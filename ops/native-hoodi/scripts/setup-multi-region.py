#!/usr/bin/env python3
"""setup-multi-region.py — configure a multi-node, multi-region Morph L2 cluster (without Docker).

Works on top of an existing L2 run directory (created by setup-nodes.py + add-node2.py) or initializes
additional Tendermint + morph-geth nodes (node-3, node-4, ...) and wires all P2P connections
(Tendermint `persistent_peers` and Geth `static-nodes.json`) either:
  - through `p2p-latency-proxy.js` (`--mode proxy`, the default) so every (srcRegion, dstRegion) pair
    experiences realistic WAN latency, jitter, and on-demand network partitions; or
  - directly over loopback (`--mode direct`) for a zero-latency baseline comparison.

Default 5-node regional layout:
  node-0 / el-0 : us-east-1      (Tendermint block producer / sequencer)
  node-1 / el-1 : us-west-2      (layer1 verify mode: derives chain from L1 blobs, no Tendermint)
  node-2 / el-2 : ap-northeast-1 (Tendermint full node)
  node-3 / el-3 : eu-central-1   (Tendermint full node)
  node-4 / el-4 : ap-southeast-1 (Tendermint full node)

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

BASE_PAIRS = [
    ("us-east-1", "us-west-2", 32, 3),
    ("us-east-1", "eu-central-1", 38, 4),
    ("us-east-1", "ap-northeast-1", 75, 8),
    ("us-east-1", "ap-southeast-1", 90, 10),
    ("us-west-2", "eu-central-1", 68, 6),
    ("us-west-2", "ap-northeast-1", 52, 5),
    ("us-west-2", "ap-southeast-1", 72, 7),
    ("eu-central-1", "ap-northeast-1", 105, 12),
    ("eu-central-1", "ap-southeast-1", 80, 8),
    ("ap-northeast-1", "ap-southeast-1", 32, 3),
]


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
        # Deterministic node_key.json per index so reruns keep the same Tendermint peer ID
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
        # Reuse ha-nodekey0..2 from ops/docker when available, else derive deterministically in run_dir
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

    # Collect node metadata (Tendermint IDs and Geth enode public keys)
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
                "listenPort": 31000 + src * 10 + dst,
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
                    "listenPort": 36000 + src * 10 + dst,
                    "targetHost": "127.0.0.1",
                    "targetPort": nodes_meta[dst]["tmP2pPort"],
                })

    # Rewrite Geth static-nodes.json for every el{i} and Tendermint persistent_peers for every node{i}
    for src in range(a.node_count):
        static_enodes = []
        for dst in range(a.node_count):
            if src == dst:
                continue
            port = (31000 + src * 10 + dst) if a.mode == "proxy" else nodes_meta[dst]["elP2pPort"]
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
                port = (36000 + src * 10 + dst) if a.mode == "proxy" else nodes_meta[dst]["tmP2pPort"]
                tm_peers.append(f"{nodes_meta[dst]['tmNodeId']}@127.0.0.1:{port}")
            cfg_path = os.path.join(nodes_dir, f"node{src}", "config", "config.toml")
            c = open(cfg_path).read()
            c = re.sub(r'persistent_peers\s*=\s*".*?"', f'persistent_peers = "{",".join(tm_peers)}"', c)
            # Allow multiple connections from loopback (through proxy ports) without IP rate-limiting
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
