#!/usr/bin/env python3
"""setup-multi-region.py — configure a multi-node, multi-region Morph L2 cluster (without Docker).

Works on top of an existing L2 run directory (created by setup-nodes.py + add-node2.py) or initializes
additional Tendermint + morph-geth nodes (node-3, node-4, ..., up to node-7) and wires all P2P connections
(Tendermint `persistent_peers` and Geth `static-nodes.json`) either:
  - through `p2p-latency-proxy.js` (`--mode proxy`, the default) using ports 31000+ (EL) and 32000+ (TM),
    both below the Linux ephemeral port range 32768..60999; or
  - directly over loopback (`--mode direct`) for a zero-latency baseline comparison.

Default regional layout (up to 8 nodes):
  node-0 / el-0 : us-east-1      (Tendermint block producer / sequencer)
  node-1 / el-1 : us-west-2      (layer1 verify mode: derives chain from L1 blobs, no Tendermint)
  node-2 / el-2 : ap-northeast-1 (Tendermint full node)
  node-3 / el-3 : eu-central-1   (Tendermint full node)
  node-4 / el-4 : ap-southeast-1 (Tendermint full node)
  node-5 / el-5 : eu-west-1      (Tendermint full node)
  node-6 / el-6 : ap-east-1      (Tendermint full node)
  node-7 / el-7 : sa-east-1      (Tendermint full node)

Idempotent and non-destructive: existing node data is preserved, and switching between `--mode proxy`
and `--mode direct` only rewrites `persistent_peers`, `static-nodes.json`, and `region-topology.json`.
"""
import argparse
import base64
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile

DEFAULT_REGIONS = {
    0: "us-east-1",
    1: "us-west-2",
    2: "ap-northeast-1",
    3: "eu-central-1",
    4: "ap-southeast-1",
    5: "eu-west-1",
    6: "ap-east-1",
    7: "sa-east-1",
}

# Complete 28-pair one-way delay (RTT / 2) and jitter matrix in milliseconds across all 8 regions.
BASE_PAIRS = [
    ("us-east-1", "us-west-2", 32, 3),
    ("us-east-1", "ap-northeast-1", 75, 8),
    ("us-east-1", "eu-central-1", 38, 4),
    ("us-east-1", "ap-southeast-1", 90, 10),
    ("us-east-1", "eu-west-1", 34, 4),
    ("us-east-1", "ap-east-1", 85, 9),
    ("us-east-1", "sa-east-1", 58, 6),
    ("us-west-2", "ap-northeast-1", 52, 5),
    ("us-west-2", "eu-central-1", 68, 6),
    ("us-west-2", "ap-southeast-1", 72, 7),
    ("us-west-2", "eu-west-1", 64, 6),
    ("us-west-2", "ap-east-1", 65, 6),
    ("us-west-2", "sa-east-1", 86, 8),
    ("ap-northeast-1", "eu-central-1", 105, 12),
    ("ap-northeast-1", "ap-southeast-1", 32, 3),
    ("ap-northeast-1", "eu-west-1", 102, 11),
    ("ap-northeast-1", "ap-east-1", 24, 3),
    ("ap-northeast-1", "sa-east-1", 132, 14),
    ("eu-central-1", "ap-southeast-1", 80, 8),
    ("eu-central-1", "eu-west-1", 12, 2),
    ("eu-central-1", "ap-east-1", 92, 9),
    ("eu-central-1", "sa-east-1", 95, 10),
    ("ap-southeast-1", "eu-west-1", 84, 8),
    ("ap-southeast-1", "ap-east-1", 18, 2),
    ("ap-southeast-1", "sa-east-1", 148, 15),
    ("eu-west-1", "ap-east-1", 96, 10),
    ("eu-west-1", "sa-east-1", 90, 9),
    ("ap-east-1", "sa-east-1", 142, 14),
]

EL_PROXY_BASE = 31000
TM_PROXY_BASE = 32000


def el_http_port(i):
    return 8545 + 100 * i


def el_p2p_port(i):
    return 30303 + i


def tm_ports(i):
    """Return (p2p, rpc, abci, prom) for node-i, or None for node-1 (layer1 verify mode)."""
    if i == 0:
        return (26656, 26657, 26658, 26660)
    if i == 1:
        return None
    base = 26656 + 10 * (i - 1)
    return (base, base + 1, base + 2, base + 4)


def tm_node_id(node_key_path):
    with open(node_key_path) as f:
        priv = json.load(f)["priv_key"]["value"]
    return hashlib.sha256(base64.b64decode(priv)[32:]).hexdigest()[:40]


