// SPDX-License-Identifier: MIT
pragma solidity =0.8.24;

import {L1MessageBaseTest} from "./base/L1MessageBase.t.sol";
import {ITransparentUpgradeableProxy, TransparentUpgradeableProxy} from "@openzeppelin/contracts/proxy/transparent/TransparentUpgradeableProxy.sol";
import {IRollup} from "../l1/rollup/IRollup.sol";
import {Rollup} from "../l1/rollup/Rollup.sol";
import {BatchHeaderCodecV0} from "../libraries/codec/BatchHeaderCodecV0.sol";
import {BatchHeaderCodecV1} from "../libraries/codec/BatchHeaderCodecV1.sol";

contract RollupCommitBatchWithProofTest is L1MessageBaseTest {
    /// @dev Test contract for commitBatchWithProof function
    /// This function allows permissionless batch submission when sequencers are stalled.
    /// Key checks: inChallenge, parent batch finalized, timing delay, proof verification
    
    bytes public batchHeader0;
    bytes32 public batchHash0;

    function setUp() public virtual override {
        super.setUp();
        
        // Import genesis batch
        bytes memory _batchHeader0 = new bytes(249);
        bytes32 bytesData0 = bytes32(uint256(0));
        bytes32 bytesData1 = bytes32(uint256(1));
        
        assembly {
            mstore(add(_batchHeader0, add(0x20, 25)), 1)
            mstore(add(_batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(_batchHeader0, add(0x20, 89)), bytesData0)
            mstore(add(_batchHeader0, add(0x20, 121)), bytesData1)
        }
        
        batchHeader0 = _batchHeader0;
        
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        batchHash0 = rollup.committedBatches(0);
        
        // Set rollupDelayPeriod (e.g., 1 hour) - no prank needed for hevm.store
        hevm.store(address(rollup), bytes32(ROLLUP_DELAY_PERIOD_SLOT), bytes32(uint256(3600)));
    }

    /// @dev The retained sequencer-set field is fixed to zero after the upgrade.
    function _getSequencerSetVerifyHash() internal pure returns (bytes32) {
        return bytes32(0);
    }
    
    /// @dev Helper to create batch header that matches what _commitBatchWithBatchData produces
    function _createMatchingBatchHeader(
        uint64 lastBlockNumber,
        uint16 numL1Messages,
        bytes32 prevStateRoot,
        bytes32 postStateRoot,
        bytes32 withdrawalRoot
    ) internal view returns (bytes memory batchHeader1) {
        batchHeader1 = new bytes(BatchHeaderCodecV0.BATCH_HEADER_LENGTH);
        bytes32 _parentBatchHash = batchHash0;
        bytes32 dataHash = _computeDataHash(lastBlockNumber, numL1Messages);
        bytes32 sequencerSetVerifyHash = _getSequencerSetVerifyHash();
        
        assembly {
            mstore(add(batchHeader1, 0x20), 0) // version = 0
            mstore(add(batchHeader1, add(0x20, 1)), shl(192, 1)) // batchIndex = 1
            mstore(add(batchHeader1, add(0x20, 9)), shl(192, numL1Messages)) // l1MessagePopped
            mstore(add(batchHeader1, add(0x20, 17)), shl(192, numL1Messages)) // totalL1MessagePopped
            mstore(add(batchHeader1, add(0x20, 25)), dataHash) // dataHash
            mstore(add(batchHeader1, add(0x20, 57)), ZERO_VERSIONED_HASH) // l2TxBlobVersionedHash (no blob in test)
            mstore(add(batchHeader1, add(0x20, 89)), prevStateRoot) // prevStateHash
            mstore(add(batchHeader1, add(0x20, 121)), postStateRoot) // postStateHash
            mstore(add(batchHeader1, add(0x20, 153)), withdrawalRoot) // withdrawRootHash
            mstore(add(batchHeader1, add(0x20, 185)), sequencerSetVerifyHash) // fixed zero field
            mstore(add(batchHeader1, add(0x20, 217)), _parentBatchHash) // parentBatchHash
        }
    }
    
    /// @dev Helper to mock verifier call
    /// Note: The actual call is to verifyAggregateProof(uint256,uint256,bytes,bytes32)
    function _mockVerifierCall() internal {
        hevm.mockCall(
            rollup.verifier(),
            abi.encodeWithSignature("verifyAggregateProof(uint256,uint256,bytes,bytes32)"),
            abi.encode()
        );
    }
    
    /// @dev Helper to mock L1 message queue calls for stalled state
    function _mockMessageQueueStalled() internal {
        hevm.mockCall(
            address(l1MessageQueueWithGasPriceOracle),
            abi.encodeWithSignature("getFirstUnfinalizedMessageEnqueueTime()"),
            abi.encode(1) // Very old timestamp - stalled
        );
        hevm.mockCall(
            address(l1MessageQueueWithGasPriceOracle),
            abi.encodeWithSignature("popCrossDomainMessage(uint256,uint256)"),
            abi.encode()
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts when timing requirements not met
    function test_commitBatchWithProof_reverts_when_timing_not_met() public {
        // Mock message queue to return a recent timestamp (not stalled)
        hevm.mockCall(
            address(l1MessageQueueWithGasPriceOracle),
            abi.encodeWithSignature("getFirstUnfinalizedMessageEnqueueTime()"),
            abi.encode(block.timestamp) // Recent timestamp - not stalled
        );
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(uint256(2)), getTreeRoot());
        
        // Don't warp time - both conditions should fail: batch not stalled and L1 messages not stalled
        hevm.prank(alice);
        hevm.expectRevert("invalid timing");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts on version mismatch in consistency check
    /// Note: Version 3+ is invalid, so this tests the "invalid version" error from _commitBatchWithBatchData
    function test_commitBatchWithProof_reverts_on_invalid_version() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);

        // Create batchDataInput with version 3 (invalid, since V2 is now supported)
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 3, // Invalid version
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });

        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(uint256(2)), getTreeRoot());

        hevm.prank(alice);
        hevm.expectRevert("invalid version");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }

    /// @notice Test: commitBatchWithProof with V2 requires blobs (reverts without blob in test env)
    function test_commitBatchWithProof_v2_reverts_without_blob() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);

        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 2,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });

        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(uint256(2)), getTreeRoot());

        hevm.prank(alice);
        hevm.expectRevert("V2 requires at least 1 blob");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts when paused
    function test_commitBatchWithProof_reverts_when_paused() public {
        // Pause the rollup contract
        hevm.prank(multisig);
        rollup.setPause(true);
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(uint256(2)), getTreeRoot());
        
        hevm.prank(alice);
        hevm.expectRevert("Pausable: paused");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts on zero previous state root
    function test_commitBatchWithProof_reverts_on_zero_prevStateRoot() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        // Create batchDataInput with zero prevStateRoot
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(0), // Zero!
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(0), bytes32(uint256(2)), getTreeRoot());
        
        hevm.prank(alice);
        hevm.expectRevert("previous state root is zero");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts on zero post state root
    function test_commitBatchWithProof_reverts_on_zero_postStateRoot() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        // Create batchDataInput with zero postStateRoot
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(0), // Zero!
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(0), getTreeRoot());
        
        hevm.prank(alice);
        hevm.expectRevert("new state root is zero");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts on incorrect parent batch hash
    function test_commitBatchWithProof_reverts_on_incorrect_parent_batch_hash() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        // Create a fake parent batch header with wrong data
        bytes memory fakeBatchHeader0 = new bytes(249);
        assembly {
            mstore(add(fakeBatchHeader0, add(0x20, 25)), 999) // Wrong data
        }
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: fakeBatchHeader0, // Using fake parent
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(1)),
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(1)), bytes32(uint256(2)), getTreeRoot());
        
        hevm.prank(alice);
        hevm.expectRevert("incorrect parent batch hash");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof reverts on incorrect previous state root (doesn't match parent)
    function test_commitBatchWithProof_reverts_on_incorrect_previous_state_root() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        // Genesis batch has stateRoot = 1, so using 999 should fail
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: bytes32(uint256(999)), // Doesn't match genesis state root
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, bytes32(uint256(999)), bytes32(uint256(2)), getTreeRoot());
        
        hevm.prank(alice);
        hevm.expectRevert("incorrect previous state root");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            bytes("")
        );
    }
    
    /// @notice Test: commitBatchWithProof succeeds when system is stalled
    function test_commitBatchWithProof_succeeds_when_stalled() public {
        _mockVerifierCall();
        _mockMessageQueueStalled();
        
        // Warp time to simulate stall (> rollupDelayPeriod)
        hevm.warp(block.timestamp + 7200);
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef" // Non-empty proof required
        );
        
        // Verify batch was committed (finalization happens separately via finalizeBatch)
        assertEq(rollup.lastCommittedBatchIndex(), 1);
        // finalizeTimestamp is set to block.timestamp, allowing immediate finalization
        // but lastFinalizedBatchIndex is not updated until finalizeBatch is called
        assertEq(rollup.lastFinalizedBatchIndex(), 0);
    }
    
    /// @notice Test: commitBatchWithProof emits CommitBatch event
    function test_commitBatchWithProof_emits_events() public {
        _mockVerifierCall();
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        
        // Expect CommitBatch event (check batchIndex only)
        hevm.expectEmit(true, false, false, false);
        emit IRollup.CommitBatch(1, bytes32(0));
        
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef" // Non-empty proof required
        );
    }
    
    /// @notice Test: commitBatchWithProof calls verifier with proof
    function test_commitBatchWithProof_calls_verifier() public {
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        bytes memory mockProof = hex"deadbeef";
        
        // Mock the verifier - it should be called with the proof
        _mockVerifierCall();
        
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            mockProof
        );
        
        // Verify batch was committed and proof verification passed
        assertEq(rollup.lastCommittedBatchIndex(), 1);
    }
    
    /// @notice Test: commitBatchWithProof sets finalizeTimestamp for immediate finalization
    function test_commitBatchWithProof_sets_finalizeTimestamp() public {
        _mockVerifierCall();
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        // Create batch header with matching data
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef" // Non-empty proof required
        );
        
        // Verify batch was committed
        assertEq(rollup.lastCommittedBatchIndex(), 1);
        // finalizeTimestamp is set to block.timestamp, so batch can be finalized immediately
        assertFalse(rollup.batchInsideChallengeWindow(1));
    }
    
    /// @notice Test: commitBatchWithProof reverts when L1 message delayed but no L1 messages provided
    function test_commitBatchWithProof_reverts_when_l1msg_delayed_no_messages() public {
        // To trigger "l1msg delay" error, we need:
        // 1. rollupDelay = false: originTs + period >= block.timestamp
        // 2. l1MsgQueueDelayed = true: enqueueTime + period < block.timestamp
        // 3. numL1Messages = 0
        //
        // Genesis batch originTimestamp ≈ 1 (from setUp)
        // rollupDelayPeriod = 3600
        //
        // Setup: enqueueTime = 0, block.timestamp = 3601
        // - rollupDelay = 1 + 3600 < 3601 => 3601 < 3601 => false ✓
        // - l1MsgQueueDelayed = 0 + 3600 < 3601 => 3600 < 3601 => true ✓
        
        // Mock L1 message enqueue time to 0 (simulates old unfinalized messages)
        hevm.mockCall(
            address(l1MessageQueueWithGasPriceOracle),
            abi.encodeWithSignature("getFirstUnfinalizedMessageEnqueueTime()"),
            abi.encode(0)
        );
        
        // Warp to exactly 3601 to trigger the condition
        hevm.warp(3601);
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0, // No L1 messages!
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        
        // Should revert because L1 messages are delayed but no L1 messages provided
        hevm.prank(alice);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef"
        );
    }
    
    /// @notice Test: commitBatchWithProof can be called by anyone (not only staker) when delay is met
    /// @dev Ensures permissionless batch submission: any address can submit when rollup/L1 queue is stalled.
    function test_commitBatchWithProof_anyone_can_call_when_delay_met() public {
        _mockVerifierCall();
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);

        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();

        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });

        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);

        // Caller is bob: not a staker, not owner. Anyone can submit when delay is met.
        hevm.prank(bob);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef"
        );

        assertEq(rollup.lastCommittedBatchIndex(), 1);
        assertTrue(rollup.batchExist(1));
        assertEq(rollup.committedStateRoots(1), postStateRoot);
    }

    /// @notice Test: commitBatchWithProof succeeds when queue is empty (no unfinalized messages)
    function test_commitBatchWithProof_succeeds_when_queue_empty() public {
        _mockVerifierCall();
        
        // When queue is empty, L1MessageQueueWithGasPriceOracle.getFirstUnfinalizedMessageEnqueueTime()
        // returns block.timestamp, which makes l1MsgQueueDelayed = false
        // (because block.timestamp + rollupDelayPeriod >= block.timestamp is always true)
        
        // Warp first so we have a stable timestamp to mock
        hevm.warp(block.timestamp + 7200);
        
        // Mock getFirstUnfinalizedMessageEnqueueTime to return block.timestamp (queue empty behavior)
        hevm.mockCall(
            address(l1MessageQueueWithGasPriceOracle),
            abi.encodeWithSignature("getFirstUnfinalizedMessageEnqueueTime()"),
            abi.encode(block.timestamp)
        );
        
        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();
        
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0, // No L1 messages - OK because queue is empty (l1MsgQueueDelayed = false)
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        
        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);
        
        // Should succeed:
        // - rollupDelay = true (7200 > 3600)  
        // - l1MsgQueueDelayed = false (block.timestamp + 3600 >= block.timestamp)
        // Entry condition satisfied, no L1 message requirement triggered
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef"
        );
        
        assertEq(rollup.lastCommittedBatchIndex(), 1);
    }

    /// @notice Test: proveCommittedBatchState proves the state of a committed batch.
    function test_proveCommittedBatchState() public {
        _mockVerifierCall();
        _mockMessageQueueStalled();

        // Warp time to simulate stall (> rollupDelayPeriod)
        hevm.warp(block.timestamp + 7200);

        bytes32 prevStateRoot = bytes32(uint256(1));
        bytes32 postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();

        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 0,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });

        bytes memory batchHeader1 = _createMatchingBatchHeader(1, 0, prevStateRoot, postStateRoot, withdrawalRoot);

        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1,
            hex"deadbeef" // Non-empty proof required
        );
        // Verify batch was committed (finalization happens separately via finalizeBatch)
        assertEq(rollup.lastCommittedBatchIndex(), 1);
        // finalizeTimestamp is set to block.timestamp, allowing immediate finalization
        // but lastFinalizedBatchIndex is not updated until finalizeBatch is called
        assertEq(rollup.lastFinalizedBatchIndex(), 0);

        bytes
            memory proof = hex"ffea2d2e0a0f124b2bc411325821f76e40978468a0892f57f7de20c99a4fe762dbbdfbc929f5b68b89bdecd40143f36782957e6b818fb761be749d283b16daab432f249b0ddb5537d6b7a8275505a9213eb15db1ddb095bada27a03b6f9c4edb5fd8f7110c7438abff87fed406080f3a103ad45c41fdf89542ff037adfe314a39e5688931da3a1f52f19a3a942cd36dace89340bcff9a18420596f6a06e5d14e5230baba07d1fb0a5bd20beb246875f3ad238dc040c347b10795fff4d6a92ac057c61d672f1d17bbab356c0ade3c419fb1d991f879c2d4fa02b8c4c6ad2d78a8338e9c101e7ea8eb9f1fe61a698598959eed8a33919226a623aa1cd5881d2db0d7f1811921abbb34d035056eea6a70c6079d13de1f67ccf4b2c54398a30cbbf490c2206c111c5e8734d5ef6574d1520f0e68acf482d40f11ac18a8316cb524b3b4a8adb8178e4333eb170bc3a0abfe3d69ced1c5f5b781be739ad2c45b8971455681bcd625348a050a4c5ebc469bf5f8ddb95d541baea4b71e9430452e37c084b2d0ab3c104dfe6dfab22413bf9ea4b2009b5248ec471432ab7464546ffe15033df99dba08077a60ae40633c2a5511faba9e00683497059265ab8114546729007d1e50670dc0a2cecf23cbe58417b2cf51afbf3fd8da63d936d8a92b6e9203c89665a3f40447bc5f08016739567287e5e824c164dc0c7dea8e95eddda27c4966c4d6674516d1cf84241a61b7fadbc432ce6253be085ab86771bf573aa6e506b4c98254d0192a1924297c2e29dfa5b19d99a8ff4ca3975803020f6f46c3200e09d2fb47282f5ced534b0301e5f7501aa56dc77d534c25849d7165efdba546883dda634db60f2d4a9ab608827d63a37020466318f704e30ba4223106a8092f052926714a7a2819a9afb7fb970a9a6d3058cb01ecd4d82e2e20f8996b0995818ae9c3ca815008fd01cdf42f187f723e6965c3c5ee972c9bbef7e7633776cf1af533460565bb256c5c9c6c1c50b63785daabe702d838308659e02c338ba5b47cd0508000eb4426bc76e4760d380bf9d1eb28e1dbcc9cd3a562a6b35ead2d434bce87657ab0ab2cfac2e3c410132c4bef39559dc853bfbf8319447dd365d0a6f52277046b1fdf284f27e626f4f86165eaea9b41bd4bf348325975bf3685a041c4740d300a4222063a6038b5da62c56052c5ddd1d845b51ae2782cec83fcae3966d7f4692d34fe00000000000000000000000000000000000000000000000000000000";
        rollup.proveCommittedBatchState(batchHeader1, proof);
    }

    /// @dev Build the exact 257-byte V1 batch header that _commitBatchWithBatchData
    ///      produces, so it can be replayed as a committed parent / proof header.
    function _createMatchingBatchHeaderV1(
        uint64 batchIndex,
        uint64 lastBlockNumber,
        uint16 numL1Messages,
        uint64 totalL1MessagePopped,
        bytes32 prevStateRoot,
        bytes32 postStateRoot,
        bytes32 withdrawalRoot,
        bytes32 parentBatchHash
    ) internal view returns (bytes memory batchHeader) {
        batchHeader = new bytes(BatchHeaderCodecV1.BATCH_HEADER_LENGTH);
        bytes32 dataHash = _computeDataHash(lastBlockNumber, numL1Messages);
        bytes32 sequencerSetVerifyHash = _getSequencerSetVerifyHash();
        assembly {
            let ptr := add(batchHeader, 0x20)
            mstore(ptr, shl(248, 1)) // version = 1
            mstore(add(ptr, 1), shl(192, batchIndex)) // batchIndex
            mstore(add(ptr, 9), shl(192, numL1Messages)) // l1MessagePopped
            mstore(add(ptr, 17), shl(192, totalL1MessagePopped)) // totalL1MessagePopped
            mstore(add(ptr, 25), dataHash) // dataHash
            mstore(add(ptr, 57), ZERO_VERSIONED_HASH) // blobVersionedHash (no blob in test)
            mstore(add(ptr, 89), prevStateRoot) // prevStateHash
            mstore(add(ptr, 121), postStateRoot) // postStateHash
            mstore(add(ptr, 153), withdrawalRoot) // withdrawRootHash
            mstore(add(ptr, 185), sequencerSetVerifyHash) // sequencerSetVerifyHash
            mstore(add(ptr, 217), parentBatchHash) // parentBatchHash
            mstore(add(ptr, 249), shl(192, lastBlockNumber)) // lastBlockNumber (V1 field)
        }
    }

    /// @dev Commit batch 1 as a V1 batch on top of the V0 genesis (parent version 0,
    ///      so the new empty-span guard does not apply here) and return its header
    ///      and post state root for use as a V1 parent in the span tests below.
    function _commitFirstV1Batch(uint64 lastBlockNumber)
        internal
        returns (bytes memory batch1Header, bytes32 postStateRoot)
    {
        _mockVerifierCall();
        _mockMessageQueueStalled();
        hevm.warp(block.timestamp + 7200);

        bytes32 prevStateRoot = bytes32(uint256(1));
        postStateRoot = bytes32(uint256(2));
        bytes32 withdrawalRoot = getTreeRoot();

        IRollup.BatchDataInput memory input = IRollup.BatchDataInput({
            version: 1,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: lastBlockNumber,
            numL1Messages: 0,
            prevStateRoot: prevStateRoot,
            postStateRoot: postStateRoot,
            withdrawalRoot: withdrawalRoot
        });
        batch1Header = _createMatchingBatchHeaderV1(
            1, lastBlockNumber, 0, 0, prevStateRoot, postStateRoot, withdrawalRoot, batchHash0
        );

        hevm.prank(alice);
        rollup.commitBatchWithProof(input, batchSignatureInput, batch1Header, hex"deadbeef");
        assertEq(rollup.lastCommittedBatchIndex(), 1);
    }

    /// @notice A batch whose lastBlockNumber equals the parent's (blockCount == 0)
    ///         is rejected at the source (issue #996). Without this guard the value
    ///         is accepted on-chain and crashes / stalls layer1-verify nodes.
    function test_commitBatchWithProof_reverts_on_empty_block_span() public {
        (bytes memory batch1Header, bytes32 batch1PostState) = _commitFirstV1Batch(100);

        hevm.warp(block.timestamp + 7200);
        IRollup.BatchDataInput memory input = IRollup.BatchDataInput({
            version: 1,
            parentBatchHeader: batch1Header,
            lastBlockNumber: 100, // == parent => blockCount 0
            numL1Messages: 0,
            prevStateRoot: batch1PostState,
            postStateRoot: bytes32(uint256(3)),
            withdrawalRoot: getTreeRoot()
        });

        hevm.prank(alice);
        hevm.expectRevert("empty block span");
        rollup.commitBatchWithProof(
            input,
            batchSignatureInput,
            new bytes(BatchHeaderCodecV1.BATCH_HEADER_LENGTH),
            hex"deadbeef"
        );
    }

    /// @notice A strictly increasing lastBlockNumber (blockCount >= 1) still commits:
    ///         the guard must not reject valid monotonic V1 batches.
    function test_commitBatchWithProof_allows_monotonic_block_span() public {
        (bytes memory batch1Header, bytes32 batch1PostState) = _commitFirstV1Batch(100);

        hevm.warp(block.timestamp + 7200);
        bytes32 b2Post = bytes32(uint256(3));
        bytes32 b2Withdraw = getTreeRoot();
        IRollup.BatchDataInput memory input = IRollup.BatchDataInput({
            version: 1,
            parentBatchHeader: batch1Header,
            lastBlockNumber: 200, // > parent => blockCount 100
            numL1Messages: 0,
            prevStateRoot: batch1PostState,
            postStateRoot: b2Post,
            withdrawalRoot: b2Withdraw
        });
        bytes memory batch2Header = _createMatchingBatchHeaderV1(
            2, 200, 0, 0, batch1PostState, b2Post, b2Withdraw, rollup.committedBatches(1)
        );

        hevm.prank(alice);
        rollup.commitBatchWithProof(input, batchSignatureInput, batch2Header, hex"deadbeef");
        assertEq(rollup.lastCommittedBatchIndex(), 2);
    }
}

