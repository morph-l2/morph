// SPDX-License-Identifier: MIT
pragma solidity =0.8.24;

import {ITransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";

import {L1MessageBaseTest} from "./base/L1MessageBase.t.sol";
import {IRollup} from "../l1/rollup/IRollup.sol";
import {Rollup} from "../l1/rollup/Rollup.sol";

/// @dev Cheatcodes that the bundled forge-std and solmate interfaces do not declare.
interface RingTestCheats {
    function blobhashes(bytes32[] calldata hashes) external;

    function pauseGasMetering() external;

    function resumeGasMetering() external;

    function snapshotState() external returns (uint256 snapshotId);

    function revertToState(uint256 snapshotId) external returns (bool success);
}

/// @dev Shared helpers: a chain of V1 batches committed by `alice`, one L2 block and one blob per batch.
///      Every batch carries a different blob versioned hash, so a value left behind by an older batch
///      can be told apart from the value of the batch under test.
abstract contract RollupBatchRingBase is L1MessageBaseTest {
    RingTestCheats internal constant cheats = RingTestCheats(address(uint160(uint256(keccak256("hevm cheat code")))));

    /// @dev Number of reusable per-batch storage entries.
    uint256 internal constant RING = INITIAL_RING_SIZE;
    uint256 internal constant MAX_RING = 16384;
    /// @dev Legacy committed state roots, used by the batches below batchRingStartIndex.
    uint256 internal constant LEGACY_COMMITTED_STATE_ROOTS_SLOT = 171;
    bytes32 internal constant WITHDRAWAL_ROOT = bytes32(uint256(3));

    bytes internal genesisHeader;
    /// @dev Post state root and header hash of the current version of every batch, by batch index.
    ///      Headers are rebuilt from these on demand: storing them would exhaust the test gas limit.
    mapping(uint256 batchIndex => bytes32 stateRoot) internal postRoots;
    mapping(uint256 batchIndex => bytes32 headerHash) internal headerHashes;

    function setUp() public virtual override {
        super.setUp();
        _registerAndStakeSubmitter(alice);

        bytes memory genesis = new bytes(249);
        bytes32 genesisRoot = _root(0);
        assembly {
            mstore(add(genesis, add(0x20, 25)), 1) // dataHash
            mstore(add(genesis, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(genesis, add(0x20, 121)), genesisRoot) // postStateHash
        }
        genesisHeader = genesis;
        postRoots[0] = genesisRoot;
        headerHashes[0] = keccak256(genesis);
        hevm.prank(multisig);
        rollup.importGenesisBatch(genesis);
    }

    /// @dev Default post state root of batch `index`.
    function _root(uint256 index) internal pure returns (bytes32) {
        return bytes32(index + 1);
    }

    /// @dev Versioned hash of the blob carried by the first commit of batch `index`.
    function _blobHash(uint256 index) internal pure returns (bytes32) {
        return bytes32((uint256(1) << 248) | index);
    }

    function _setBlobHash(bytes32 blobHash) internal {
        bytes32[] memory hashes = new bytes32[](blobHash == bytes32(0) ? 0 : 1);
        if (blobHash != bytes32(0)) hashes[0] = blobHash;
        cheats.blobhashes(hashes);
    }

    function _input(uint256 index, bytes32 postStateRoot) internal view returns (IRollup.BatchDataInput memory) {
        return
            IRollup.BatchDataInput({
                version: 1,
                parentBatchHeader: _headerOf(index - 1),
                lastBlockNumber: uint64(index),
                numL1Messages: 0,
                prevStateRoot: postRoots[index - 1],
                postStateRoot: postStateRoot,
                withdrawalRoot: WITHDRAWAL_ROOT
            });
    }

    /// @dev The header of the current version of batch `index`.
    function _headerOf(uint256 index) internal view returns (bytes memory) {
        if (index == 0) return genesisHeader;
        return _buildHeader(index, postRoots[index]);
    }

    /// @dev The V1 header the contract builds for `_input(index, postStateRoot)` and blob `_blobHash(index)`.
    function _buildHeader(uint256 index, bytes32 postStateRoot) internal view returns (bytes memory header) {
        bytes32 dataHash = _computeDataHash(uint64(index), 0);
        bytes32 blobHash = _blobHash(index);
        bytes32 prevStateRoot = postRoots[index - 1];
        bytes32 withdrawalRoot = WITHDRAWAL_ROOT;
        bytes32 parentBatchHash = headerHashes[index - 1];
        header = new bytes(257);
        assembly {
            let p := add(header, 0x20)
            mstore8(p, 1) // version
            mstore(add(p, 1), shl(192, index)) // batchIndex, then zero l1MessagePopped and totalL1MessagePopped
            mstore(add(p, 25), dataHash)
            mstore(add(p, 57), blobHash)
            mstore(add(p, 89), prevStateRoot)
            mstore(add(p, 121), postStateRoot)
            mstore(add(p, 153), withdrawalRoot)
            mstore(add(p, 217), parentBatchHash) // sequencerSetVerifyHash at 185 stays zero
            mstore(add(p, 225), or(shl(64, parentBatchHash), index)) // tail of parentBatchHash, then lastBlockNumber
        }
    }

    function _track(uint256 index, bytes32 postStateRoot) internal {
        bytes32 headerHash = keccak256(_buildHeader(index, postStateRoot));
        headerHashes[index] = headerHash;
        postRoots[index] = postStateRoot;
        assertEq(rollup.committedBatches(index), headerHash, "unexpected batch hash");
        assertEq(rollup.lastCommittedBatchIndex(), index);
    }

    function _commit(uint256 index) internal {
        _commit(index, _root(index));
    }

    /// @dev Commits batch `index` with a blob.
    function _commit(uint256 index, bytes32 postStateRoot) internal {
        _commitAs(alice, index, postStateRoot);
    }

    /// @dev Commits batch `index` with a blob, sent by the submitter `sender`.
    function _commitAs(address sender, uint256 index, bytes32 postStateRoot) internal {
        IRollup.BatchDataInput memory input = _input(index, postStateRoot);
        _setBlobHash(_blobHash(index));
        hevm.prank(sender);
        rollup.commitBatch(input);
        _track(index, postStateRoot);
    }

    /// @dev Commits batch `index` again after a revert, without a blob.
    function _commitState(uint256 index, bytes32 postStateRoot) internal {
        IRollup.BatchDataInput memory input = _input(index, postStateRoot);
        _setBlobHash(bytes32(0));
        hevm.prank(alice);
        rollup.commitState(input);
        _track(index, postStateRoot);
    }

    function _deadlineOf(uint256 index) internal view returns (uint256 deadline) {
        (, deadline, , ) = rollup.batchDataStore(index);
    }

    function _challenge(uint64 index) internal {
        hevm.deal(bob, CHALLENGE_DEPOSIT);
        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(index, headerHashes[index]);
    }

    function _cancelChallenge() internal {
        hevm.startPrank(multisig);
        rollup.setPause(true);
        rollup.setPause(false);
        hevm.stopPrank();
        assertFalse(rollup.inChallenge());
    }

    function _finalize(uint256 index) internal {
        (, uint256 finalizeTimestamp, , ) = rollup.batchDataStore(index);
        if (finalizeTimestamp > block.timestamp) {
            hevm.warp(finalizeTimestamp);
        }
        rollup.finalizeBatch(_headerOf(index));
        assertEq(rollup.lastFinalizedBatchIndex(), index);
    }

    /// @dev Commits and finalizes every batch in [from, to], one at a time.
    function _commitAndFinalize(uint256 from, uint256 to) internal {
        _fill(from, to, true);
    }

    /// @dev A whole lap now exceeds Forge's gas limit for a single test. Only exclude fixture setup.
    function _fill(uint256 from, uint256 to, bool finalize) internal {
        cheats.pauseGasMetering();
        for (uint256 i = from; i <= to; i++) {
            uint256 memoryMark = _memoryMark();
            _commit(i);
            if (finalize) _finalize(i);
            _releaseMemory(memoryMark);
        }
        cheats.resumeGasMetering();
    }

    /// @dev Long loops would otherwise spend most of the test gas limit on memory expansion: memory
    ///      allocated in an iteration is released by restoring the free memory pointer afterwards.
    ///      Nothing allocated between the two calls may be used after the release.
    function _memoryMark() internal pure returns (uint256 mark) {
        assembly {
            mark := mload(0x40)
        }
    }

    function _releaseMemory(uint256 mark) internal pure {
        assembly {
            mstore(0x40, mark)
        }
    }

    /// @dev Reverts every batch from `index` up to the last committed one.
    function _revertFrom(uint256 index) internal {
        uint256 count = rollup.lastCommittedBatchIndex() - index + 1;
        hevm.prank(multisig);
        rollup.revertBatch(_headerOf(index), count);
        assertEq(rollup.lastCommittedBatchIndex(), index - 1);
    }

    function _assertNoBatchData(uint256 index) internal {
        (uint256 originTimestamp, uint256 finalizeTimestamp, uint256 blockNumber, address batchSubmitter) = rollup
            .batchDataStore(index);
        assertEq(originTimestamp, 0, "originTimestamp");
        assertEq(finalizeTimestamp, 0, "finalizeTimestamp");
        assertEq(blockNumber, 0, "blockNumber");
        assertEq(batchSubmitter, address(0), "submitter");
        assertEq(rollup.committedStateRoots(index), bytes32(0), "committedStateRoots");
        assertFalse(rollup.batchExist(index));
        assertFalse(rollup.batchInsideChallengeWindow(index));
    }

    function _assertBatchData(uint256 index) internal {
        (uint256 originTimestamp, uint256 finalizeTimestamp, uint256 blockNumber, address batchSubmitter) = rollup
            .batchDataStore(index);
        assertGt(originTimestamp, 0, "originTimestamp");
        assertGe(finalizeTimestamp, originTimestamp + finalizationPeriodSeconds, "finalizeTimestamp");
        assertEq(blockNumber, index, "blockNumber");
        assertEq(batchSubmitter, alice, "submitter");
        assertEq(rollup.committedStateRoots(index), postRoots[index], "committedStateRoots");
        assertEq(rollup.batchBlobVersionedHashes(index), _blobHash(index), "batchBlobVersionedHashes");
        assertTrue(rollup.batchExist(index));
    }

    /// @dev Executes `data` on the rollup as `sender` and reports how many of its storage slots
    ///      went from zero to non-zero (`created`) and from non-zero to zero (`cleared`).
    function _slotChanges(address sender, bytes memory data) internal returns (uint256 created, uint256 cleared) {
        uint256 snapshot = cheats.snapshotState();
        hevm.record();
        _call(sender, data);
        (, bytes32[] memory writes) = hevm.accesses(address(rollup));
        bytes32[] memory post = new bytes32[](writes.length);
        for (uint256 i = 0; i < writes.length; i++) {
            post[i] = hevm.load(address(rollup), writes[i]);
        }

        cheats.revertToState(snapshot);
        for (uint256 i = 0; i < writes.length; i++) {
            bool seen = false;
            for (uint256 j = 0; j < i; j++) {
                seen = seen || writes[j] == writes[i];
            }
            if (seen) continue;
            bytes32 pre = hevm.load(address(rollup), writes[i]);
            if (pre == bytes32(0) && post[i] != bytes32(0)) created++;
            if (pre != bytes32(0) && post[i] == bytes32(0)) cleared++;
        }

        _call(sender, data);
    }

    function _call(address sender, bytes memory data) private {
        hevm.prank(sender);
        (bool success, bytes memory returndata) = address(rollup).call(data);
        if (!success) {
            assembly {
                revert(add(returndata, 0x20), mload(returndata))
            }
        }
    }
}

/// @dev Per-batch bookkeeping (batch data, committed state root, blob versioned hash) lives in a ring
///      of `RING` reusable entries, so that steady-state commits rewrite storage instead of creating it.
contract RollupBatchRingTest is RollupBatchRingBase {
    function test_initialize_startsTheRingAtTheFirstBatch() public {
        assertEq(rollup.batchRingStartIndex(), 1);
        assertEq(rollup.BATCH_RING_SIZE(), MAX_RING);
        assertEq(rollup.currentRingSize(), 1024);
        assertEq(rollup.highestRevertedBatchIndex(), 0);
    }

    /*//////////////////////////////////////////////////////////////
                              Storage reuse
    //////////////////////////////////////////////////////////////*/

    function test_commitBatch_afterOneLap_createsOnlyTheBatchHashSlot() public {
        _commitAndFinalize(1, RING);

        uint256 index = RING + 1;
        _setBlobHash(_blobHash(index));
        (uint256 created, uint256 cleared) = _slotChanges(
            alice,
            abi.encodeCall(IRollup.commitBatch, (_input(index, _root(index))))
        );
        _track(index, _root(index));

        assertEq(created, 1, "only committedBatches[index] may occupy a new slot");
        assertEq(cleared, 0);
    }

    function test_finalizeBatch_doesNotClearPerBatchData() public {
        _commitAndFinalize(1, 2);
        _commit(3);
        hevm.warp(block.timestamp + finalizationPeriodSeconds);

        (uint256 created, uint256 cleared) = _slotChanges(
            address(this),
            abi.encodeWithSignature("finalizeBatch(bytes)", _headerOf(3))
        );

        assertEq(rollup.lastFinalizedBatchIndex(), 3);
        assertEq(cleared, 0, "entries of batch 2 must stay in place for reuse");
        assertEq(created, 1, "only finalizedStateRoots[3] may occupy a new slot");
    }

    /*//////////////////////////////////////////////////////////////
                                Capacity
    //////////////////////////////////////////////////////////////*/

    function test_growth_preservesEveryLiveEntryAcrossFourUnalignedDoublings() public {
        // Start after the base ring has wrapped. Advance the parent between doublings so
        // none of the four growth phases can be inferred from the others.
        uint256 parent = RING + 5;
        _commitAndFinalize(1, parent);
        for (uint256 n = RING; n < MAX_RING; n *= 2) {
            uint256 k = parent + n;
            _fill(rollup.lastCommittedBatchIndex() + 1, k - 1, false);
            assertEq(rollup.currentRingSize(), n);
            uint256 parentDeadline = _deadlineOf(parent);
            uint256 before = _deadlineOf(k - 2);
            _challenge(uint64(k - 1));
            hevm.expectEmit(true, false, false, true);
            emit IRollup.BatchRingExpanded(n, n * 2, k);
            _commit(k);
            assertEq(rollup.currentRingSize(), n * 2);
            assertEq(_deadlineOf(parent), parentDeadline);
            assertEq(_deadlineOf(k - 2), before + proofWindow);
            assertEq(_deadlineOf(k - 1), before);
            assertEq(_deadlineOf(k), block.timestamp + finalizationPeriodSeconds + proofWindow);
            _cancelChallenge();

            // Undo the expansion-triggering batch and its parent. Recommit must find both
            // blobs at their original addresses without shrinking or replaying growth.
            _revertFrom(k - 1);
            assertEq(rollup.currentRingSize(), n * 2);
            for (uint256 i = k - 1; i <= k; i++) {
                _assertNoBatchData(i);
                assertEq(rollup.batchBlobVersionedHashes(i), _blobHash(i));
                _commitState(i, bytes32(i + 100000));
                assertEq(_deadlineOf(i), block.timestamp + finalizationPeriodSeconds);
            }
            _checkLiveRange(parent, k);
            for (uint256 j = 0; j < n / RING; j++) _finalize(++parent);
        }

        // Fill all banks, then reuse the oldest physical slot after one finalization.
        uint256 end = parent + MAX_RING - 1;
        _fill(rollup.lastCommittedBatchIndex() + 1, end, false);
        _checkLiveRange(parent, end);
        _finalize(parent + 1);
        _commit(end + 1);
        _assertNoBatchData(parent);
        _checkLiveRange(parent + 1, end + 1);
    }

    function _checkLiveRange(uint256 first, uint256 last) private {
        // Compare to per-index bookkeeping, never to a copy of the contract's slot formula.
        // Tens of thousands of separate view calls exceed the single Forge test gas budget.
        cheats.pauseGasMetering();
        for (uint256 i = first; i <= last; i++) {
            uint256 mark = _memoryMark();
            _assertBatchData(i);
            _releaseMemory(mark);
        }
        cheats.resumeGasMetering();
    }

    function test_growth_failedProofRevertsExpansionAndRetryGrowsOnce() public {
        _fill(1, RING - 1, false);
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();
        IRollup.BatchDataInput memory input = _input(RING, _root(RING));
        bytes memory header = _buildHeader(RING, _root(RING));
        _setBlobHash(_blobHash(RING));
        hevm.prank(bob);
        hevm.expectRevert("Invalid batch proof");
        rollup.commitBatchWithProof(input, header, hex"");
        assertEq(rollup.currentRingSize(), RING);
        assertEq(rollup.lastCommittedBatchIndex(), RING - 1);
        _assertBatchData(RING - 1);
        _setBlobHash(_blobHash(RING));
        hevm.prank(bob);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        assertEq(rollup.currentRingSize(), RING * 2);
        assertEq(_deadlineOf(RING), block.timestamp);
        _assertBatchData(RING - 1);
    }

    function test_commitBatch_revertsWhenEveryEntryIsStillNeeded() public {
        // Entries of the last finalized batch (genesis) and of batches 1..MAX_RING-1 are all still needed.
        _fill(1, MAX_RING - 1, false);

        IRollup.BatchDataInput memory input = _input(MAX_RING, _root(MAX_RING));
        _setBlobHash(_blobHash(MAX_RING));
        hevm.prank(alice);
        hevm.expectRevert("batch ring full");
        rollup.commitBatch(input);

        // Reverting batches releases nothing for good: they have to be committed again one by one,
        // with the blobs they were first committed with.
        _revertFrom(MAX_RING - 3);
        for (uint256 i = MAX_RING - 3; i < MAX_RING; i++) {
            _commitState(i, bytes32(uint256(0xa000) + i));
        }
        input = _input(MAX_RING, _root(MAX_RING));
        _setBlobHash(_blobHash(MAX_RING));
        hevm.prank(alice);
        hevm.expectRevert("batch ring full");
        rollup.commitBatch(input);

        // Finalizing one batch releases one entry.
        _finalize(1);
        _commit(MAX_RING);
    }

    function test_commitBatch_capacityFollowsTheLastFinalizedBatch() public {
        _commitAndFinalize(1, 5);
        uint256 last = 5 + MAX_RING - 1;
        _fill(6, last, false);

        // Every entry now describes a different batch: the last finalized one and MAX_RING - 1 unfinalized ones.
        _assertBatchData(5);
        _assertBatchData(6);
        _assertBatchData(last);

        IRollup.BatchDataInput memory input = _input(last + 1, _root(last + 1));
        _setBlobHash(_blobHash(last + 1));
        hevm.prank(alice);
        hevm.expectRevert("batch ring full");
        rollup.commitBatch(input);

        // The permissionless path is bound by the same capacity.
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();
        bytes memory header = _buildHeader(last + 1, _root(last + 1));
        hevm.prank(bob);
        hevm.expectRevert("batch ring full");
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
    }

    function test_commitBatchWithProof_fullRing_goesThroughOnceAnyoneFinalizesABatch() public {
        _fill(1, MAX_RING - 1, false);
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();

        IRollup.BatchDataInput memory input = _input(MAX_RING, _root(MAX_RING));
        bytes memory header = _buildHeader(MAX_RING, _root(MAX_RING));
        _setBlobHash(_blobHash(MAX_RING));
        hevm.prank(bob);
        hevm.expectRevert("batch ring full");
        rollup.commitBatchWithProof(input, header, hex"deadbeef");

        // finalizeBatch is open to anyone: once the window of the oldest batch has passed, the account
        // that commits with a proof can make room itself. bob is not a submitter.
        assertFalse(submitter.isActive(bob));
        assertFalse(rollup.batchInsideChallengeWindow(1));
        hevm.prank(bob);
        rollup.finalizeBatch(_headerOf(1));
        assertEq(rollup.lastFinalizedBatchIndex(), 1);

        _setBlobHash(_blobHash(MAX_RING));
        hevm.prank(bob);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        _track(MAX_RING, _root(MAX_RING));
    }

    /*//////////////////////////////////////////////////////////////
                                 Views
    //////////////////////////////////////////////////////////////*/

    function test_views_returnDataOfUnfinalizedAndLastFinalizedBatches() public {
        _commitAndFinalize(1, 2);
        _commit(3);
        _commit(4);

        _assertBatchData(2);
        _assertBatchData(3);
        _assertBatchData(4);
        assertFalse(rollup.batchInsideChallengeWindow(2));
        assertTrue(rollup.batchInsideChallengeWindow(3));
        assertTrue(rollup.batchInsideChallengeWindow(4));
    }

    function test_views_returnNothingForBatchesOlderThanTheLastFinalized() public {
        _commitAndFinalize(1, 3);

        // Like the data that used to be deleted when the next batch was finalized.
        _assertNoBatchData(1);
        _assertNoBatchData(2);
        assertEq(rollup.batchBlobVersionedHashes(1), bytes32(0));
        assertEq(rollup.batchBlobVersionedHashes(2), bytes32(0));
        _assertBatchData(3);
    }

    function test_views_afterOneLap_ignoreEntriesOfOtherBatches() public {
        _commitAndFinalize(1, RING + 2);
        _commit(RING + 3);

        // Not committed yet: its entry still holds the data of batch 4.
        _assertNoBatchData(RING + 4);
        assertEq(rollup.batchBlobVersionedHashes(RING + 4), bytes32(0));
        // Finalized long ago: its entry now holds the data of batch RING + 3.
        _assertNoBatchData(3);
        assertEq(rollup.batchBlobVersionedHashes(3), bytes32(0));

        _assertBatchData(RING + 2);
        _assertBatchData(RING + 3);
    }

    function test_views_returnOnlyTheBlobHashForRevertedBatches() public {
        _commitAndFinalize(1, 1);
        _commit(2);
        _commit(3);
        _revertFrom(2);

        _assertNoBatchData(2);
        _assertNoBatchData(3);
        assertEq(rollup.batchBlobVersionedHashes(2), _blobHash(2));
        assertEq(rollup.batchBlobVersionedHashes(3), _blobHash(3));
        assertEq(rollup.batchBlobVersionedHashes(4), bytes32(0));
        assertEq(rollup.highestRevertedBatchIndex(), 3);
    }

    /*//////////////////////////////////////////////////////////////
                        Revert and commit again
    //////////////////////////////////////////////////////////////*/

    function test_commitState_afterRevert_reusesTheStoredBlobHash() public {
        _commitAndFinalize(1, 1);
        _commit(2);
        _commit(3);
        _revertFrom(2);

        // A reverted batch must be committed again with the blob it was first committed with.
        IRollup.BatchDataInput memory input = _input(2, bytes32(uint256(0xbeef)));
        _setBlobHash(bytes32(uint256(0xdead)));
        hevm.prank(alice);
        hevm.expectRevert("commitBatch requires no stored blob hash");
        rollup.commitBatch(input);

        // `_track` checks that the batch hash covers the blob hash of the first commit.
        _commitState(2, bytes32(uint256(0xbeef)));
        _commitState(3, bytes32(uint256(0xcafe)));
        _assertBatchData(2);
        _assertBatchData(3);

        // Batch 4 has never been committed.
        input = _input(4, _root(4));
        _setBlobHash(bytes32(0));
        hevm.prank(alice);
        hevm.expectRevert("no stored blob hash for this batch");
        rollup.commitState(input);
        _commit(4);

        _finalize(2);
        _finalize(3);
        _finalize(4);
    }

    function test_commitState_afterOneLap_ignoresTheBlobHashOfAnOlderBatch() public {
        _commitAndFinalize(1, RING);
        _commit(RING + 1);
        _commit(RING + 2);
        _commit(RING + 3);
        _revertFrom(RING + 2);
        assertEq(rollup.highestRevertedBatchIndex(), RING + 3);

        _commitState(RING + 2, bytes32(uint256(0xbeef)));
        _commitState(RING + 3, bytes32(uint256(0xcafe)));

        // The entry of batch RING + 4 still holds the blob hash of batch 4.
        IRollup.BatchDataInput memory input = _input(RING + 4, _root(RING + 4));
        _setBlobHash(bytes32(0));
        hevm.prank(alice);
        hevm.expectRevert("no stored blob hash for this batch");
        rollup.commitState(input);
        _commit(RING + 4);

        for (uint256 i = RING + 1; i <= RING + 4; i++) {
            _finalize(i);
        }
    }

    /*//////////////////////////////////////////////////////////////
                    Challenge and permissionless commit
    //////////////////////////////////////////////////////////////*/

    function test_challengeState_afterOneLap_extendsOnlyTheOtherUnfinalizedBatches() public {
        _commitAndFinalize(1, RING);
        _commit(RING + 1);
        _commit(RING + 2);
        _commit(RING + 3);
        uint256[4] memory before;
        for (uint256 i = 0; i < 4; i++) {
            (, before[i], , ) = rollup.batchDataStore(RING + i);
        }

        hevm.deal(bob, CHALLENGE_DEPOSIT);
        bytes32 batchHash = rollup.committedBatches(RING + 2);
        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(uint64(RING + 2), batchHash);

        for (uint256 i = 0; i < 4; i++) {
            (, uint256 finalizeTimestamp, , ) = rollup.batchDataStore(RING + i);
            // The last finalized batch (RING) and the challenged batch (RING + 2) keep their time.
            assertEq(finalizeTimestamp, i == 1 || i == 3 ? before[i] + proofWindow : before[i]);
        }

        // The prover misses the proof window: the submitter recorded for the batch is slashed.
        hevm.warp(block.timestamp + proofWindow + 1);
        hevm.prank(alice);
        rollup.proveState(_headerOf(RING + 2), hex"deadbeef");
        assertEq(rollup.revertReqIndex(), RING + 2);
        assertEq(submitter.stakeOf(alice), 0);

        _revertFrom(RING + 2);
        assertEq(rollup.revertReqIndex(), 0);
        _assertBatchData(RING + 1);
        _assertNoBatchData(RING + 2);
        _assertNoBatchData(RING + 3);
    }

    function _checkChallengeWrites(uint256 last) internal {
        _fill(1, last, false);
        uint256 before = _deadlineOf(1);
        hevm.record();
        _challenge(2);
        (, bytes32[] memory writes) = hevm.accesses(address(rollup));
        // Four challenge slots, batchChallenged, inChallenge, cumulative delay and the target's deadline.
        assertEq(writes.length, 8);
        assertEq(_deadlineOf(1), before + proofWindow);
        assertEq(_deadlineOf(2), before);
        assertEq(_deadlineOf(last), before + proofWindow);
    }

    function test_challengeState_threeOutstanding() public {
        _checkChallengeWrites(3);
    }

    function test_challengeState_handlesAFullRing() public {
        _checkChallengeWrites(MAX_RING - 1);

        // The owner must roll back the newest suffix first, keeping every blob for recommit.
        hevm.prank(multisig);
        hevm.expectRevert("reverting must start from the ending");
        rollup.revertBatch(_headerOf(1), 128);
        uint256 last = MAX_RING - 1;
        while (last > 0) {
            uint256 first = last > 128 ? last - 127 : 1;
            _revertFrom(first);
            _assertNoBatchData(first);
            _assertNoBatchData(last);
            assertEq(rollup.batchBlobVersionedHashes(first), _blobHash(first));
            assertEq(rollup.batchBlobVersionedHashes(last), _blobHash(last));
            assertEq(rollup.highestRevertedBatchIndex(), MAX_RING - 1);
            last = first - 1;
        }
        assertFalse(rollup.inChallenge());
        assertEq(rollup.batchChallengeReward(bob), CHALLENGE_DEPOSIT);
        _commitState(1, _root(1));
        assertEq(_deadlineOf(1), block.timestamp + finalizationPeriodSeconds);
    }

    function test_challengeState_changedWindowsAndNegativeRelativeDeadlines() public {
        hevm.warp(10);
        _commit(1);
        _commit(2);
        uint256 before = block.timestamp + finalizationPeriodSeconds;
        _challenge(1);
        // The unchanged target deadline is earlier than the cumulative extension.
        uint256 entry = uint256(keccak256(abi.encode(uint256(1), BATCH_RING_SLOT)));
        int256 stored = int256(uint256(hevm.load(address(rollup), bytes32(entry + 1))));
        assertEq(stored, int256(before) - int256(proofWindow));
        assertEq(_deadlineOf(1), before);
        assertEq(_deadlineOf(2), before + proofWindow);

        hevm.warp(11);
        _commit(3); // Only the remaining 99 seconds, not another full extension.
        _cancelChallenge();
        assertEq(_deadlineOf(3), before + proofWindow);
        hevm.prank(multisig);
        rollup.updateProofWindow(37);
        _challenge(2);
        _mockVerifierForProof();
        hevm.prank(alice);
        rollup.proveState(_headerOf(2), hex"deadbeef");
        assertEq(_deadlineOf(1), before + 37);
        assertEq(_deadlineOf(2), before + proofWindow);
        assertEq(_deadlineOf(3), before + proofWindow + 37);

        hevm.warp(before + 36);
        assertTrue(rollup.batchInsideChallengeWindow(1));
        hevm.expectRevert("batch in challenge window");
        rollup.finalizeBatch(_headerOf(1));
        _finalize(1);
        _commit(4); // Even a new batch now has a negative relative deadline.
        assertEq(_deadlineOf(4), block.timestamp + finalizationPeriodSeconds);
        _challenge(3);
        assertEq(_deadlineOf(1), before + 37, "finalized ring parent is frozen");
        assertFalse(rollup.batchInsideChallengeWindow(1));
        assertEq(_deadlineOf(2), before + proofWindow + 37);
        assertEq(_deadlineOf(3), before + proofWindow + 37);
        assertEq(_deadlineOf(4), block.timestamp + finalizationPeriodSeconds + 37);
        _assertNoBatchData(5);
    }

    function test_challengeState_rejectsOutOfRangeWindow() public {
        _commit(1);
        hevm.prank(multisig);
        rollup.updateProofWindow(uint256(type(int256).max) + 1);
        hevm.deal(bob, CHALLENGE_DEPOSIT);
        hevm.prank(bob);
        hevm.expectRevert("SafeCast: value doesn't fit in an int256");
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(1, headerHashes[1]);
    }

    function test_challengeState_rejectsDelayThatCouldOverflowAnotherBatch() public {
        _commit(1);
        _commit(2);
        uint256 before = _deadlineOf(1);
        hevm.prank(multisig);
        rollup.updateProofWindow(uint256(type(int256).max));
        hevm.deal(bob, CHALLENGE_DEPOSIT);
        hevm.prank(bob);
        hevm.expectRevert("time overflow");
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(2, headerHashes[2]);
        assertFalse(rollup.inChallenge());
        assertEq(_deadlineOf(1), before);
        _finalize(1);
    }

    function test_challengeState_boundsTotalDelayNotJustOneWindow() public {
        _commit(1);
        _commit(2);
        uint256 before = _deadlineOf(1);
        _challenge(2);
        _cancelChallenge();
        hevm.prank(multisig);
        rollup.updateProofWindow(type(uint128).max - proofWindow);
        _challenge(2);
        _cancelChallenge();
        assertEq(_deadlineOf(1), before + type(uint128).max);
        assertEq(_deadlineOf(2), before);
        hevm.prank(multisig);
        rollup.updateProofWindow(1);
        hevm.deal(bob, CHALLENGE_DEPOSIT);
        hevm.prank(bob);
        hevm.expectRevert("time overflow");
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(2, headerHashes[2]);
        assertEq(_deadlineOf(1), before + type(uint128).max);
    }

    function test_commitBatch_boundsAbsoluteDeadline() public {
        hevm.prank(multisig);
        rollup.updateFinalizePeriodSeconds(type(uint128).max - block.timestamp);
        _commit(1);
        assertEq(_deadlineOf(1), type(uint128).max);
        hevm.warp(block.timestamp + 1);
        IRollup.BatchDataInput memory input = _input(2, _root(2));
        _setBlobHash(_blobHash(2));
        hevm.prank(alice);
        hevm.expectRevert("time overflow");
        rollup.commitBatch(input);
        assertEq(rollup.lastCommittedBatchIndex(), 1);
    }

    function test_commitBatchWithProof_afterOneLap_canBeFinalizedAtOnce() public {
        _commit(1);
        _challenge(1);
        _cancelChallenge();
        _finalize(1);
        _commitAndFinalize(2, RING);
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();

        uint256 index = RING + 1;
        IRollup.BatchDataInput memory input = _input(index, _root(index));
        bytes memory header = _buildHeader(index, _root(index));
        _setBlobHash(_blobHash(index));
        hevm.prank(bob);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        _track(index, _root(index));

        (uint256 originTimestamp, uint256 finalizeTimestamp, uint256 blockNumber, address batchSubmitter) = rollup
            .batchDataStore(index);
        assertEq(originTimestamp, block.timestamp);
        assertEq(finalizeTimestamp, block.timestamp);
        assertEq(blockNumber, index);
        assertEq(batchSubmitter, address(0));
        assertFalse(rollup.batchInsideChallengeWindow(index));

        rollup.finalizeBatch(_headerOf(index));
        assertEq(rollup.lastFinalizedBatchIndex(), index);
    }

    function test_commitBatchWithProof_afterOneLap_commitsARevertedBatchAgain() public {
        _commitAndFinalize(1, RING);
        _commit(RING + 1);
        _commit(RING + 2);
        _revertFrom(RING + 1);
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();

        // The blob versioned hash of the first commit is still stored, so the blob is not sent again.
        uint256 index = RING + 1;
        bytes32 postStateRoot = bytes32(uint256(0xbeef));
        IRollup.BatchDataInput memory input = _input(index, postStateRoot);
        bytes memory header = _buildHeader(index, postStateRoot);
        _setBlobHash(_blobHash(index));
        hevm.prank(bob);
        hevm.expectRevert("must not carry blob when using stored blob hash");
        rollup.commitBatchWithProof(input, header, hex"deadbeef");

        _setBlobHash(bytes32(0));
        hevm.prank(bob);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        // `_track` checks that the batch hash covers the blob hash of the first commit.
        _track(index, postStateRoot);
        assertEq(rollup.batchBlobVersionedHashes(index), _blobHash(index));
        (, uint256 finalizeTimestamp, , address batchSubmitter) = rollup.batchDataStore(index);
        assertEq(finalizeTimestamp, block.timestamp);
        assertEq(batchSubmitter, address(0));

        // The hash of the other reverted batch is still stored as well.
        _commitState(RING + 2, bytes32(uint256(0xcafe)));
        _finalize(RING + 1);
        _finalize(RING + 2);
    }

    function _enqueueAndReachDelayBoundary() internal {
        hevm.prank(multisig);
        rollup.updateRollupDelayPeriod(7 days);
        hevm.prank(address(l1CrossDomainMessenger));
        l1MessageQueueWithGasPriceOracle.appendCrossDomainMessage(alice, defaultGasLimit, hex"abcd");
        uint256 enqueued = l1MessageQueueWithGasPriceOracle.getFirstUnfinalizedMessageEnqueueTime();
        hevm.warp(enqueued + 7 days);
        _commit(1); // Strict inequality: still allowed at the boundary.
        _challenge(1);
        _cancelChallenge();
    }

    function test_commitBatch_overdueMessageRequiresInclusionEvenWithFreeRingSpace() public {
        _enqueueAndReachDelayBoundary();
        // The old message is already in a committed batch but has not been finalized.
        IRollup.BatchDataInput memory input = _input(2, _root(2));
        input.numL1Messages = 1;
        _setBlobHash(bytes32(0));
        hevm.prank(alice);
        rollup.commitBatch(input);
        bytes32 dataHash = keccak256(
            abi.encodePacked(uint64(2), uint16(1), l1MessageQueueWithGasPriceOracle.getCrossDomainMessage(0))
        );
        bytes memory parent = _createBatchHeaderV0ForProof(
            2, 1, 1, dataHash, _root(1), _root(2), WITHDRAWAL_ROOT, bytes32(0), headerHashes[1]
        );
        // A V1 parent requires a V1+ child. V1 adds the last block number to the common header.
        parent[0] = bytes1(input.version);
        parent = abi.encodePacked(parent, input.lastBlockNumber);
        assertEq(keccak256(parent), rollup.committedBatches(2));
        hevm.warp(block.timestamp + 1);
        input = _input(3, _root(3));
        input.parentBatchHeader = parent;
        input.prevStateRoot = _root(2);
        _setBlobHash(_blobHash(3));
        hevm.prank(alice);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatch(input);
        hevm.prank(bob);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatchWithProof(input, _buildHeader(3, _root(3)), hex"deadbeef");

        // A fresh message does not reset the oldest unfinalized message's timer.
        hevm.prank(address(l1CrossDomainMessenger));
        l1MessageQueueWithGasPriceOracle.appendCrossDomainMessage(bob, defaultGasLimit, hex"cdef");
        hevm.prank(alice);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatch(input);
        input.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitBatch(input);
        assertEq(rollup.lastCommittedBatchIndex(), 3);
    }

    function test_commitState_overdueMessageCannotChangeTheRevertedBatch() public {
        _enqueueAndReachDelayBoundary();
        _commit(2);
        _revertFrom(2);
        hevm.warp(block.timestamp + 1);
        IRollup.BatchDataInput memory input = _input(2, _root(2));
        input.numL1Messages = 1;
        _setBlobHash(bytes32(0));
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep L1 msg count");
        rollup.commitState(input);

        _commitState(2, _root(2));
        input = _input(3, _root(3));
        hevm.prank(alice);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatch(input);
    }

    function test_proveState_afterOneLap_slashesTheSubmitterOfTheChallengedBatch() public {
        // Every entry is first used by a batch from alice.
        _commitAndFinalize(1, RING);
        _registerAndStakeSubmitter(alice1);
        uint256 index = RING + 1;
        _commitAs(alice1, index, _root(index));
        (, , , address batchSubmitter) = rollup.batchDataStore(index);
        assertEq(batchSubmitter, alice1);

        hevm.deal(bob, CHALLENGE_DEPOSIT);
        bytes32 batchHash = rollup.committedBatches(index);
        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(uint64(index), batchHash);

        // Nobody proves the batch in time.
        hevm.warp(block.timestamp + proofWindow + 1);
        hevm.prank(alice);
        rollup.proveState(_headerOf(index), hex"deadbeef");

        assertEq(rollup.revertReqIndex(), index);
        assertEq(submitter.stakeOf(alice1), 0, "the submitter of the challenged batch is slashed");
        assertEq(submitter.stakeOf(alice), STAKING_VALUE, "the submitter that used the entry before is not");
        assertTrue(submitter.isActive(alice));
    }

    /*//////////////////////////////////////////////////////////////
                               initialize2
    //////////////////////////////////////////////////////////////*/

    function test_initialize2_leavesABatchInTheRingAlone() public {
        _commit(1);

        rollup.initialize2(bytes32(uint256(0xdead)));

        assertEq(rollup.committedStateRoots(1), _root(1));
        // The state root of a batch in the ring is stored when the batch is committed. Nothing is
        // written to the legacy mapping for it.
        bytes32 legacySlot = keccak256(abi.encode(uint256(1), LEGACY_COMMITTED_STATE_ROOTS_SLOT));
        assertEq(hevm.load(address(rollup), legacySlot), bytes32(0));
    }
}

/// @dev `initialize2` on a deployment whose last committed batch is kept in the legacy mappings.
contract RollupInitialize2Test is L1MessageBaseTest {
    function test_initialize2_setsTheStateRootBeforeTheGenesisBatchIsImported() public {
        rollup.initialize2(bytes32(uint256(7)));

        assertEq(rollup.committedStateRoots(0), bytes32(uint256(7)));
    }

    function test_initialize2_keepsTheStateRootOfTheGenesisBatch() public {
        bytes memory genesis = new bytes(249);
        assembly {
            mstore(add(genesis, add(0x20, 25)), 1) // dataHash
            mstore(add(genesis, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(genesis, add(0x20, 121)), 5) // postStateHash
        }
        hevm.prank(multisig);
        rollup.importGenesisBatch(genesis);

        // The order used by the deployment scripts.
        rollup.initialize2(bytes32(uint256(7)));

        assertEq(rollup.committedStateRoots(0), bytes32(uint256(5)));
    }
}

/// @dev A random sequence of commit, finalize, revert and commit again that crosses from the first lap
///      of the ring into the second. After every step the views must report what the per-index
///      bookkeeping used to report: batch data for the batches from the last finalized to the last
///      committed one, and the blob versioned hash of every batch that has been committed and is not
///      older than the last finalized one.
contract RollupBatchRingRandomWalkTest is RollupBatchRingBase {
    /// @dev The highest batch index committed so far. Reverts do not lower it.
    uint256 internal highestCommitted;
    uint256 internal seed = 20261201;

    function _rand(uint256 n) internal returns (uint256) {
        seed = uint256(keccak256(abi.encode(seed)));
        return seed % n;
    }

    function _commitNext(uint256 step) internal {
        uint256 next = rollup.lastCommittedBatchIndex() + 1;
        if (next <= highestCommitted) {
            _commitState(next, keccak256(abi.encode(next, step)));
        } else {
            _commit(next);
            highestCommitted = next;
        }
    }

    function _check(uint256 index) internal {
        if (index == 0) return; // the genesis batch has no submitter and no L2 block
        uint256 finalized = rollup.lastFinalizedBatchIndex();
        if (index >= finalized && index <= rollup.lastCommittedBatchIndex()) {
            _assertBatchData(index);
        } else {
            _assertNoBatchData(index);
            assertEq(
                rollup.batchBlobVersionedHashes(index),
                index >= finalized && index <= highestCommitted ? _blobHash(index) : bytes32(0),
                "batchBlobVersionedHashes"
            );
        }
    }

    function test_randomWalk_viewsMatchPerIndexBookkeeping() public {
        // Start just before wraparound so the walk exercises both laps.
        _commitAndFinalize(1, RING - 20);
        highestCommitted = RING - 20;

        for (uint256 step = 0; step < 520; step++) {
            uint256 memoryMark = _memoryMark();
            uint256 committed = rollup.lastCommittedBatchIndex();
            uint256 finalized = rollup.lastFinalizedBatchIndex();
            uint256 action = _rand(100);
            if (action < 8 && committed > finalized) {
                uint256 count = 1 + _rand(4);
                if (count > committed - finalized) count = committed - finalized;
                _revertFrom(committed - count + 1);
            } else if (committed == finalized || (action < 56 && committed - finalized < 40)) {
                _commitNext(step);
            } else {
                _finalize(finalized + 1);
            }

            // Every view call costs test gas, so each step checks the batches at the two ends of the
            // committed range plus one more batch, which rotates over the remaining interesting ones.
            committed = rollup.lastCommittedBatchIndex();
            finalized = rollup.lastFinalizedBatchIndex();
            _check(finalized - 1);
            _check(committed);
            _check(committed + 1);
            if (step % 6 == 0) _check(finalized);
            if (step % 6 == 1) _check(highestCommitted);
            if (step % 6 == 2) _check(highestCommitted + 1);
            // Batches that share a ring entry with a batch checked above.
            if (step % 6 == 3) _check(finalized - 1 + RING);
            if (step % 6 == 4 && committed > RING) _check(committed - RING);
            if (step % 6 == 5 && committed + 1 > RING) _check(committed + 1 - RING);
            _releaseMemory(memoryMark);
        }

        assertGt(rollup.lastFinalizedBatchIndex(), RING + 100, "the walk must go well into the second lap");
        assertGt(rollup.highestRevertedBatchIndex(), RING + 100, "the walk must revert batches on the second lap");
    }
}

/// @dev An existing deployment keeps the per-batch data of its committed batches in the legacy mappings.
///      `initialize5` moves every later batch to the ring.
contract RollupBatchRingCutoverTest is RollupBatchRingBase {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }

    function _upgradeAndCall(bytes memory initializer) internal {
        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            initializer
        );
    }

    function _startRing() internal {
        _upgradeAndCall(abi.encodeCall(Rollup.initialize5, ()));
    }

    /*//////////////////////////////////////////////////////////////
                               initialize5
    //////////////////////////////////////////////////////////////*/

    function test_initialize5_startsTheRingAfterTheLastCommittedBatch() public {
        _commitAndFinalize(1, 1);
        _commit(2);
        _commit(3);

        hevm.expectEmit(true, false, false, true);
        emit IRollup.BatchRingStarted(4);
        _startRing();

        assertEq(rollup.batchRingStartIndex(), 4);
        assertEq(rollup.lastCommittedBatchIndex(), 3);
        assertEq(rollup.lastFinalizedBatchIndex(), 1);
        _assertBatchData(1);
        _assertBatchData(2);
        _assertBatchData(3);
    }

    function test_initialize5_revertsUnlessCalledThroughTheProxyAdmin() public {
        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        proxyAdmin.upgrade(ITransparentUpgradeableProxy(payable(address(rollup))), address(nextImplementation));

        hevm.prank(alice);
        hevm.expectRevert("only proxy admin");
        rollup.initialize5();

        hevm.prank(multisig);
        hevm.expectRevert("only proxy admin");
        rollup.initialize5();

        assertEq(rollup.batchRingStartIndex(), 0);
    }

    function test_initialize5_revertsWhenTheRingIsAlreadyStarted() public {
        // A new deployment starts the ring in `initialize`.
        hevm.store(address(rollup), bytes32(BATCH_RING_STATE_SLOT), bytes32(uint256(1)));

        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        hevm.expectRevert("batch ring already started");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize5, ())
        );
    }

    function test_initialize5_revertsBeforeTheSubmitterCutover() public {
        // A deployment that has not run initialize4 still has the legacy staking contract in this slot,
        // which does not answer the Submitter interface. Running initialize5 first would make
        // initialize4 impossible.
        uint256 submitterContractSlot = 151;
        hevm.store(address(rollup), bytes32(submitterContractSlot), bytes32(uint256(uint160(address(emptyContract)))));

        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        hevm.expectRevert("submitter cutover required");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize5, ())
        );
    }

    function test_initialize5_revertsWhileARevertedBatchAwaitsRecommit() public {
        _commit(1);
        _commit(2);
        _revertFrom(2);

        // Batch 2 would move to the ring, but its blob hash is in the legacy mapping.
        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        hevm.expectRevert("reverted batch awaits recommit");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize5, ())
        );

        _commitState(2, bytes32(uint256(0xbeef)));
        _startRing();
        assertEq(rollup.batchRingStartIndex(), 3);

        // The revert before the ring was started has left highestRevertedBatchIndex at 2.
        assertEq(rollup.highestRevertedBatchIndex(), 2);
        assertEq(rollup.batchBlobVersionedHashes(3), bytes32(0));
        _commit(3);
        for (uint256 i = 1; i <= 3; i++) {
            _assertBatchData(i);
            _finalize(i);
        }
    }

    function test_initialize5_firstRingWriteGrowsOnlyWhenNeeded() public {
        _fill(1, RING - 2, false);
        _startRing();
        _commit(RING - 1);
        assertEq(rollup.currentRingSize(), RING);
        _commit(RING);
        assertEq(rollup.currentRingSize(), 2 * RING);
        _assertBatchData(RING - 2);
        _assertBatchData(RING - 1);
        _assertBatchData(RING);
    }

    function test_initialize5_revertsWhileTooManyBatchesAwaitFinalization() public {
        _fill(1, MAX_RING - 1, false);

        // With MAX_RING - 1 unfinalized batches the first batch in the ring could not be committed:
        // starting the ring would stop every commit until a batch is finalized.
        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        hevm.expectRevert("too many unfinalized batches");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize5, ())
        );
        assertEq(rollup.batchRingStartIndex(), 0);

        // One finalized batch makes room for it.
        _finalize(1);
        _startRing();
        assertEq(rollup.batchRingStartIndex(), MAX_RING);
        assertEq(rollup.currentRingSize(), RING);
        _commit(MAX_RING);
        assertEq(rollup.currentRingSize(), MAX_RING);
        _assertBatchData(MAX_RING);
    }

    function test_initialize5_runsOnce() public {
        _startRing();

        Rollup nextImplementation = new Rollup(layer2ChainID);
        hevm.prank(multisig);
        hevm.expectRevert("Initializable: contract is already initialized");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize5, ())
        );
    }

    /*//////////////////////////////////////////////////////////////
                    Batches on both sides of the cutover
    //////////////////////////////////////////////////////////////*/

    function test_cutover_batchesCommittedBeforeItAreFinalizedAsBefore() public {
        _commit(1);
        _commit(2);
        _commit(3);
        _startRing();
        // The parent of the first batch in the ring is in the legacy mappings.
        _commit(4);
        _commit(5);
        for (uint256 i = 1; i <= 5; i++) {
            _assertBatchData(i);
        }

        _finalize(1);
        _finalize(2);
        hevm.warp(block.timestamp + finalizationPeriodSeconds);

        // Finalizing batch 3 and 4 deletes the legacy data of batch 2 and 3.
        (, uint256 cleared) = _slotChanges(
            address(this),
            abi.encodeWithSignature("finalizeBatch(bytes)", _headerOf(3))
        );
        assertEq(cleared, 6);
        _assertNoBatchData(2);
        (, cleared) = _slotChanges(address(this), abi.encodeWithSignature("finalizeBatch(bytes)", _headerOf(4)));
        assertEq(cleared, 6);
        _assertNoBatchData(3);
        // Batch 4 is in the ring.
        (, cleared) = _slotChanges(address(this), abi.encodeWithSignature("finalizeBatch(bytes)", _headerOf(5)));
        assertEq(cleared, 0);
        _assertNoBatchData(4);
        _assertBatchData(5);
        assertEq(rollup.lastFinalizedBatchIndex(), 5);
    }

    function test_cutover_revertAcrossItAndCommitAgain() public {
        _commit(1);
        _commit(2);
        _commit(3);
        // Batch 3 predates recommit metadata. Only its height and blob hash are available.
        bytes32 dataBase = keccak256(abi.encode(uint256(3), BATCH_DATA_STORE_SLOT));
        hevm.store(address(rollup), bytes32(uint256(dataBase) + 2), bytes32(uint256(3)));
        _startRing();
        _commit(4);
        _commit(5);

        _revertFrom(3);
        assertEq(rollup.highestRevertedBatchIndex(), 5);
        for (uint256 i = 3; i <= 5; i++) {
            assertEq(rollup.batchBlobVersionedHashes(i), _blobHash(i));
            assertFalse(rollup.batchExist(i));
        }
        // Batch 3 is in the legacy mappings, which behave as they did before the ring: the data of a
        // reverted batch is reported until the batch is committed again. Batch 4 and 5 are in the ring.
        (uint256 originTimestamp, , uint256 blockNumber, address batchSubmitter) = rollup.batchDataStore(3);
        assertGt(originTimestamp, 0);
        assertEq(blockNumber, 3);
        assertEq(batchSubmitter, alice);
        assertEq(rollup.committedStateRoots(3), _root(3));
        _assertNoBatchData(4);
        _assertNoBatchData(5);

        // Batch 3 goes back to the legacy mappings, batch 4 and 5 to the ring.
        _commitState(3, bytes32(uint256(0xa3)));
        // Hidden ring data still binds the recommit to the original block range.
        IRollup.BatchDataInput memory changed = _input(4, bytes32(uint256(0xa4)));
        changed.lastBlockNumber = 5;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitState(changed);
        _commitState(4, bytes32(uint256(0xa4)));
        _commitState(5, bytes32(uint256(0xa5)));
        _commit(6);
        for (uint256 i = 1; i <= 6; i++) {
            _assertBatchData(i);
            _finalize(i);
        }
    }

    function test_cutover_challengeExtendsBatchesOnBothSides() public {
        _commit(1);
        _commit(2);
        _startRing();
        _commit(3);
        _commit(4);
        uint256[5] memory before;
        for (uint256 i = 1; i <= 4; i++) {
            (, before[i], , ) = rollup.batchDataStore(i);
        }

        hevm.deal(bob, CHALLENGE_DEPOSIT);
        bytes32 batchHash = rollup.committedBatches(3);
        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(3, batchHash);

        for (uint256 i = 1; i <= 4; i++) {
            (, uint256 finalizeTimestamp, , ) = rollup.batchDataStore(i);
            assertEq(finalizeTimestamp, i == 3 ? before[i] : before[i] + proofWindow);
        }
    }

    function test_cutover_firstBatchInTheRingCommittedWithProof() public {
        // Late enough for a missing commit time (zero) to look older than the delay period.
        hevm.warp(block.timestamp + 10 * 3600);
        _commit(1);
        _commit(2);
        _startRing();
        hevm.store(address(rollup), bytes32(ROLLUP_DELAY_PERIOD_SLOT), bytes32(uint256(3600)));
        _mockVerifierForProof();

        // The permissionless commit is allowed once the last committed batch is old enough. That
        // batch is in the legacy mappings.
        uint256 index = 3;
        IRollup.BatchDataInput memory input = _input(index, _root(index));
        bytes memory header = _buildHeader(index, _root(index));
        _setBlobHash(_blobHash(index));
        hevm.prank(bob);
        hevm.expectRevert("invalid timing");
        rollup.commitBatchWithProof(input, header, hex"deadbeef");

        hevm.warp(block.timestamp + 3601);
        _setBlobHash(_blobHash(index));
        hevm.prank(bob);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        _track(index, _root(index));
        (, uint256 finalizeTimestamp, , address batchSubmitter) = rollup.batchDataStore(index);
        assertEq(finalizeTimestamp, block.timestamp);
        assertEq(batchSubmitter, address(0));

        for (uint256 i = 1; i <= 3; i++) {
            _finalize(i);
        }
    }

    function test_cutover_rollbackFreezesNegativeLegacyDeadline() public {
        hevm.warp(10);
        _commit(1);
        _commit(2);
        _startRing();
        _commit(3);
        uint256 before = _deadlineOf(2);
        assertLt(before, proofWindow);
        _challenge(2); // Stored target deadline is now negative.
        _revertFrom(2);
        assertEq(_deadlineOf(2), before);
        _challenge(1);
        assertEq(_deadlineOf(2), before);
        hevm.warp(before);
        assertFalse(rollup.batchInsideChallengeWindow(2));
        _assertNoBatchData(3);
    }

    function test_cutover_revertedLegacyDeadlineFreezesUntilRecommit() public {
        _commit(1);
        _commit(2);
        _commit(3);
        uint256 before = _deadlineOf(1);
        _startRing();
        _commit(4);
        _challenge(4);
        _revertFrom(3);
        assertEq(_deadlineOf(1), before + proofWindow);
        assertEq(_deadlineOf(3), before + proofWindow);
        _assertNoBatchData(4);
        _challenge(2);
        assertEq(_deadlineOf(1), before + 2 * proofWindow);
        assertEq(_deadlineOf(2), before + proofWindow);
        assertEq(_deadlineOf(3), before + proofWindow, "legacy rollback frozen");
        assertFalse(rollup.batchExist(3));
        _assertNoBatchData(4);
        _cancelChallenge();
        hevm.warp(before + proofWindow);
        assertFalse(rollup.batchInsideChallengeWindow(3));
        _commitState(3, _root(3));
        _commitState(4, _root(4));
        uint256 fresh = block.timestamp + finalizationPeriodSeconds;
        assertEq(_deadlineOf(3), fresh);
        assertEq(_deadlineOf(4), fresh);
        _finalize(1);
        _commit(5);
        _challenge(5);
        assertEq(_deadlineOf(1), before + 2 * proofWindow, "finalized legacy parent frozen");
        assertEq(_deadlineOf(3), fresh + proofWindow);
        assertEq(_deadlineOf(4), fresh + proofWindow);
        _assertNoBatchData(0);
    }

    function test_cutover_whileABatchIsChallenged() public {
        _commit(1);
        _commit(2);
        uint256 before = _deadlineOf(1);
        _challenge(1);
        // Simulate the pre-upgrade eager layout: absolute deadlines, zero appended delay.
        uint256 legacyDataSlot = 162;
        uint256 target = uint256(keccak256(abi.encode(uint256(1), legacyDataSlot)));
        uint256 other = uint256(keccak256(abi.encode(uint256(2), legacyDataSlot)));
        hevm.store(address(rollup), bytes32(target + 1), bytes32(before));
        hevm.store(address(rollup), bytes32(other + 1), bytes32(before + proofWindow));
        hevm.store(address(rollup), bytes32(BATCH_RING_SLOT + 1), bytes32(0));
        _startRing();
        assertEq(_deadlineOf(1), before);
        assertEq(_deadlineOf(2), before + proofWindow);
        assertTrue(rollup.inChallenge());

        // A batch committed during the challenge cannot be finalized before the challenge ends.
        _commit(3);
        (uint256 originTimestamp, uint256 finalizeTimestamp, , ) = rollup.batchDataStore(3);
        assertEq(finalizeTimestamp, originTimestamp + finalizationPeriodSeconds + proofWindow);

        // The challenged batch is still in the legacy mappings and can be defended.
        _mockVerifierForProof();
        hevm.prank(alice);
        rollup.proveState(_headerOf(1), hex"deadbeef");
        assertFalse(rollup.inChallenge());
        assertEq(rollup.revertReqIndex(), 0);

        for (uint256 i = 1; i <= 3; i++) {
            _finalize(i);
        }
    }

    function test_cutover_whileARevertRequestIsPending() public {
        _commit(1);
        _commit(2);
        hevm.deal(bob, CHALLENGE_DEPOSIT);
        bytes32 batchHash = rollup.committedBatches(1);
        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(1, batchHash);

        // Nobody proves batch 1 in time: the challenger wins and the batch has to be reverted.
        hevm.warp(block.timestamp + proofWindow + 1);
        hevm.prank(alice);
        rollup.proveState(_headerOf(1), hex"deadbeef");
        assertEq(rollup.revertReqIndex(), 1);

        _startRing();
        assertEq(rollup.batchRingStartIndex(), 3);
        assertEq(rollup.revertReqIndex(), 1);

        _revertFrom(1);
        assertEq(rollup.revertReqIndex(), 0);
        assertEq(rollup.highestRevertedBatchIndex(), 2);

        // The timeout slashed and removed the submitter.
        _registerAndStakeSubmitter(alice);

        // Batch 1 and 2 go back to the legacy mappings, batch 3 is the first one in the ring.
        _commitState(1, bytes32(uint256(0xa1)));
        _commitState(2, bytes32(uint256(0xa2)));
        _commit(3);
        for (uint256 i = 1; i <= 3; i++) {
            _assertBatchData(i);
            _finalize(i);
        }
    }

    /*//////////////////////////////////////////////////////////////
                    Upgraded without starting the ring
    //////////////////////////////////////////////////////////////*/

    function test_withoutTheRing_perBatchDataIsCreatedAndDeletedAsBefore() public {
        _upgradeAndCall(new bytes(0));
        _commitAndFinalize(1, 2);

        _setBlobHash(_blobHash(3));
        (uint256 created, uint256 cleared) = _slotChanges(
            alice,
            abi.encodeCall(IRollup.commitBatch, (_input(3, _root(3))))
        );
        _track(3, _root(3));
        assertEq(created, 7);
        assertEq(cleared, 0);

        hevm.warp(block.timestamp + finalizationPeriodSeconds);
        (created, cleared) = _slotChanges(address(this), abi.encodeWithSignature("finalizeBatch(bytes)", _headerOf(3)));
        assertEq(created, 1);
        assertEq(cleared, 6);
        _assertNoBatchData(2);
        _assertBatchData(3);
        assertEq(rollup.batchRingStartIndex(), 0);
    }
}
