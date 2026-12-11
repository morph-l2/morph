#!/usr/bin/env node
/*
 * p2p-latency-proxy.js — user-space TCP P2P latency, jitter and network-partition proxy for multi-region testing.
 *
 * Why: simulating cross-region WAN latency (e.g. us-east-1 <-> eu-central-1 <-> ap-northeast-1 <-> ap-southeast-1)
 * on a single Linux host without Docker or root/CAP_NET_ADMIN privileges. Each node dials local proxy ports in its
 * Tendermint `persistent_peers` and Geth `static-nodes.json`; the proxy forwards each full-duplex TCP stream to the
 * destination node's real P2P port while delaying chunks in FIFO order according to the (srcRegion, dstRegion) matrix.
 *
 * Usage:
 *   node scripts/p2p-latency-proxy.js [HTTP_PORT=18547]
 *
 * Environment:
 *   LATENCY_TOPOLOGY_FILE  optional JSON file written by setup-multi-region.py with {nodes, matrix, links}
 *   LATENCY_NODE_COUNT     number of nodes when no topology file is given (default 5: node 0..4)
 *   LATENCY_SCALE          multiplier applied to all delays (default 1.0; set 0 for zero-latency passthrough)
 *
 * HTTP control API (on 127.0.0.1:HTTP_PORT):
 *   GET  /health           {"status":"ok"}
 *   GET  /stats            regions, active matrix, partition state, per-link connection/byte/delay counters
 *   POST /matrix           merge link overrides, e.g. {"us-east-1:ap-northeast-1":{"delay":300,"jitter":50,"drop":false}}
 *                          (symmetric by default unless "symmetric":false is passed)
 *   POST /partition        isolate region groups, e.g. {"groups":[["us-east-1","eu-central-1"],["ap-northeast-1","ap-southeast-1"]]}
 *                          Immediately destroys active cross-partition TCP sockets and refuses new ones.
 *   POST /isolate          isolate one region from all others, e.g. {"region":"ap-northeast-1"}
 *   POST /heal             clear all partitions/drops and restore the base latency matrix
 */
const fs = require("fs");
const net = require("net");
const http = require("http");

const httpPort = Number(process.argv[2] || process.env.LATENCY_PROXY_PORT || 18547);
const scale = process.env.LATENCY_SCALE !== undefined ? Number(process.env.LATENCY_SCALE) : 1.0;

const DEFAULT_REGIONS = {
  0: "us-east-1",
  1: "us-west-2",
  2: "ap-northeast-1",
  3: "eu-central-1",
  4: "ap-southeast-1",
  5: "eu-west-1",
  6: "ap-east-1",
  7: "sa-east-1",
};

// Base one-way delays (RTT / 2) and jitter in milliseconds between regions.
const BASE_PAIRS = [
  ["us-east-1", "us-west-2", 32, 3],
  ["us-east-1", "eu-central-1", 38, 4],
  ["us-east-1", "ap-northeast-1", 75, 8],
  ["us-east-1", "ap-southeast-1", 90, 10],
  ["us-west-2", "eu-central-1", 68, 6],
  ["us-west-2", "ap-northeast-1", 52, 5],
  ["us-west-2", "ap-southeast-1", 72, 7],
  ["eu-central-1", "ap-northeast-1", 105, 12],
  ["eu-central-1", "ap-southeast-1", 80, 8],
  ["ap-northeast-1", "ap-southeast-1", 32, 3],
];

function buildDefaultMatrix(regions) {
  const m = {};
  for (const r of Object.values(regions)) {
    m[`${r}:${r}`] = { delay: 1, jitter: 0, drop: false };
  }
  for (const [a, b, delay, jitter] of BASE_PAIRS) {
    m[`${a}:${b}`] = { delay, jitter, drop: false };
    m[`${b}:${a}`] = { delay, jitter, drop: false };
  }
  return m;
}