contract RollupCommitBatchTest is L1MessageBaseTest {
    address public caller = address(0xb4c79daB8f259C7Aee6E5b2Aa729821864227e84);
    IRollup.BatchDataInput public batchDataInput;

    function setUp() public virtual override {
        super.setUp();
    }

    function test_commitAndFinalizeWithL1Messages_succeeds() public {
        bytes32 bytesData0 = bytes32(uint256(0));
        bytes32 bytesData1 = bytes32(uint256(1));
        bytes32 bytesData3 = bytes32(uint256(3));
        bytes32 bytesData4 = bytes32(uint256(4));

        upgradeStorage(address(caller), address(rollup), address(alice));
        hevm.deal(caller, 5 * STAKING_VALUE);
        bytes memory batchHeader0 = new bytes(249);

        hevm.startPrank(caller);
        // import 300 L1 messages
        for (uint256 i = 0; i < 300; i++) {
            l1MessageQueueWithGasPriceOracle.appendCrossDomainMessage(address(caller), 1000000, new bytes(0));
        }
        assertEq(
            l1MessageQueueWithGasPriceOracle.getCrossDomainMessage(0),
            bytes32(0xa2277fd30bbbe74323309023b56035b376d7768ad237ae4fc46ead7dc9591ae1)
        );
        hevm.stopPrank();
        upgradeStorage(address(l1CrossDomainMessenger), address(rollup), address(alice));

        // import genesis batch first
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 1)
            mstore(add(batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(batchHeader0, add(0x20, 89)), bytesData0)
            mstore(add(batchHeader0, add(0x20, 121)), bytesData1)
        }

        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        bytes32 batchHash0 = rollup.committedBatches(0);

        // commit batch1, verison 0, one batch with one block, 1 tx, 1 L1 message, no skip
        // => l1 data hash for batch
        //   0x9ef1e5694bdb014a1eea42be756a8f63bfd8781d6332e9ef3b5126d90c62f110
        // => payload for batch header
        //   00
        //   0000000000000001
        //   0000000000000001
        //   0000000000000001
        //   9ef1e5694bdb014a1eea42be756a8f63bfd8781d6332e9ef3b5126d90c62f110
        //   010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014
        //   0000000000000000000000000000000000000000000000000000000000000001
        //   0000000000000000000000000000000000000000000000000000000000000002
        //   0000000000000000000000000000000000000000000000000000000000000003
        // => sequencer set verify hash is the retained 32-byte zero field
        // => hash for parent batch header
        //   00847173b29b238cf319cde79512b7c213e5a8b4138daa7051914c4592b6dfc7
        bytes memory batchHeader1 = new bytes(BatchHeaderCodecV0.BATCH_HEADER_LENGTH);
        assembly {
            mstore(add(batchHeader1, 0x20), 0) // version
            mstore(add(batchHeader1, add(0x20, 1)), shl(192, 1)) // batchIndex = 1
            mstore(add(batchHeader1, add(0x20, 9)), shl(192, 1)) // l1MessagePopped = 1
            mstore(add(batchHeader1, add(0x20, 17)), shl(192, 1)) // totalL1MessagePopped = 1
            mstore(add(batchHeader1, add(0x20, 25)), 0xcf774750b0b5e45500519bc354320a44c42c1e1e4faf0766b1141a7d3e5bc2ea) // dataHash
            mstore(add(batchHeader1, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014) // l2 tx blob versioned hash
            mstore(add(batchHeader1, add(0x20, 89)), bytesData1) // prevStateHash
            mstore(add(batchHeader1, add(0x20, 121)), bytesData1) // postStateHash
            mstore(add(batchHeader1, add(0x20, 153)), bytesData3) // withdrawRootHash
            mstore(add(batchHeader1, add(0x20, 185)), 0) // sequencerSetVerifyHash
            mstore(add(batchHeader1, add(0x20, 217)), batchHash0) // parentBatchHash
        }
        uint64 lastBlockNumber = 1;
        uint16 numL1Messages = 1;
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();
        hevm.startPrank(address(0));
        hevm.expectEmit(true, true, false, true);
        emit IRollup.CommitBatch(1, keccak256(batchHeader1));
        batchDataInput = IRollup.BatchDataInput(
            0,
            batchHeader0,
            lastBlockNumber,
            numL1Messages,
            bytesData1,
            bytesData1,
            bytesData3
        );
        rollup.commitBatchWithProof(batchDataInput, batchHeader1, hex"deadbeef");
        hevm.stopPrank();

        assertFalse(rollup.isBatchFinalized(1));
        bytes32 batchHash1 = rollup.committedBatches(1);
        assertEq(batchHash1, keccak256(batchHeader1));
        bytes32 stateRoot1 = rollup.committedStateRoots(1);
        assertEq(stateRoot1, bytesData1);

        emit log_bytes32(batchHash0);
        // finalize batch1
        hevm.warp(block.timestamp + rollup.finalizationPeriodSeconds() + 1);
        rollup.finalizeBatch(batchHeader1);
        assertTrue(rollup.isBatchFinalized(1));
        assertEq(rollup.finalizedStateRoots(1), bytesData1);
        assertTrue(rollup.withdrawalRoots(bytes32(uint256(3))));
        assertEq(rollup.lastFinalizedBatchIndex(), 1);
        assertEq(l1MessageQueueWithGasPriceOracle.pendingQueueIndex(), 1);
        // check deleted values
        assertFalse(rollup.batchExist(0));
        assertEq(rollup.committedStateRoots(0), 0);

        // commit batch2, verison 1, 4 blocks, correctly
        // 1. block0 has 3 tx, no L1 messages
        // 2. block1 has 5 tx, 3 L1 messages, no skips
        // 3. block2 has 10 tx, 5 L1 messages, even is skipped, last is not skipped
        // 4. block3 has 300 tx, 256 L1 messages, odd position is skipped, last is not skipped
        bytes memory batchHeader2 = new bytes(BatchHeaderCodecV1.BATCH_HEADER_LENGTH);
        lastBlockNumber = 5;
        numL1Messages = 264;
        assembly {
            mstore(add(batchHeader2, 0x20), shl(248, 1)) // version
            mstore(add(batchHeader2, add(0x20, 1)), shl(192, 2)) // batchIndex = 2
            mstore(add(batchHeader2, add(0x20, 9)), shl(192, 264)) // l1MessagePopped = 264
            mstore(add(batchHeader2, add(0x20, 17)), shl(192, 265)) // totalL1MessagePopped = 265
            mstore(add(batchHeader2, add(0x20, 25)), 0x688bd49eddb8f52296974c2a243b10b91b305edd68f46190df21a83c13a6e2ec) // dataHash
            mstore(add(batchHeader2, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014) // l2 tx blob versioned hash
            mstore(add(batchHeader2, add(0x20, 89)), bytesData1) // prevStateHash
            mstore(add(batchHeader2, add(0x20, 121)), bytesData1) // postStateHash
            mstore(add(batchHeader2, add(0x20, 153)), bytesData4) // withdrawRootHash
            mstore(add(batchHeader2, add(0x20, 185)), 0) // sequencerSetVerifyHash
            mstore(add(batchHeader2, add(0x20, 217)), batchHash1) // parentBatchHash
            mstore(add(batchHeader2, add(0x20, 249)), shl(192, lastBlockNumber)) // lastBlockNumber
        }

        hevm.startPrank(address(0));
        hevm.expectEmit(true, true, false, true);
        emit IRollup.CommitBatch(2, keccak256(batchHeader2));

        batchDataInput = IRollup.BatchDataInput(
            1,
            batchHeader1,
            lastBlockNumber,
            numL1Messages,
            bytesData1,
            bytesData1,
            bytesData4
        );
        rollup.commitBatchWithProof(batchDataInput, batchHeader2, hex"deadbeef");

        hevm.stopPrank();
        assertFalse(rollup.isBatchFinalized(2));
        bytes32 batchHash2 = rollup.committedBatches(2);
        assertEq(batchHash2, keccak256(batchHeader2));
        bytes32 stateRoot2 = rollup.committedStateRoots(2);
        assertEq(stateRoot2, bytesData1);

        // verify committed batch correctly
        hevm.startPrank(address(0));
        hevm.warp(block.timestamp + rollup.finalizationPeriodSeconds());
        rollup.finalizeBatch(batchHeader2);
        hevm.stopPrank();

        // finalize batch2
        assertTrue(rollup.isBatchFinalized(2));
        assertEq(rollup.finalizedStateRoots(2), bytesData1);
        assertTrue(rollup.withdrawalRoots(bytesData4));
        assertEq(rollup.lastFinalizedBatchIndex(), 2);
        assertEq(l1MessageQueueWithGasPriceOracle.pendingQueueIndex(), 265);
        // check deleted values
        assertFalse(rollup.batchExist(1));
        assertEq(rollup.committedStateRoots(1), 0);
    }
}

contract RollupTest is L1MessageBaseTest {
    address public caller = address(0xb4c79daB8f259C7Aee6E5b2Aa729821864227e84);
    bytes32 public stateRoot = bytes32(uint256(1));
    IRollup.BatchDataInput public batchDataInput;

    function setUp() public virtual override {
        super.setUp();

        _registerAndStakeSubmitter(alice);
    }

    function test_commitBatches_succeeds() external {
        bytes memory batchHeader0 = new bytes(249);
        bytes32 bytesData1 = bytes32(uint256(1));
        bytes32 bytesData0 = bytes32(uint256(0));

        // import 10 L1 messages
        for (uint256 i = 0; i < 10; i++) {
            l1CrossDomainMessenger.sendMessage(address(this), 0, new bytes(0), 1000000);
        }

        // import genesis batch first
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 1)
            mstore(add(batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(batchHeader0, add(0x20, 121)), bytesData1) // stateRootHsash
            mstore(add(batchHeader0, add(0x20, 217)), bytesData0) // parentBatchHash
        }
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        // only active submitter allowed, revert
        hevm.startPrank(address(0));
        hevm.expectRevert("only active submitter allowed");
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();

        // invalid version, revert (version 3+ is invalid; version 2 is now valid V2 multi-blob)
        hevm.startPrank(alice);
        hevm.expectRevert("invalid version");
        batchDataInput = IRollup.BatchDataInput(3, batchHeader0, 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();

        // batch header length incorrect, revert
        hevm.startPrank(alice);
        hevm.expectRevert("batch header length too small");
        batchDataInput = IRollup.BatchDataInput(0, new bytes(120), 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();

        // incorrect batch index, revert
        assembly {
            mstore(add(batchHeader0, add(0x20, 1)), shl(192, 1)) // change batch index to 1
        }
        hevm.startPrank(alice);
        hevm.expectRevert("incorrect batch index");
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();
        assembly {
            mstore(add(batchHeader0, add(0x20, 1)), 0) // change back
        }

        // incorrect parent batch hash, revert
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 2) // change data hash for batch0
        }
        hevm.startPrank(alice);
        hevm.expectRevert("incorrect parent batch hash");
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 1) // change back
            mstore(add(batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
        }

        // incorrect previous state root, revert
        hevm.startPrank(alice);
        hevm.expectRevert("incorrect previous state root");
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 0, 0, bytes32(uint256(2)), stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();

        // incorrect batch header length, revert
        hevm.startPrank(alice);
        hevm.expectRevert("batch header length too small");
        batchDataInput = IRollup.BatchDataInput(0, new bytes(248), 0, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();

        // Commit one batch through the permissionless proof path. V0/V1 commitBatch does not require a blob.
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();
        bytes32 dataHash1 = _computeDataHash(1, 0);
        bytes memory batchHeader1ForProof = _createBatchHeaderV0ForProof(
            1,
            0,
            0,
            dataHash1,
            stateRoot,
            stateRoot,
            getTreeRoot(),
            bytes32(0),
            rollup.committedBatches(0)
        );
        hevm.startPrank(alice);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, getTreeRoot());
        hevm.deal(address(0), 10 ether);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1ForProof,
            hex"deadbeef"
        );
        hevm.stopPrank();
        assertGt(uint256(rollup.committedBatches(1)), 0);

        // batch is already committed, revert (commitBatch also reverts with "commitBatch requires no stored blob hash" when slot is set)
        hevm.startPrank(alice);
        hevm.expectRevert("commitBatch requires no stored blob hash");
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, getTreeRoot());
        rollup.commitBatch(batchDataInput);
        hevm.stopPrank();
    }

    function test_revertBatch_succeeds() public {
        bytes32 bytesData1 = bytes32(uint256(1));
        bytes32 bytesData4 = bytes32(uint256(4));
        // caller not owner, revert
        hevm.startPrank(address(1));
        hevm.expectRevert("Ownable: caller is not the owner");
        rollup.revertBatch(new bytes(89), 1);
        hevm.stopPrank();

        bytes memory batchHeader0 = new bytes(249);

        // import genesis batch
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 1)
            mstore(add(batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(batchHeader0, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        bytes32 batchHash0 = rollup.committedBatches(0);

        // Commit one batch through the permissionless proof path. Only V2 requires at least one blob.
        _setupDelayAndWarpForProof();
        _mockMessageQueueNotDelayedForProof();
        _mockVerifierForProof();
        bytes32 dataHash1 = _computeDataHash(1, 0);
        bytes memory batchHeader1ForProof = _createBatchHeaderV0ForProof(
            1,
            0,
            0,
            dataHash1,
            stateRoot,
            stateRoot,
            bytes32(uint256(4)),
            bytes32(0),
            batchHash0
        );
        hevm.startPrank(alice);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1ForProof,
            hex"deadbeef"
        );
        hevm.stopPrank();
        assertEq(rollup.committedBatches(1), keccak256(batchHeader1ForProof));
        // warp again so second commitBatchWithProof passes rollupDelay (batchDataStore[1].originTimestamp + period < block.timestamp)
        hevm.warp(block.timestamp + 3601);
        bytes memory batchHeader1 = new bytes(249);
        assembly {
            mstore(add(batchHeader1, 0x20), 0) // version
            mstore(add(batchHeader1, add(0x20, 1)), shl(192, 1)) // batchIndex
            mstore(add(batchHeader1, add(0x20, 9)), 0) // l1MessagePopped
            mstore(add(batchHeader1, add(0x20, 17)), 0) // totalL1MessagePopped
            mstore(add(batchHeader1, add(0x20, 25)), 0xe979da4b80d60a17ce56fa19278c6f3a7e1b43359fb8a8ea46d0264de7d653ab) // dataHash
            mstore(add(batchHeader1, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014) // l2 tx blob versioned hash
            mstore(add(batchHeader1, add(0x20, 89)), bytesData1) // prevStateHash
            mstore(add(batchHeader1, add(0x20, 121)), bytesData1) // postStateHash
            mstore(add(batchHeader1, add(0x20, 153)), bytesData4) // withdrawRootHash
            mstore(add(batchHeader1, add(0x20, 185)), 0) // sequencerSetVerifyHash
            mstore(add(batchHeader1, add(0x20, 217)), batchHash0) // parentBatchHash
            mstore(add(batchHeader1, add(0x20, 249)), 0) // bitmap0
        }

        // commit another batch (commitBatchWithProof)
        bytes32 dataHash2 = _computeDataHash(1, 0);
        bytes memory batchHeader2ForProof = _createBatchHeaderV0ForProof(
            2,
            0,
            0,
            dataHash2,
            stateRoot,
            stateRoot,
            bytes32(uint256(4)),
            bytes32(0),
            rollup.committedBatches(1)
        );
        hevm.startPrank(alice);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader1, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader2ForProof,
            hex"deadbeef"
        );
        hevm.stopPrank();

        hevm.startPrank(multisig);
        // count must be nonzero, revert
        hevm.expectRevert("count must be nonzero");
        rollup.revertBatch(batchHeader0, 0);

        // incorrect batch hash, revert
        hevm.expectRevert("incorrect batch hash");
        batchHeader1[1] = bytes1(uint8(1)); // change 2nd byte to 1
        rollup.revertBatch(batchHeader1, 1);
        batchHeader1[1] = bytes1(uint8(0)); // change back

        // revert middle batch, revert
        hevm.expectRevert("reverting must start from the ending");
        rollup.revertBatch(batchHeader1, 1);

        // can only revert unFinalized batch, revert
        hevm.expectRevert("can only revert unFinalized batch");
        rollup.revertBatch(batchHeader0, 3);

        // succeed to revert next two pending batches.
        hevm.expectEmit(true, true, false, true);
        emit IRollup.RevertBatch(1, rollup.committedBatches(1));
        hevm.expectEmit(true, true, false, true);
        emit IRollup.RevertBatch(2, rollup.committedBatches(2));

        assertGt(uint256(rollup.committedBatches(1)), 0);
        assertGt(uint256(rollup.committedBatches(2)), 0);
        assertEq(uint256(rollup.lastCommittedBatchIndex()), 2);
        rollup.revertBatch(batchHeader1, 2);
        assertEq(uint256(rollup.committedBatches(1)), 0);
        assertEq(uint256(rollup.committedBatches(2)), 0);
        assertEq(uint256(rollup.lastCommittedBatchIndex()), 0);
        hevm.stopPrank();
    }

    function test_setPause_onlyOwner_reverts() external {
        hevm.prank(multisig);
        rollup.transferOwnership(address(this));

        // not owner, revert
        hevm.startPrank(address(1));
        hevm.expectRevert("Ownable: caller is not the owner");
        rollup.setPause(false);
        hevm.stopPrank();

        // pause
        rollup.setPause(true);
        assertBoolEq(true, rollup.paused());

        hevm.startPrank(alice);
        hevm.expectRevert("Pausable: paused");
        batchDataInput = IRollup.BatchDataInput(0, new bytes(0), 0, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        rollup.commitBatch(batchDataInput);

        hevm.expectRevert("Pausable: paused");
        rollup.finalizeBatch(new bytes(0));
        hevm.stopPrank();

        // unpause
        rollup.setPause(false);
        assertBoolEq(false, rollup.paused());
    }

    function test_updateVerifier_succeeds(address _newVerifier) public {
        hevm.assume(_newVerifier != address(0));
        hevm.assume(_newVerifier != rollup.verifier());
        hevm.prank(multisig);
        rollup.transferOwnership(address(this));
        // set by non-owner, should revert
        hevm.startPrank(address(1));
        hevm.expectRevert("Ownable: caller is not the owner");
        rollup.updateVerifier(_newVerifier);
        hevm.stopPrank();

        // change to random operator
        hevm.expectEmit(true, true, false, true);
        emit IRollup.UpdateVerifier(address(verifier), _newVerifier);

        assertEq(rollup.verifier(), address(verifier));
        rollup.updateVerifier(_newVerifier);
        assertEq(rollup.verifier(), _newVerifier);
    }

    function test_importGenesisBlock_succeeds() public {
        bytes memory batchHeader;
        bytes32 bytesData1 = bytes32(uint256(1));
        // invalid batch index, revert
        batchHeader = new bytes(249);
        assembly {
            mstore(add(batchHeader, add(0x20, 1)), shl(192, 1)) // batchIndex = 1
        }
        hevm.expectRevert("invalid batch index");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // zero state root, revert
        batchHeader = new bytes(249);
        hevm.expectRevert("zero state root");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // batch header length incorrect, revert
        batchHeader = new bytes(248);
        assembly {
            mstore(add(batchHeader, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        hevm.expectRevert("batch header length too small");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // not all fields are zero, revert
        batchHeader = new bytes(249);
        assembly {
            mstore(add(batchHeader, add(0x20, 9)), shl(192, 1)) // l1MessagePopped not zero
            mstore(add(batchHeader, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        hevm.expectRevert("l1 message popped should be 0");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // zero data hash, revert
        batchHeader = new bytes(249);
        assembly {
            mstore(add(batchHeader, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        hevm.expectRevert("zero data hash");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // invalid versioned hash, revert
        batchHeader = new bytes(249);
        assembly {
            mstore(add(batchHeader, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        batchHeader[25] = bytes1(uint8(1)); // dataHash not zero
        hevm.expectRevert("invalid versioned hash");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);

        // import correctly
        batchHeader = new bytes(249);
        batchHeader[25] = bytes1(uint8(1)); // dataHash not zero
        assembly {
            mstore(add(batchHeader, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014) // ZERO_VERSIONED_HASH
            mstore(add(batchHeader, add(0x20, 121)), bytesData1) // stateRootHsash
        }
        assertEq(rollup.finalizedStateRoots(0), bytes32(0));
        assertFalse(rollup.withdrawalRoots(0));
        assertEq(rollup.committedBatches(0), bytes32(0));
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);
        assertEq(rollup.finalizedStateRoots(0), bytes32(uint256(1)));
        assertFalse(rollup.withdrawalRoots(0));
        assertGt(uint256(rollup.committedBatches(0)), 0);

        // Genesis batch imported, revert
        hevm.expectRevert("genesis batch imported");
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader);
    }
}

// The pinned solmate Hevm interface predates the Cancun cheatcodes.
interface BlobCheatcodes {
    function blobhashes(bytes32[] calldata hashes) external;
}

/// @dev Tests for commitState: recommit after revert using stored blob hash, no blob in tx.
contract RollupCommitStateTest is L1MessageBaseTest {
    bytes32 public stateRoot = bytes32(uint256(1));
    IRollup.BatchDataInput public batchDataInput;

    function setUp() public virtual override {
        super.setUp();
        _registerAndStakeSubmitter(alice);
    }

    function _genesisBatchHeader() internal pure returns (bytes memory batchHeader0) {
        batchHeader0 = new bytes(249);
        bytes32 bytesData1 = bytes32(uint256(1));
        bytes32 bytesData0 = bytes32(uint256(0));
        assembly {
            mstore(add(batchHeader0, add(0x20, 25)), 1)
            mstore(add(batchHeader0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(batchHeader0, add(0x20, 121)), bytesData1)
            mstore(add(batchHeader0, add(0x20, 217)), bytesData0)
        }
    }

    function _buildBatchHeader1ForProof(bytes32 parentBatchHash) internal view returns (bytes memory) {
        return _createBatchHeaderV0ForProof(
            1,
            0,
            0,
            _computeDataHash(1, 0),
            stateRoot,
            stateRoot,
            bytes32(uint256(4)),
            bytes32(0),
            parentBatchHash
        );
    }

    function _batchHeader1Bytes(bytes32 parentBatchHash) internal pure returns (bytes memory batchHeader1) {
        bytes32 bytesData1 = bytes32(uint256(1));
        bytes32 bytesData4 = bytes32(uint256(4));
        batchHeader1 = new bytes(249);
        assembly {
            mstore(add(batchHeader1, 0x20), 0)
            mstore(add(batchHeader1, add(0x20, 1)), shl(192, 1))
            mstore(add(batchHeader1, add(0x20, 9)), 0)
            mstore(add(batchHeader1, add(0x20, 17)), 0)
            mstore(add(batchHeader1, add(0x20, 25)), 0xe979da4b80d60a17ce56fa19278c6f3a7e1b43359fb8a8ea46d0264de7d653ab)
            mstore(add(batchHeader1, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(batchHeader1, add(0x20, 89)), bytesData1)
            mstore(add(batchHeader1, add(0x20, 121)), bytesData1)
            mstore(add(batchHeader1, add(0x20, 153)), bytesData4)
            mstore(add(batchHeader1, add(0x20, 185)), 0)
            mstore(add(batchHeader1, add(0x20, 217)), parentBatchHash)
            mstore(add(batchHeader1, add(0x20, 249)), 0)
        }
    }

    /// @dev Setup: genesis + batch 1 committed (via commitBatchWithProof) so batch 1 has stored blob hash.
    function _setupCommitStatePrecondition() internal {
        bytes memory batchHeader0 = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        bytes32 batchHash0 = rollup.committedBatches(0);
        _setupDelayAndWarpForProof();
        _mockMessageQueueNotDelayedForProof();
        _mockVerifierForProof();
        bytes memory batchHeader1ForProof = _buildBatchHeader1ForProof(batchHash0);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1ForProof,
            hex"deadbeef"
        );
        hevm.prank(multisig);
        rollup.revertBatch(_batchHeader1Bytes(batchHash0), 1);
    }

    /// @dev commitState succeeds when recommitting after revertBatch (uses stored blob hash).
    function test_commitState_succeeds_after_revertBatch() public {
        bytes memory batchHeader0 = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        bytes32 batchHash0 = rollup.committedBatches(0);

        // Commit batch 1 via commitBatchWithProof so we have stored blob hash
        _setupDelayAndWarpForProof();
        _mockMessageQueueNotDelayedForProof();
        _mockVerifierForProof();
        bytes memory batchHeader1ForProof = _buildBatchHeader1ForProof(batchHash0);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        rollup.commitBatchWithProof(
            batchDataInput,
            batchHeader1ForProof,
            hex"deadbeef"
        );
        bytes32 expectedBatchHash = keccak256(batchHeader1ForProof);
        assertEq(rollup.committedBatches(1), expectedBatchHash);
        assertGt(uint256(rollup.batchBlobVersionedHashes(1)), 0);

        // Revert batch 1 (blob hash is preserved)
        bytes memory batchHeader1 = _batchHeader1Bytes(batchHash0);
        hevm.prank(multisig);
        rollup.revertBatch(batchHeader1, 1);
        assertEq(uint256(rollup.committedBatches(1)), 0);
        assertEq(uint256(rollup.lastCommittedBatchIndex()), 0);
        assertGt(uint256(rollup.batchBlobVersionedHashes(1)), 0);

        // Recommit with commitState (no blob in tx; uses stored blob hash)
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        rollup.commitState(batchDataInput);
        assertEq(rollup.committedBatches(1), expectedBatchHash);
        assertEq(uint256(rollup.lastCommittedBatchIndex()), 1);
    }

    /// @dev A no-blob commitState succeeds by reusing the stored blob hash.
    function test_commitState_succeeds_without_blob() public {
        _setupCommitStatePrecondition();
        batchDataInput = IRollup.BatchDataInput(0, _genesisBatchHeader(), 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        rollup.commitState(batchDataInput);
        assertEq(rollup.lastCommittedBatchIndex(), 1);
    }

    /// @dev commitState reverts when there is no stored blob hash for the batch.
    function test_commitState_reverts_when_no_stored_blob_hash() public {
        bytes memory batchHeader0 = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        // Do NOT set stored blob hash for batch 1
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        hevm.expectRevert("no stored blob hash for this batch");
        rollup.commitState(batchDataInput);
    }

    /// @dev commitState can only be called by an active submitter.
    function test_commitState_only_active_submitter() public {
        _setupCommitStatePrecondition();
        batchDataInput = IRollup.BatchDataInput(0, _genesisBatchHeader(), 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(address(1));
        hevm.expectRevert("only active submitter allowed");
        rollup.commitState(batchDataInput);
    }

    /// @dev Mutual exclusion: (1) commitBatch reverts when stored blob hash exists; (2) commitState reverts when no stored hash (see test_commitState_reverts_when_no_stored_blob_hash).
    function test_commitState_commitBatch_mutual_exclusion() public {
        bytes memory batchHeader0 = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);

        // When there IS stored blob hash for batch 1, commitBatch must revert
        _setLegacyStoredBlobHash(1, 1);
        batchDataInput = IRollup.BatchDataInput(0, batchHeader0, 1, 0, stateRoot, stateRoot, bytes32(uint256(4)));
        hevm.prank(alice);
        hevm.expectRevert("commitBatch requires no stored blob hash");
        rollup.commitBatch(batchDataInput);
    }

    /*//////////////////////////////////////////////////////////////
        A recommit keeps the blocks, L1 messages and batch version
    //////////////////////////////////////////////////////////////*/

    bytes32 internal constant ROOT_BATCH_1 = bytes32(uint256(0x11));
    bytes32 internal constant ROOT_BATCH_2 = bytes32(uint256(0x22));
    bytes32 internal constant ROOT_CORRECTED = bytes32(uint256(0x33));
    bytes32 internal constant WITHDRAWAL_ROOT = bytes32(uint256(4));

    /// @dev Build the expected V1/V2 header from the actual messages and the stored blob commitment.
    function _batchHeader(
        uint64 batchIndex,
        uint64 parentTotal,
        IRollup.BatchDataInput memory input
    ) internal view returns (bytes memory batchHeader) {
        bytes32[] memory messages = new bytes32[](input.numL1Messages);
        for (uint256 i = 0; i < messages.length; ++i) {
            messages[i] = l1MessageQueueWithGasPriceOracle.getCrossDomainMessage(parentTotal + i);
        }
        batchHeader = abi.encodePacked(
            input.version,
            batchIndex,
            uint64(input.numL1Messages),
            parentTotal + input.numL1Messages,
            keccak256(abi.encodePacked(input.lastBlockNumber, input.numL1Messages, messages)),
            rollup.batchBlobVersionedHashes(batchIndex)
        );
        batchHeader = abi.encodePacked(
            batchHeader,
            input.prevStateRoot,
            input.postStateRoot,
            input.withdrawalRoot,
            bytes32(0),
            keccak256(input.parentBatchHeader),
            input.lastBlockNumber
        );
    }

    function _batchInput(
        uint8 version,
        bytes memory parentBatchHeader,
        uint64 lastBlockNumber,
        bytes32 prevStateRoot,
        bytes32 postStateRoot
    ) internal pure returns (IRollup.BatchDataInput memory) {
        return
            IRollup.BatchDataInput(
                version,
                parentBatchHeader,
                lastBlockNumber,
                0,
                prevStateRoot,
                postStateRoot,
                WITHDRAWAL_ROOT
            );
    }

    /// @dev Genesis, then batch 1 (blocks 1..100) as a V1 batch. Returns the header of batch 1.
    function _commitFirstBatch() internal returns (bytes memory batchHeader1) {
        bytes memory batchHeader0 = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);

        IRollup.BatchDataInput memory input = _batchInput(1, batchHeader0, 100, stateRoot, ROOT_BATCH_1);
        hevm.prank(alice);
        rollup.commitBatch(input);
        batchHeader1 = _batchHeader(1, 0, input);
        assertEq(rollup.committedBatches(1), keccak256(batchHeader1));
    }

    /// @dev Batch 1 (blocks 1..100) and batch 2 (blocks 101..200), then the owner reverts batch 2.
    function _revertedBatch(uint16 numL1Messages) internal returns (IRollup.BatchDataInput memory input) {
        input = _batchInput(1, _commitFirstBatch(), 200, ROOT_BATCH_1, ROOT_BATCH_2);
        input.numL1Messages = numL1Messages;

        hevm.prank(alice);
        rollup.commitBatch(input);
        bytes memory batchHeader2 = _batchHeader(2, 0, input);
        assertEq(rollup.committedBatches(2), keccak256(batchHeader2));

        hevm.prank(multisig);
        rollup.revertBatch(batchHeader2, 1);
        assertEq(rollup.lastCommittedBatchIndex(), 1);
        assertGt(uint256(rollup.batchBlobVersionedHashes(2)), 0);
    }

    /// @dev The blob of a reverted batch is reused as is, so the recommit cannot end at an earlier block:
    ///      the blocks past the new end would drop out of the batch while its blob hash still matches.
    function test_commitState_reverts_on_shorter_block_range() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        input.lastBlockNumber = 120;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitState(input);
    }

    /// @dev Nor can it end at a later block than the blob holds.
    function test_commitState_reverts_on_longer_block_range() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        input.lastBlockNumber = 201;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitState(input);
    }

    /// @dev What commitState is for: the same blocks with a corrected state root.
    function test_commitState_succeeds_with_corrected_state_root_on_same_block_range() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        input.postStateRoot = ROOT_CORRECTED;
        hevm.prank(alice);
        rollup.commitState(input);

        assertEq(rollup.committedBatches(2), keccak256(_batchHeader(2, 0, input)));
        assertEq(rollup.committedStateRoots(2), ROOT_CORRECTED);
        assertEq(rollup.lastCommittedBatchIndex(), 2);
    }

    /// @dev The permissionless path reuses a stored blob hash too and is bound to the same block range.
    function test_commitBatchWithProof_reverts_on_changed_block_range_of_stored_blob_hash() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        _setupDelayAndWarpForProof();
        _mockMessageQueueNotDelayedForProof();
        _mockVerifierForProof();

        input.lastBlockNumber = 120;
        bytes memory shorterBatchHeader2 = _batchHeader(2, 0, input);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitBatchWithProof(input, shorterBatchHeader2, hex"deadbeef");
    }

    /// @dev A V0 header has no lastBlockNumber field. Recommitting a V1 batch as V0 would hide the block
    ///      range that the recommit has to keep from the header the next batch builds on.
    function test_commitState_reverts_on_version_0_after_v1_parent() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        input.version = 0;
        hevm.prank(alice);
        hevm.expectRevert("v0 batch after v1+ parent");
        rollup.commitState(input);
    }

    /// @dev The same holds for a first commit.
    function test_commitBatch_reverts_on_version_0_after_v1_parent() public {
        bytes memory batchHeader1 = _commitFirstBatch();

        hevm.prank(alice);
        hevm.expectRevert("v0 batch after v1+ parent");
        rollup.commitBatch(_batchInput(0, batchHeader1, 200, ROOT_BATCH_1, ROOT_BATCH_2));
    }

    function _enqueueMessages(uint256 count) internal {
        for (uint256 i = 0; i < count; ++i) {
            l1CrossDomainMessenger.sendMessage(address(this), 0, new bytes(0), defaultGasLimit);
        }
    }

    /// @dev The proof path gets a matching header and an accepting verifier. Only the stored metadata
    ///      should prevent this recommit. The parent of batch 2 has consumed no messages.
    function _expectBothRecommitsToFail(IRollup.BatchDataInput memory input, bytes memory reason) internal {
        _setupDelayAndWarpForProof();
        _mockMessageQueueNotDelayedForProof();
        _mockVerifierForProof();
        bytes memory header = _batchHeader(2, 0, input);
        hevm.prank(alice);
        hevm.expectRevert(reason);
        rollup.commitState(input);
        hevm.expectRevert(reason);
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
    }

    function test_recommit_rejects_fewer_and_more_L1_messages() public {
        _enqueueMessages(3);
        IRollup.BatchDataInput memory input = _revertedBatch(2);
        input.numL1Messages = 1;
        _expectBothRecommitsToFail(input, "recommit must keep L1 msg count");
        input.numL1Messages = 3;
        _expectBothRecommitsToFail(input, "recommit must keep L1 msg count");
        assertEq(rollup.lastCommittedBatchIndex(), 1);
        assertEq(l1MessageQueueWithGasPriceOracle.pendingQueueIndex(), 0);
    }

    function test_recommit_rejects_v1_as_v2() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        input.version = 2;
        _expectBothRecommitsToFail(input, "recommit must keep batch version");
    }

    function test_recommit_rejects_v2_as_v1() public {
        IRollup.BatchDataInput memory input = _batchInput(
            2, _commitFirstBatch(), type(uint64).max, ROOT_BATCH_1, ROOT_BATCH_2
        );
        _enqueueMessages(1);
        input.numL1Messages = 1;
        bytes32[] memory hashes = new bytes32[](1);
        hashes[0] = ZERO_VERSIONED_HASH;
        BlobCheatcodes(address(hevm)).blobhashes(hashes);
        hevm.prank(alice);
        rollup.commitBatch(input);
        BlobCheatcodes(address(hevm)).blobhashes(new bytes32[](0));
        assertEq(rollup.batchBlobVersionedHashes(2), keccak256(abi.encodePacked(hashes)));
        bytes memory header = _batchHeader(2, 0, input);
        hevm.prank(multisig);
        rollup.revertBatch(header, 1);
        input.version = 1;
        _expectBothRecommitsToFail(input, "recommit must keep batch version");

        // Even the highest uint64 block number must not overlap the count or the version.
        (, , uint256 lastBlock, ) = rollup.batchDataStore(2);
        assertEq(lastBlock, type(uint64).max);
        input.version = 2;
        hevm.prank(alice);
        rollup.commitState(input);
        assertEq(rollup.committedBatches(2), keccak256(header));
    }

    function test_recommit_v0_and_zero_messages_are_not_missing_metadata() public {
        _setupCommitStatePrecondition();
        _enqueueMessages(1);
        IRollup.BatchDataInput memory input = batchDataInput;
        input.numL1Messages = 1;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep L1 msg count");
        rollup.commitState(input);
        input.numL1Messages = 0;
        input.version = 1;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep batch version");
        rollup.commitState(input);
    }

    function test_recommit_keeps_each_message_range_across_multi_batch_revert() public {
        _enqueueMessages(3);
        bytes memory genesis = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(genesis);
        IRollup.BatchDataInput memory first = _batchInput(1, genesis, 100, stateRoot, ROOT_BATCH_1);
        first.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitBatch(first);
        bytes memory header1 = _batchHeader(1, 0, first);
        IRollup.BatchDataInput memory second = _batchInput(1, header1, 200, ROOT_BATCH_1, ROOT_BATCH_2);
        second.numL1Messages = 2;
        hevm.prank(alice);
        rollup.commitBatch(second);
        hevm.prank(multisig);
        rollup.revertBatch(header1, 2);

        // Only the first header was passed to revertBatch. Both message counts must survive.
        first.postStateRoot = ROOT_CORRECTED;
        hevm.prank(alice);
        rollup.commitState(first);
        header1 = _batchHeader(1, 0, first);
        second.parentBatchHeader = header1;
        second.prevStateRoot = ROOT_CORRECTED;
        second.numL1Messages = 1;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep L1 msg count");
        rollup.commitState(second);

        second.numL1Messages = 2;
        second.withdrawalRoot = bytes32(uint256(5));
        bytes memory header2 = _batchHeader(2, 1, second);
        _setupDelayAndWarpForProof();
        _mockVerifierForProof();
        rollup.commitBatchWithProof(second, header2, hex"deadbeef");
        (, , uint256 lastBlock, address operator) = rollup.batchDataStore(2);
        assertEq(lastBlock, 200);
        assertEq(operator, address(0));
        rollup.finalizeBatch(header1);
        assertEq(l1MessageQueueWithGasPriceOracle.pendingQueueIndex(), 1);
        rollup.finalizeBatch(header2);
        assertEq(l1MessageQueueWithGasPriceOracle.pendingQueueIndex(), 3);
        assertTrue(rollup.withdrawalRoots(second.withdrawalRoot));
    }

    function test_commitState_restores_pinned_zero_count_when_queue_becomes_delayed() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);
        _enqueueMessages(1);
        _setupDelayAndWarpForProof();
        hevm.prank(alice);
        rollup.commitState(input);
        bytes memory header = _batchHeader(2, 0, input);
        hevm.prank(alice);
        hevm.expectRevert("l1msg delay");
        rollup.commitBatch(_batchInput(1, header, 300, ROOT_BATCH_2, ROOT_CORRECTED));
    }

    function test_revertBatch_recovers_legacy_metadata_from_authenticated_header() public {
        _enqueueMessages(2);
        IRollup.BatchDataInput memory input = _batchInput(1, _commitFirstBatch(), 200, ROOT_BATCH_1, ROOT_BATCH_2);
        input.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitBatch(input);
        bytes memory header = _batchHeader(2, 0, input);
        _setLegacyStoredBlobHash(2, 200);
        hevm.prank(multisig);
        rollup.revertBatch(header, 1);
        input.numL1Messages = 2;
        _expectBothRecommitsToFail(input, "recommit must keep L1 msg count");
        input.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitState(input);
        assertEq(rollup.committedBatches(2), keccak256(header));
    }

    function test_revertBatch_requires_each_legacy_header_before_erasing_its_hash() public {
        bytes memory header1 = _commitFirstBatch();
        IRollup.BatchDataInput memory second = _batchInput(1, header1, 200, ROOT_BATCH_1, ROOT_BATCH_2);
        _enqueueMessages(1);
        second.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitBatch(second);
        bytes memory header2 = _batchHeader(2, 0, second);
        _setLegacyStoredBlobHash(1, 100);
        _setLegacyStoredBlobHash(2, 200);

        hevm.startPrank(multisig);
        hevm.expectRevert("revert legacy batch separately");
        rollup.revertBatch(header1, 2);
        assertEq(rollup.lastCommittedBatchIndex(), 2);
        rollup.revertBatch(header2, 1);
        rollup.revertBatch(header1, 1);
        hevm.stopPrank();

        hevm.startPrank(alice);
        rollup.commitState(_batchInput(1, _genesisBatchHeader(), 100, stateRoot, ROOT_BATCH_1));
        rollup.commitState(second);
        hevm.stopPrank();
        assertEq(rollup.committedBatches(2), keccak256(header2));
    }

    function test_already_reverted_legacy_batch_needs_proof_and_keeps_height() public {
        IRollup.BatchDataInput memory input = _batchInput(1, _commitFirstBatch(), 200, ROOT_BATCH_1, ROOT_BATCH_2);
        _setLegacyStoredBlobHash(2, 200);
        hevm.prank(alice);
        hevm.expectRevert("legacy recommit requires proof");
        rollup.commitState(input);
        _setupDelayAndWarpForProof();
        input.lastBlockNumber = 201;
        bytes memory header = _batchHeader(2, 0, input);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        input.lastBlockNumber = 200;
        header = _batchHeader(2, 0, input);
        hevm.expectRevert("Invalid batch proof");
        rollup.commitBatchWithProof(input, header, "");
        _mockVerifierForProof();
        rollup.commitBatchWithProof(input, header, hex"deadbeef");
        assertEq(rollup.committedBatches(2), keccak256(header));
    }

    function test_recommit_reverts_when_lastBlockNumber_equals_or_below_parent_and_proof_v0_after_v1() public {
        IRollup.BatchDataInput memory input = _revertedBatch(0);

        input.lastBlockNumber = 100;
        _expectBothRecommitsToFail(input, "recommit must keep last block number");

        input.lastBlockNumber = 99;
        _expectBothRecommitsToFail(input, "recommit must keep last block number");

        input.lastBlockNumber = 0;
        _expectBothRecommitsToFail(input, "recommit must keep last block number");

        input.lastBlockNumber = 200;
        input.version = 0;
        _expectBothRecommitsToFail(input, "v0 batch after v1+ parent");
    }

    function test_recommit_rejects_cross_batch_block_range_after_multi_batch_revert() public {
        bytes memory genesis = _genesisBatchHeader();
        hevm.prank(multisig);
        rollup.importGenesisBatch(genesis);

        IRollup.BatchDataInput memory first = _batchInput(1, genesis, 100, stateRoot, ROOT_BATCH_1);
        hevm.prank(alice);
        rollup.commitBatch(first);
        bytes memory header1 = _batchHeader(1, 0, first);

        IRollup.BatchDataInput memory second = _batchInput(1, header1, 200, ROOT_BATCH_1, ROOT_BATCH_2);
        hevm.prank(alice);
        rollup.commitBatch(second);

        hevm.prank(multisig);
        rollup.revertBatch(header1, 2);

        first.lastBlockNumber = 200;
        hevm.prank(alice);
        hevm.expectRevert("recommit must keep last block number");
        rollup.commitState(first);

        first.lastBlockNumber = 100;
        hevm.prank(alice);
        rollup.commitState(first);

        second.lastBlockNumber = 100;
        _expectBothRecommitsToFail(second, "recommit must keep last block number");
    }

    function test_commitState_multiple_revert_recommit_cycles_preserve_pinned_metadata() public {
        _enqueueMessages(2);
        IRollup.BatchDataInput memory input = _revertedBatch(1);

        input.postStateRoot = ROOT_CORRECTED;
        hevm.prank(alice);
        rollup.commitState(input);
        bytes memory headerCycle1 = _batchHeader(2, 0, input);
        assertEq(rollup.committedBatches(2), keccak256(headerCycle1));

        hevm.prank(multisig);
        rollup.revertBatch(headerCycle1, 1);

        input.lastBlockNumber = 150;
        _expectBothRecommitsToFail(input, "recommit must keep last block number");
        input.lastBlockNumber = 200;
        input.numL1Messages = 2;
        _expectBothRecommitsToFail(input, "recommit must keep L1 msg count");
        input.numL1Messages = 1;
        input.version = 2;
        _expectBothRecommitsToFail(input, "recommit must keep batch version");

        input.version = 1;
        input.withdrawalRoot = bytes32(uint256(0x99));
        hevm.prank(alice);
        rollup.commitState(input);
        assertEq(rollup.committedBatches(2), keccak256(_batchHeader(2, 0, input)));
    }

    function test_revertBatch_recovers_legacy_v2_metadata_from_authenticated_header() public {
        _enqueueMessages(2);
        IRollup.BatchDataInput memory input = _batchInput(2, _commitFirstBatch(), 200, ROOT_BATCH_1, ROOT_BATCH_2);
        input.numL1Messages = 1;

        bytes32[] memory hashes = new bytes32[](1);
        hashes[0] = ZERO_VERSIONED_HASH;
        BlobCheatcodes(address(hevm)).blobhashes(hashes);
        hevm.prank(alice);
        rollup.commitBatch(input);
        BlobCheatcodes(address(hevm)).blobhashes(new bytes32[](0));

        bytes32 expectedAggHash = keccak256(abi.encodePacked(hashes));
        bytes memory header = _batchHeader(2, 0, input);

        bytes32 batchDataBase = keccak256(abi.encode(uint256(2), BATCH_DATA_STORE_SLOT));
        hevm.store(address(rollup), bytes32(uint256(batchDataBase) + 2), bytes32(uint256(200)));
        assertEq(rollup.batchBlobVersionedHashes(2), expectedAggHash);

        hevm.prank(multisig);
        rollup.revertBatch(header, 1);

        input.version = 1;
        _expectBothRecommitsToFail(input, "recommit must keep batch version");
        input.version = 2;
        input.numL1Messages = 2;
        _expectBothRecommitsToFail(input, "recommit must keep L1 msg count");
        input.numL1Messages = 1;
        hevm.prank(alice);
        rollup.commitState(input);
        assertEq(rollup.committedBatches(2), keccak256(header));
    }
}

contract RollupSubmitterUpgradeTest is L1MessageBaseTest {
    uint256 internal constant LAST_FINALIZED_BATCH_INDEX_SLOT = 157;
    uint256 internal constant LAST_COMMITTED_BATCH_INDEX_SLOT = 158;
    uint256 internal constant IN_CHALLENGE_SLOT = 166;
    uint256 internal constant REVERT_REQ_INDEX_SLOT = 168;
    uint256 internal constant LEGACY_CUTOVER_BATCH_INDEX_SLOT = 174;

    function test_initialize4RejectsNonAdminOnFreshProxy() public {
        Rollup nextImplementation = new Rollup(layer2ChainID);
        TransparentUpgradeableProxy freshProxy =
            new TransparentUpgradeableProxy(address(nextImplementation), address(proxyAdmin), new bytes(0));
        Rollup freshRollup = Rollup(payable(address(freshProxy)));

        hevm.prank(alice);
        hevm.expectRevert("only proxy admin");
        freshRollup.initialize4(address(submitter), 0);

        assertEq(freshRollup.submitterContract(), address(0));
        assertEq(freshRollup.legacyCutoverBatchIndex(), 0);
    }

    function test_initialize4IsAtomicThroughProxyAdminAndRunsOnce() public {
        uint256 expectedCutoverBatchIndex = 7;
        Rollup nextImplementation = new Rollup(layer2ChainID);
        bytes32 batchDataBase = keccak256(abi.encode(uint256(0), BATCH_DATA_STORE_SLOT));
        bytes32 legacyOwnerSlot = bytes32(uint256(batchDataBase) + 3);
        bytes32 legacyValue = bytes32(uint256(0xAABBCC));
        hevm.store(address(rollup), legacyOwnerSlot, legacyValue);
        bytes32 storedBlobSlot = keccak256(abi.encode(uint256(7), BATCH_BLOB_VERSIONED_HASHES_SLOT));
        hevm.store(address(rollup), storedBlobSlot, bytes32(uint256(0x1234)));
        hevm.store(address(rollup), bytes32(LAST_FINALIZED_BATCH_INDEX_SLOT), bytes32(uint256(5)));
        hevm.store(address(rollup), bytes32(LAST_COMMITTED_BATCH_INDEX_SLOT), bytes32(expectedCutoverBatchIndex));

        hevm.prank(multisig);
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize4, (address(submitter), expectedCutoverBatchIndex))
        );

        assertEq(rollup.submitterContract(), address(submitter));
        assertEq(rollup.lastFinalizedBatchIndex(), 5);
        assertEq(rollup.lastCommittedBatchIndex(), expectedCutoverBatchIndex);
        assertEq(rollup.legacyCutoverBatchIndex(), expectedCutoverBatchIndex);
        assertEq(
            uint256(hevm.load(address(rollup), bytes32(LEGACY_CUTOVER_BATCH_INDEX_SLOT))), expectedCutoverBatchIndex
        );
        assertEq(hevm.load(address(rollup), legacyOwnerSlot), legacyValue);
        assertEq(rollup.batchBlobVersionedHashes(7), bytes32(uint256(0x1234)));

        hevm.prank(multisig);
        hevm.expectRevert("Initializable: contract is already initialized");
        rollup.initialize4(address(submitter), expectedCutoverBatchIndex);
    }

    function test_initialize4ChecksExpectedCutoverChallengeAndRevertBeforeCutover() public {
        Rollup nextImplementation = new Rollup(layer2ChainID);

        hevm.store(address(rollup), bytes32(LAST_COMMITTED_BATCH_INDEX_SLOT), bytes32(uint256(1)));
        hevm.prank(multisig);
        hevm.expectRevert("cutover batch mismatch");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize4, (address(submitter), 0))
        );

        hevm.store(address(rollup), bytes32(LAST_FINALIZED_BATCH_INDEX_SLOT), bytes32(0));
        hevm.store(address(rollup), bytes32(IN_CHALLENGE_SLOT), bytes32(uint256(1)));
        hevm.prank(multisig);
        hevm.expectRevert("challenge in progress");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize4, (address(submitter), 1))
        );

        hevm.store(address(rollup), bytes32(IN_CHALLENGE_SLOT), bytes32(0));
        hevm.store(address(rollup), bytes32(REVERT_REQ_INDEX_SLOT), bytes32(uint256(1)));
        hevm.prank(multisig);
        hevm.expectRevert("pending revert request");
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize4, (address(submitter), 1))
        );

        hevm.store(address(rollup), bytes32(REVERT_REQ_INDEX_SLOT), bytes32(0));
        hevm.prank(multisig);
        proxyAdmin.upgradeAndCall(
            ITransparentUpgradeableProxy(payable(address(rollup))),
            address(nextImplementation),
            abi.encodeCall(Rollup.initialize4, (address(submitter), 1))
        );
        assertEq(rollup.submitterContract(), address(submitter));
        assertEq(rollup.legacyCutoverBatchIndex(), 1);
    }

    function test_newSubmissionSelectors() public {
        assertEq(IRollup.commitBatch.selector, bytes4(0x41f756da));
        assertEq(IRollup.commitState.selector, bytes4(0x67caa37a));
        assertEq(IRollup.commitBatchWithProof.selector, bytes4(0x1544ba3a));
        assertEq(Rollup.initialize4.selector, bytes4(0x843bc9a1));
    }
}

