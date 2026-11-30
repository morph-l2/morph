#!/usr/bin/env python3
"""setup-nodes.py — create the local run directories of a 2-node (single sequencer) Morph L2, without Docker.

Adapted from upstream ops/devnet-morph/devnet/setup_nodes.py. Differences:
  - only node-0 (Tendermint validator, produces blocks) and node-1 (layer1 verify mode, no Tendermint)
  - every path is under --run-dir; every hostname is 127.0.0.1; the ports are split as in PLAN.md section 6
  - does not rely on a tendermint on PATH: the full path is given with --tendermint
  - also initialises the data directories of both morph-geth instances (geth init) and places nodekey / static-nodes.json

Output (all under --run-dir):
  nodes/node0, nodes/node1      Tendermint / morphnode home directories
  el0, el1                      morph-geth data directories (already initialised)
  jwt-secret.txt                JWT of the engine API
Idempotent: it refuses to overwrite an existing target directory (nothing is deleted; use another --run-dir or deal with it yourself).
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

# Port plan (PLAN.md section 6)
EL = {
    "el0": dict(http=8545, ws=8546, authrpc=8551, p2p=30303, metrics=6060),
    "el1": dict(http=8645, ws=8646, authrpc=8651, p2p=30304, metrics=6061),
}
NODE0 = dict(p2p=26656, rpc=26657, prometheus=26660)


def node_id(node_key_path):
    """Tendermint node ID = the first 20 bytes of sha256(ed25519 public key); private key = seed(32) || pubkey(32)."""
    with open(node_key_path) as f:
        priv = json.load(f)["priv_key"]["value"]
    return hashlib.sha256(base64.b64decode(priv)[32:]).hexdigest()[:40]


def run(cmd, **kw):
    print("+", " ".join(cmd))
    subprocess.run(cmd, check=True, **kw)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--morph", required=True, help="root directory of the Morph repository")
    ap.add_argument("--run-dir", required=True, help="output directory (must not exist, or be empty)")
    ap.add_argument("--genesis", required=True, help="L2 genesis file genesis-l2.json")
    ap.add_argument("--tendermint", required=True, help="full path of the tendermint binary")
    ap.add_argument("--geth", required=True, help="full path of the morph-geth binary")
    a = ap.parse_args()

    docker_dir = os.path.join(a.morph, "ops", "docker")
    run_dir = os.path.abspath(a.run_dir)
    if os.path.exists(run_dir) and os.listdir(run_dir):
        sys.exit(f"{run_dir} already exists and is not empty; refusing to overwrite")
    os.makedirs(run_dir, exist_ok=True)
    nodes_dir = os.path.join(run_dir, "nodes")

    # ---- tendermint homes: 1 validator (node0) + 1 non-validator (node1) ----
    run([a.tendermint, "testnet", "--v", "1", "--n", "1", "--o", nodes_dir,
         "--populate-persistent-peers", "--hostname", "127.0.0.1", "--hostname", "127.0.0.1"])

    for node in ("node0", "node1"):
        cfg_dir = os.path.join(nodes_dir, node, "config")
        shutil.copyfile(os.path.join(docker_dir, node, "node_key.json"), os.path.join(cfg_dir, "node_key.json"))
        shutil.copyfile(os.path.join(docker_dir, "tendermint-devnet-genesis.json"), os.path.join(cfg_dir, "genesis.json"))
        if node == "node0":
            shutil.copyfile(os.path.join(docker_dir, node, "priv_validator_key.json"),
                            os.path.join(cfg_dir, "priv_validator_key.json"))
        else:
            # only the sole genesis validator may hold a validator key; otherwise block sync is disabled
            for f in (os.path.join(cfg_dir, "priv_validator_key.json"),
                      os.path.join(nodes_dir, node, "data", "priv_validator_state.json")):
                if os.path.exists(f):
                    os.remove(f)

    # ---- config.toml: same tuning as upstream, ports/peers for a single host ----
    for node in ("node0", "node1"):
        path = os.path.join(nodes_dir, node, "config", "config.toml")
        with open(path) as f:
            c = f.read()
        c = c.replace('create_empty_blocks_interval = "0s"', 'create_empty_blocks_interval = "5s"')
        c = c.replace('peer_gossip_sleep_duration = "100ms"', 'peer_gossip_sleep_duration = "10ms"')
        c = c.replace('flush_throttle_timeout = "100ms"', 'flush_throttle_timeout = "10ms"')
        c = c.replace('max_packet_msg_payload_size = 1024', 'max_packet_msg_payload_size = 10485760')
        c = c.replace('send_rate = 5120000', 'send_rate = 52428800')
        c = c.replace('recv_rate = 5120000', 'recv_rate = 102428800')
        c = c.replace('block_sync = false', 'block_sync = true')
        c = c.replace('prometheus = false', 'prometheus = true')
        # only node0 runs tendermint; nobody else to dial in single-sequencer mode
        c = re.sub(r'persistent_peers\s*=\s*".*?"', 'persistent_peers = ""', c)
        if node == "node0":
            c = c.replace('pex = true', 'pex = false')
            c = re.sub(r'(\[rpc\][\s\S]*?laddr\s*=\s*)"[^"]*"', rf'\1"tcp://127.0.0.1:{NODE0["rpc"]}"', c, count=1)
            c = re.sub(r'(\[p2p\][\s\S]*?laddr\s*=\s*)"[^"]*"', rf'\1"tcp://127.0.0.1:{NODE0["p2p"]}"', c, count=1)
            c = re.sub(r'prometheus_listen_addr\s*=\s*"[^"]*"', f'prometheus_listen_addr = "127.0.0.1:{NODE0["prometheus"]}"', c)
        with open(path, "w") as f:
            f.write(c)

    # ---- morph-geth datadirs ----
    jwt_src = os.path.join(docker_dir, "jwt-secret.txt")
    shutil.copyfile(jwt_src, os.path.join(run_dir, "jwt-secret.txt"))
    for i, el in enumerate(("el0", "el1")):
        datadir = os.path.join(run_dir, el)
        os.makedirs(os.path.join(datadir, "geth"), exist_ok=True)
        shutil.copyfile(os.path.join(docker_dir, f"nodekey{i}"), os.path.join(datadir, "geth", "nodekey"))
        run([a.geth, "--verbosity=3", "init", f"--datadir={datadir}", a.genesis])

    # static-nodes.json: the upstream file names containers; rewrite to loopback with our p2p ports
    with open(os.path.join(docker_dir, "static-nodes.json")) as f:
        static = json.load(f)
    fixed = []
    for enode in static:
        m = re.match(r"(enode://[0-9a-f]+)@morph-el-(\d):30303", enode)
        if not m:
            sys.exit(f"unexpected enode format: {enode}")
        port = EL[f"el{m.group(2)}"]["p2p"]
        fixed.append(f"{m.group(1)}@127.0.0.1:{port}")
    with open(os.path.join(run_dir, "el1", "geth", "static-nodes.json"), "w") as f:
        json.dump(fixed, f, indent=2)

    print()
    print("node0 id:", node_id(os.path.join(nodes_dir, "node0", "config", "node_key.json")))
    print("done:", run_dir)


if __name__ == "__main__":
    main()
