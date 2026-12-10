//! Differential and negative tests of [`SparseState`].
use std::collections::BTreeMap;

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
use alloy_rlp::Encodable;
use alloy_trie::{EMPTY_ROOT_HASH, HashBuilder, Nibbles, TrieAccount, proof::ProofRetainer};
use prover_state::{AccountInfo, AccountUpdate, SparseState, reachable_nodes};

/// A reference world state with full knowledge of all values.
#[derive(Clone, Default)]
struct World {
    accounts: BTreeMap<Address, (AccountInfo, BTreeMap<U256, U256>)>,
}

fn trie_with_proofs<V: AsRef<[u8]>>(
    leaves: impl IntoIterator<Item = (B256, V)>,
) -> (B256, Vec<Bytes>) {
    let leaves: BTreeMap<_, _> = leaves.into_iter().collect();
    let targets = leaves.keys().map(|k| Nibbles::unpack(k)).collect();
    let mut hb = HashBuilder::default().with_proof_retainer(ProofRetainer::new(targets));
    for (key, value) in &leaves {
        hb.add_leaf(Nibbles::unpack(key), value.as_ref());
    }
    let root = hb.root();
    let nodes = hb.take_proof_nodes().into_nodes_sorted().into_iter().map(|(_, n)| n).collect();
    (root, nodes)
}

impl World {
    fn storage_trie(storage: &BTreeMap<U256, U256>) -> (B256, Vec<Bytes>) {
        trie_with_proofs(
            storage
                .iter()
                .filter(|(_, v)| !v.is_zero())
                .map(|(k, v)| (keccak256(B256::from(*k)), alloy_rlp::encode(v))),
        )
    }

    /// Returns the state root and all trie nodes.
    fn build(&self) -> (B256, Vec<Bytes>) {
        let mut all_nodes = Vec::new();
        let accounts = self.accounts.iter().map(|(address, (info, storage))| {
            let (storage_root, nodes) = Self::storage_trie(storage);
            all_nodes.extend(nodes);
            let account = TrieAccount {
                nonce: info.nonce,
                balance: info.balance,
                storage_root,
                code_hash: info.code_hash,
            };
            let mut rlp = Vec::new();
            account.encode(&mut rlp);
            (keccak256(address), rlp)
        });
        let accounts: Vec<_> = accounts.collect();
        let (root, nodes) = trie_with_proofs(accounts);
        all_nodes.extend(nodes);
        (root, all_nodes)
    }

    fn apply(&mut self, updates: &[AccountUpdate]) {
        for update in updates {
            match update.info {
                None => {
                    self.accounts.remove(&update.address);
                }
                Some(info) => {
                    let entry =
                        self.accounts.entry(update.address).or_insert((info, BTreeMap::new()));
                    if update.destroyed {
                        entry.1.clear();
                    }
                    entry.0 = info;
                    for (slot, value) in &update.storage {
                        entry.1.insert(*slot, *value);
                    }
                    entry.1.retain(|_, v| !v.is_zero());
                }
            }
        }
    }
}

fn info(n: u64) -> AccountInfo {
    AccountInfo { nonce: n, balance: U256::from(n * 1000), code_hash: keccak256([n as u8]) }
}

fn addr(n: u64) -> Address {
    Address::with_last_byte(n as u8)
}

fn world(accounts: u64, slots: u64) -> World {
    let mut w = World::default();
    for a in 1..=accounts {
        let storage = (0..slots).map(|s| (U256::from(s), U256::from(a * 100 + s + 1))).collect();
        w.accounts.insert(addr(a), (info(a), storage));
    }
    w
}

/// Deterministic pseudo random generator.
struct Rng(u64);
impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0
    }
}

fn random_updates(rng: &mut Rng, w: &World) -> Vec<AccountUpdate> {
    let mut updates = BTreeMap::new();
    for _ in 0..(rng.next() % 8 + 1) {
        let a = rng.next() % 24 + 1;
        let address = addr(a);
        let exists = w.accounts.contains_key(&address);
        let update = match rng.next() % 10 {
            0 if exists => AccountUpdate { address, info: None, destroyed: true, storage: vec![] },
            1 => AccountUpdate {
                address,
                info: Some(info(a + 50)),
                destroyed: exists,
                storage: (0..rng.next() % 3).map(|s| (U256::from(s + 7), U256::from(9))).collect(),
            },
            _ => AccountUpdate {
                address,
                info: Some(info(rng.next() % 50)),
                destroyed: false,
                storage: (0..rng.next() % 6)
                    .map(|_| {
                        let slot = U256::from(rng.next() % 12);
                        let value = if rng.next().is_multiple_of(3) {
                            U256::ZERO
                        } else {
                            U256::from(rng.next())
                        };
                        (slot, value)
                    })
                    .collect::<BTreeMap<_, _>>()
                    .into_iter()
                    .collect(),
            },
        };
        updates.insert(address, update);
    }
    updates.into_values().collect()
}