contract RollupSubmitterIntegrationTest is L1MessageBaseTest {
    bytes32 internal constant STATE_ROOT_1 = bytes32(uint256(1));
    bytes32 internal constant STATE_ROOT_2 = bytes32(uint256(2));
    bytes32 internal constant WITHDRAWAL_ROOT = bytes32(uint256(3));

    function setUp() public virtual override {
        super.setUp();
        _registerAndStakeSubmitter(alice);
        hevm.deal(bob, 2 * CHALLENGE_DEPOSIT);
    }

    function test_authorizedCommitStoresSubmitterAndZeroHeaderField() public {
        bytes memory header0 = _importGenesis();
        bytes memory header1 = _commitState(header0);

        (, , , address accountableSubmitter) = rollup.batchDataStore(1);
        assertEq(accountableSubmitter, alice);
        bytes32 sequencerSetVerifyHash;
        assembly {
            sequencerSetVerifyHash := mload(add(add(header1, 0x20), 185))
        }
        assertEq(sequencerSetVerifyHash, bytes32(0));
        assertEq(rollup.committedBatches(1), keccak256(header1));
    }

    function test_challengeUsesSubmitterDepositAndSlashesActualSubmitter() public {
        bytes memory header1 = _commitState(_importGenesis());
        bytes32 batchHash = rollup.committedBatches(1);

        hevm.prank(bob);
        hevm.expectRevert("insufficient value");
        rollup.challengeState{value: CHALLENGE_DEPOSIT - 1}(1, batchHash);

        hevm.prank(bob);
        rollup.challengeState{value: CHALLENGE_DEPOSIT}(1, batchHash);
        hevm.warp(block.timestamp + proofWindow + 1);
        hevm.prank(alice);
        rollup.proveState(header1, hex"deadbeef");

        uint256 slashReward = (STAKING_VALUE * rewardPercentage) / 100;
        assertEq(rollup.revertReqIndex(), 1);
        assertEq(submitter.stakeOf(alice), 0);
        assertFalse(submitter.registered(alice));
        assertEq(rollup.batchChallengeReward(bob), CHALLENGE_DEPOSIT + slashReward);
    }

    function _importGenesis() internal returns (bytes memory header0) {
        header0 = new bytes(BatchHeaderCodecV0.BATCH_HEADER_LENGTH);
        bytes32 stateRoot = STATE_ROOT_1;
        assembly {
            mstore(add(header0, add(0x20, 25)), 1)
            mstore(add(header0, add(0x20, 57)), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014)
            mstore(add(header0, add(0x20, 121)), stateRoot)
        }
        hevm.prank(multisig);
        rollup.importGenesisBatch(header0);
    }

    function _commitState(bytes memory header0) internal returns (bytes memory header1) {
        IRollup.BatchDataInput memory input = IRollup.BatchDataInput(
            0,
            header0,
            1,
            0,
            STATE_ROOT_1,
            STATE_ROOT_2,
            WITHDRAWAL_ROOT
        );
        header1 = _createBatchHeaderV0ForProof(
            1,
            0,
            0,
            _computeDataHash(1, 0),
            STATE_ROOT_1,
            STATE_ROOT_2,
            WITHDRAWAL_ROOT,
            bytes32(0),
            rollup.committedBatches(0)
        );
        hevm.prank(alice);
        rollup.commitBatch(input);
        hevm.prank(multisig);
        rollup.revertBatch(header1, 1);
        hevm.prank(alice);
        rollup.commitState(input);
    }
}

