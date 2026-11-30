// Self-test for rpc-consistency-proxy.js against a fake chain. Exits non-zero on failure.
// Ports are random (a leftover process of an earlier run cannot be talked to by mistake), readiness is polled instead of
// slept for, and every process this test starts is stopped on every path.
const http = require("http"); const { spawn } = require("child_process");
const PROXY = process.argv[2] || require("path").join(__dirname, "rpc-consistency-proxy.js");
const SENDER = "0x" + "aa".repeat(20);
const FAIL_SENDER = "0x" + "bb".repeat(20);                    // the fake never returns a nonce for this one
const BASE = 20000 + Math.floor(Math.random() * 20000);        // fake = BASE, proxy = BASE + 1, proxy2 = BASE + 2
let head = 100, ticking = false; const ticker = setInterval(() => { if (ticking) head++; }, 1000);   // 1 block / second once the test lets the chain run
const CHANGE_AT = 103;                                         // contract state changes in block 103
let lastLogsFilter = null;                                     // what the fake last received for eth_getLogs
const fake = http.createServer((q, r) => { let b = ""; q.on("data", c => b += c); q.on("end", () => {
  if (q.method === "GET") { r.end(JSON.stringify(lastLogsFilter)); return; }
  const req = JSON.parse(b); const P = req.params || []; let result = null; const hexn = n => "0x" + n.toString(16);
  const tagNum = t => (t === "latest" || t === "pending" || t === undefined) ? head : parseInt(t, 16);
  const reply = (o) => { r.setHeader("content-type", "application/json"); r.end(JSON.stringify({ jsonrpc: "2.0", id: req.id, ...o })); };
  switch (req.method) {
    case "eth_chainId": result = "0x88bb0"; break;
    case "eth_getLogs": { const f = P[0] || {}; lastLogsFilter = f; const lo = tagNum(f.fromBlock), hi = Math.max(lo, tagNum(f.toBlock));
      if (hi - lo > 1000) return reply({ error: { code: -32000, message: "getLogs request exceeded max allowed range" } });
      if (hi > head) return reply({ error: { code: -32000, message: "block range extends beyond current head block" } });
      result = []; break; }
    case "eth_blockNumber": result = hexn(head); break;
    case "eth_call": { const n = tagNum(P[1]); result = n > head ? null : (n < CHANGE_AT ? "0x01" : "0x02"); break; }
    case "eth_getTransactionCount": { if (P[0] === FAIL_SENDER) return reply({ error: { code: -32000, message: "boom" } }); const n = tagNum(P[1]); result = n > head ? null : "0x5"; break; }   // never sees the mempool (stale node)
    case "eth_sendRawTransaction": result = "0x" + "ab".repeat(32); break;
    case "eth_getTransactionByHash": result = { from: SENDER, nonce: "0x5", hash: P[0] }; break;
  }
  reply({ result });
}); });
const rpc = (url, method, params = []) => fetch(url, { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }) }).then(r => r.json());
const sleep = ms => new Promise(r => setTimeout(r, ms));
const procs = [];
const start = (port, env = {}) => { const p = spawn("node", [PROXY, "http://127.0.0.1:" + BASE, String(port)], { stdio: ["ignore", "ignore", "inherit"], env: { ...process.env, PROXY_UPSTREAMS: "", ...env } }); procs.push(p); return p; };
const ready = async (port) => { for (let i = 0; i < 50; i++) { try { await fetch(`http://127.0.0.1:${port}/stats`); return; } catch (_) { await sleep(100); } } throw new Error("proxy on port " + port + " did not come up"); };
const stopAll = () => { for (const p of procs) { try { p.kill(); } catch (_) { /* already gone */ } } clearInterval(ticker); fake.close(); };

