#!/usr/bin/env node
/*
 * p2p-latency-proxy.selftest.js — offline self-test for p2p-latency-proxy.js.
 *
 * Tests:
 *   1. Full-duplex RTT delay matches the configured (srcRegion, dstRegion) one-way delays.
 *   2. High-rate multi-tick burst (5,000 frames across many 1ms ticks with jitter) preserves 100% FIFO order (0 out-of-order pairs).
 *   3. Graceful half-close (`end` while chunks are delayed in-flight) flushes all trailing bytes before closing.
 *   4. Dynamic runtime latency update via POST /matrix takes effect immediately on open sockets.
 *   5. Input validation & security: rejects NaN/negative delay (400), text/plain POST (415), and browser Origin headers (403).
 *   6. Network partition via POST /partition severs cross-partition sockets and leaves intra-partition sockets intact.
 *   7. POST /heal restores connectivity and base latency.
 */
const fs = require("fs");
const os = require("os");
const net = require("net");
const path = require("path");
const { spawn } = require("child_process");

const PROXY = process.argv[2] || path.join(__dirname, "p2p-latency-proxy.js");
const BASE = 21000 + Math.floor(Math.random() * 5000);
const HTTP_PORT = BASE;
const TARGET_A = BASE + 1;
const TARGET_B = BASE + 2;
const LISTEN_0_TO_1 = BASE + 10; // us-east-1 -> us-east-1 (same region, 2ms one-way)
const LISTEN_0_TO_2 = BASE + 11; // us-east-1 -> ap-northeast-1 (cross region, 60ms one-way -> ~120ms RTT)

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const postJson = (url, obj, headers = {}) =>
  fetch(url, {
    method: "POST",
    headers: { "content-type": "application/json", ...headers },
    body: JSON.stringify(obj),
  });

function startEchoServer(port) {
  const srv = net.createServer({ allowHalfOpen: true }, (sock) => {
    sock.setNoDelay(true);
    sock.on("data", (d) => { if (!sock.destroyed) sock.write(d); });
    sock.on("end", () => { if (!sock.destroyed) sock.end(); });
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

    // 2) High-rate multi-tick burst with jitter (5,000 frames across multiple 1ms ticks -> 0 out-of-order pairs)
    await postJson(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      "us-east-1:ap-northeast-1": { delay: 25, jitter: 20 },
    });
    const TOTAL_FRAMES = 5000;
    const sBurst = net.connect(LISTEN_0_TO_2, "127.0.0.1");
    sBurst.setNoDelay(true);
    await new Promise((res) => sBurst.once("connect", res));

    const burstReceived = new Promise((resolve) => {
      const chunks = [];
      let lineCount = 0;
      sBurst.on("data", (d) => {
        chunks.push(d);
        for (let i = 0; i < d.length; i++) {
          if (d[i] === 10) lineCount++;
        }
        if (lineCount >= TOTAL_FRAMES) {
          resolve(Buffer.concat(chunks).toString("utf8"));
        }
      });
    });

    // Send 5,000 frames paced at ~5 frames per millisecond across 1,000 ticks (the exact condition that triggered Date.now() vs setTimeout skew)
    for (let i = 0; i < TOTAL_FRAMES; i++) {
      sBurst.write(`${i}\n`);
      if (i % 5 === 4) await new Promise((r) => setImmediate(r));
    }
    const burstText = await burstReceived;
    const lines = burstText.trim().split("\n").map(Number);
    let outOfOrder = 0;
    for (let i = 1; i < lines.length; i++) {
      if (lines[i] !== lines[i - 1] + 1) outOfOrder++;
    }
    sBurst.destroy();
    check(
      "single-queue + single-timer preserves strict FIFO across 5,000 multi-tick frames with jitter",
      lines.length === TOTAL_FRAMES && outOfOrder === 0,
      `frames=${lines.length}, outOfOrder=${outOfOrder}`
    );

    // 3) Graceful half-close (end while delayed chunks are still queued in-flight)
    const sHalf = net.connect({ port: LISTEN_0_TO_2, host: "127.0.0.1", allowHalfOpen: true });
    await new Promise((res) => sHalf.once("connect", res));
    const halfDone = new Promise((resolve) => {
      let buf = "";
      sHalf.on("data", (d) => { buf += d.toString("utf8"); });
      sHalf.on("end", () => resolve(buf));
    });
    sHalf.write("trailing-1\n");
    sHalf.write("trailing-2\n");
    sHalf.end("trailing-3\n"); // immediate FIN while chunks are still delayed by ~25ms
    const trailing = await halfDone;
    check(
      "graceful half-close flushes all delayed trailing bytes before EOF",
      trailing === "trailing-1\ntrailing-2\ntrailing-3\n",
      `received=${JSON.stringify(trailing)}`
    );

    // 4) Dynamic matrix update increases RTT immediately
    await postJson(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      "us-east-1:ap-northeast-1": { delay: 110, jitter: 0 },
    });
    const rBumped = await sendFrameAndMeasureRtt(sCross, "ping-bumped");
    check("POST /matrix updates live connection RTT to ~220ms", rBumped.rttMs >= 190, `rtt=${rBumped.rttMs}ms`);

    // 5) Input validation & security checks (NaN delay -> 400, text/plain -> 415, browser Origin -> 403)
    const rNan = await postJson(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      "us-east-1:ap-northeast-1": { delay: "not-a-number" },
    });
    const rNeg = await postJson(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      "us-east-1:ap-northeast-1": { delay: -10 },
    });
    const rPlain = await fetch(`http://127.0.0.1:${HTTP_PORT}/matrix`, {
      method: "POST",
      headers: { "content-type": "text/plain" },
      body: '{"us-east-1:ap-northeast-1":{"delay":10}}',
    });
    const rOrigin = await postJson(
      `http://127.0.0.1:${HTTP_PORT}/matrix`,
      { "us-east-1:ap-northeast-1": { delay: 10 } },
      { Origin: "https://evil.example" }
    );
    check(
      "control API rejects NaN/negative delay (400), text/plain POST (415), and browser Origin (403)",
      rNan.status === 400 && rNeg.status === 400 && rPlain.status === 415 && rOrigin.status === 403,
      `nan=${rNan.status}, neg=${rNeg.status}, plain=${rPlain.status}, origin=${rOrigin.status}`
    );

    // 6) POST /partition severs cross-region socket while keeping intra-region socket alive
    const crossClosed = new Promise((res) => sCross.once("close", () => res(true)));
    await postJson(`http://127.0.0.1:${HTTP_PORT}/partition`, {
      groups: [["us-east-1"], ["ap-northeast-1"]],
    });
    const wasClosed = await Promise.race([crossClosed, sleep(1000).then(() => false)]);
    const rIntraStillAlive = await sendFrameAndMeasureRtt(sIntra, "still-alive");
    check(
      "POST /partition severs cross-partition socket and preserves intra-partition socket",
      wasClosed && rIntraStillAlive.line === "still-alive",
      `crossClosed=${wasClosed}, intraReply=${rIntraStillAlive.line}`
    );

    // 7) POST /heal restores connectivity
    await postJson(`http://127.0.0.1:${HTTP_PORT}/heal`, {});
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
