#!/usr/bin/env node
/*
 * p2p-latency-proxy.selftest.js — offline self-test for p2p-latency-proxy.js.
 *
 * Tests:
 *   1. Full-duplex RTT delay matches the configured (srcRegion, dstRegion) one-way delays.
 *   2. FIFO ordering is preserved under high-frequency burst writes with jitter.
 *   3. Dynamic runtime latency update via POST /matrix takes effect immediately on open sockets.
 *   4. Network partition via POST /partition severs cross-partition sockets and leaves intra-partition sockets intact.
 *   5. POST /heal restores connectivity and base latency.
 */
const fs = require("fs");
const os = require("os");
const net = require("net");
const path = require("path");
const { spawn } = require("child_process");

const PROXY = process.argv[2] || path.join(__dirname, "p2p-latency-proxy.js");
const BASE = 41000 + Math.floor(Math.random() * 5000);
const HTTP_PORT = BASE;
const TARGET_A = BASE + 1;
const TARGET_B = BASE + 2;
const LISTEN_0_TO_1 = BASE + 10; // us-east-1 -> us-east-1 (same region, 2ms one-way)
const LISTEN_0_TO_2 = BASE + 11; // us-east-1 -> ap-northeast-1 (cross region, 60ms one-way -> ~120ms RTT)

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Echo server that replies to each newline-terminated frame with the same line.
function startEchoServer(port) {
  const srv = net.createServer((sock) => {
    sock.setNoDelay(true);
    sock.on("data", (d) => { if (!sock.destroyed) sock.write(d); });
    sock.on("error", () => {});
  });
  return new Promise((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(port, "127.0.0.1", () => resolve(srv));
  });
}

function sendFrameAndMeasureRtt(sock, payload) {
  return new Promise((resolve, reject) => {
    const t0 = Date.now();
    let buf = "";
    const onData = (d) => {
      buf += d.toString("utf8");
      if (buf.includes("\n")) {
        cleanup();
        resolve({ line: buf.trim(), rttMs: Date.now() - t0 });
      }
    };
    const onErr = (e) => { cleanup(); reject(e); };
    const onClose = () => { cleanup(); reject(new Error("socket closed")); };
    const cleanup = () => {
      sock.off("data", onData);
      sock.off("error", onErr);
      sock.off("close", onClose);
    };
    sock.on("data", onData);
    sock.on("error", onErr);
    sock.on("close", onClose);
    sock.write(payload + "\n");
  });
}

