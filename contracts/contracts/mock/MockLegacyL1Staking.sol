// SPDX-License-Identifier: MIT

pragma solidity =0.8.24;

/// @dev Stands for the legacy L1Staking contract in upgrade tests. Like L1Staking it reports the
///      Rollup it belongs to, and it has none of the functions of the Submitter.
contract MockLegacyL1Staking {
    address public rollupContract;

    constructor(address _rollupContract) {
        rollupContract = _rollupContract;
    }
}