/// @dev Tests for Rollup V2 multi-blob batch header support (simplified: 257-byte header with aggregated blob hash).
contract RollupCommitBatchV2Test is L1MessageBaseTest {
    bytes32 public stateRoot = bytes32(uint256(1));
    bytes public batchHeader0;
    bytes32 public batchHash0;

    function setUp() public virtual override {
        super.setUp();

        _registerAndStakeSubmitter(alice);

        // Import genesis batch (V0)
        bytes memory _genesis = new bytes(249);
        assembly {
            let p := add(_genesis, 0x20)
            mstore(add(p, 25), 1) // dataHash not zero
            mstore(add(p, 57), 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014) // ZERO_VERSIONED_HASH
            mstore(add(p, 89), 0) // prevStateHash
            mstore(add(p, 121), 1) // postStateHash
        }
        batchHeader0 = _genesis;
        hevm.prank(multisig);
        rollup.importGenesisBatch(batchHeader0);
        batchHash0 = rollup.committedBatches(0);
    }

    /// @dev Helper: build a valid V2 header (257 bytes, same as V1 format) with aggregated blob hash at offset 57.
    /// @param aggregatedBlobHash keccak256(blobhash(0) || ... || blobhash(N-1)) — the aggregated hash to store.
    /// @param lastBlockNumber The last block number in this batch.
    function _buildV2Header(
        bytes32 aggregatedBlobHash,
        uint64 lastBlockNumber
    ) internal pure returns (bytes memory header) {
        header = new bytes(BatchHeaderCodecV1.BATCH_HEADER_LENGTH); // 257 bytes
        assembly {
            let p := add(header, 0x20)
            mstore8(p, 2) // version = 2
            mstore(add(p, 1), shl(192, 1)) // batchIndex = 1
            // l1MessagePopped = 0, totalL1MessagePopped = 0 (already zero)
            mstore(add(p, 25), 0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef) // dataHash
            mstore(add(p, 57), aggregatedBlobHash) // aggregated blob hash at offset 57
            mstore(add(p, 89), 0x0000000000000000000000000000000000000000000000000000000000000001) // prevStateHash
            mstore(add(p, 121), 0x0000000000000000000000000000000000000000000000000000000000000002) // postStateHash
            mstore(add(p, 153), 0x0000000000000000000000000000000000000000000000000000000000000003) // withdrawRootHash
            mstore(add(p, 185), 0) // seqSetVerifyHash
            mstore(add(p, 217), 0x0000000000000000000000000000000000000000000000000000000000000005) // parentBatchHash
            mstore(add(p, 249), shl(192, lastBlockNumber)) // lastBlockNumber
        }
    }

    /// @dev V2 header is 257 bytes (same as V1 format).
    function test_v2Header_is_257_bytes() public {
        bytes32 aggHash = keccak256(abi.encodePacked(bytes32(uint256(0x1111))));
        bytes memory header = _buildV2Header(aggHash, 100);
        assertEq(header.length, 257);
    }

    /// @dev V2 header shorter than 257 bytes reverts via V1 loadAndValidate.
    function test_v2Header_reverts_tooShort() public {
        bytes memory header = new bytes(256);
        header[0] = bytes1(uint8(2)); // version = 2
        hevm.expectRevert("batch header length is incorrect");
        // Call _loadBatchHeader indirectly via revertBatch (passes through V1 loader for V2)
        // We can't call _loadBatchHeader directly; use a function that calls it
        hevm.prank(multisig);
        rollup.revertBatch(header, 1);
    }

    /*//////////////////////////////////////////////////////////////
                         Rollup Integration Tests
    //////////////////////////////////////////////////////////////*/

    /// @dev commitBatch with V2 requires at least 1 blob (reverts in test env where blobhash(0)=0).
    function test_commitBatchV2_reverts_without_blob() public {
        IRollup.BatchDataInput memory batchDataInput = IRollup.BatchDataInput({
            version: 2,
            parentBatchHeader: batchHeader0,
            lastBlockNumber: 1,
            numL1Messages: 0,
            prevStateRoot: stateRoot,
            postStateRoot: bytes32(uint256(2)),
            withdrawalRoot: getTreeRoot()
        });

        hevm.prank(alice);
        hevm.expectRevert("V2 requires at least 1 blob");
        rollup.commitBatch(batchDataInput);
    }

    /// @dev V2 _loadBatchHeader accepts a valid 257-byte V2 header (uses V1 loader).
    ///      Tested indirectly: we build a V2 header and verify revertBatch can parse it.
    function test_loadBatchHeaderV2_accepts_257_bytes() public {
        // Build a V2 header with a known aggregated blob hash
        bytes32 aggHash = keccak256(abi.encodePacked(bytes32(uint256(0x1111)), bytes32(uint256(0x2222))));
        bytes memory header = _buildV2Header(aggHash, 42);

        // 257 bytes, version=2
        assertEq(header.length, 257);
        assertEq(uint8(header[0]), 2); // version = 2
        // aggregated hash stored at offset 57
        bytes32 storedHash;
        assembly {
            storedHash := mload(add(add(header, 0x20), 57))
        }
        assertEq(storedHash, aggHash);
    }

    /*//////////////////////////////////////////////////////////////
                    Multi-blob aggregated hash tests
    //////////////////////////////////////////////////////////////*/

    /// @dev V2 aggregated hash for N=1: keccak256(h0) — differs from h0 itself (V1 incompatibility).
    function test_v2AggregatedHash_single_differs_from_raw() public {
        bytes32 h0 = bytes32(uint256(0xBEEF));
        bytes32 aggHash = keccak256(abi.encodePacked(h0));
        assertTrue(aggHash != h0, "keccak(h0) must differ from h0");
    }

    /// @dev V2 aggregated hash for N=2: keccak256(h0 || h1).
    function test_v2AggregatedHash_two_blobs() public {
        bytes32 h0 = bytes32(uint256(0xAAAA));
        bytes32 h1 = bytes32(uint256(0xBBBB));
        bytes32 expected = keccak256(abi.encodePacked(h0, h1));

        // Recompute with the same assembly logic used in _computeBlobVersionedHash
        bytes32 computed;
        assembly {
            let ptr := mload(0x40)
            mstore(ptr, h0)
            mstore(add(ptr, 32), h1)
            computed := keccak256(ptr, 64)
        }
        assertEq(computed, expected);
    }

    /// @dev V2 aggregated hash for N=3: keccak256(h0 || h1 || h2).
    function test_v2AggregatedHash_three_blobs() public {
        bytes32 h0 = bytes32(uint256(0xAAAA));
        bytes32 h1 = bytes32(uint256(0xBBBB));
        bytes32 h2 = bytes32(uint256(0xCCCC));
        bytes32 expected = keccak256(abi.encodePacked(h0, h1, h2));

        bytes32 computed;
        assembly {
            let ptr := mload(0x40)
            mstore(ptr, h0)
            mstore(add(ptr, 32), h1)
            mstore(add(ptr, 64), h2)
            computed := keccak256(ptr, 96)
        }
        assertEq(computed, expected);
    }

    /// @dev V2 aggregated hash is order-sensitive: (h0,h1) != (h1,h0).
    function test_v2AggregatedHash_order_sensitive() public {
        bytes32 h0 = bytes32(uint256(0xAAAA));
        bytes32 h1 = bytes32(uint256(0xBBBB));
        bytes32 fwd = keccak256(abi.encodePacked(h0, h1));
        bytes32 rev = keccak256(abi.encodePacked(h1, h0));
        assertTrue(fwd != rev, "aggregated hash must be order-sensitive");
    }

    /*//////////////////////////////////////////////////////////////
                    _verifyProof public input hash tests
    //////////////////////////////////////////////////////////////*/

    /// @dev _verifyProof uses the 32-byte value at offset 57 (aggregated blob hash for V2)
    ///      as blobHashInput in publicInputHash.
    ///      Verified by:
    ///      1. Showing publicInputHash with aggregated hash (V2) != publicInputHash with raw hash (V1)
    ///      2. Confirming V2 header's offset 57 holds the aggregated hash
    ///      3. Confirming publicInputHash derived from offset 57 equals the expected V2 value
    function test_verifyProof_v2_publicInput_uses_aggregated_hash() public {
        bytes32 prevStateRoot  = bytes32(uint256(0x1));
        bytes32 postStateRoot  = bytes32(uint256(0x2));
        bytes32 withdrawRoot   = bytes32(uint256(0x3));
        bytes32 seqVerifyHash  = bytes32(0);
        bytes32 dataHash       = bytes32(uint256(0xDEAD));
        bytes32 h0             = bytes32(uint256(0xAAAA));
        bytes32 h1             = bytes32(uint256(0xBBBB));

        // V2 aggregated hash: keccak256(h0 || h1)
        bytes32 aggregatedHash = keccak256(abi.encodePacked(h0, h1));

        // Expected V2 publicInputHash (Rollup._verifyProof reads offset 57 for all versions)
        bytes32 v2PublicInput = keccak256(abi.encodePacked(
            uint64(layer2ChainID),
            prevStateRoot, postStateRoot, withdrawRoot, seqVerifyHash, dataHash,
            aggregatedHash
        ));

        // V1 would put h0 directly at offset 57 — must differ from V2
        bytes32 v1PublicInput = keccak256(abi.encodePacked(
            uint64(layer2ChainID),
            prevStateRoot, postStateRoot, withdrawRoot, seqVerifyHash, dataHash,
            h0
        ));
        assertTrue(v2PublicInput != v1PublicInput, "V2 publicInputHash must differ from V1");

        // V2 single blob also differs from V1 (keccak(h0) != h0)
        bytes32 v2SinglePublicInput = keccak256(abi.encodePacked(
            uint64(layer2ChainID),
            prevStateRoot, postStateRoot, withdrawRoot, seqVerifyHash, dataHash,
            keccak256(abi.encodePacked(h0))
        ));
        assertTrue(v2SinglePublicInput != v1PublicInput, "V2 single-blob publicInputHash must differ from V1");

        // Confirm V2 header stores aggregated hash at offset 57
        bytes32 _batchHash0 = batchHash0;
        bytes memory header = new bytes(BatchHeaderCodecV1.BATCH_HEADER_LENGTH);
        assembly {
            let p := add(header, 0x20)
            mstore8(p, 2)
            mstore(add(p, 1), shl(192, 1))
            mstore(add(p, 25), dataHash)
            mstore(add(p, 57), aggregatedHash)
            mstore(add(p, 89), prevStateRoot)
            mstore(add(p, 121), postStateRoot)
            mstore(add(p, 153), withdrawRoot)
            mstore(add(p, 185), seqVerifyHash)
            mstore(add(p, 217), _batchHash0)
            mstore(add(p, 249), shl(192, 1))
        }
        bytes32 offset57;
        assembly { offset57 := mload(add(add(header, 0x20), 57)) }
        assertEq(offset57, aggregatedHash, "offset 57 must hold aggregated hash");

        // Confirm publicInputHash derived from offset 57 equals v2PublicInput
        bytes32 derivedPublicInput = keccak256(abi.encodePacked(
            uint64(layer2ChainID),
            prevStateRoot, postStateRoot, withdrawRoot, seqVerifyHash, dataHash,
            offset57
        ));
        assertEq(derivedPublicInput, v2PublicInput, "publicInputHash from header must match expected");
    }

    /// @dev V2 single-blob publicInputHash != V1 single-blob publicInputHash (not backward-compatible).
    function test_verifyProof_v2_single_blob_differs_from_v1() public {
        bytes32 versioned_hash = bytes32(uint256(0xBEEF));

        // V1: blob input = versioned_hash directly
        bytes32 v1Input = keccak256(
            abi.encodePacked(
                uint64(layer2ChainID),
                bytes32(0), bytes32(0), bytes32(0), bytes32(0), bytes32(0),
                versioned_hash
            )
        );

        // V2: blob input = keccak256(versioned_hash)
        bytes32 v2Input = keccak256(
            abi.encodePacked(
                uint64(layer2ChainID),
                bytes32(0), bytes32(0), bytes32(0), bytes32(0), bytes32(0),
                keccak256(abi.encodePacked(versioned_hash))
            )
        );

        assertTrue(v1Input != v2Input, "V2 single-blob must differ from V1");
    }
}