def _secp256k1_add(p, q, mod):
    if p is None:
        return q
    if q is None:
        return p
    (x1, y1), (x2, y2) = p, q
    if x1 == x2 and y1 != y2:
        return None
    m = ((3 * x1 * x1) * pow(2 * y1, mod - 2, mod)) % mod if p == q else ((y2 - y1) * pow(x2 - x1, mod - 2, mod)) % mod
    x3 = (m * m - x1 - x2) % mod
    return (x3, (m * (x1 - x3) - y1) % mod)


def el_enode_pubkey(_morph_root, nodekey_path):
    """Derive the 128-hex uncompressed secp256k1 public key from a 32-byte hex geth nodekey file."""
    mod = (1 << 256) - (1 << 32) - 977
    gx = int("79BE667EF9DCBBAC55A06295CE870B07" + "029BFCDB2DCE28D959F2815B16F81798", 16)
    gy = int("483ADA7726A3C4655DA4FBFC0E1108A8" + "FD17B448A68554199C47D08FFB10D4B8", 16)
    k = int(open(nodekey_path).read().strip(), 16)
    r, p = None, (gx, gy)
    while k:
        if k & 1:
            r = _secp256k1_add(r, p, mod)
        p = _secp256k1_add(p, p, mod)
        k >>= 1
    return f"{r[0]:064x}{r[1]:064x}"


