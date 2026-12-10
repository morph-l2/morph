import base64
import hashlib
import json
import os
import shutil
import subprocess
import sys
import re

# One home directory per validator. The index in this tuple is the validator's
# index in ops/docker/validators.json.
NODE_DIRS = ("node0", "node1", "node2", "node3")

# Directory name -> compose service hostname, used to build peer addresses.
SERVICE_HOSTNAMES = {
    "node0": "node-0",
    "node1": "node-1",
    "node2": "node-2",
    "node3": "node-3",
}

# Fixed devnet keys installed into every node home: the p2p identity and the
# Alpenglow validator key. They are test fixtures and must never be used on a
# real network.
KEY_FILES = ("node_key.json", "validator_key.json")

# The validator set shared by every node. Its entries are in NODE_DIRS order.
VALIDATORS_FILE = "validators.json"

# Files `tendermint testnet` writes for Tendermint's own consensus. morphnode
# only reads config.toml and node_key.json, so these are removed to make it
# plain that nothing depends on them.
UNUSED_FILES = (
    ("config", "genesis.json"),
    ("config", "priv_validator_key.json"),
    ("data", "priv_validator_state.json"),
)


def tendermint_node_id(node_key_path):
    """Derive a p2p node ID from a node_key.json file.

    The ID is the hex encoding of the first 20 bytes of sha256(pubkey). An
    ed25519 private key is stored as seed(32) || pubkey(32), so the public half
    is the tail of the decoded value.

    IDs must be derived from the key files that are actually in place, which is
    why this runs after the key files have been copied: overwriting a
    node_key.json changes the node's identity.
    """
    with open(node_key_path) as f:
        priv_key = json.load(f)["priv_key"]["value"]
    pubkey = base64.b64decode(priv_key)[32:]
    return hashlib.sha256(pubkey).hexdigest()[:40]


def copy_key_files(docker_dir, devnet_dir):
    """Install the fixed keys and the shared validator set into each node home."""
    print("Copying key files...")

    for node in NODE_DIRS:
        source_dir = os.path.join(docker_dir, node)
        dest_dir = os.path.join(devnet_dir, node, "config")

        if not os.path.isdir(dest_dir):
            print(f"Error: Missing destination directory for {node}. Exiting.")
            sys.exit(1)

        for key_file in KEY_FILES:
            shutil.copyfile(os.path.join(source_dir, key_file), os.path.join(dest_dir, key_file))
        shutil.copyfile(os.path.join(docker_dir, VALIDATORS_FILE), os.path.join(dest_dir, VALIDATORS_FILE))

        for unused in UNUSED_FILES:
            path = os.path.join(devnet_dir, node, *unused)
            if os.path.exists(path):
                os.remove(path)

        print(f"Files copied successfully for {node}.")

    print("All key files have been copied successfully.")


def build_persistent_peers(devnet_dir):
    """Map each node directory to the peer list it should dial.

    Validators send their votes straight to each other, so every node is given
    all the others: the validators form a full mesh.
    """
    addresses = {}
    for node in NODE_DIRS:
        node_key = os.path.join(devnet_dir, node, "config", "node_key.json")
        node_id = tendermint_node_id(node_key)
        addresses[node] = f"{node_id}@{SERVICE_HOSTNAMES[node]}:26656"

    peers = {}
    for node in NODE_DIRS:
        peers[node] = ",".join(
            address for peer, address in addresses.items() if peer != node
        )
    return peers


def devnet_is_current(devnet_dir):
    """Report whether an existing .devnet directory matches this topology.

    A directory left by the single-sequencer devnet has no validator set and
    holds the HA node homes; it has to be regenerated.
    """
    if os.path.exists(os.path.join(devnet_dir, "ha-node0")):
        return False
    return all(
        os.path.isfile(os.path.join(devnet_dir, node, "config", VALIDATORS_FILE))
        for node in NODE_DIRS
    )


def setup_devnet_nodes():
    """
    Set up the devnet nodes: generate their home directories, install the fixed keys and the
    validator set, and adjust config.toml.
    """
    root_dir = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip()
    # The tendermint binary is only used to generate config.toml files.
    if shutil.which("tendermint") is None:
        print("Tendermint is not installed. Starting the build process...")
        node_dir = os.path.join(root_dir, "node")

        if not os.path.isdir(node_dir):
            print(f"Error: Node directory not found at {node_dir}. Exiting.")
            sys.exit(1)

        os.chdir(node_dir)
        print(f"Building Tendermint in {node_dir}...")
        if subprocess.call(["make", "install-tendermint"]) != 0:
            print("Error: Failed to build Tendermint. Exiting.")
            sys.exit(1)

        os.chdir(root_dir)
        print("Tendermint build process completed.")

    # Check if .devnet directory already exists
    docker_dir = os.path.join(root_dir, "ops", "docker")
    devnet_dir = os.path.join(docker_dir, ".devnet")
    if os.path.exists(devnet_dir):
        if not devnet_is_current(devnet_dir):
            print("Existing stale devnet detected. Regenerating the four-validator config.")
            shutil.rmtree(devnet_dir)
        else:
            print(".devnet directory already exists. Devnet nodes setup has already been completed. Exiting.")
            return

    # Generate one home directory per validator.
    print("Setting up the devnet...")
    command = [
        "tendermint", "testnet", "--v", str(len(NODE_DIRS)), "--n", "0", "--o", devnet_dir,
        "--populate-persistent-peers",
    ]
    for node in NODE_DIRS:
        command.extend(["--hostname", SERVICE_HOSTNAMES[node]])

    if subprocess.call(command) != 0:
        print("Failed to set up devnet.")
        sys.exit(1)

    # Install the key files first: node IDs are derived from node_key.json, so
    # the peer addresses below must be computed from the final keys.
    copy_key_files(docker_dir, devnet_dir)

    persistent_peers = build_persistent_peers(devnet_dir)

    # Modify config.toml files. Only the [p2p] and [instrumentation] sections
    # matter: morphnode ignores the rest.
    print("Modifying config.toml files...")

    for node in NODE_DIRS:
        config_file = os.path.join(devnet_dir, node, "config", "config.toml")
        if not os.path.isfile(config_file):
            print(f"Error: {config_file} not found. Exiting.")
            sys.exit(1)

        with open(config_file, "r") as f:
            content = f.read()

        # Blocks are sent whole, so the p2p limits are raised well above the defaults.
        content = content.replace('flush_throttle_timeout = "100ms"', 'flush_throttle_timeout = "10ms"')
        content = content.replace('max_packet_msg_payload_size = 1024', 'max_packet_msg_payload_size = 10485760')
        content = content.replace('send_rate = 5120000', 'send_rate = 52428800')
        content = content.replace('recv_rate = 5120000', 'recv_rate = 102428800')
        content = re.sub(r'persistent_peers\s*=\s*".*?"', f'persistent_peers = "{persistent_peers[node]}"', content)

        # Enable prometheus metrics for all nodes
        content = content.replace('prometheus = false', 'prometheus = true')

        with open(config_file, "w") as f:
            f.write(content)

    print("All config.toml files have been updated successfully.")
    print("Devnet nodes setup completed successfully.")