// Default port layout matching morph-native.sh and setup-multi-region.py:
//   Geth EL P2P target:      30303 + i           proxy listen: 31000 + src*10 + dst
//   Tendermint P2P target:   26656 (i=0), 26656 + 10*(i-1) (i>=2)   proxy listen: 36000 + src*10 + dst
function defaultTmPort(i) {
  if (i === 0) return 26656;
  if (i === 1) return null; // node-1 runs in layer1 verify mode (no tendermint)
  return 26656 + 10 * (i - 1);
}

function buildDefaultTopology(nodeCount) {
  const nodes = {};
  for (let i = 0; i < nodeCount; i++) {
    nodes[i] = {
      index: i,
      name: `node-${i}`,
      region: DEFAULT_REGIONS[i] || `region-${i}`,
      elP2pPort: 30303 + i,
      tmP2pPort: defaultTmPort(i),
    };
  }
  const links = [];
  for (let src = 0; src < nodeCount; src++) {
    for (let dst = 0; dst < nodeCount; dst++) {
      if (src === dst) continue;
      links.push({
        kind: "el",
        src,
        dst,
        srcRegion: nodes[src].region,
        dstRegion: nodes[dst].region,
        listenPort: 31000 + src * 10 + dst,
        targetHost: "127.0.0.1",
        targetPort: nodes[dst].elP2pPort,
      });
      if (nodes[src].tmP2pPort && nodes[dst].tmP2pPort) {
        links.push({
          kind: "tm",
          src,
          dst,
          srcRegion: nodes[src].region,
          dstRegion: nodes[dst].region,
          listenPort: 36000 + src * 10 + dst,
          targetHost: "127.0.0.1",
          targetPort: nodes[dst].tmP2pPort,
        });
      }
    }
  }
  return { nodes, matrix: buildDefaultMatrix(DEFAULT_REGIONS), links };
}

function loadTopology() {
  const file = process.env.LATENCY_TOPOLOGY_FILE;
  if (file && fs.existsSync(file)) {
    const raw = JSON.parse(fs.readFileSync(file, "utf8"));
    return {
      nodes: raw.nodes || {},
      matrix: raw.matrix || buildDefaultMatrix(DEFAULT_REGIONS),
      links: raw.links || [],
    };
  }
  const count = Number(process.env.LATENCY_NODE_COUNT || 5);
  return buildDefaultTopology(count);
}

const initial = loadTopology();
const baseMatrix = JSON.parse(JSON.stringify(initial.matrix));
let matrix = JSON.parse(JSON.stringify(initial.matrix));
let partitionGroups = null; // null or Array<Array<string>>

const activeSockets = new Set(); // { srcRegion, dstRegion, client, upstream, linkKey }
const linkStats = {};

function pairKey(a, b) {
  return `${a}:${b}`;
}

function isPartitioned(srcRegion, dstRegion) {
  if (!partitionGroups || srcRegion === dstRegion) return false;
  for (const grp of partitionGroups) {
    const hasSrc = grp.includes(srcRegion);
    const hasDst = grp.includes(dstRegion);
    if (hasSrc && hasDst) return false;
    if (hasSrc !== hasDst) return true;
  }
  return false;
}

function getLinkRule(srcRegion, dstRegion) {
  const key = pairKey(srcRegion, dstRegion);
  const rule = matrix[key] || { delay: srcRegion === dstRegion ? 1 : 50, jitter: 0, drop: false };
  const drop = Boolean(rule.drop) || isPartitioned(srcRegion, dstRegion);
  return {
    delay: Math.max(0, Number(rule.delay || 0) * scale),
    jitter: Math.max(0, Number(rule.jitter || 0) * scale),
    drop,
  };
}

function dropSeveredSockets() {
  let dropped = 0;
  for (const conn of Array.from(activeSockets)) {
    const fwd = getLinkRule(conn.srcRegion, conn.dstRegion);
    const rev = getLinkRule(conn.dstRegion, conn.srcRegion);
    if (fwd.drop || rev.drop) {
      conn.client.destroy();
      conn.upstream.destroy();
      activeSockets.delete(conn);
      if (linkStats[conn.linkKey]) linkStats[conn.linkKey].droppedConnections++;
      dropped++;
    }
  }
  return dropped;
}