#[test]
fn differential_random_updates() {
    let mut rng = Rng(0x9e3779b97f4a7c15);
    for _ in 0..200 {
        let mut w = world(rng.next() % 16 + 1, rng.next() % 8);
        let (root, nodes) = w.build();
        let mut state = SparseState::new(root, nodes).unwrap();
        assert_eq!(state.state_root(), root);

        // several blocks on the same state
        for _ in 0..3 {
            let mut updates = random_updates(&mut rng, &w);
            w.apply(&updates);
            let (expected, _) = w.build();
            // the result must not depend on the order of the updates
            updates.reverse();
            assert_eq!(state.apply_updates(updates).unwrap(), expected);
        }
        for (address, (_, storage)) in &w.accounts {
            for (slot, value) in storage {
                assert_eq!(state.storage(*address, *slot).unwrap(), *value);
            }
        }
    }
}

#[test]
fn destroyed_and_recreated_without_slots_has_empty_storage() {
    let w = world(3, 5);
    let (root, nodes) = w.build();
    let mut state = SparseState::new(root, nodes).unwrap();
    let update =
        AccountUpdate { address: addr(2), info: Some(info(9)), destroyed: true, storage: vec![] };
    state.apply_updates([update]).unwrap();
    assert_eq!(state.account(addr(2)).unwrap().unwrap().storage_root, EMPTY_ROOT_HASH);
    assert_eq!(state.storage(addr(2), U256::from(1)).unwrap(), U256::ZERO);
}

#[test]
fn destroyed_account_storage_may_be_unresolved() {
    let w = world(3, 5);
    let (root, nodes) = w.build();
    let (storage_root, _) = World::storage_trie(&w.accounts[&addr(2)].1);
    // drop the storage trie nodes of account 2
    let storage_nodes: Vec<_> = World::storage_trie(&w.accounts[&addr(2)].1).1;
    let nodes: Vec<_> = nodes.into_iter().filter(|n| !storage_nodes.contains(n)).collect();
    assert_ne!(storage_root, EMPTY_ROOT_HASH);

    let state = SparseState::new(root, nodes.clone()).unwrap();
    assert!(state.storage(addr(2), U256::from(1)).is_err());

    let mut state = SparseState::new(root, nodes).unwrap();
    let update = AccountUpdate {
        address: addr(2),
        info: Some(info(9)),
        destroyed: true,
        storage: vec![(U256::from(3), U256::from(4))],
    };
    let mut expected = w.clone();
    expected.apply(std::slice::from_ref(&update));
    assert_eq!(state.apply_updates([update]).unwrap(), expected.build().0);
}

#[test]
fn unrelated_nodes_are_ignored() {
    let w = world(4, 3);
    let (root, mut nodes) = w.build();
    nodes.extend(world(9, 9).build().1);
    nodes.push(Bytes::from_static(&[0xc0]));
    let state = SparseState::new(root, nodes).unwrap();
    assert_eq!(state.storage(addr(3), U256::from(2)).unwrap(), U256::from(303));
}

#[test]
fn missing_nodes_never_read_as_absent() {
    let w = world(8, 6);
    let (root, nodes) = w.build();
    for skip in 0..nodes.len() {
        let partial: Vec<_> =
            nodes.iter().enumerate().filter(|(i, _)| *i != skip).map(|(_, n)| n.clone()).collect();
        let Ok(state) = SparseState::new(root, partial) else { continue };
        for (address, (info, storage)) in &w.accounts {
            if let Ok(account) = state.account(*address) {
                assert_eq!(account.map(|a| a.nonce), Some(info.nonce));
            }
            for (slot, value) in storage {
                if let Ok(v) = state.storage(*address, *slot) {
                    assert_eq!(v, *value);
                }
            }
        }
    }
}

#[test]
fn removing_with_unresolved_orphan_fails() {
    // two accounts whose leaves are siblings in the root branch
    let mut w = World::default();
    let (a, b) = {
        let mut found = None;
        'outer: for i in 1..=255u8 {
            for j in (i + 1)..=255u8 {
                let (hi, hj) =
                    (keccak256(Address::with_last_byte(i)), keccak256(Address::with_last_byte(j)));
                if hi[0] >> 4 != hj[0] >> 4 {
                    found = Some((Address::with_last_byte(i), Address::with_last_byte(j)));
                    break 'outer;
                }
            }
        }
        found.unwrap()
    };
    w.accounts.insert(a, (info(1), BTreeMap::new()));
    w.accounts.insert(b, (info(2), BTreeMap::from([(U256::from(1), U256::from(1)); 1])));
    let (root, nodes) = w.build();

    // only reveal the path to `a`: `b` is a digest in the root branch
    let root_rlp = nodes.iter().find(|n| keccak256(n) == root).unwrap().clone();
    let a_leaf: Vec<_> = nodes
        .iter()
        .filter(|n| {
            let s: &[u8] = n.as_ref();
            s.windows(8).any(|w| w == &info(1).code_hash[..8])
        })
        .cloned()
        .collect();
    let mut partial = vec![root_rlp];
    partial.extend(a_leaf);

    let mut state = SparseState::new(root, partial).unwrap();
    assert!(state.account(a).unwrap().is_some());
    let delete = AccountUpdate { address: a, info: None, destroyed: true, storage: vec![] };
    assert!(state.apply_updates([delete.clone()]).is_err());

    // with the orphan revealed the removal works
    let mut state = SparseState::new(root, nodes).unwrap();
    let mut expected = w.clone();
    expected.apply(std::slice::from_ref(&delete));
    assert_eq!(state.apply_updates([delete]).unwrap(), expected.build().0);
}