def _ed25519_pubkey(seed32):
    """Derive the 32-byte Ed25519 public key from a 32-byte seed using standard-library integer math."""
    q = (1 << 255) - 19
    d = (-121665 * pow(121666, q - 2, q)) % q
    sqrt_m1 = pow(2, (q - 1) // 4, q)

    def xrecover(y):
        xx = (y * y - 1) * pow(d * y * y + 1, q - 2, q) % q
        x = pow(xx, (q + 3) // 8, q)
        if (x * x - xx) % q != 0:
            x = (x * sqrt_m1) % q
        return (q - x) if (x & 1) else x

    by = (4 * pow(5, q - 2, q)) % q
    bx = xrecover(by) % q
    base = (bx, by, 1, (bx * by) % q)

    def pt_add(p1, p2):
        (x1, y1, z1, t1), (x2, y2, z2, t2) = p1, p2
        a = (y1 - x1) * (y2 - x2) % q
        b = (y1 + x1) * (y2 + x2) % q
        c = 2 * d * t1 * t2 % q
        dd = 2 * z1 * z2 % q
        e, f, g, h = (b - a) % q, (dd - c) % q, (dd + c) % q, (b + a) % q
        return (e * f % q, g * h % q, f * g % q, e * h % q)

    digest = bytearray(hashlib.sha512(seed32).digest()[:32])
    digest[0] &= 248
    digest[31] &= 127
    digest[31] |= 64
    scalar = int.from_bytes(digest, "little")

    res, cur = (0, 1, 1, 0), base
    while scalar > 0:
        if scalar & 1:
            res = pt_add(res, cur)
        cur = pt_add(cur, cur)
        scalar >>= 1

    rx, ry, rz, _ = res
    zi = pow(rz, q - 2, q)
    x, y = (rx * zi) % q, (ry * zi) % q
    out = bytearray(y.to_bytes(32, "little"))
    out[31] |= (x & 1) << 7
    return bytes(out)


def write_deterministic_tm_node_key(index, dst_path):
    """Write a deterministic Tendermint node_key.json derived from node index."""
    seed = hashlib.sha256(f"morph-native-tm-nodekey-{index}".encode()).digest()
    pub = _ed25519_pubkey(seed)
    val = base64.b64encode(seed + pub).decode("ascii")
    with open(dst_path, "w") as f:
        json.dump({"priv_key": {"type": "tendermint/PrivKeyEd25519", "value": val}}, f, indent=2)


def ensure_node_i(i, a, docker_dir, run_dir, nodes_dir, genesis):
    """Create nodes/node{i} and el{i} for i >= 3 if they do not exist yet."""
    ni = os.path.join(nodes_dir, f"node{i}")
    eli = os.path.join(run_dir, f"el{i}")
    p2p, rpc, abci, prom = tm_ports(i)

    if not os.path.exists(ni):
        tmp = tempfile.mkdtemp(prefix=f"node{i}-skel-")
        try:
            subprocess.run(
                [a.tendermint, "testnet", "--v", "1", "--n", str(i), "--o", tmp, "--populate-persistent-peers"]
                + sum([["--hostname", "127.0.0.1"] for _ in range(i + 1)], []),
                check=True,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            shutil.copytree(os.path.join(tmp, f"node{i}"), ni)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

        cfg_dir = os.path.join(ni, "config")
        write_deterministic_tm_node_key(i, os.path.join(cfg_dir, "node_key.json"))
        shutil.copyfile(os.path.join(docker_dir, "tendermint-devnet-genesis.json"), os.path.join(cfg_dir, "genesis.json"))
        for f in (
            os.path.join(cfg_dir, "priv_validator_key.json"),
            os.path.join(ni, "data", "priv_validator_state.json"),
        ):
            if os.path.exists(f):
                os.remove(f)

        cfg_path = os.path.join(cfg_dir, "config.toml")
        c = open(cfg_path).read()
        for old, new in [
            ('create_empty_blocks_interval = "0s"', 'create_empty_blocks_interval = "5s"'),
            ('peer_gossip_sleep_duration = "100ms"', 'peer_gossip_sleep_duration = "10ms"'),
            ('flush_throttle_timeout = "100ms"', 'flush_throttle_timeout = "10ms"'),
            ("max_packet_msg_payload_size = 1024", "max_packet_msg_payload_size = 10485760"),
            ("send_rate = 5120000", "send_rate = 52428800"),
            ("recv_rate = 5120000", "recv_rate = 102428800"),
            ("block_sync = false", "block_sync = true"),
            ("prometheus = false", "prometheus = true"),
            ("pex = true", "pex = false"),
        ]:
            c = c.replace(old, new)
        c = re.sub(r'proxy_app\s*=\s*"[^"]*"', f'proxy_app = "tcp://127.0.0.1:{abci}"', c, count=1)
        c = re.sub(r'(\[rpc\][\s\S]*?laddr\s*=\s*)"[^"]*"', rf'\1"tcp://127.0.0.1:{rpc}"', c, count=1)
        c = re.sub(r'(\[p2p\][\s\S]*?laddr\s*=\s*)"[^"]*"', rf'\1"tcp://127.0.0.1:{p2p}"', c, count=1)
        c = re.sub(r'prometheus_listen_addr\s*=\s*"[^"]*"', f'prometheus_listen_addr = "127.0.0.1:{prom}"', c)
        with open(cfg_path, "w") as f:
            f.write(c)

    if not os.path.exists(eli):
        os.makedirs(os.path.join(eli, "geth"), exist_ok=True)
        ha_idx = i - 3
        ha_key = os.path.join(docker_dir, f"ha-nodekey{ha_idx}")
        dst_key = os.path.join(eli, "geth", "nodekey")
        if os.path.exists(ha_key):
            shutil.copyfile(ha_key, dst_key)
        else:
            derived = hashlib.sha256(f"morph-native-el-nodekey-{i}".encode()).hexdigest()
            with open(dst_key, "w") as f:
                f.write(derived)
        subprocess.run(
            [a.geth, "--verbosity=3", "init", f"--datadir={eli}", os.path.abspath(genesis)],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )


def build_matrix(regions):
    m = {}
    for r in set(regions.values()):
        m[f"{r}:{r}"] = {"delay": 1, "jitter": 0, "drop": False}
    for a, b, delay, jitter in BASE_PAIRS:
        m[f"{a}:{b}"] = {"delay": delay, "jitter": jitter, "drop": False}
        m[f"{b}:{a}"] = {"delay": delay, "jitter": jitter, "drop": False}
    return m


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--morph", required=True, help="root directory of the Morph repository")
    ap.add_argument("--run-dir", required=True, help="L2 run directory (e.g. run/l2)")
    ap.add_argument("--genesis", required=True, help="L2 genesis file (genesis-l2.json)")
    ap.add_argument("--tendermint", required=True, help="path to tendermint binary")
    ap.add_argument("--geth", required=True, help="path to morph-geth binary")
    ap.add_argument("--node-count", type=int, default=5, help="total L2 nodes (default 5: node 0..4)")
    ap.add_argument("--mode", choices=("proxy", "direct"), default="proxy", help="route P2P via latency proxy or direct loopback")
    ap.add_argument("--regions", default="", help="optional comma-separated index=region overrides")
    a = ap.parse_args()

    if a.node_count < 3 or a.node_count > 8:
        sys.exit("--node-count must be between 3 and 8")

    morph_root = os.path.abspath(a.morph)
    docker_dir = os.path.join(morph_root, "ops", "docker")
    run_dir = os.path.abspath(a.run_dir)
    nodes_dir = os.path.join(run_dir, "nodes")

    for req in (os.path.join(nodes_dir, "node0"), os.path.join(nodes_dir, "node2"), os.path.join(run_dir, "el0")):
        if not os.path.exists(req):
            sys.exit(f"missing {req}: run setup-nodes.py and add-node2.py first")

    regions = dict(DEFAULT_REGIONS)
    if a.regions:
        for item in a.regions.split(","):
            if "=" in item:
                k, v = item.split("=", 1)
                regions[int(k.strip())] = v.strip()

    for i in range(3, a.node_count):
        ensure_node_i(i, a, docker_dir, run_dir, nodes_dir, a.genesis)

    nodes_meta = {}
    for i in range(a.node_count):
        el_key = os.path.join(run_dir, f"el{i}", "geth", "nodekey")
        enode_pub = el_enode_pubkey(morph_root, el_key)
        tm = tm_ports(i)
        tm_id = None
        if tm is not None:
            tm_id = tm_node_id(os.path.join(nodes_dir, f"node{i}", "config", "node_key.json"))
        nodes_meta[i] = {
            "index": i,
            "name": f"node-{i}",
            "region": regions[i],
            "elHttpPort": el_http_port(i),
            "elP2pPort": el_p2p_port(i),
            "enodePubkey": enode_pub,
            "tmP2pPort": tm[0] if tm else None,
            "tmRpcPort": tm[1] if tm else None,
            "tmNodeId": tm_id,
        }

    links = []
    for src in range(a.node_count):
        for dst in range(a.node_count):
            if src == dst:
                continue
            links.append({
                "kind": "el",
                "src": src,
                "dst": dst,
                "srcRegion": nodes_meta[src]["region"],
                "dstRegion": nodes_meta[dst]["region"],
                "listenPort": EL_PROXY_BASE + src * 10 + dst,
                "targetHost": "127.0.0.1",
                "targetPort": nodes_meta[dst]["elP2pPort"],
            })
            if nodes_meta[src]["tmP2pPort"] and nodes_meta[dst]["tmP2pPort"]:
                links.append({
                    "kind": "tm",
                    "src": src,
                    "dst": dst,
                    "srcRegion": nodes_meta[src]["region"],
                    "dstRegion": nodes_meta[dst]["region"],
                    "listenPort": TM_PROXY_BASE + src * 10 + dst,
                    "targetHost": "127.0.0.1",
                    "targetPort": nodes_meta[dst]["tmP2pPort"],
                })

    for src in range(a.node_count):
        static_enodes = []
        for dst in range(a.node_count):
            if src == dst:
                continue
            port = (EL_PROXY_BASE + src * 10 + dst) if a.mode == "proxy" else nodes_meta[dst]["elP2pPort"]
            static_enodes.append(f"enode://{nodes_meta[dst]['enodePubkey']}@127.0.0.1:{port}")
        static_path = os.path.join(run_dir, f"el{src}", "geth", "static-nodes.json")
        with open(static_path + ".tmp", "w") as f:
            json.dump(static_enodes, f, indent=2)
        os.replace(static_path + ".tmp", static_path)

        if nodes_meta[src]["tmP2pPort"] is not None:
            tm_peers = []
            for dst in range(a.node_count):
                if src == dst or nodes_meta[dst]["tmP2pPort"] is None:
                    continue
                port = (TM_PROXY_BASE + src * 10 + dst) if a.mode == "proxy" else nodes_meta[dst]["tmP2pPort"]
                tm_peers.append(f"{nodes_meta[dst]['tmNodeId']}@127.0.0.1:{port}")
            cfg_path = os.path.join(nodes_dir, f"node{src}", "config", "config.toml")
            c = open(cfg_path).read()
            c = re.sub(r'persistent_peers\s*=\s*".*?"', f'persistent_peers = "{",".join(tm_peers)}"', c)
            c = c.replace("allow_duplicate_ip = false", "allow_duplicate_ip = true")
            c = c.replace("addr_book_strict = true", "addr_book_strict = false")
            with open(cfg_path + ".tmp", "w") as f:
                f.write(c)
            os.replace(cfg_path + ".tmp", cfg_path)

    topo = {
        "mode": a.mode,
        "nodeCount": a.node_count,
        "nodes": nodes_meta,
        "matrix": build_matrix(regions),
        "links": links,
    }
    topo_path = os.path.join(run_dir, "region-topology.json")
    with open(topo_path + ".tmp", "w") as f:
        json.dump(topo, f, indent=2)
    os.replace(topo_path + ".tmp", topo_path)

    print(f"multi-region setup complete ({a.node_count} nodes, mode={a.mode}): {topo_path}")
    for i in range(a.node_count):
        n = nodes_meta[i]
        role = "layer1-verifier" if i == 1 else ("sequencer/validator" if i == 0 else "tendermint-fullnode")
        print(f"  node-{i} [{n['region']:15s}] ({role:19s}) el=:{n['elHttpPort']}/p2p:{n['elP2pPort']} tm_p2p={n['tmP2pPort'] or '-'}")


if __name__ == "__main__":
    main()
