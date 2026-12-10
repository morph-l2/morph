use alloy_primitives::{B256, Bytes, keccak256, map::B256Map};
use alloy_rlp::{Decodable, EMPTY_STRING_CODE, Header, PayloadView};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use serde::{Deserialize, Serialize};

/// The untrusted state data needed to execute a sequence of blocks statelessly.
///
/// Only contains raw bytes, so it is deterministic in any serde format. In binary formats each
/// entry is encoded as a single byte string.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct StateWitness {
    /// Deduplicated raw RLP trie nodes of the state trie and all storage tries.
    pub state_nodes: Vec<Bytes>,
    /// Raw contract bytecodes.
    pub codes: Vec<Bytes>,
}

/// Returns the nodes of `nodes` reachable from the state trie `root`, sorted by their hash.
///
/// Storage tries are followed through the `storage_root` of every reachable account leaf. Nodes
/// that cannot be decoded are kept if they are reachable, so that validation still rejects them.
///
/// This is a host-side helper to drop nodes that the stateless execution cannot use, e.g. the
/// nodes created by earlier blocks of a batch that are part of the witness of later blocks.
pub fn reachable_nodes(root: B256, nodes: impl IntoIterator<Item = Bytes>) -> Vec<Bytes> {
    let mut by_digest: B256Map<Bytes> = nodes.into_iter().map(|n| (keccak256(&n), n)).collect();
    let mut reachable: Vec<(B256, Bytes)> = Vec::new();
    // (digest, is_state_trie)
    let mut stack = vec![(root, true)];
    let mut pending = Vec::new();
    while let Some((digest, is_state)) = stack.pop() {
        let Some(rlp) = by_digest.remove(&digest) else { continue };
        walk_node(&rlp, is_state, &mut pending);
        stack.append(&mut pending);
        reachable.push((digest, rlp));
    }
    reachable.sort_unstable_by_key(|(digest, _)| *digest);
    reachable.into_iter().map(|(_, rlp)| rlp).collect()
}

/// Pushes the hash references of `rlp` (and of the nodes embedded into it) to `out`.
fn walk_node(rlp: &[u8], is_state: bool, out: &mut Vec<(B256, bool)>) {
    let mut buf = rlp;
    let Ok(PayloadView::List(items)) = Header::decode_raw(&mut buf) else { return };
    match items.as_slice() {
        [children @ .., _value] if children.len() == 16 => {
            children.iter().for_each(|child| walk_reference(child, is_state, out))
        }
        [path, value] => {
            let mut path = *path;
            let Ok(path) = Header::decode_bytes(&mut path, false) else { return };
            let Some(flag) = path.first().map(|b| b >> 4) else { return };
            if flag & 0x2 == 0 {
                walk_reference(value, is_state, out);
            } else if is_state {
                let mut value = *value;
                let Ok(mut account) = Header::decode_bytes(&mut value, false) else { return };
                if let Ok(account) = TrieAccount::decode(&mut account)
                    && account.storage_root != EMPTY_ROOT_HASH
                {
                    out.push((account.storage_root, false));
                }
            }
        }
        _ => {}
    }
}

fn walk_reference(reference: &[u8], is_state: bool, out: &mut Vec<(B256, bool)>) {
    match reference.split_first() {
        Some((&b, digest)) if b == EMPTY_STRING_CODE + 32 && digest.len() == 32 => {
            out.push((B256::from_slice(digest), is_state))
        }
        // an embedded node
        Some((&b, _)) if b >= 0xc0 => walk_node(reference, is_state, out),
        _ => {}
    }
}