/*
 * FIFO delayed stream forwarding:
 * Pauses reads only when the socket buffer is full, schedules each chunk at
 * `max(lastScheduledTime, now + delay ± jitter)` so chunks are never reordered,
 * and cleans up pending timers on socket close.
 */
function pipeDelayed(reader, writer, getRule, statObj) {
  let lastScheduled = Date.now();
  const timers = new Set();

  reader.on("data", (chunk) => {
    const rule = getRule();
    if (rule.drop) {
      statObj.droppedConnections++;
      reader.destroy();
      writer.destroy();
      return;
    }
    const jitter = rule.jitter > 0 ? (Math.random() * 2 - 1) * rule.jitter : 0;
    const targetDelay = Math.max(0, Math.round(rule.delay + jitter));
    const now = Date.now();
    const fireAt = Math.max(lastScheduled, now + targetDelay);
    lastScheduled = fireAt;
    const waitMs = Math.max(0, fireAt - now);

    statObj.chunks++;
    statObj.bytes += chunk.length;
    statObj.totalDelayMs += waitMs;

    if (waitMs === 0) {
      if (!writer.destroyed) writer.write(chunk);
      return;
    }
    const t = setTimeout(() => {
      timers.delete(t);
      if (!writer.destroyed) writer.write(chunk);
    }, waitMs);
    timers.add(t);
  });

  const cleanup = () => {
    for (const t of timers) clearTimeout(t);
    timers.clear();
  };
  reader.on("close", () => { cleanup(); writer.destroy(); });
  reader.on("error", () => { cleanup(); writer.destroy(); });
  writer.on("close", cleanup);
  writer.on("error", () => { cleanup(); reader.destroy(); });
}

const servers = [];

function startLinkServer(link) {
  const linkKey = `${link.kind}:node${link.src}(${link.srcRegion})->node${link.dst}(${link.dstRegion}):${link.listenPort}->${link.targetPort}`;
  linkStats[linkKey] = {
    kind: link.kind,
    src: link.src,
    dst: link.dst,
    srcRegion: link.srcRegion,
    dstRegion: link.dstRegion,
    listenPort: link.listenPort,
    targetPort: link.targetPort,
    connections: 0,
    activeConnections: 0,
    droppedConnections: 0,
    tx: { chunks: 0, bytes: 0, totalDelayMs: 0 },
    rx: { chunks: 0, bytes: 0, totalDelayMs: 0 },
  };

  const srv = net.createServer((client) => {
    const st = linkStats[linkKey];
    const fwdRule = getLinkRule(link.srcRegion, link.dstRegion);
    const revRule = getLinkRule(link.dstRegion, link.srcRegion);
    if (fwdRule.drop || revRule.drop) {
      st.droppedConnections++;
      client.destroy();
      return;
    }
    st.connections++;
    st.activeConnections++;
    client.setNoDelay(true);

    const upstream = net.connect(link.targetPort, link.targetHost || "127.0.0.1");
    upstream.setNoDelay(true);

    const record = { srcRegion: link.srcRegion, dstRegion: link.dstRegion, client, upstream, linkKey };
    activeSockets.add(record);

    let closed = false;
    const onDone = () => {
      if (closed) return;
      closed = true;
      st.activeConnections = Math.max(0, st.activeConnections - 1);
      activeSockets.delete(record);
    };
    client.on("close", onDone);
    upstream.on("close", onDone);
    client.on("error", () => upstream.destroy());
    upstream.on("error", () => client.destroy());

    pipeDelayed(client, upstream, () => getLinkRule(link.srcRegion, link.dstRegion), st.tx);
    pipeDelayed(upstream, client, () => getLinkRule(link.dstRegion, link.srcRegion), st.rx);
  });

  return new Promise((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(link.listenPort, "127.0.0.1", () => {
      servers.push(srv);
      resolve();
    });
  });
}

