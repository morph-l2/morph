# Rollup: adaptive batch storage and constant-cost challenge extensions

## Decision

Start with 1,024 reusable entries and double on demand to 2,048, 4,096, 8,192 and finally 16,384. The last finalized parent occupies one entry, so the maximum number of outstanding batches is 16,383. At 144 commits/day the first lap takes about 7.11 days if no growth is needed, compared with 28.44 for a fixed 4,096-entry ring. The final capacity corresponds to 113.77 days at that cadence, not a change to the two-day proof-free finalization period or a guarantee that commits can continue that long.

A three-day extension at this rate increases the two-day backlog from 288 to 720. Two such extensions could require 1,152 entries, crossing the first growth boundary. The earlier challenge loop would eventually exceed the single-transaction execution budget. Keep challenge extensions independent of backlog; do not shorten protocol windows to fit storage.

## Why choose scheme B?

The normal working set and the largest backlog we want to tolerate are different numbers. At Ethereum block 26,626,447 the gap was 70,509 − 70,221 = 288, with 144 commits in the preceding 7,200 blocks. We want ordinary commits to start reusing storage early, without making the response to an exceptional backlog depend on governance. The table assumes 144 batches/day, no growth during the first lap, and no other limits on submission.

| Design | First reuse after | Maximum pending | Capacity in days | Trade-off |
|---|---:|---:|---:|---|
| Fixed 1,024 | 7.11 days | 1,023 | 7.10 | Fast reuse but two extensions can exhaust it. |
| Fixed 4,096 (previous revision) | 28.44 days | 4,095 | 28.44 | Simple routing; pays for 3,072 extra entries even at low occupancy. |
| Fixed 16,384 | 113.78 days | 16,383 | 113.77 | Same ceiling as B, but every entry must be written before the first reuse. |
| A: 4,096 → 8,192 | 28.44 days | 8,191 | 56.88 | One growth point to audit, but the same initial cost as fixed 4,096. |
| **B: 1,024 → 16,384** | **7.11 days** | **16,383** | **113.77** | Four bounded routing decisions; only pay to fill new banks if needed. |

**Sizing the endpoints.** A 512-entry ring would already be too small for the 720-batch single-extension scenario. At the other end, budget `peak batches/day × (normal days + extensions × proof days + recovery days) + 1` including the retained parent. At five minutes per batch, a hypothetical seven-day window, two three-day extensions and one day of recovery need 4,033 entries. At two minutes that becomes 10,081: scheme A falls short, while 16,384 is the next doubling that fits. These are planning scenarios, not proposed parameter changes. Unbounded growth would remove the storage ceiling and the fixed lookup bound; even B must stop if finalization never resumes.

**Alternatives rejected.** Changing `% N` to `% (2N)` loses old addresses: with N = 1,024, parent 1,500 lives at 476, and the triggering write at 2,524 would overwrite 476 under the new modulus. A bulk copy makes the critical commit proportional to the backlog. Switching to a separate, full-sized ring avoids the copy but strands the old warmed entries. Segmented growth preserves them. Shrinking on a batch rollback would invalidate hashes still needed by recommits.

**Cost of flexibility.** In the Amsterdam fixture below, a steady commit at 1,024 costs 262,140 versus 261,400 with fixed 4,096 (+740 gas). At maximum capacity the longest sampled route costs 262,924 (+1,524). The first lap starts reuse about 21.33 days earlier than fixed 4,096. If the ring stays small, 3,072 avoided first writes instead of reuses represent roughly 1,804,861,440 gas before routing overhead, not a guaranteed lifetime saving. A growth transaction pays for one empty entry plus about 12.4–12.6k gas for growth itself. Filling the remaining new entries costs far more: each empty entry in this fixture costs about 587,520 gas more than reuse. Monitor pending and sealed-but-unsubmitted batches, growth events and fee headroom. Do not suppress commits at intermediate boundaries.

## Growth and addressing

`BATCH_RING_SIZE()` is the hard ceiling. `currentRingSize()` is zero while disabled and starts at 1,024 on activation. When writing batch K would make `K - lastFinalizedBatchIndex >= currentRingSize`, `_storeBatch` grows before writing. Each doubling emits `BatchRingExpanded(oldSize, newSize, batchIndex)`. Reject `K - lastFinalizedBatchIndex >= 16384` with `batch ring full`. An unsuccessful transaction reverts all changes, including growth. A later owner rollback of a successful batch does **not** shrink the ring.

