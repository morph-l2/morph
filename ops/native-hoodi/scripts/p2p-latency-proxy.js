#!/usr/bin/env node
/*
 * p2p-latency-proxy.js — user-space TCP P2P latency, jitter and network-partition proxy for multi-region testing.
 *
 * Why: simulating cross-region WAN latency (e.g. us-east-1 <-> eu-central-1 <-> ap-northeast-1 <-> ap-southeast-1)
 * on a single Linux host without Docker or root/CAP_NET_ADMIN privileges. Each node dials local proxy ports in its
 * Tendermint `persistent_peers` and Geth `static-nodes.json`; the proxy forwards each full-duplex TCP stream to the
 * destination node's real P2P port while delaying chunks in strict FIFO order according to the (srcRegion, dstRegion)
 * matrix.
 *
 * Port ranges (kept below Linux default ephemeral range 32768..60999):
 *   Geth EL P2P proxy:     31000 + src*10 + dst  -> 127.0.0.1:(30303 + dst)
 *   Tendermint P2P proxy:  32000 + src*10 + dst  -> 127.0.0.1:(26656 for dst=0, 26656 + 10*(dst-1) for dst>=2)
 *
 * Usage:
 *   node scripts/p2p-latency-proxy.js [HTTP_PORT=18547]
 *
 * Environment:
 *   LATENCY_TOPOLOGY_FILE  optional JSON file written by setup-multi-region.py with {nodes, matrix, links}
 *   LATENCY_NODE_COUNT     number of nodes when no topology file is given (default 5: node 0..4)
 *   LATENCY_SCALE          multiplier applied to all delays (default 1.0; set 0 for zero-latency passthrough)
 *
 * HTTP control API (on 127.0.0.1:HTTP_PORT; POST with a body requires Content-Type: application/json):
 *   GET  /health           {"status":"ok"}
 *   GET  /stats            regions, active matrix, partition state, per-link connection/byte/delay counters
 *   POST /matrix           merge link overrides, e.g. {"us-east-1:ap-northeast-1":{"delay":300,"jitter":50,"drop":false}}
 *   POST /partition        isolate region groups, e.g. {"groups":[["us-east-1","eu-central-1"],["ap-northeast-1","ap-southeast-1"]]}
 *   POST /isolate          isolate one region from all others, e.g. {"region":"ap-northeast-1"}
 *   POST /heal             clear all partitions/drops and restore the base latency matrix
 */
const fs = require("fs");
const net = require("net");
const http = require("http");
const { performance } = require("perf_hooks");

const httpPort = Number(process.argv[2] || process.env.LATENCY_PROXY_PORT || 18547);
const rawScale = process.env.LATENCY_SCALE !== undefined ? Number(process.env.LATENCY_SCALE) : 1.0;
const scale = Number.isFinite(rawScale) && rawScale >= 0 ? rawScale : 1.0;

const HIGH_WATER_BYTES = 256 * 1024;
const LOW_WATER_BYTES = 64 * 1024;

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

