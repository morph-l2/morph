import importlib
import json
import shutil
import sys
import tempfile
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[3]
DEVNET_PACKAGE = REPO_ROOT / "ops" / "devnet-morph"
DOCKER_DIR = REPO_ROOT / "ops" / "docker"


class DevnetConfigTest(unittest.TestCase):
    def test_root_dockerignore_excludes_generated_build_outputs(self):
        dockerignore = (REPO_ROOT / ".dockerignore").read_text().splitlines()

        for generated_path in (
            "gas-oracle/app/target/",
            "node/build/",
            "ops/docker/.devnet/",
            # Claude Code keeps its worktrees here; on a machine that has used
            # one, this is the single largest directory in the repo and every
            # image build would ship it as build context.
            ".claude/",
        ):
            self.assertIn(generated_path, dockerignore)

    def test_node_dockerfile_caches_go_dependencies_before_source_copy(self):
        dockerfile = (DOCKER_DIR / "Dockerfile.l2-node").read_text()

        dependency_layer = dockerfile.index("RUN go mod download")
        source_layer = dockerfile.index("COPY . /morph")

        self.assertLess(dependency_layer, source_layer)
        self.assertIn("COPY go.work go.work.sum /morph/", dockerfile)
        self.assertIn("COPY node/go.mod node/go.sum /morph/node/", dockerfile)

    def test_geth_dockerfile_caches_go_dependencies_before_source_copy(self):
        dockerfile = (DOCKER_DIR / "Dockerfile.l2-geth").read_text()

        dependency_layer = dockerfile.index("RUN go mod download")
        source_layer = dockerfile.index("COPY go-ethereum /go-ethereum")

        self.assertLess(dependency_layer, source_layer)
        self.assertIn("COPY go-ethereum/go.mod go-ethereum/go.sum /go-ethereum/", dockerfile)

    def test_devnet_clean_removes_compose_project_volumes(self):
        makefile = (REPO_ROOT / "Makefile").read_text()

        self.assertIn(
            "DEVNET_CLEAN_COMPOSE_FILES := -f docker-compose-devnet.yml "
            "-f docker-compose-reth.yml\n",
            makefile,
        )
        self.assertIn("docker compose $(DEVNET_CLEAN_COMPOSE_FILES) down --volumes --remove-orphans", makefile)
        self.assertIn("--filter label=com.docker.compose.project=docker", makefile)
        self.assertNotIn("docker_morph_data_0 docker_morph_data_1", makefile)
        self.assertNotIn("devnet-clean-build-reth", makefile)
        self.assertNotIn("devnet-clean-reth", makefile)

    def test_default_compose_runs_four_validators(self):
        compose = (DOCKER_DIR / "docker-compose-devnet.yml").read_text()

        for index in range(4):
            self.assertIn(f"  node-{index}:", compose)
            self.assertIn(f"  morph-el-{index}:", compose)
            self.assertIn(f"MORPH_NODE_L2_ETH_RPC=http://morph-el-{index}:8545", compose)
            self.assertIn(f"MORPH_NODE_L2_ENGINE_RPC=http://morph-el-{index}:8551", compose)
            self.assertIn(f'".devnet/node{index}:${{NODE_DATA_DIR}}"', compose)
            self.assertIn(f'"${{PWD}}/nodekey{index}:/db/geth/nodekey"', compose)
        self.assertNotIn("node-4:", compose)
        self.assertNotIn("morph-el-4:", compose)

        # Every validator votes: none may fall back to deriving blocks from L1,
        # and nothing of the single-sequencer setup may be left behind.
        for removed_setting in (
            "MORPH_NODE_DERIVATION_VERIFY_MODE",
            "MORPH_NODE_SEQUENCER_PRIVATE_KEY",
            "MORPH_NODE_L1_SEQUENCER_CONTRACT",
            "MORPH_NODE_SEQUENCER_UPGRADE_TIME",
            "MORPH_NODE_HA_",
        ):
            self.assertNotIn(removed_setting, compose)

    def test_execution_clients_form_a_full_mesh(self):
        """A transaction sent to one execution client has to reach the pool of
        whichever validator leads next, so each client must know all the others."""
        compose = (DOCKER_DIR / "docker-compose-devnet.yml").read_text()
        self.assertEqual(
            compose.count('"${PWD}/static-nodes.json:/db/geth/static-nodes.json"'), 4)

        static_nodes = json.loads((DOCKER_DIR / "static-nodes.json").read_text())
        self.assertEqual(
            [enode.split("@")[1] for enode in static_nodes],
            [f"morph-el-{index}:30303" for index in range(4)],
        )
        self.assertEqual(len({enode.split("@")[0] for enode in static_nodes}), 4)

    def test_validator_fixtures_match_the_validator_set(self):
        """The index of a node directory is its validator index, so the key
        installed in node<N> must be entry N of the shared validator set."""
        validators = json.loads((DOCKER_DIR / "validators.json").read_text())["validators"]
        self.assertEqual(len(validators), 4)

        for index, entry in enumerate(validators):
            key = json.loads((DOCKER_DIR / f"node{index}" / "validator_key.json").read_text())
            self.assertEqual(key["pubkey"], entry["pubkey"])
            self.assertEqual(key["pop"], entry["pop"])
            self.assertEqual(entry["stake"], 1)
            self.assertTrue((DOCKER_DIR / f"node{index}" / "node_key.json").exists())
        self.assertEqual(len({entry["pubkey"] for entry in validators}), 4)

    def test_tx_submitter_uses_submitter_contract_and_explicit_batch_settings(self):
        compose = (DOCKER_DIR / "docker-compose-devnet.yml").read_text()

        self.assertIn("TX_SUBMITTER_SUBMITTER_ADDRESS=${MORPH_SUBMITTER}", compose)
        self.assertIn("TX_SUBMITTER_BATCH_BLOCK_INTERVAL=${BATCH_BLOCK_INTERVAL}", compose)
        self.assertIn("TX_SUBMITTER_BATCH_TIMEOUT=${BATCH_TIMEOUT}", compose)
        self.assertIn("TX_SUBMITTER_L1_PRIVATE_KEY=${BATCH_SUBMITTER_PRIVATE_KEY}", compose)
        self.assertIn("until (true > /dev/tcp/morph-el-0/8545)", compose)
        for removed_setting in (
            "TX_SUBMITTER_PRIORITY_ROLLUP",
            "TX_SUBMITTER_L1_STAKING_ADDRESS",
            "TX_SUBMITTER_L1_STAKING_DEPLOYED_BLOCKNUM",
        ):
            self.assertNotIn(removed_setting, compose)

        launcher = (DEVNET_PACKAGE / "devnet" / "__init__.py").read_text()
        self.assertIn("addresses['Proxy__Submitter']", launcher)
        self.assertIn("deploy_config['govBatchBlockInterval']", launcher)
        self.assertIn("deploy_config['govBatchTimeout']", launcher)
        self.assertIn("batchSubmitterPks", launcher)
        self.assertIn("args.batch_submitter_private_key", launcher)
        fund_command = "'npx', 'hardhat', 'fund', '--network', 'l1'"
        register_command = "'npx', 'hardhat', 'register', '--network', 'l1'"
        self.assertIn(fund_command, launcher)
        self.assertLess(launcher.index(fund_command), launcher.index(register_command))
        self.assertIn(
            "deploy_config['l1StakingProxy'] = LEGACY_GENESIS_L1_STAKING_PROXY",
            launcher,
        )
        self.assertIn(
            "LEGACY_GENESIS_L1_STAKING_PROXY = '0x000000000000000000000000000000000000dEaD'",
            launcher,
        )
        self.assertNotIn("addresses['Proxy__L1Staking']", launcher)
        self.assertIn("env_data.pop('Proxy__L1Staking', None)", launcher)
        self.assertIn("env_data.pop('MORPH_L1STAKING', None)", launcher)
        self.assertNotIn("Proxy__L1Staking", (DOCKER_DIR / ".env").read_text())
        self.assertNotIn(
            "'layer1-el', 'layer1-cl', 'layer1-vc'], check=False",
            launcher,
        )
        self.assertNotIn(
            "'up', '-d'], check=False",
            launcher,
        )

        deploy_task = (REPO_ROOT / "contracts" / "tasks" / "deploy.ts").read_text()
        register_task = deploy_task[deploy_task.index('task("register")'):]
        self.assertIn('JSON.parse(process.env.batchSubmitterPks || "[]")', register_task)
        self.assertIn("new ethers.Wallet(privateKey).address", register_task)

    def test_reth_compose_configures_deterministic_peering(self):
        compose = (DOCKER_DIR / "docker-compose-reth.yml").read_text()

        # reth cannot read geth's static-nodes.json, so peers are passed as
        # flags, and a fixed key file is what makes the enodes predictable.
        static_nodes = json.loads((DOCKER_DIR / "static-nodes.json").read_text())
        for index in range(4):
            self.assertIn(f"  morph-el-{index}:", compose)
            self.assertIn(f'"${{PWD}}/nodekey{index}:/p2p-secret.key"', compose)
        self.assertEqual(compose.count("--p2p-secret-key=/p2p-secret.key"), 4)

        # Same mesh as geth's static-nodes.json: each client trusts the three
        # others and not itself.
        trusted = [line.split("--trusted-peers=")[1] for line in compose.splitlines()
                   if "--trusted-peers=" in line]
        self.assertEqual(len(trusted), 4)
        for index, peers in enumerate(trusted):
            expected = [enode for other, enode in enumerate(static_nodes) if other != index]
            self.assertEqual(peers.split(","), expected)

    def test_execution_client_keys_have_no_trailing_newline(self):
        """reth rejects a key file with a trailing newline ("malformed or
        out-of-range secret key"); geth accepts it either way."""
        for key in ("nodekey0", "nodekey1", "nodekey2", "nodekey3"):
            contents = (DOCKER_DIR / key).read_bytes()
            self.assertEqual(len(contents), 64, f"{key} should be 64 hex characters")
            self.assertFalse(contents.endswith(b"\n"), f"{key} must not end with a newline")

    def load_setup_nodes(self):
        sys.path.insert(0, str(DEVNET_PACKAGE))
        try:
            setup_nodes = importlib.import_module("devnet.setup_nodes")
            importlib.reload(setup_nodes)
        finally:
            sys.path.remove(str(DEVNET_PACKAGE))
        return setup_nodes

    def test_validators_are_peered_in_a_full_mesh(self):
        setup_nodes = self.load_setup_nodes()

        # Anchored on the ID that used to be hardcoded in persistent_peers.
        self.assertEqual(
            setup_nodes.tendermint_node_id(DOCKER_DIR / "node0" / "node_key.json"),
            "93e27ea2306e158a8146d5f44caaab97496797d2",
        )
        self.assertEqual(setup_nodes.NODE_DIRS, ("node0", "node1", "node2", "node3"))

        # Votes are not relayed, so every validator must dial all the others.
        with tempfile.TemporaryDirectory() as devnet_dir:
            for node in setup_nodes.NODE_DIRS:
                config_dir = Path(devnet_dir) / node / "config"
                config_dir.mkdir(parents=True)
                shutil.copyfile(DOCKER_DIR / node / "node_key.json", config_dir / "node_key.json")
            peers = setup_nodes.build_persistent_peers(devnet_dir)

        for index, node in enumerate(setup_nodes.NODE_DIRS):
            hosts = [address.split("@")[1] for address in peers[node].split(",")]
            self.assertEqual(
                hosts,
                [f"node-{other}:26656" for other in range(4) if other != index],
            )
            node_id = setup_nodes.tendermint_node_id(DOCKER_DIR / node / "node_key.json")
            self.assertNotIn(node_id, peers[node])

        source = (DEVNET_PACKAGE / "devnet" / "setup_nodes.py").read_text()
        # Node IDs come from the keys that end up installed, so the copy step
        # must run before the peer list is built.
        self.assertLess(
            source.index("copy_key_files(docker_dir, devnet_dir)"),
            source.index("persistent_peers = build_persistent_peers(devnet_dir)"),
        )

    def test_setup_installs_keys_and_validator_set_into_every_node_home(self):
        setup_nodes = self.load_setup_nodes()

        with tempfile.TemporaryDirectory() as devnet_dir:
            for node in setup_nodes.NODE_DIRS:
                (Path(devnet_dir) / node / "config").mkdir(parents=True)
                (Path(devnet_dir) / node / "data").mkdir()
                # What `tendermint testnet` leaves behind for its own consensus.
                (Path(devnet_dir) / node / "config" / "genesis.json").write_text("{}")
                (Path(devnet_dir) / node / "config" / "priv_validator_key.json").write_text("{}")
                (Path(devnet_dir) / node / "data" / "priv_validator_state.json").write_text("{}")
            self.assertFalse(setup_nodes.devnet_is_current(devnet_dir))

            setup_nodes.copy_key_files(str(DOCKER_DIR), devnet_dir)

            self.assertTrue(setup_nodes.devnet_is_current(devnet_dir))
            for node in setup_nodes.NODE_DIRS:
                config_dir = Path(devnet_dir) / node / "config"
                for installed in ("node_key.json", "validator_key.json"):
                    self.assertEqual(
                        (config_dir / installed).read_text(),
                        (DOCKER_DIR / node / installed).read_text(),
                    )
                self.assertEqual(
                    (config_dir / "validators.json").read_text(),
                    (DOCKER_DIR / "validators.json").read_text(),
                )
                self.assertFalse((config_dir / "genesis.json").exists())
                self.assertFalse((config_dir / "priv_validator_key.json").exists())
                self.assertFalse((Path(devnet_dir) / node / "data" / "priv_validator_state.json").exists())

            # A home directory of the old HA topology marks the devnet as stale.
            (Path(devnet_dir) / "ha-node0").mkdir()
            self.assertFalse(setup_nodes.devnet_is_current(devnet_dir))

    def test_compose_file_args_select_the_execution_client(self):
        sys.path.insert(0, str(DEVNET_PACKAGE))
        try:
            devnet = importlib.import_module("devnet")
            importlib.reload(devnet)
        finally:
            sys.path.remove(str(DEVNET_PACKAGE))

        self.assertEqual(devnet.compose_file_args("geth"), ["-f", "docker-compose-devnet.yml"])
        self.assertEqual(
            devnet.compose_file_args("reth"),
            ["-f", "docker-compose-devnet.yml", "-f", "docker-compose-reth.yml"],
        )


if __name__ == "__main__":
    unittest.main()