Do not simply change the modulus. For each doubling from N to 2N, save `phase = K mod (2N)` as a 16-bit value. Starting with the newest phase, route i to `N + i mod N` if `(i - phase) mod (2N) < N`; otherwise try the next smaller level. The base case is `i mod 1024`. `currentRingSize` determines how many phases are active, so phase zero is valid. At most four levels are examined. Capacity and phases occupy previously unused bytes at offsets 16 and 18 of slot 175, after the two uint64 indices. The ring remains at slot 176, with six words per entry, and the challenge delay stays at slot 177.

**Why no migration is needed.** Initially routing is a periodic permutation. At doubling, every index in `[K-N,K)` stays on the previous permutation; `[K,K+N)` maps bijectively onto the newly available upper half. This gives a permutation with period 2N, regardless of alignment or previous phases. Only the next commit writes an entry; there is no copy or prefill.

**Rollback.** Keep blob hashes from the last finalized parent F through H = max(last committed, highest reverted). Before ordinary growth `H-F < N`, so a trigger at `K = F+N` is strictly newer than H. Entries needed by `commitState` cannot be displaced. Leave the phases intact even if a rollback crosses more than one growth point. A proof commit is subject to the same limit.

## Time accounting

Keep a monotonic cumulative extension D. A live batch stores its absolute deadline T minus D at commit, as a signed difference in the existing timestamp word. A challenge adds the proof window to D and subtracts it from the target's stored difference. All other live batches gain exactly one extension. Completion or cancellation does not undo this increment. A new commit during a challenge includes only the remaining proof time. A proof-backed commit starts with an effective deadline of the current timestamp.

Freeze the effective time of the finalized parent and reverted legacy batches where their data remains visible. Hide reverted ring data except for the retained blob hash. Recommit computes a fresh deadline. Preserve ordered finalization, the proof verifier and the seven-day L1 message delay policy, which can independently reject commits with no messages.

## Upgrade and verification

Only switch a pre-ring proxy via `upgradeAndCall(initialize5)`. Do not reinterpret an existing fixed ring using these new phases. Verify the actual ProxyAdmin owner, L2 chain ID, Submitter back-reference, time parameters and ordinary legacy deadlines. With D initially zero, previous extensions are already included. The old mappings remain addressable below the cutover. Reject 16,383 or more pending legacy batches at upgrade to leave room for the first commit. With a large legacy backlog that first commit can double several times at the same K: no pre-existing ring keys need remapping.

Use the Rollup-specific Hardhat optimizer setting (200 runs), enforce the 24,576-byte deployed-code limit, and check generated ABI, storage offsets and bytecode. The deployable artifact is 21,993 bytes with solc 0.8.24 (Cancun, metadata hash disabled). A 10,000-run build of the same source is 25,117 bytes and must not be used for deployment. Test non-aligned growth, first-lap reuse, every live root and hash, deadlines across challenges, rollback and recommit, proof failure atomicity, maximum occupancy and recovery by finalizing one batch. Measure cold first writes separately from steady reuse. Repeat the deployment-artifact mainnet fork rehearsal before any rollout; synthetic local gas is not a mainnet quote.

## Local gas checks

Anvil 1.10.1 transaction receipts using the 200-run implementation, transparent proxy, stub Submitter and queue, seeded touched slots and V1 batches without L1 messages or blobs. Each row measures one commit at the boundary, including the write into the newly allocated bank. A growth commit is not priced like steady reuse.

| Growth | Osaka gas | Amsterdam gas |
|---|---:|---:|
| 1,024 → 2,048 | 236,822 | 862,062 |
| 2,048 → 4,096 | 236,830 | 862,070 |
| 4,096 → 8,192 | 237,018 | 862,258 |
| 8,192 → 16,384 | 236,830 | 862,070 |

In the same Amsterdam fixture the base ring used 849,660 for an empty entry and 262,140 for reuse. The first ring write with 16,382 pending legacy batches used 867,358 gas for all four doublings. At capacity 16,384 the sampled challenge cost 737,253 gas with either 3 or 16,383 outstanding. Address lookup depends on the bank and growth depth, not on the number of pending batches.