// Complete 28-pair one-way delay (RTT / 2) and jitter matrix in milliseconds across all 8 default regions.
const BASE_PAIRS = [
  ["us-east-1", "us-west-2", 32, 3],
  ["us-east-1", "ap-northeast-1", 75, 8],
  ["us-east-1", "eu-central-1", 38, 4],
  ["us-east-1", "ap-southeast-1", 90, 10],
  ["us-east-1", "eu-west-1", 34, 4],
  ["us-east-1", "ap-east-1", 85, 9],
  ["us-east-1", "sa-east-1", 58, 6],
  ["us-west-2", "ap-northeast-1", 52, 5],
  ["us-west-2", "eu-central-1", 68, 6],
  ["us-west-2", "ap-southeast-1", 72, 7],
  ["us-west-2", "eu-west-1", 64, 6],
  ["us-west-2", "ap-east-1", 65, 6],
  ["us-west-2", "sa-east-1", 86, 8],
  ["ap-northeast-1", "eu-central-1", 105, 12],
  ["ap-northeast-1", "ap-southeast-1", 32, 3],
  ["ap-northeast-1", "eu-west-1", 102, 11],
  ["ap-northeast-1", "ap-east-1", 24, 3],
  ["ap-northeast-1", "sa-east-1", 132, 14],
  ["eu-central-1", "ap-southeast-1", 80, 8],
  ["eu-central-1", "eu-west-1", 12, 2],
  ["eu-central-1", "ap-east-1", 92, 9],
  ["eu-central-1", "sa-east-1", 95, 10],
  ["ap-southeast-1", "eu-west-1", 84, 8],
  ["ap-southeast-1", "ap-east-1", 18, 2],
  ["ap-southeast-1", "sa-east-1", 148, 15],
  ["eu-west-1", "ap-east-1", 96, 10],
  ["eu-west-1", "sa-east-1", 90, 9],
  ["ap-east-1", "sa-east-1", 142, 14],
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
          listenPort: 32000 + src * 10 + dst,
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
let partitionGroups = null;

const activeSockets = new Set();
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
  const d = Number(rule.delay);
  const j = Number(rule.jitter);
  return {
    delay: Number.isFinite(d) && d >= 0 ? d * scale : 0,
    jitter: Number.isFinite(j) && j >= 0 ? j * scale : 0,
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
 * Single-queue + single-timer FIFO delayed pipe:
 * - All chunks (and any half-close EOF marker) enter a single per-direction array `queue` in arrival order.
 * - A single timer wakes at `queue[0].fireAt` (measured with monotonic `performance.now()`) and drains
 *   all items whose `fireAt <= performance.now()` strictly from `queue[0]` onward. Chunks can never overtake
 *   each other even when clamped to the same millisecond.
 * - Backpressure: pauses `reader` when `queuedBytes >= HIGH_WATER_BYTES` or when `writer.write()` returns false,
 *   and resumes once `writer` drains and `queuedBytes <= LOW_WATER_BYTES`.
 * - Graceful half-close: when `reader` emits `end`, an `{ eof: true }` item is queued after all pending chunks
 *   so trailing bytes are delivered before `writer.end()`.
 */
function pipeDelayed(reader, writer, getRule, statObj) {
  const queue = [];
  let timer = null;
  let lastScheduled = performance.now();
  let queuedBytes = 0;
  let pausedForBuffer = false;
  let waitingDrain = false;
  let readerEnded = false;
  let aborted = false;

  function clearTimer() {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
  }

  function abortBoth() {
    if (aborted) return;
    aborted = true;
    clearTimer();
    queue.length = 0;
    queuedBytes = 0;
    reader.destroy();
    writer.destroy();
  }

  function maybeResumeReader() {
    if (!aborted && !readerEnded && pausedForBuffer && !waitingDrain && queuedBytes <= LOW_WATER_BYTES) {
      pausedForBuffer = false;
      reader.resume();
    }
  }

  function drainQueue() {
    if (aborted || waitingDrain) return;
    const rule = getRule();
    if (rule.drop) {
      statObj.droppedConnections++;
      abortBoth();
      return;
    }

    const now = performance.now();
    while (queue.length > 0) {
      const head = queue[0];
      const remain = head.fireAt - performance.now();
      if (remain > 0.5) {
        if (timer === null) {
          timer = setTimeout(() => {
            timer = null;
            drainQueue();
          }, Math.ceil(remain));
        }
        return;
      }
      queue.shift();
      if (head.eof) {
        if (!writer.destroyed) writer.end();
        return;
      }
      queuedBytes -= head.chunk.length;
      if (writer.destroyed) {
        abortBoth();
        return;
      }
      const ok = writer.write(head.chunk);
      if (!ok) {
        waitingDrain = true;
        if (!pausedForBuffer && !readerEnded) {
          pausedForBuffer = true;
          reader.pause();
        }
        writer.once("drain", () => {
          waitingDrain = false;
          maybeResumeReader();
          drainQueue();
        });
        return;
      }
    }
    void now;
    maybeResumeReader();
  }

  reader.on("data", (chunk) => {
    if (aborted) return;
    const rule = getRule();
    if (rule.drop) {
      statObj.droppedConnections++;
      abortBoth();
      return;
    }
    const jitter = rule.jitter > 0 ? (Math.random() * 2 - 1) * rule.jitter : 0;
    const targetDelay = Math.max(0, Math.round(rule.delay + jitter));
    const now = performance.now();
    const fireAt = Math.max(lastScheduled, now + targetDelay);
    lastScheduled = fireAt;
    const waitMs = Math.max(0, Math.round(fireAt - now));

    statObj.chunks++;
    statObj.bytes += chunk.length;
    statObj.totalDelayMs += waitMs;

    queue.push({ chunk, fireAt, eof: false });
    queuedBytes += chunk.length;
    if (!pausedForBuffer && queuedBytes >= HIGH_WATER_BYTES) {
      pausedForBuffer = true;
      reader.pause();
    }
    drainQueue();
  });

  reader.on("end", () => {
    readerEnded = true;
    if (aborted) return;
    queue.push({ chunk: null, fireAt: lastScheduled, eof: true });
    drainQueue();
  });

  reader.on("error", abortBoth);
  writer.on("error", abortBoth);
  writer.on("close", () => {
    aborted = true;
    clearTimer();
    queue.length = 0;
    queuedBytes = 0;
  });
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

  const srv = net.createServer({ allowHalfOpen: true }, (client) => {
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

    const upstream = net.connect({
      port: link.targetPort,
      host: link.targetHost || "127.0.0.1",
      allowHalfOpen: true,
    });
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

    pipeDelayed(client, upstream, () => getLinkRule(link.srcRegion, link.dstRegion), st.tx);
    pipeDelayed(upstream, client, () => getLinkRule(link.dstRegion, link.srcRegion), st.rx);
  });

  return new Promise((resolve, reject) => {
    srv.once("error", (err) => {
      reject(new Error(`failed to bind ${linkKey} on 127.0.0.1:${link.listenPort}: ${err.message}`));
    });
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
      const ct = String(req.headers["content-type"] || "").toLowerCase();
      if (!ct.includes("application/json")) {
        const err = new Error("POST body requires Content-Type: application/json");
        err.statusCode = 415;
        return reject(err);
      }
      try { resolve(JSON.parse(body)); } catch (e) { reject(e); }
    });
  });
}