(async () => {
  const tmpFile = path.join(os.tmpdir(), `p2p-latency-topo-${process.pid}.json`);
  const topology = {
    nodes: {
      0: { index: 0, name: "node-0", region: "us-east-1" },
      1: { index: 1, name: "node-1", region: "us-east-1" },
      2: { index: 2, name: "node-2", region: "ap-northeast-1" },
    },
    matrix: {
      "us-east-1:us-east-1": { delay: 2, jitter: 0, drop: false },
      "us-east-1:ap-northeast-1": { delay: 60, jitter: 0, drop: false },
      "ap-northeast-1:us-east-1": { delay: 60, jitter: 0, drop: false },
    },
    links: [
      { kind: "tm", src: 0, dst: 1, srcRegion: "us-east-1", dstRegion: "us-east-1", listenPort: LISTEN_0_TO_1, targetPort: TARGET_A },
      { kind: "tm", src: 0, dst: 2, srcRegion: "us-east-1", dstRegion: "ap-northeast-1", listenPort: LISTEN_0_TO_2, targetPort: TARGET_B },
    ],
  };
  fs.writeFileSync(tmpFile, JSON.stringify(topology));

  let echoA, echoB, proxyProc;
  let failed = 0;
  const check = (name, ok, detail) => {
    console.log((ok ? "PASS " : "FAIL ") + name + "  " + detail);
    if (!ok) failed++;
  };

  try {
    echoA = await startEchoServer(TARGET_A);
    echoB = await startEchoServer(TARGET_B);
    proxyProc = spawn("node", [PROXY, String(HTTP_PORT)], {
      stdio: ["ignore", "ignore", "inherit"],
      env: { ...process.env, LATENCY_TOPOLOGY_FILE: tmpFile, LATENCY_SCALE: "1" },
    });

    for (let i = 0; i < 50; i++) {
      try {
        const r = await fetch(`http://127.0.0.1:${HTTP_PORT}/health`).then((x) => x.json());
        if (r.status === "ok") break;
      } catch (_) {
        await sleep(50);
      }
    }

    const sIntra = net.connect(LISTEN_0_TO_1, "127.0.0.1");
    const sCross = net.connect(LISTEN_0_TO_2, "127.0.0.1");
    await Promise.all([
      new Promise((res) => sIntra.once("connect", res)),
      new Promise((res) => sCross.once("connect", res)),
    ]);

    // 1) Intra-region vs cross-region RTT
    const rIntra = await sendFrameAndMeasureRtt(sIntra, "ping-intra");
    const rCross = await sendFrameAndMeasureRtt(sCross, "ping-cross");
    check(
      "intra-region RTT (~4ms) vs cross-region RTT (~120ms)",
      rIntra.line === "ping-intra" && rCross.line === "ping-cross" && rIntra.rttMs < 40 && rCross.rttMs >= 100,
      `intra=${rIntra.rttMs}ms, cross=${rCross.rttMs}ms`
    );

    // 2) FIFO ordering under burst with jitter
    await fetch(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      method: "POST",
      body: JSON.stringify({ "us-east-1:ap-northeast-1": { delay: 30, jitter: 20 } }),
    });
    const expected = Array.from({ length: 20 }, (_, i) => `frame-${i}`).join("\n") + "\n";
    const orderDone = new Promise((resolve) => {
      let acc = "";
      const h = (d) => {
        acc += d.toString("utf8");
        if (acc.length >= expected.length) { sCross.off("data", h); resolve(acc); }
      };
      sCross.on("data", h);
    });
    for (let i = 0; i < 20; i++) sCross.write(`frame-${i}\n`);
    const received = await orderDone;
    check("FIFO byte order preserved across 20 burst frames with jitter", received === expected, `bytes=${received.length}`);

    // 3) Dynamic matrix update increases RTT immediately
    await fetch(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      method: "POST",
      body: JSON.stringify({ "us-east-1:ap-northeast-1": { delay: 110, jitter: 0 } }),
    });
    const rBumped = await sendFrameAndMeasureRtt(sCross, "ping-bumped");
    check("POST /matrix updates live connection RTT to ~220ms", rBumped.rttMs >= 190, `rtt=${rBumped.rttMs}ms`);

    // 4) POST /partition severs cross-region socket while keeping intra-region socket alive
    const crossClosed = new Promise((res) => sCross.once("close", () => res(true)));
    await fetch(`http://127.0.0.1:${HTTP_PORT}/partition`, {
      method: "POST",
      body: JSON.stringify({ groups: [["us-east-1"], ["ap-northeast-1"]] }),
    });
    const wasClosed = await Promise.race([crossClosed, sleep(1000).then(() => false)]);
    const rIntraStillAlive = await sendFrameAndMeasureRtt(sIntra, "still-alive");
    check(
      "POST /partition severs cross-partition socket and preserves intra-partition socket",
      wasClosed && rIntraStillAlive.line === "still-alive",
      `crossClosed=${wasClosed}, intraReply=${rIntraStillAlive.line}`
    );

    // 5) POST /heal restores connectivity
    await fetch(`http://127.0.0.1:${HTTP_PORT}/heal`, { method: "POST" });
    const sCrossReconnected = net.connect(LISTEN_0_TO_2, "127.0.0.1");
    await new Promise((res) => sCrossReconnected.once("connect", res));
    const rHealed = await sendFrameAndMeasureRtt(sCrossReconnected, "ping-healed");
    check(
      "POST /heal restores cross-region connectivity and base RTT (~120ms)",
      rHealed.line === "ping-healed" && rHealed.rttMs >= 100 && rHealed.rttMs < 180,
      `rtt=${rHealed.rttMs}ms`
    );

    sIntra.destroy();
    sCrossReconnected.destroy();
  } catch (e) {
    console.log("FAIL test harness  " + (e && e.stack ? e.stack : e));
    failed++;
  } finally {
    if (proxyProc) try { proxyProc.kill(); } catch (_) {}
    if (echoA) echoA.close();
    if (echoB) echoB.close();
    try { fs.unlinkSync(tmpFile); } catch (_) {}
  }
  console.log(failed ? `\n${failed} FAILED` : "\nall passed");
  process.exit(failed ? 1 : 0);
})();