function readJson(req) {
  return new Promise((resolve, reject) => {
    let body = "";
    req.on("data", (c) => { body += c; });
    req.on("end", () => {
      if (!body.trim()) return resolve({});
      try { resolve(JSON.parse(body)); } catch (e) { reject(e); }
    });
  });
}

const controlServer = http.createServer(async (req, res) => {
  const send = (code, obj) => {
    res.statusCode = code;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify(obj, null, 2));
  };

  try {
    if (req.method === "GET" && req.url === "/health") {
      return send(200, { status: "ok", links: initial.links.length, activeSockets: activeSockets.size });
    }
    if (req.method === "GET" && req.url === "/stats") {
      const summary = {};
      for (const [k, v] of Object.entries(linkStats)) {
        if (v.connections > 0 || v.droppedConnections > 0) {
          summary[k] = {
            ...v,
            avgTxDelayMs: v.tx.chunks ? Math.round(v.tx.totalDelayMs / v.tx.chunks) : 0,
            avgRxDelayMs: v.rx.chunks ? Math.round(v.rx.totalDelayMs / v.rx.chunks) : 0,
          };
        }
      }
      return send(200, {
        scale,
        nodes: initial.nodes,
        partitionGroups,
        activeSockets: activeSockets.size,
        matrix,
        activeLinks: summary,
      });
    }
    if (req.method === "POST" && req.url === "/matrix") {
      const body = await readJson(req);
      const symmetric = body.symmetric !== false;
      const updates = body.links || body;
      let changed = 0;
      for (const [k, cfg] of Object.entries(updates)) {
        if (k === "symmetric" || typeof cfg !== "object" || cfg === null) continue;
        matrix[k] = { ...(matrix[k] || { delay: 0, jitter: 0, drop: false }), ...cfg };
        changed++;
        if (symmetric && k.includes(":")) {
          const [a, b] = k.split(":");
          const rev = `${b}:${a}`;
          matrix[rev] = { ...(matrix[rev] || { delay: 0, jitter: 0, drop: false }), ...cfg };
        }
      }
      const severed = dropSeveredSockets();
      return send(200, { ok: true, changed, severed });
    }
    if (req.method === "POST" && req.url === "/partition") {
      const body = await readJson(req);
      if (!Array.isArray(body.groups) || body.groups.length < 2) {
        return send(400, { error: "expected {\"groups\": [[\"regionA\", ...], [\"regionB\", ...]]}" });
      }
      partitionGroups = body.groups;
      const severed = dropSeveredSockets();
      return send(200, { ok: true, partitionGroups, severed });
    }
    if (req.method === "POST" && req.url === "/isolate") {
      const body = await readJson(req);
      const target = body.region;
      if (!target) return send(400, { error: "expected {\"region\": \"...\"}" });
      const allRegions = Array.from(new Set(Object.values(initial.nodes).map((n) => n.region)));
      const others = allRegions.filter((r) => r !== target);
      partitionGroups = [[target], others];
      const severed = dropSeveredSockets();
      return send(200, { ok: true, isolated: target, partitionGroups, severed });
    }
    if (req.method === "POST" && req.url === "/heal") {
      partitionGroups = null;
      matrix = JSON.parse(JSON.stringify(baseMatrix));
      return send(200, { ok: true, partitionGroups: null });
    }
    send(404, { error: "not found" });
  } catch (e) {
    send(400, { error: e.message });
  }
});

(async () => {
  for (const link of initial.links) {
    await startLinkServer(link);
  }
  controlServer.listen(httpPort, "127.0.0.1", () => {
    console.error(`[p2p-latency-proxy] listening on 127.0.0.1:${httpPort} (${initial.links.length} P2P proxy ports active, scale=${scale})`);
  });
})();