function validateLinkConfig(key, cfg) {
  if (typeof cfg !== "object" || cfg === null || Array.isArray(cfg)) {
    throw new Error(`invalid config object for ${key}`);
  }
  const out = {};
  if (cfg.delay !== undefined) {
    const d = Number(cfg.delay);
    if (typeof cfg.delay === "boolean" || !Number.isFinite(d) || d < 0) {
      throw new Error(`invalid delay for ${key}: must be a non-negative number`);
    }
    out.delay = d;
  }
  if (cfg.jitter !== undefined) {
    const j = Number(cfg.jitter);
    if (typeof cfg.jitter === "boolean" || !Number.isFinite(j) || j < 0) {
      throw new Error(`invalid jitter for ${key}: must be a non-negative number`);
    }
    out.jitter = j;
  }
  if (cfg.drop !== undefined) {
    if (typeof cfg.drop !== "boolean") {
      throw new Error(`invalid drop for ${key}: must be boolean`);
    }
    out.drop = cfg.drop;
  }
  return out;
}

const controlServer = http.createServer(async (req, res) => {
  const send = (code, obj) => {
    res.statusCode = code;
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify(obj, null, 2));
  };

  // Block browser cross-site requests (CSRF / DNS-rebinding protection on localhost)
  if (req.headers.origin || req.headers["sec-fetch-site"] === "cross-site") {
    return send(403, { error: "browser cross-origin requests are not allowed" });
  }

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
      const validated = [];
      for (const [k, cfg] of Object.entries(updates)) {
        if (k === "symmetric") continue;
        validated.push([k, validateLinkConfig(k, cfg)]);
      }
      for (const [k, cleanCfg] of validated) {
        matrix[k] = { ...(matrix[k] || { delay: 0, jitter: 0, drop: false }), ...cleanCfg };
        if (symmetric && k.includes(":")) {
          const [a, b] = k.split(":");
          const rev = `${b}:${a}`;
          matrix[rev] = { ...(matrix[rev] || { delay: 0, jitter: 0, drop: false }), ...cleanCfg };
        }
      }
      const severed = dropSeveredSockets();
      return send(200, { ok: true, changed: validated.length, severed });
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
    send(e.statusCode || 400, { error: e.message });
  }
});

(async () => {
  try {
    for (const link of initial.links) {
      await startLinkServer(link);
    }
    await new Promise((resolve, reject) => {
      controlServer.once("error", (err) => {
        reject(new Error(`failed to bind HTTP control port 127.0.0.1:${httpPort}: ${err.message}`));
      });
      controlServer.listen(httpPort, "127.0.0.1", resolve);
    });
    console.error(`[p2p-latency-proxy] listening on 127.0.0.1:${httpPort} (${initial.links.length} P2P proxy ports active, scale=${scale})`);
  } catch (err) {
    console.error(`[p2p-latency-proxy] fatal: ${err.message}`);
    for (const s of servers) {
      try { s.close(); } catch (_) {}
    }
    process.exit(1);
  }
})();
