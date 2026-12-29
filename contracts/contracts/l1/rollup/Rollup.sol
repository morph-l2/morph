// SPDX-License-Identifier: MIT
pragma solidity =0.8.24;

import {SafeCast} from "@openzeppelin/contracts/utils/math/SafeCast.sol";
import {OwnableUpgradeable} from "@openzeppelin/contracts-upgradeable/access/OwnableUpgradeable.sol";
import {PausableUpgradeable} from "@openzeppelin/contracts-upgradeable/security/PausableUpgradeable.sol";
import {BatchHeaderCodecV0} from "../../libraries/codec/BatchHeaderCodecV0.sol";
import {BatchHeaderCodecV1} from "../../libraries/codec/BatchHeaderCodecV1.sol";

import {IRollupVerifier} from "../../libraries/verifier/IRollupVerifier.sol";
import {IL1MessageQueue} from "./IL1MessageQueue.sol";
import {IRollup} from "./IRollup.sol";
import {ISubmitter} from "./ISubmitter.sol";

// solhint-disable no-inline-assembly
// solhint-disable reason-string

/// @title Rollup
/// @notice This contract maintains data for the Morph rollup.
contract Rollup is IRollup, OwnableUpgradeable, PausableUpgradeable {
    /*************
     * Constants *
     *************/

    /// @notice The zero versioned hash.
    bytes32 internal constant ZERO_VERSIONED_HASH = 0x010657f37554c781402a22917dee2f75def7ab966d7b770905398eba3c444014;

    /// @dev Bit offsets above the original uint64 height in BatchData.packedMetadata.
    uint256 private constant MESSAGE_COUNT_SHIFT = 64;
    uint256 private constant VERSION_TAG_SHIFT = 128;

    /// @notice EIP-1967 storage slot containing the current proxy admin.
    bytes32 private constant EIP1967_PROXY_ADMIN_SLOT =
        0xb53127684a568b3173ae13b9f8a6016e243e63b6e8ee1178d6a717850b5d6103;

    /// @notice Hard capacity including the last finalized parent. See currentRingSize for the active size.
    uint256 public constant BATCH_RING_SIZE = 16384;
    uint16 private constant INITIAL_RING_SIZE = 1024;

    /// @dev Bound both absolute deadlines at commit and lifetime challenge delay. Their sum then
    ///      fits in 129 bits, even for a non-target batch whose deadline is decoded only later.
    uint256 private constant MAX_TIME = type(uint128).max;

    /// @notice The chain id of the corresponding layer 2 chain.
    uint64 public immutable LAYER_2_CHAIN_ID;

    /***********
     * Structs *
     ***********/

    /// @dev The data of a batch that is only needed until the batch is finalized.
    /// @param data                 The batch data used by the challenge and finalization logic.
    /// @param committedStateRoot   The post state root of the batch.
    /// @param blobVersionedHash    The blob versioned hash of the batch, kept so a reverted batch can be
    ///                             committed again without carrying the blob.
    struct BatchRingEntry {
        BatchData data;
        bytes32 committedStateRoot;
        bytes32 blobVersionedHash;
    }

    /*************
     * Variables *
     *************/

    /// @notice Submitter registration and staking contract.
    /// @dev Occupies the legacy staking dependency's storage slot.
    address public submitterContract;

    /// @notice Batch challenge time.
    uint256 public finalizationPeriodSeconds;

    /// @notice The time when zkProof was generated and executed.
    uint256 public proofWindow;

    /// @notice The maximum number of transactions allowed in each chunk. Deprecated.
    uint256 public __maxNumTxInChunk;

    /// @notice The address of L1MessageQueue.
    address public messageQueue;

    /// @notice The address of RollupVerifier.
    address public verifier;

    /// @inheritdoc IRollup
    uint256 public override lastFinalizedBatchIndex;

    /// @inheritdoc IRollup
    uint256 public override lastCommittedBatchIndex;

    /// @notice Whether an account is a challenger.
    mapping(address challengerAddress => bool isChallenger) public isChallenger;

    /// @inheritdoc IRollup
    mapping(uint256 batchIndex => bytes32 stateRoot) public override finalizedStateRoots;

    /// @notice Store committed batch hash.
    mapping(uint256 batchIndex => bytes32 batchHash) public override committedBatches;

    /// @dev Batch data of the batches below `batchRingStartIndex`, keyed by batch index and cleared on
    ///      finalization. Read the data of any batch through `batchDataStore(uint256)`.
    /// @custom:oz-renamed-from _batchDataStore
    mapping(uint256 batchIndex => BatchData) private _legacyBatchDataStore;

    /// @notice Store the withdrawalRoot.
    mapping(bytes32 withdrawalRoot => bool exist) public withdrawalRoots;

    /// @notice Store Challenge Information.
    mapping(uint256 batchIndex => BatchChallenge) public challenges;

    /// @notice Store Challenge reward information.
    mapping(address owner => uint256 amount) public batchChallengeReward;

    /// @notice Whether in challenge
    bool public inChallenge;

    /// @notice The batch being challenged
    uint256 public batchChallenged;

    /// @notice The index of the revert request.
    uint256 public revertReqIndex;

    /// @notice percentage awarded to prover
    uint256 public proofRewardPercent;

    /// @notice prove remaining
    uint256 public proveRemaining;

    /// @dev Committed state roots of the batches below `batchRingStartIndex`, keyed by batch index and
    ///      cleared on finalization. Read the root of any batch through `committedStateRoots(uint256)`.
    /// @custom:oz-renamed-from committedStateRoots
    mapping(uint256 batchIndex => bytes32 stateRoot) private _legacyCommittedStateRoots;

    /// @notice The delay period for permissionless batch submission.
    /// @dev After this period, anyone can submit batches if sequencers are offline or censoring.
    uint256 public rollupDelayPeriod;

    /// @dev Blob versioned hashes of the batches below `batchRingStartIndex`, keyed by batch index and
    ///      cleared on finalization. Preserved across revertBatch so recommit can reuse.
    ///      Read the hash of any batch through `batchBlobVersionedHashes(uint256)`.
    /// @dev Placed after rollupDelayPeriod for upgrade-safe storage layout (forward compatibility).
    /// @custom:oz-renamed-from batchBlobVersionedHashes
    mapping(uint256 batchIndex => bytes32 blobVersionedHash) private _legacyBatchBlobVersionedHashes;

    /// @inheritdoc IRollup
    /// @dev Appended to Rollup's own storage layout. This is an audit marker; transition safety relies on the cutover runbook.
    uint256 public override legacyCutoverBatchIndex;

    /// @notice The first batch index whose per-batch data is kept in the storage ring.
    /// @dev Zero until the ring is started. Batches below this index keep using the legacy mappings.
    uint64 public batchRingStartIndex;

    /// @notice The highest batch index that has ever been reverted.
    /// @dev A reverted batch keeps its blob versioned hash in storage until it is committed again.
    uint64 public highestRevertedBatchIndex;

    /// @notice Zero before activation, then doubles from 1024 to 16384. Never shrinks on rollback.
    uint16 public currentRingSize;

    /// @dev Four 16-bit growth phases, newest in the low bits. Packed with the indices in slot 175.
    uint64 private _ringPhases;

    /// @dev Per-batch data from `batchRingStartIndex` on, keyed by `_ringIndex`.
    mapping(uint256 ringIndex => BatchRingEntry) private _batchRing;

    /// @dev Sum of proof windows at challenge start, including cancelled challenges. Starts at zero
    ///      so existing absolute deadlines need no migration, even during an active challenge.
    int256 private _cumulativeChallengeDelay;

    /**********************
     * Function Modifiers *
     **********************/

    /// @notice Only an active submitter is allowed.
    modifier onlyActiveSubmitter() {
        require(ISubmitter(submitterContract).isActive(_msgSender()), "only active submitter allowed");
        _;
    }

    /// @notice Only challenger allowed.
    modifier onlyChallenger() {
        require(isChallenger[_msgSender()], "only challenger allowed");
        _;
    }

    /// @notice Modifier to ensure that there is no pending revert request.
    modifier nonReqRevert() {
        require(revertReqIndex == 0, "pending revert request");
        _;
    }

    /***************
     * Constructor *
     ***************/

    /// @notice constructor
    /// @param _chainID The chain ID
    constructor(uint64 _chainID) {
        LAYER_2_CHAIN_ID = _chainID;
        _disableInitializers();
    }

    /// @notice Allow the contract to receive ETH.
    receive() external payable {}

    /***************
     * Initializer *
     ***************/

    /// @notice initializer
    /// @param _submitterContract         submitter contract
    /// @param _messageQueue              message queue
    /// @param _verifier                  verifier
    /// @param _finalizationPeriodSeconds finalization period seconds
    /// @param _proofWindow               proof window
    function initialize(
        address _submitterContract,
        address _messageQueue,
        address _verifier,
        uint256 _finalizationPeriodSeconds,
        uint256 _proofWindow,
        uint256 _proofRewardPercent
    ) public initializer {
        if (_messageQueue == address(0) || _verifier == address(0)) {
            revert ErrZeroAddress();
        }
        require(_submitterContract != address(0), "invalid submitter contract");

        __Pausable_init();
        __Ownable_init();

        submitterContract = _submitterContract;
        messageQueue = _messageQueue;
        verifier = _verifier;
        finalizationPeriodSeconds = _finalizationPeriodSeconds;
        proofWindow = _proofWindow;
        proofRewardPercent = _proofRewardPercent;
        // A new deployment keeps per-batch data in the ring from the first batch on.
        // The genesis batch (index 0) uses the legacy mappings.
        _startBatchRing(1);
        emit UpdateVerifier(address(0), _verifier);
        emit UpdateFinalizationPeriodSeconds(0, _finalizationPeriodSeconds);
        emit UpdateProofWindow(0, _proofWindow);
        emit UpdateProofRewardPercent(0, _proofRewardPercent);
    }

    function initialize2(bytes32 _prevStateRoot) external reinitializer(2) {
        require(_getInitializedVersion() == 2, "must have initialized!");
        require(_prevStateRoot != bytes32(0), "can not set state root with bytes32(0)!");

        // A batch kept in the storage ring always has its state root stored when it is committed.
        uint256 _lastCommitted = lastCommittedBatchIndex;
        if (
            !_inBatchRing(_lastCommitted, batchRingStartIndex) &&
            _legacyCommittedStateRoots[_lastCommitted] == bytes32(0)
        ) {
            _legacyCommittedStateRoots[_lastCommitted] = _prevStateRoot;
        }
    }

    /// @notice Initializer for upgrade to version 3.
    /// @param _rollupDelayPeriod The delay period for permissionless batch submission.
    function initialize3(uint256 _rollupDelayPeriod) external reinitializer(3) {
        require(_rollupDelayPeriod != 0, "invalid rollup delay period");
        rollupDelayPeriod = _rollupDelayPeriod;
        emit UpdateRollupDelayPeriod(0, _rollupDelayPeriod);
    }

    /// @notice One-time cutover from the legacy staking address to the Submitter proxy.
    /// @dev Called atomically through the existing ProxyAdmin upgradeAndCall flow.
    /// @param _newSubmitter The new Submitter proxy.
    /// @param _expectedLegacyCutoverBatchIndex The last committed batch expected by the cutover operator.
    function initialize4(address _newSubmitter, uint256 _expectedLegacyCutoverBatchIndex) external reinitializer(4) {
        require(_msgSender() == _getProxyAdmin(), "only proxy admin");
        require(_newSubmitter != address(0) && _newSubmitter.code.length > 0, "invalid submitter");
        require(lastCommittedBatchIndex == _expectedLegacyCutoverBatchIndex, "cutover batch mismatch");
        require(!inChallenge, "challenge in progress");
        require(revertReqIndex == 0, "pending revert request");

        legacyCutoverBatchIndex = _expectedLegacyCutoverBatchIndex;
        emit SubmitterContractUpdated(submitterContract, _newSubmitter, _expectedLegacyCutoverBatchIndex);
        submitterContract = _newSubmitter;
    }

    /// @notice One-time switch of an existing deployment to the per-batch storage ring.
    /// @dev Called atomically through the existing ProxyAdmin upgradeAndCall flow.
    ///      Batches committed before the call keep their data in the legacy mappings until they are
    ///      finalized. Every later batch uses the ring.
    function initialize5() external reinitializer(5) {
        require(_msgSender() == _getProxyAdmin(), "only proxy admin");
        require(batchRingStartIndex == 0, "batch ring already started");

        // This initializer makes initialize4 unusable. A deployment that still depends on the legacy
        // staking contract, which does not answer the Submitter interface, must run initialize4 first.
        try ISubmitter(submitterContract).isActive(address(0)) returns (bool) {} catch {
            revert("submitter cutover required");
        }

        // A reverted batch that has not been committed again would move to the ring while the blob
        // versioned hash needed to commit it again stays in the legacy mapping.
        uint256 _startBatchIndex = lastCommittedBatchIndex + 1;
        require(_legacyBatchBlobVersionedHashes[_startBatchIndex] == bytes32(0), "reverted batch awaits recommit");

        // The first batch in the ring can only be committed while fewer than BATCH_RING_SIZE - 1 batches
        // await finalization. Starting the ring with more would stop every commit until enough of them
        // are finalized.
        require(_startBatchIndex - lastFinalizedBatchIndex < BATCH_RING_SIZE, "too many unfinalized batches");

        _startBatchRing(_startBatchIndex);
    }

    /************************
     * Restricted Functions *
     ************************/

    /// @notice Import layer 2 genesis block
    function importGenesisBatch(bytes calldata _batchHeader) external onlyOwner {
        // check whether the genesis batch is imported
        require(finalizedStateRoots[0] == bytes32(0), "genesis batch imported");

        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        // check batch index is 0
        require(_batchIndex == 0, "invalid batch index");
        bytes32 _postStateRoot = BatchHeaderCodecV0.getPostStateHash(memPtr);
        require(_postStateRoot != bytes32(0), "zero state root");
        // check all fields except `dataHash` and `lastBlockHash` are zero
        require(BatchHeaderCodecV0.getL1MessagePopped(memPtr) == 0, "l1 message popped should be 0");
        require(BatchHeaderCodecV0.getDataHash(memPtr) != bytes32(0), "zero data hash");
        require(BatchHeaderCodecV0.getBlobVersionedHash(memPtr) == ZERO_VERSIONED_HASH, "invalid versioned hash");

        committedBatches[_batchIndex] = _batchHash;
        _storeBatch(
            _batchIndex,
            _postStateRoot,
            BatchHeaderCodecV0.getBlobVersionedHash(memPtr),
            BatchData(block.timestamp, block.timestamp, 0, address(0))
        );

        finalizedStateRoots[_batchIndex] = _postStateRoot;
        lastCommittedBatchIndex = _batchIndex;
        lastFinalizedBatchIndex = _batchIndex;

        emit CommitBatch(_batchIndex, _batchHash);
        emit FinalizeBatch(_batchIndex, _batchHash, _postStateRoot, bytes32(0));
    }

    /// @inheritdoc IRollup
    function commitBatch(
        BatchDataInput calldata batchDataInput
    ) external payable override onlyActiveSubmitter nonReqRevert whenNotPaused {
        uint256 _nextBatchIndex = _getNextBatchIndex(batchDataInput);
        require(_storedBlobVersionedHash(_nextBatchIndex) == bytes32(0), "commitBatch requires no stored blob hash");
        if (
            IL1MessageQueue(messageQueue).getFirstUnfinalizedMessageEnqueueTime() + rollupDelayPeriod < block.timestamp
        ) {
            require(batchDataInput.numL1Messages > 0, "l1msg delay");
        }
        bytes32 _blobVersionedHash = _computeBlobVersionedHash(batchDataInput.version);
        _commitBatchWithBatchData(batchDataInput, _msgSender(), _blobVersionedHash);
    }

    /// @inheritdoc IRollup
    /// @notice Commit batch state when blob hash is already stored (recommit after revert without blob).
    function commitState(
        BatchDataInput calldata batchDataInput
    ) external override onlyActiveSubmitter nonReqRevert whenNotPaused {
        require(blobhash(0) == bytes32(0), "commitState must not carry blob");
        uint256 _nextBatchIndex = _getNextBatchIndex(batchDataInput);
        bytes32 _blobVersionedHash = _storedBlobVersionedHash(_nextBatchIndex);
        require(_blobVersionedHash != bytes32(0), "no stored blob hash for this batch");
        // A pinned zero-message batch cannot take messages that became overdue after its original commit.
        // Restore it first; commitBatch still enforces the queue delay on new content.
        _checkRecommitMetadata(_nextBatchIndex, batchDataInput, false);
        _commitBatchWithBatchData(batchDataInput, _msgSender(), _blobVersionedHash);
    }

    function _commitBatchWithBatchData(
        BatchDataInput calldata batchDataInput,
        address submitter,
        bytes32 blobVersionedHash
    ) internal {
        require(batchDataInput.version <= 2, "invalid version");
        require(batchDataInput.prevStateRoot != bytes32(0), "previous state root is zero");
        require(batchDataInput.postStateRoot != bytes32(0), "new state root is zero");

        // The overall memory layout in this function is organized as follows
        // +---------------------+-------------------+------------------+
        // | parent batch header | batch data hashes | new batch header |
        // +---------------------+-------------------+------------------+
        // ^                     ^                   ^
        // batchPtr              dataPtr             newBatchPtr (re-use var batchPtr)
        //
        // 1. We copy the parent batch header from calldata to memory starting at batchPtr
        // 2. we store the batch data hash
        // 3. The memory starting at `newBatchPtr` is used to store the new batch header and compute
        //    the batch hash.
        // the variable `batchPtr` will be reused later for the current batch
        (uint256 _batchPtr, bytes32 _parentBatchHash) = _loadBatchHeader(batchDataInput.parentBatchHeader);
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(_batchPtr);
        require(committedBatches[_batchIndex + 1] == bytes32(0), "batch already committed");
        require(_batchIndex == lastCommittedBatchIndex, "incorrect batch index");
        require(committedBatches[_batchIndex] == _parentBatchHash, "incorrect parent batch hash");
        require(_committedStateRoot(_batchIndex) == batchDataInput.prevStateRoot, "incorrect previous state root");

        uint256 _totalL1MessagesPoppedOverall = BatchHeaderCodecV0.getTotalL1MessagePopped(_batchPtr);
        // compute the data hash for batch
        bytes32 dataHash = _commitBatch(
            batchDataInput.lastBlockNumber,
            batchDataInput.numL1Messages,
            _totalL1MessagesPoppedOverall
        );

        unchecked {
            _totalL1MessagesPoppedOverall += batchDataInput.numL1Messages;
        }
        assembly {
            _batchIndex := add(_batchIndex, 1) // increase batch index
        }
        {
            // Determine header length: V0 = 249, V1/V2 = 257
            uint256 _headerLength = BatchHeaderCodecV0.BATCH_HEADER_LENGTH;
            if (batchDataInput.version >= 1) {
                _headerLength = BatchHeaderCodecV1.BATCH_HEADER_LENGTH;
            }
            assembly {
                _batchPtr := mload(0x40)
                mstore(0x40, add(_batchPtr, _headerLength))
            }

            // Store header fields (identical layout for all versions)
            BatchHeaderCodecV0.storeVersion(_batchPtr, batchDataInput.version);
            BatchHeaderCodecV0.storeBatchIndex(_batchPtr, _batchIndex);
            BatchHeaderCodecV0.storeL1MessagePopped(_batchPtr, batchDataInput.numL1Messages);
            BatchHeaderCodecV0.storeTotalL1MessagePopped(_batchPtr, _totalL1MessagesPoppedOverall);
            BatchHeaderCodecV0.storeDataHash(_batchPtr, dataHash);
            BatchHeaderCodecV0.storeBlobVersionedHash(_batchPtr, blobVersionedHash);
            BatchHeaderCodecV0.storePrevStateHash(_batchPtr, batchDataInput.prevStateRoot);
            BatchHeaderCodecV0.storePostStateHash(_batchPtr, batchDataInput.postStateRoot);
            BatchHeaderCodecV0.storeWithdrawRootHash(_batchPtr, batchDataInput.withdrawalRoot);
            BatchHeaderCodecV0.storeSequencerSetVerifyHash(_batchPtr, bytes32(0));
            BatchHeaderCodecV0.storeParentBatchHash(_batchPtr, _parentBatchHash);
            if (batchDataInput.version >= 1) {
                BatchHeaderCodecV1.storeLastBlockNumber(_batchPtr, batchDataInput.lastBlockNumber);
            }

            committedBatches[_batchIndex] = BatchHeaderCodecV0.computeBatchHash(_batchPtr, _headerLength);
            uint256 proveRemainingTime = 0;
            if (inChallenge) {
                // Make the batch finalize time longer than the time required for the current challenge
                proveRemainingTime = proofWindow + challenges[batchChallenged].startTime - block.timestamp;
            }
            // storage batch data for challenge status check
            BatchData memory _data = BatchData(
                block.timestamp,
                _relativeDeadline(block.timestamp + finalizationPeriodSeconds + proveRemainingTime),
                _packBatchMetadata(batchDataInput.lastBlockNumber, _batchPtr),
                submitter
            );
            _storeBatch(_batchIndex, batchDataInput.postStateRoot, blobVersionedHash, _data);

            lastCommittedBatchIndex = _batchIndex;
        }

        emit CommitBatch(_batchIndex, committedBatches[_batchIndex]);
    }

    /// @inheritdoc IRollup
    /// @dev Allows permissionless batch submission when sequencers are offline or censoring.
    ///      Entry conditions: rollup delay OR L1 message queue delay must be met.
    function commitBatchWithProof(
        BatchDataInput calldata batchDataInput,
        bytes calldata _batchHeader,
        bytes calldata _batchProof
    ) external override nonReqRevert whenNotPaused {
        // check delay timing - allow if EITHER batch submission OR L1 message processing is stalled
        // This enables permissionless batch submission when sequencers are offline or censoring
        bool rollupDelay = _batchData(lastCommittedBatchIndex).originTimestamp + rollupDelayPeriod < block.timestamp;

        // Check if L1 message queue is delayed
        bool l1MsgQueueDelayed = IL1MessageQueue(messageQueue).getFirstUnfinalizedMessageEnqueueTime() +
            rollupDelayPeriod <
            block.timestamp;

        if (!rollupDelay && l1MsgQueueDelayed) {
            require(batchDataInput.numL1Messages > 0, "l1msg delay");
        }
        require(rollupDelay || l1MsgQueueDelayed, "invalid timing");
        uint256 _nextBatchIndex = _getNextBatchIndex(batchDataInput);
        bytes32 _blobVersionedHash = _storedBlobVersionedHash(_nextBatchIndex);
        if (_blobVersionedHash != bytes32(0)) {
            require(blobhash(0) == bytes32(0), "must not carry blob when using stored blob hash");
            _checkRecommitMetadata(_nextBatchIndex, batchDataInput, true);
        } else {
            _blobVersionedHash = _computeBlobVersionedHash(batchDataInput.version);
        }
        // A batch committed here has no submitter. In the storage ring the zero address clears the
        // submitter slot of the entry, so the next batch that reuses the entry creates that slot again.
        _commitBatchWithBatchData(batchDataInput, address(0), _blobVersionedHash);

        // get batch data from batch header
        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        // check batch hash
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        require(lastCommittedBatchIndex == _batchIndex, "incorrect batch header");
        require(committedBatches[_batchIndex] == _batchHash, "incorrect batch hash");

        // Override finalizeTimestamp for ZKP-backed immediate finality
        _batchData(_batchIndex).finalizeTimestamp = _relativeDeadline(block.timestamp);

        // verify proof
        _verifyProof(memPtr, _batchProof);
    }

    /// @inheritdoc IRollup
    /// @dev If the owner wants to revert a sequence of batches by sending multiple transactions,
    ///      make sure to revert recent batches first.
    function revertBatch(bytes calldata _batchHeader, uint256 _count) external onlyOwner {
        require(_count > 0, "count must be nonzero");

        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        // check batch hash
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        require(committedBatches[_batchIndex] == _batchHash, "incorrect batch hash");

        // make sure no gap is left when reverting from the ending to the beginning.
        require(committedBatches[_batchIndex + _count] == bytes32(0), "reverting must start from the ending");
        // check finalization
        require(_batchIndex > lastFinalizedBatchIndex, "can only revert unFinalized batch");

        // The reverted batches keep their blob versioned hashes so they can be committed again.
        // Record how far those hashes reach: nothing else tells them apart from older ring entries.
        uint256 _lastCommitted = lastCommittedBatchIndex;
        if (_lastCommitted > highestRevertedBatchIndex) {
            highestRevertedBatchIndex = uint64(_lastCommitted);
        }

        uint256 _newLastCommitted = _batchIndex - 1;
        while (_count > 0) {
            emit RevertBatch(_batchIndex, _batchHash);

            // Unlike hidden ring entries, reverted legacy data stays visible until recommit.
            if (!_inBatchRing(_batchIndex, batchRingStartIndex)) {
                // Only legacy entries can predate recommit metadata. Only the first header is
                // authenticated, so a legacy child must be reverted with its own header first.
                BatchData storage _data = _legacyBatchDataStore[_batchIndex];
                if (
                    _data.packedMetadata >> VERSION_TAG_SHIFT == 0 &&
                    _legacyBatchBlobVersionedHashes[_batchIndex] != bytes32(0)
                ) {
                    require(_batchIndex == BatchHeaderCodecV0.getBatchIndex(memPtr), "revert legacy batch separately");
                    _data.packedMetadata = _packBatchMetadata(uint64(_data.packedMetadata), memPtr);
                }
                _freezeDeadline(_batchIndex);
            }
            committedBatches[_batchIndex] = bytes32(0);
            // if challenge exist and not finished yet, return challenge deposit to challenger
            if (batchInChallenge(_batchIndex)) {
                batchChallengeReward[challenges[_batchIndex].challenger] += challenges[_batchIndex].challengeDeposit;
                inChallenge = false;
            }
            delete challenges[_batchIndex];

            if (revertReqIndex > 0 && _batchIndex == revertReqIndex) {
                revertReqIndex = 0;
            }

            unchecked {
                _batchIndex += 1;
                _count -= 1;
            }
            _batchHash = committedBatches[_batchIndex];
            if (_batchHash == bytes32(0)) {
                break;
            }
        }
        lastCommittedBatchIndex = _newLastCommitted;
    }

    /// @dev challengeState challenges a batch by submitting a deposit.
    function challengeState(
        uint64 batchIndex,
        bytes32 _batchHash
    ) external payable onlyChallenger nonReqRevert whenNotPaused {
        require(!inChallenge, "already in challenge");
        require(lastFinalizedBatchIndex < batchIndex, "batch already finalized");
        require(committedBatches[batchIndex] == _batchHash, "incorrect batch hash");
        require(batchExist(batchIndex), "batch not exist");
        require(challenges[batchIndex].challenger == address(0), "batch already challenged");
        // check challenge window
        require(batchInsideChallengeWindow(batchIndex), "cannot challenge batch outside the challenge window");
        // check challenge amount
        require(msg.value >= ISubmitter(submitterContract).challengeDeposit(), "insufficient value");

        batchChallenged = batchIndex;
        challenges[batchIndex] = BatchChallenge(batchIndex, _msgSender(), msg.value, block.timestamp, false, false);
        emit ChallengeState(batchIndex, _msgSender(), msg.value);

        // Extend all live deadlines at once, cancelling this increment only for the target.
        int256 _increment = SafeCast.toInt256(proofWindow);
        require(_increment <= int256(MAX_TIME) - _cumulativeChallengeDelay, "time overflow");
        _cumulativeChallengeDelay += _increment;
        BatchData storage _target = _batchData(batchIndex);
        _target.finalizeTimestamp = uint256(int256(_target.finalizeTimestamp) - _increment);

        inChallenge = true;
    }

    /// @notice Update proofWindow.
    /// @param _newWindow New proof window.
    function updateProofWindow(uint256 _newWindow) external onlyOwner {
        require(_newWindow > 0 && _newWindow != proofWindow, "invalid new proof window");
        uint256 _oldProofWindow = proofWindow;
        proofWindow = _newWindow;
        emit UpdateProofWindow(_oldProofWindow, proofWindow);
    }

    /// @notice Update finalizationPeriodSeconds.
    /// @param _newPeriod New finalize period seconds.
    function updateFinalizePeriodSeconds(uint256 _newPeriod) external onlyOwner {
        require(_newPeriod > 0 && _newPeriod != finalizationPeriodSeconds, "invalid new finalize period");
        uint256 _oldFinalizationPeriodSeconds = finalizationPeriodSeconds;
        finalizationPeriodSeconds = _newPeriod;
        emit UpdateFinalizationPeriodSeconds(_oldFinalizationPeriodSeconds, finalizationPeriodSeconds);
    }

    /// @notice Update rollupDelayPeriod.
    /// @param _newPeriod New rollup delay period.
    function updateRollupDelayPeriod(uint256 _newPeriod) external onlyOwner {
        require(_newPeriod > 0 && _newPeriod != rollupDelayPeriod, "invalid new rollup delay period");
        uint256 _oldRollupDelayPeriod = rollupDelayPeriod;
        rollupDelayPeriod = _newPeriod;
        emit UpdateRollupDelayPeriod(_oldRollupDelayPeriod, rollupDelayPeriod);
    }

    /// @notice Add an account to the challenger list.
    /// @param _account The address of account to add.
    function addChallenger(address _account) external onlyOwner {
        require(!isChallenger[_account], "account is already a challenger");
        isChallenger[_account] = true;
        emit UpdateChallenger(_account, true);
    }

    /// @notice Remove an account from the challenger list.
    /// @param _account The address of account to remove.
    function removeChallenger(address _account) external onlyOwner {
        require(isChallenger[_account], "account is not a challenger");
        isChallenger[_account] = false;
        emit UpdateChallenger(_account, false);
    }

    /// @notice Update the address verifier contract.
    /// @param _newVerifier The address of new verifier contract.
    function updateVerifier(address _newVerifier) external onlyOwner {
        require(_newVerifier != address(0) && _newVerifier != verifier, "invalid new verifier");
        address _oldVerifier = verifier;
        verifier = _newVerifier;
        emit UpdateVerifier(_oldVerifier, _newVerifier);
    }

    /// @notice Update proof reward percentage
    /// @param _newProofRewardPercent Percentage awarded to prover
    function updateRewardPercentage(uint256 _newProofRewardPercent) external onlyOwner {
        require(
            _newProofRewardPercent > 0 && _newProofRewardPercent <= 100 && _newProofRewardPercent != proofRewardPercent,
            "invalid proof reward percentage"
        );
        uint256 _oldRewardPercentage = proofRewardPercent;
        proofRewardPercent = _newProofRewardPercent;
        emit UpdateProofRewardPercent(_oldRewardPercentage, _newProofRewardPercent);
    }

    /// @notice claim prove remaining
    /// @param receiver  receiver address
    function claimProveRemaining(address receiver) external onlyOwner {
        uint256 _proveRemaining = proveRemaining;
        proveRemaining = 0;
        _transfer(receiver, _proveRemaining);
        emit ProveRemainingClaimed(receiver, _proveRemaining);
    }

    /// @notice Pause the contract
    /// @param _status The pause status to update.
    function setPause(bool _status) external onlyOwner {
        if (_status) {
            _pause();
            // if challenge exist and not finished yet, return challenge deposit to challenger
            if (inChallenge) {
                batchChallengeReward[challenges[batchChallenged].challenger] += challenges[batchChallenged]
                    .challengeDeposit;
                delete challenges[batchChallenged];
                inChallenge = false;
            }
            emit Paused(_msgSender());
        } else {
            _unpause();
            emit Unpaused(_msgSender());
        }
    }

    /*****************************
     * Public Mutating Functions *
     *****************************/

    /// @dev proveState proves a batch by submitting a proof.
    function proveState(
        bytes calldata _batchHeader,
        bytes calldata _batchProof
    ) external nonReqRevert whenNotPaused onlyActiveSubmitter {
        // get batch data from batch header
        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        // check batch hash
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        require(committedBatches[_batchIndex] == _batchHash, "incorrect batch hash");

        // Ensure challenge exists and is not finished
        require(batchInChallenge(_batchIndex), "batch in challenge");

        // Mark challenge as finished
        challenges[_batchIndex].finished = true;
        inChallenge = false;

        // Check for timeout
        if (challenges[_batchIndex].startTime + proofWindow <= block.timestamp) {
            // set status
            challenges[_batchIndex].challengeSuccess = true;
            _challengerWin(_batchIndex, _batchData(_batchIndex).submitter, "Timeout");
        } else {
            _verifyProof(memPtr, _batchProof);
            // Record defender win
            _defenderWin(_batchIndex, _msgSender(), "Proof success");
        }
    }

    /// @dev finalize batch
    function finalizeBatch(bytes calldata _batchHeader) public nonReqRevert whenNotPaused {
        // get batch data from batch header
        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        require(committedBatches[_batchIndex] == _batchHash, "incorrect batch hash");
        require(batchExist(_batchIndex), "batch not exist");
        require(!batchInChallenge(_batchIndex), "batch in challenge");
        require(!batchChallengedSuccess(_batchIndex), "batch should be revert");
        require(!batchInsideChallengeWindow(_batchIndex), "batch in challenge window");
        // verify previous state root.
        require(
            finalizedStateRoots[_batchIndex - 1] == BatchHeaderCodecV0.getPrevStateHash(memPtr),
            "incorrect previous state root"
        );
        // avoid duplicated verification
        require(finalizedStateRoots[_batchIndex] == bytes32(0), "batch already verified");
        // The last finalized parent remains visible, but no longer accrues challenge delays.
        _freezeDeadline(_batchIndex);
        // check and update lastFinalizedBatchIndex
        unchecked {
            require(lastFinalizedBatchIndex + 1 == _batchIndex, "incorrect batch index");
            lastFinalizedBatchIndex = _batchIndex;
        }

        // record state root and withdraw root
        withdrawalRoots[BatchHeaderCodecV0.getWithdrawRootHash(memPtr)] = true;
        finalizedStateRoots[_batchIndex] = BatchHeaderCodecV0.getPostStateHash(memPtr);

        // Pop finalized and non-skipped message from L1MessageQueue.
        _popL1Messages(
            BatchHeaderCodecV0.getTotalL1MessagePopped(memPtr),
            BatchHeaderCodecV0.getL1MessagePopped(memPtr)
        );

        // Per-batch data in the ring stays in place so that a later batch can overwrite it.
        // Only data in the legacy mappings is cleared.
        if (!_inBatchRing(_batchIndex - 1, batchRingStartIndex)) {
            delete _legacyBatchDataStore[_batchIndex - 1];
            delete _legacyCommittedStateRoots[_batchIndex - 1];
            delete _legacyBatchBlobVersionedHashes[_batchIndex - 1];
        }
        delete challenges[_batchIndex - 1];

        emit FinalizeBatch(
            _batchIndex,
            committedBatches[_batchIndex],
            BatchHeaderCodecV0.getPostStateHash(memPtr),
            BatchHeaderCodecV0.getWithdrawRootHash(memPtr)
        );
    }

    /// @notice Claim challenge reward
    /// @param receiver The receiver address
    function claimReward(address receiver) external {
        uint256 amount = batchChallengeReward[_msgSender()];
        require(amount != 0, "invalid batchChallengeReward");
        delete batchChallengeReward[_msgSender()];
        _transfer(receiver, amount);
        emit ChallengeRewardClaim(receiver, amount);
    }

    /*************************
     * Public View Functions *
     *************************/

    /// @inheritdoc IRollup
    function isBatchFinalized(uint256 _batchIndex) external view override returns (bool) {
        return _batchIndex <= lastFinalizedBatchIndex;
    }

    /// @dev Public function to checks whether the batch is in challenge.
    /// @param batchIndex The index of the batch to be checked.
    function batchInChallenge(uint256 batchIndex) public view returns (bool) {
        return challenges[batchIndex].challenger != address(0) && !challenges[batchIndex].finished;
    }

    /// @dev Retrieves the success status of a batch challenge.
    /// @param batchIndex The index of the batch to check.
    function batchChallengedSuccess(uint256 batchIndex) public view returns (bool) {
        return challenges[batchIndex].challengeSuccess;
    }

    /// @dev Public function to checks whether batch exists.
    /// @param batchIndex The index of the batch to be checked.
    function batchExist(uint256 batchIndex) public view returns (bool) {
        uint256 _ringStart = batchRingStartIndex;
        return
            _hasBatchData(batchIndex, _ringStart) &&
            _batchData(batchIndex, _ringStart).originTimestamp > 0 &&
            committedBatches[batchIndex] != bytes32(0);
    }

    /// @dev Public function to checks whether the batch is in challengeWindow.
    /// @param batchIndex The index of the batch to be checked.
    function batchInsideChallengeWindow(uint256 batchIndex) public view returns (bool) {
        uint256 _ringStart = batchRingStartIndex;
        return
            _hasBatchData(batchIndex, _ringStart) &&
            _deadline(batchIndex, _batchData(batchIndex, _ringStart).finalizeTimestamp) > block.timestamp;
    }

    /// @notice Return the data stored for a batch.
    /// @dev For a batch in the storage ring, all values are zero unless the batch is committed and not
    ///      older than the last finalized batch. A batch in the legacy mappings behaves as before the
    ///      ring: its data is deleted when the next batch is finalized, and the data of a reverted
    ///      batch is returned until the batch is committed again.
    /// @param batchIndex The index of the batch.
    /// @return originTimestamp Time the batch was committed.
    /// @return finalizeTimestamp Time the batch can be finalized.
    /// @return blockNumber Last L2 block number, without the recommit metadata.
    /// @return submitter Account responsible for the batch, or zero for permissionless submissions.
    function batchDataStore(
        uint256 batchIndex
    )
        external
        view
        returns (uint256 originTimestamp, uint256 finalizeTimestamp, uint256 blockNumber, address submitter)
    {
        uint256 _ringStart = batchRingStartIndex;
        if (_hasBatchData(batchIndex, _ringStart)) {
            BatchData storage _data = _batchData(batchIndex, _ringStart);
            return (
                _data.originTimestamp,
                _deadline(batchIndex, _data.finalizeTimestamp),
                uint64(_data.packedMetadata),
                _data.submitter
            );
        }
    }

    /// @notice Return the post state root stored for a batch.
    /// @dev Zero in the same cases in which `batchDataStore` returns zero values.
    /// @param batchIndex The index of the batch.
    function committedStateRoots(uint256 batchIndex) external view returns (bytes32 stateRoot) {
        if (_hasBatchData(batchIndex, batchRingStartIndex)) {
            return _committedStateRoot(batchIndex);
        }
    }

    /// @notice Return the blob versioned hash stored for a batch, or zero when there is none.
    /// @dev The hash of a reverted batch stays stored until the batch is committed again.
    /// @param batchIndex The index of the batch.
    function batchBlobVersionedHashes(uint256 batchIndex) external view returns (bytes32 blobVersionedHash) {
        return _storedBlobVersionedHash(batchIndex);
    }

    /// @dev proveCommittedBatchState verifies the ZK proof for a committed batch.
    function proveCommittedBatchState(bytes calldata _batchHeader, bytes calldata _batchProof) public view {
        // get batch data from batch header
        (uint256 memPtr, bytes32 _batchHash) = _loadBatchHeader(_batchHeader);
        // check batch hash
        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);
        require(committedBatches[_batchIndex] == _batchHash, "incorrect batch hash");

        _verifyProof(memPtr, _batchProof);
    }

    /**********************
     * Internal Functions *
     **********************/

    /// @dev Read the current EIP-1967 admin from proxy storage. It is zero on the implementation contract.
    function _getProxyAdmin() internal view returns (address admin) {
        bytes32 slot = EIP1967_PROXY_ADMIN_SLOT;
        assembly {
            admin := sload(slot)
        }
    }

    /// @dev Keeps the per-batch data of every batch from `startBatchIndex` on in the storage ring.
    function _startBatchRing(uint256 startBatchIndex) private {
        batchRingStartIndex = uint64(startBatchIndex);
        currentRingSize = INITIAL_RING_SIZE;
        emit BatchRingStarted(startBatchIndex);
    }

    /// @dev Each doubling at K preserves [K-N,K) and routes [K,K+N) to the new N slots.
    ///      Store K modulo 2N; even if K itself is reverted, its phase remains in force.
    ///      Only the first ring commit after a large legacy backlog can skip several levels.
    function _ensureRingCapacity(uint256 batchIndex) private {
        uint256 pending = batchIndex - lastFinalizedBatchIndex;
        require(pending < BATCH_RING_SIZE, "batch ring full");
        uint256 size = currentRingSize;
        if (pending < size) return;
        require(size != 0, "ring not initialized");
        uint64 phases = _ringPhases;
        while (pending >= size) {
            uint256 next = size << 1;
            phases = (phases << 16) | uint64(batchIndex % next);
            emit BatchRingExpanded(size, next, batchIndex);
            size = next;
        }
        _ringPhases = phases;
        currentRingSize = uint16(size);
    }

    /// @dev Resolve at most four levels, newest first. At each level the low half of the
    ///      phase-relative period selects the newly allocated bank; the rest use the old routing.
    function _ringIndex(uint256 batchIndex) private view returns (uint256) {
        uint256 phases = _ringPhases;
        for (uint256 n = currentRingSize >> 1; n >= INITIAL_RING_SIZE; n >>= 1) {
            // N is a power of two dividing 2^256. Wrapping subtraction followed by the N bit
            // test is equivalent to (batchIndex - phase) mod (2*N) < N, including before K.
            unchecked {
                if (((batchIndex - uint16(phases)) & n) == 0) return n + (batchIndex % n);
            }
            phases >>= 16;
        }
        return batchIndex % INITIAL_RING_SIZE;
    }

    /// @dev Whether the per-batch data of `batchIndex` is kept in the storage ring rather than in the
    ///      legacy mappings.
    /// @param batchIndex The index of the batch.
    /// @param ringStart  The value of `batchRingStartIndex`.
    function _inBatchRing(uint256 batchIndex, uint256 ringStart) private pure returns (bool) {
        return ringStart != 0 && batchIndex >= ringStart;
    }

    /// @dev Whether the stored batch data and state root of `batchIndex` may be reported.
    ///      Ring entries are never cleared, so an entry describes `batchIndex` only while that batch is
    ///      committed and not older than the last finalized batch. Data in the legacy mappings is
    ///      reported as it was before the ring: it is cleared on finalization, and the data of a
    ///      reverted batch stays in place until the batch is committed again.
    /// @param batchIndex The index of the batch.
    /// @param ringStart  The value of `batchRingStartIndex`.
    function _hasBatchData(uint256 batchIndex, uint256 ringStart) private view returns (bool) {
        return
            !_inBatchRing(batchIndex, ringStart) ||
            (batchIndex >= lastFinalizedBatchIndex && batchIndex <= lastCommittedBatchIndex);
    }

    /// @dev A live batch stores its deadline minus the delay at commit, in the existing uint256
    ///      field. The signed difference can be negative; casts of the stored word preserve its bits.
    function _relativeDeadline(uint256 timestamp) private view returns (uint256) {
        require(timestamp <= MAX_TIME, "time overflow");
        return uint256(SafeCast.toInt256(timestamp) - _cumulativeChallengeDelay);
    }

    /// @dev Only the contiguous unfinalized range uses relative time. Missing, finalized and
    ///      reverted legacy entries retain their absolute values, including zero.
    function _deadline(uint256 batchIndex, uint256 stored) private view returns (uint256) {
        if (batchIndex > lastFinalizedBatchIndex && batchIndex <= lastCommittedBatchIndex) {
            return uint256(int256(stored) + _cumulativeChallengeDelay);
        }
        return stored;
    }

    /// @dev Materialize the absolute deadline before moving either end of the live range.
    function _freezeDeadline(uint256 batchIndex) private {
        if (_cumulativeChallengeDelay == 0) return;
        BatchData storage _data = _batchData(batchIndex);
        _data.finalizeTimestamp = _deadline(batchIndex, _data.finalizeTimestamp);
    }

    /// @dev The storage location of the batch data of `batchIndex`.
    function _batchData(uint256 batchIndex) private view returns (BatchData storage) {
        return _batchData(batchIndex, batchRingStartIndex);
    }

    /// @dev Same as `_batchData(uint256)` for callers that have already loaded `batchRingStartIndex`.
    function _batchData(uint256 batchIndex, uint256 ringStart) private view returns (BatchData storage) {
        if (_inBatchRing(batchIndex, ringStart)) {
            return _batchRing[_ringIndex(batchIndex)].data;
        }
        return _legacyBatchDataStore[batchIndex];
    }

    /// @dev The post state root stored for `batchIndex`.
    function _committedStateRoot(uint256 batchIndex) private view returns (bytes32) {
        if (_inBatchRing(batchIndex, batchRingStartIndex)) {
            return _batchRing[_ringIndex(batchIndex)].committedStateRoot;
        }
        return _legacyCommittedStateRoots[batchIndex];
    }

    /// @dev The blob versioned hash stored for `batchIndex`, or zero when there is none.
    ///      A hash is stored when a batch is committed and stays stored after the batch is reverted, so
    ///      that the batch can be committed again without carrying the blob.
    function _storedBlobVersionedHash(uint256 batchIndex) private view returns (bytes32) {
        if (!_inBatchRing(batchIndex, batchRingStartIndex)) {
            return _legacyBatchBlobVersionedHashes[batchIndex];
        }
        // Ring entries are never cleared, so the entry may still hold the hash of an older batch.
        // It holds the hash of `batchIndex` only if that batch has been committed (it may have been
        // reverted since) and is not older than the last finalized batch.
        uint256 _lastStored = lastCommittedBatchIndex;
        uint256 _highestReverted = highestRevertedBatchIndex;
        if (_highestReverted > _lastStored) {
            _lastStored = _highestReverted;
        }
        if (batchIndex > _lastStored || batchIndex < lastFinalizedBatchIndex) {
            return bytes32(0);
        }
        return _batchRing[_ringIndex(batchIndex)].blobVersionedHash;
    }

    /// @dev Stores the per-batch data of a newly committed batch.
    function _storeBatch(
        uint256 batchIndex,
        bytes32 stateRoot,
        bytes32 blobVersionedHash,
        BatchData memory data
    ) private {
        if (_inBatchRing(batchIndex, batchRingStartIndex)) {
            _ensureRingCapacity(batchIndex);
            BatchRingEntry storage _entry = _batchRing[_ringIndex(batchIndex)];
            _entry.data = data;
            _entry.committedStateRoot = stateRoot;
            _entry.blobVersionedHash = blobVersionedHash;
        } else {
            _legacyBatchDataStore[batchIndex] = data;
            _legacyCommittedStateRoots[batchIndex] = stateRoot;
            _legacyBatchBlobVersionedHashes[batchIndex] = blobVersionedHash;
        }
    }

    function _getNextBatchIndex(BatchDataInput calldata _input) private pure returns (uint256) {
        (uint256 _parentPtr, ) = _loadBatchHeader(_input.parentBatchHeader);
        // V0 cannot expose the last block number to the next batch.
        require(_input.version != 0 || BatchHeaderCodecV0.getVersion(_parentPtr) == 0, "v0 batch after v1+ parent");
        return BatchHeaderCodecV0.getBatchIndex(_parentPtr) + 1;
    }

    /// @dev The old uint256 blockNumber slot was only ever written with a uint64 height. Keep that in
    ///      bits 0..63, the header's uint64 L1 message count in bits 64..127 and version + 1 above it.
    ///      This distinguishes a V0 batch with zero messages from an entry written before the upgrade.
    function _packBatchMetadata(uint64 _lastBlockNumber, uint256 _batchPtr) private pure returns (uint256) {
        return
            uint256(_lastBlockNumber) |
            (BatchHeaderCodecV0.getL1MessagePopped(_batchPtr) << MESSAGE_COUNT_SHIFT) |
            ((BatchHeaderCodecV0.getVersion(_batchPtr) + 1) << VERSION_TAG_SHIFT);
    }

    /// @dev Reusing the blob allows correcting roots, not changing its block range, L1 queue consumption
    ///      or blob hash interpretation. A stored blob hash also retains the metadata, even when the
    ///      reverted ring entry is hidden from batchDataStore.
    function _checkRecommitMetadata(uint256 _batchIndex, BatchDataInput calldata _input, bool _withProof) private view {
        uint256 _metadata = _batchData(_batchIndex).packedMetadata;
        require(uint64(_metadata) == _input.lastBlockNumber, "recommit must keep last block number");
        uint256 _versionTag = _metadata >> VERSION_TAG_SHIFT;
        if (_versionTag == 0) {
            // This batch was already reverted at upgrade time. Only a validity proof binds the
            // recomputed data hash and the surviving blob commitment to the submitted roots.
            require(_withProof, "legacy recommit requires proof");
            return;
        }
        require(uint64(_metadata >> MESSAGE_COUNT_SHIFT) == _input.numL1Messages, "recommit must keep L1 msg count");
        require(_versionTag == uint256(_input.version) + 1, "recommit must keep batch version");
    }

    /// @dev Internal function to pop finalized l1 messages.
    /// @param totalL1MessagePopped The total number of L1 messages popped in all batches including current batch.
    /// @param l1MessagePopped The number of L1 messages popped in current batch.
    function _popL1Messages(uint256 totalL1MessagePopped, uint256 l1MessagePopped) internal {
        if (l1MessagePopped == 0) return;
        unchecked {
            uint256 startIndex = totalL1MessagePopped - l1MessagePopped;

            for (uint256 i = 0; i < l1MessagePopped; i += 256) {
                uint256 _count = 256;
                if (l1MessagePopped - i < _count) {
                    _count = l1MessagePopped - i;
                }
                IL1MessageQueue(messageQueue).popCrossDomainMessage(startIndex, _count);
                startIndex += 256;
            }
        }
    }

    /// @dev Internal function to verify the zk proof.
    function _verifyProof(uint256 memPtr, bytes calldata _batchProof) private view {
        // Check validity of proof
        require(_batchProof.length > 0, "Invalid batch proof");

        uint256 _batchIndex = BatchHeaderCodecV0.getBatchIndex(memPtr);

        // All versions (V0, V1, V2) store the blob hash input at offset 57.
        // For V2, this is the aggregated blob hash (keccak256 of all blob hashes concatenated),
        // stored at commit time. For V0/V1, it is the single blob versioned hash.
        bytes32 _blobHashInput = BatchHeaderCodecV0.getBlobVersionedHash(memPtr);

        bytes32 _publicInputHash = keccak256(
            abi.encodePacked(
                LAYER_2_CHAIN_ID,
                BatchHeaderCodecV0.getPrevStateHash(memPtr),
                BatchHeaderCodecV0.getPostStateHash(memPtr),
                BatchHeaderCodecV0.getWithdrawRootHash(memPtr),
                BatchHeaderCodecV0.getSequencerSetVerifyHash(memPtr),
                BatchHeaderCodecV0.getDataHash(memPtr),
                _blobHashInput
            )
        );

        IRollupVerifier(verifier).verifyAggregateProof(
            BatchHeaderCodecV0.getVersion(memPtr),
            _batchIndex,
            _batchProof,
            _publicInputHash
        );
    }

    /// @dev Internal function executed when the defender wins.
    /// @param batchIndex   The index of the batch indicating where the challenge occurred.
    /// @param prover       The zkProof prover address.
    /// @param _type        Description of the challenge type.
    function _defenderWin(uint256 batchIndex, address prover, string memory _type) internal {
        uint256 challengeDeposit = challenges[batchIndex].challengeDeposit;
        uint256 reward = (challengeDeposit * proofRewardPercent) / 100;
        proveRemaining += challengeDeposit - reward;
        batchChallengeReward[prover] += reward;
        emit ChallengeRes(batchIndex, prover, _type);
    }

    /// @dev Internal function executed when the challenger wins.
    /// @param batchIndex           The index of the batch indicating where the challenge occurred.
    /// @param submitter            The submitter responsible for the challenged batch.
    /// @param _type                Description of the challenge type.
    function _challengerWin(uint256 batchIndex, address submitter, string memory _type) internal {
        revertReqIndex = batchIndex;
        address challenger = challenges[batchIndex].challenger;
        uint256 reward = ISubmitter(submitterContract).slash(submitter);
        batchChallengeReward[challenges[batchIndex].challenger] += (challenges[batchIndex].challengeDeposit + reward);
        emit ChallengeRes(batchIndex, challenger, _type);
    }

    /// @dev Internal function to transfer ETH to a specified address.
    /// @param _to      The address to transfer ETH to.
    /// @param _amount  The amount of ETH to transfer.
    function _transfer(address _to, uint256 _amount) internal {
        if (_amount > 0) {
            (bool success, ) = _to.call{value: _amount}("");
            require(success, "Rollup: ETH transfer failed");
        }
    }

    /// @notice Extract the version number from a batch header
    /// @param batchHeader The encoded batch header bytes
    /// @return version The version of the batch header
    function _getBatchVersion(bytes calldata batchHeader) internal pure returns (uint8 version) {
        require(batchHeader.length > 0, "Empty batch header");
        version = uint8(batchHeader[0]); // Safe extraction of the first byte
    }

    /// @dev Internal function to load batch header from calldata to memory.
    /// @param _batchHeader The batch header in calldata.
    /// @return _memPtr     The start memory offset of loaded batch header.
    /// @return _batchHash  The hash of the loaded batch header.
    function _loadBatchHeader(bytes calldata _batchHeader) internal pure returns (uint256 _memPtr, bytes32 _batchHash) {
        uint8 _version = _getBatchVersion(_batchHeader);

        // load to memory
        uint256 _length;
        if (_version == 0) {
            (_memPtr, _length) = BatchHeaderCodecV0.loadAndValidate(_batchHeader);
        } else if (_version == 1 || _version == 2) {
            // V2 uses same 257-byte format as V1 (aggregated blob hash at offset 57)
            (_memPtr, _length) = BatchHeaderCodecV1.loadAndValidate(_batchHeader);
        } else {
            revert("Unsupported batch version");
        }

        // compute batch hash
        // all the versions use the same way to compute batch hash
        _batchHash = BatchHeaderCodecV0.computeBatchHash(_memPtr, _length);
    }

    /// @dev Internal function to commit a batch with version 0.
    /// @param _lastBlockNumber The last block number in this batch.
    /// @param _numL1Messages The number of L1 messages in this batch
    /// @param _totalL1MessagesPoppedOverall The total number of L1 messages popped in all batches including current batch.
    /// @return _dataHash The computed data hash for this batch.
    function _commitBatch(
        uint64 _lastBlockNumber,
        uint16 _numL1Messages,
        uint256 _totalL1MessagesPoppedOverall
    ) internal view returns (bytes32 _dataHash) {
        uint256 startDataPtr;
        uint256 dataPtr;

        assembly {
            dataPtr := mload(0x40)
            startDataPtr := dataPtr
        }

        assembly {
            mstore(dataPtr, shl(192, _lastBlockNumber)) // store lastBlockNumber
            dataPtr := add(dataPtr, 8)
            mstore(dataPtr, shl(240, _numL1Messages)) // store numL1Messages
            dataPtr := add(dataPtr, 2)
            mstore(0x40, add(dataPtr, mul(_numL1Messages, 0x20))) // reserve memory for l1 message hashes
        }

        // concatenate l1 message hashes
        dataPtr = _loadL1MessageHashes(dataPtr, _numL1Messages, _totalL1MessagesPoppedOverall);

        // compute data hash and store to memory
        assembly {
            _dataHash := keccak256(startDataPtr, sub(dataPtr, startDataPtr))
        }
    }

    /// @dev Compute the blob versioned hash for the current transaction.
    ///      V0/V1: blobhash(0), or ZERO_VERSIONED_HASH if no blob is attached.
    ///      At most one blob is allowed: extra blobs are ignored by this hash but
    ///      would still be delivered to L2 derivation, which concatenates all blobs.
    ///      V2: keccak256(blobhash(0) || ... || blobhash(N-1)), requires at least 1 blob.
    function _computeBlobVersionedHash(uint256 _version) internal view returns (bytes32 _blobVersionedHash) {
        if (_version == 2) {
            uint256 _blobCount;
            // Single assembly block: collect blob hashes, hash, and bump 0x40 before any
            // Solidity code runs. Splitting assembly around `require` left scratch memory
            // unreserved and allowed the compiler to overwrite it via mload(0x40).
            assembly {
                let scratchPtr := mload(0x40)
                let i := 0
                for {} 1 {} {
                    let h := blobhash(i)
                    if iszero(h) {
                        break
                    }
                    mstore(add(scratchPtr, mul(i, 32)), h)
                    i := add(i, 1)
                }
                _blobCount := i
                _blobVersionedHash := keccak256(scratchPtr, mul(i, 32))
                mstore(0x40, add(scratchPtr, mul(i, 32)))
            }
            require(_blobCount > 0, "V2 requires at least 1 blob");
        } else {
            require(blobhash(1) == bytes32(0), "legacy batches support exactly 1 blob");
            _blobVersionedHash = (blobhash(0) == bytes32(0)) ? ZERO_VERSIONED_HASH : blobhash(0);
        }
    }

    /// @dev Internal function to load L1 message hashes from the message queue.
    /// @param _ptr                             The memory offset to store the transaction hash.
    /// @param _numL1Messages                   The number of L1 messages to load.
    /// @param _totalL1MessagesPoppedOverall    The total number of L1 messages popped in all batches including current batch.
    /// @return uint256                         The new memory offset after loading.
    function _loadL1MessageHashes(
        uint256 _ptr,
        uint256 _numL1Messages,
        uint256 _totalL1MessagesPoppedOverall
    ) internal view returns (uint256) {
        if (_numL1Messages == 0) {
            return _ptr;
        }
        IL1MessageQueue _messageQueue = IL1MessageQueue(messageQueue);

        unchecked {
            for (uint256 i = 0; i < _numL1Messages; i++) {
                bytes32 _hash = _messageQueue.getCrossDomainMessage(_totalL1MessagesPoppedOverall);
                assembly {
                    mstore(_ptr, _hash)
                    _ptr := add(_ptr, 0x20)
                }
                _totalL1MessagesPoppedOverall += 1;
            }
        }

        return _ptr;
    }
}
