# Rollup: 4,096 entries and constant-cost challenge extensions

## Decision

Use a fixed 4,096-entry ring and remove the per-batch loop from `challengeState` in the same release. Do not shorten the proof or finalization windows to fit storage. The invariant is `newBatchIndex - lastFinalizedBatchIndex < 4096` for ring writes: retain the last finalized parent and up to 4,095 outstanding batches. Preserve the independent blob-hash retention window for recommits. Neither an immediate proof nor an ordinary recommit may overwrite live data.

At 144 batches per day, a two-day window needs 288 entries, one three-day extension needs 720 in total and two need 1,152. The old 1,024-entry design cannot absorb two. Raising the bound alone is unsafe: the old loop used 13,624,466 gas at 1,023 outstanding under the Amsterdam replay; extrapolating 12,942 gas per extra batch gives about 53.38M at 4,095, above the 16,777,216 execution limit. A 2,048-entry ring leaves just 31 spare entries at 14 days and 144/day. At 288/day, a seven-day window, two three-day extensions and one recovery day need 4,033 entries including the parent. 4,096 fits; 8,192 would double the initial fill time again.

## Time accounting

Keep a monotonic cumulative extension D. A live batch has a base deadline T and a snapshot S. Its effective deadline is T + (D - S). A challenge adds the current proof window to D and to the target's S only. The target retains its existing deadline; all other live batches gain exactly one extension. Completing or cancelling a challenge does not undo this increment. Never multiply a challenge count by the latest proof window.

On commit or recommit set S to D and T to the normal deadline plus only the remaining time of an active challenge. A proof-backed commit sets its effective deadline to the current timestamp. When a batch leaves the live set, freeze its effective deadline where it remains visible. A reverted ring entry keeps its blob hash but no visible batch data; a reverted legacy entry must retain its old view without accruing future extensions. Reset timing on reuse. Missing entries must not acquire a synthetic timestamp. All deadline consumers, including the public getter, challenge eligibility and finalization, must agree. Preserve ordered finalization, proof checks and the existing pause, timeout and revert rules.

## Upgrade and compatibility

Preserve existing proxy storage slots, legacy structs and public getter signatures. Append accounting state; keep the snapshot in reusable storage for ring batches, not an unbounded per-index mapping. Existing legacy deadlines already contain all historical extensions, so use a zero initial accumulator and zero default snapshots. Support outstanding batches on both sides of the cutover, including upgrade during a challenge. Do not assume that a legacy batch is live merely because it has stored data. Retain the no-ring fallback, existing initializer checks, and synchronized upgrade preflight. A deployed 1,024 ring cannot be reinterpreted with a new modulus: stop the rollout if a ring has already started. No deployment or governance parameter change is part of this work.

## Acceptance checks

- Compare the lazy deadlines with an eager per-index reference across successive challenges, different proof windows, mid-challenge commits, finalization, pause, rollback, recommit and wraparound. Include the latest finalized parent, missing entries and legacy views.
- Exercise 4,095 outstanding batches, rejection of the next commit through all applicable paths and recovery by finalizing one batch. Compare challenge storage writes at small and full occupancy and check execution gas on representative bytecode. Rehearse newest-first chunked rollback. Do not infer an Amsterdam measurement from a local gas report.
- Test the separate seven-day L1 queue rule with an overdue message, with and without new L1 messages. Keep the anti-censorship policy unchanged. Ring capacity is not a guarantee of uninterrupted submissions.
- Update upgrade checks, bindings, tests and documentation together. Check production bytecode size, storage layout and relevant Solidity, Hardhat and Go suites. Report any unrun fork or replay checks explicitly.

## Release notes

The PR and design wiki should distinguish historical measurements from new measurements and projections. At 144/day the new capacity represents 28.44 days of outstanding work or 26.44 additional days starting at 288. The first 4,096 commits fill the ring in about 28.44 days. Recompute gas estimates if slot layout changes. Treat owner prewarming, a new message-delay policy, and submitter transaction scheduling as separate changes; they are not prerequisites for constant-cost challenges.