#[test]
fn insert_into_unresolved_subtrie_fails() {
    let w = world(16, 0);
    let (root, nodes) = w.build();
    let root_rlp = nodes.iter().find(|n| keccak256(n) == root).unwrap().clone();
    let mut state = SparseState::new(root, [root_rlp]).unwrap();
    let update =
        AccountUpdate { address: addr(1), info: Some(info(5)), destroyed: false, storage: vec![] };
    assert!(state.apply_updates([update]).is_err());
}

/// The audit's leaf/extension confusion: the same RLP cannot be interpreted as both types.
#[test]
fn leaf_extension_confusion_is_rejected() {
    // a storage trie with a single slot whose value is 31 bytes long
    let mut w = World::default();
    let value = U256::from_be_slice(&[0x9f; 31]);
    w.accounts.insert(addr(1), (info(1), BTreeMap::from([(U256::from(1), value)])));
    let (root, nodes) = w.build();
    let state = SparseState::new(root, nodes.clone()).unwrap();
    assert_eq!(state.storage(addr(1), U256::from(1)).unwrap(), value);

    // a forged child with the leaf value as its "hash" cannot be attached
    let mut forged = nodes;
    forged.push(Bytes::from(alloy_rlp::encode(vec![
        Bytes::from_static(&[0x00, 0x01]),
        Bytes::from_static(&[1]),
    ])));
    let state = SparseState::new(root, forged).unwrap();
    assert_eq!(state.storage(addr(1), U256::from(1)).unwrap(), value);
}

#[test]
fn malformed_nodes_are_rejected() {
    // a leaf whose path is not 64 nibbles long
    let leaf = alloy_rlp::encode(vec![Bytes::from(vec![0x20; 17]), Bytes::from(vec![1; 40])]);
    assert!(SparseState::new(keccak256(&leaf), [Bytes::from(leaf)]).is_err());

    // a branch with a single child
    let mut items = vec![Bytes::new(); 17];
    items[0] = Bytes::from(vec![0x11; 32]);
    let mut branch = Vec::new();
    let payload: Vec<u8> = items
        .iter()
        .flat_map(|i| if i.is_empty() { vec![0x80] } else { [vec![0xa0], i.to_vec()].concat() })
        .collect();
    alloy_rlp::Header { list: true, payload_length: payload.len() }.encode(&mut branch);
    branch.extend(payload);
    assert!(SparseState::new(keccak256(&branch), [Bytes::from(branch)]).is_err());
}

#[test]
fn reachable_nodes_keeps_exactly_the_reachable_nodes() {
    let w = world(10, 4);
    let (root, nodes) = w.build();
    let mut noisy = nodes.clone();
    noisy.extend(world(12, 7).build().1);
    let mut pruned = reachable_nodes(root, noisy);
    let mut expected = nodes;
    expected.sort();
    expected.dedup();
    pruned.sort();
    assert_eq!(pruned, expected);
}

#[test]
fn witness_serde_roundtrip() {
    let witness = prover_state::StateWitness {
        state_nodes: vec![Bytes::from_static(&[1, 2, 3]), Bytes::from(vec![0xab; 600])],
        codes: vec![Bytes::from_static(&[0x60, 0x00])],
    };
    let json = serde_json::to_string(&witness).unwrap();
    assert!(json.starts_with(r#"{"state_nodes":["0x010203","#));
    assert_eq!(serde_json::from_str::<prover_state::StateWitness>(&json).unwrap(), witness);

    let cbor = minicbor_serde::to_vec(&witness).unwrap();
    assert_eq!(minicbor_serde::to_vec(&witness).unwrap(), cbor);
    assert_eq!(minicbor_serde::from_slice::<prover_state::StateWitness>(&cbor).unwrap(), witness);
    // byte strings, not arrays of integers
    assert!(cbor.len() < 3 + 2 + 600 + 2 + 64, "{}", cbor.len());
}
