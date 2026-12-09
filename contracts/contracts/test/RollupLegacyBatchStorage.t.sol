// SPDX-License-Identifier: MIT
pragma solidity =0.8.24;

import {RollupCommitBatchWithProofTest, RollupCommitBatchTest, RollupTest, RollupCommitStateTest, RollupSubmitterIntegrationTest, RollupCommitBatchV2Test} from "./Rollup.t.sol";

// A new deployment keeps per-batch data in the batch ring from the first batch on, so the suites in
// Rollup.t.sol run on the ring. A deployment that predates the ring keeps using the legacy mappings:
// for the batches committed before `initialize5`, and for every batch while it is upgraded without
// `initialize5`. The contracts below repeat the suites that commit batches on such a deployment.

contract RollupCommitBatchWithProofLegacyStorageTest is RollupCommitBatchWithProofTest {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}

contract RollupCommitBatchLegacyStorageTest is RollupCommitBatchTest {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}

contract RollupLegacyStorageTest is RollupTest {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}

contract RollupCommitStateLegacyStorageTest is RollupCommitStateTest {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}

contract RollupSubmitterIntegrationLegacyStorageTest is RollupSubmitterIntegrationTest {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}

contract RollupCommitBatchV2LegacyStorageTest is RollupCommitBatchV2Test {
    function setUp() public virtual override {
        super.setUp();
        _useLegacyBatchStorage();
    }
}