(async () => {
  let failed = 0;
  const check = (name, ok, detail) => { console.log((ok ? "PASS " : "FAIL ") + name + "  " + detail); if (!ok) failed++; };
  try {
    await new Promise((res, rej) => { fake.once("error", rej); fake.listen(BASE, "127.0.0.1", res); });
    start(BASE + 1); await ready(BASE + 1); const P = "http://127.0.0.1:" + (BASE + 1);

    // 1) frozen-floor bug: ask for the block number ONCE (the chain is held below CHANGE_AT), then only poll `latest` while it advances
    const bn = parseInt((await rpc(P, "eth_blockNumber")).result, 16);
    const callLatest = async () => (await rpc(P, "eth_call", [{ to: "0x" + "11".repeat(20), data: "0x" }, "latest"])).result;
    const before1 = await callLatest(); ticking = true;
    const t0 = Date.now(); let value = null, polls = 0;
    while (Date.now() - t0 < 12000) { value = await callLatest(); polls++; if (value === "0x02") break; await sleep(500); }
    check("polling `latest` sees the state change (floor follows the chain)", before1 === "0x01" && value === "0x02", `first block number seen=${bn}, change at ${CHANGE_AT}, value before=${before1}, final value=${value} after ${polls} polls, ${(Date.now() - t0)} ms`);

    // 2) pending nonce after we sent a transaction through the proxy, upstream stays stale at 5
    const before = parseInt((await rpc(P, "eth_getTransactionCount", [SENDER, "pending"])).result, 16);
    await rpc(P, "eth_sendRawTransaction", ["0xdeadbeef"]);
    const after = parseInt((await rpc(P, "eth_getTransactionCount", [SENDER, "pending"])).result, 16);
    check("pending nonce reflects a tx we sent even if the node is stale", before === 5 && after === 6, `before=${before} after=${after} (expect 5 -> 6)`);

    // 3) latest nonce is not inflated by our local record
    const latest = parseInt((await rpc(P, "eth_getTransactionCount", [SENDER, "latest"])).result, 16);
    check("latest nonce unchanged", latest === 5, `latest=${latest} (expect 5)`);

    // 4) explicit block tags pass through untouched (future block -> upstream's null, immediately)
    const s = Date.now(); const fut = (await rpc(P, "eth_call", [{ to: "0x" + "11".repeat(20), data: "0x" }, "0xfffff"])).result;
    check("explicit future block passes straight through", fut === null && Date.now() - s < 1500, `result=${fut} in ${Date.now() - s} ms`);

    // 5) an explicit range at/below the floor that a lagging backend does not have yet is waited for, a real future range is not
    start(BASE + 2, { PROXY_TEST_FLOOR_AHEAD: "2" }); await ready(BASE + 2); const P2 = "http://127.0.0.1:" + (BASE + 2);
    const fl = (await rpc(P2, "eth_blockNumber")).result;                         // primes floor = head + 2
    const t1 = Date.now(); const lg = await rpc(P2, "eth_getLogs", [{ fromBlock: fl, toBlock: fl }]);
    check("explicit range <= floor is retried until the backend catches up", Array.isArray(lg.result) && Date.now() - t1 > 500, `result=${JSON.stringify(lg.result || lg.error)} after ${Date.now() - t1} ms`);
    const farBlock = "0x" + (parseInt(fl, 16) + 1000).toString(16); const t2 = Date.now();
    const far = await rpc(P2, "eth_getLogs", [{ fromBlock: farBlock, toBlock: farBlock }]);
    check("explicit range above the floor passes straight through (upstream's error)", far.error && /beyond/.test(far.error.message) && Date.now() - t2 < 1500, `error=${far.error && far.error.message} in ${Date.now() - t2} ms`);

    // 6) a range that starts above the floor and ends at `latest` is not rewritten into fromBlock > toBlock
    await rpc(P, "eth_blockNumber");                                              // floor = head
    const fromAbove = "0x" + (head + 50).toString(16);
    await rpc(P, "eth_getLogs", [{ fromBlock: fromAbove, toBlock: "latest" }]);
    check("fromBlock above the floor with toBlock=latest reaches the upstream unchanged", lastLogsFilter && lastLogsFilter.fromBlock === fromAbove && lastLogsFilter.toBlock === "latest", `upstream saw ${JSON.stringify(lastLogsFilter)}`);

    // 7) when no upstream read returns a nonce, the answer is an error, not "0x0"
    const nn = await rpc(P, "eth_getTransactionCount", [FAIL_SENDER, "pending"]);
    check("pending nonce with both reads failing is an error, not 0x0", nn.result === undefined && nn.error, `answer=${JSON.stringify(nn)}`);

    // 8) a getLogs range-limit error is an answer, not a rate limit to back off from
    const t3 = Date.now(); const big = await rpc(P, "eth_getLogs", [{ fromBlock: "0x1", toBlock: "0x2000" }]);
    check("`getLogs request exceeded max allowed range` comes back at once", big.error && /exceeded max allowed range/.test(big.error.message) && Date.now() - t3 < 1500, `error=${big.error && big.error.message} in ${Date.now() - t3} ms`);
  } catch (e) {
    console.log("FAIL test harness  " + (e && e.message)); failed++;
  } finally {
    stopAll();
  }
  console.log(failed ? `\n${failed} FAILED` : "\nall passed"); process.exit(failed ? 1 : 0);
})();
