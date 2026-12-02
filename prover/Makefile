start-server:
	docker compose -f docker-compose-app.yml up -d

stop-server:
	docker compose -f docker-compose-app.yml down


# Tests and invariants of the stateless trie
check:
	cargo test -p zeth-mpt -p prover-mpt -p prover-storage-witness -p prover-executor-client
	cargo clippy -p zeth-mpt -p prover-mpt --all-features -- -D warnings
	@# the parity `rlp` crate is only used by the removed typed MPT
	@! cargo tree -p verifier-client -e normal -i rlp 2>/dev/null | grep -q rlp
	@# the shared trie/state crates stay chain- and zkVM-agnostic
	@! cargo tree -p prover-mpt -e normal --prefix none | grep -qE '^(morph-|reth-|sp1-)'
	@# zeth-mpt is used without its optional serialization features
	@! cargo tree -p verifier-client -e features -i zeth-mpt | grep -qE 'serde|rkyv'

build-shadow-prove:
	cd bin/shadow-prove && cargo build --release

build-challenge:
	cd bin/challenge && cargo build --release
