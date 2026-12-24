import { expect } from "chai"
import { artifacts, ethers, network, run } from "hardhat"

describe("upgradeRollupBatchRing", () => {
    const layer2ChainID = 900
    // The Submitter, or the legacy staking contract before the Submitter cutover.
    const submitterContractSlot = 151
    const lastFinalizedBatchIndexSlot = 157
    const lastCommittedBatchIndexSlot = 158
    // Batch hashes, keyed by batch index.
    const committedBatchesSlot = 161
    // Legacy blob versioned hashes, keyed by batch index.
    const legacyBlobVersionedHashesSlot = 173
    // batchRingStartIndex (low 8 bytes) and highestRevertedBatchIndex (next 8 bytes).
    const batchRingStateSlot = 175
    const minimumStake = ethers.utils.parseEther("1")
    const challengeDeposit = ethers.utils.parseEther("2")
    const rewardPercentage = 25

    async function setStorage(address: string, slot: string, value: string): Promise<void> {
        // The slot is a quantity: it must not have leading zeros.
        await network.provider.send("hardhat_setStorageAt", [
            address,
            ethers.utils.hexValue(slot),
            ethers.utils.hexZeroPad(value, 32),
        ])
        await network.provider.send("evm_mine")
    }

    async function setUintStorage(address: string, slot: number, value: number): Promise<void> {
        await setStorage(address, ethers.utils.hexValue(slot), ethers.utils.hexlify(value))
    }

    // A Rollup with pending batches that has gone through the Submitter cutover (initialize4) but
    // still keeps per-batch data in the legacy mappings.
    async function deployRollupBeforeTheRing(submitterCutover = true): Promise<{
        proxyAdminAddress: string
        rollupProxyAddress: string
        rollupImplementationAddress: string
    }> {
        const [owner, messageQueue, verifier] = await ethers.getSigners()
        const rollupFactory = await ethers.getContractFactory("Rollup")
        const rollupImplementation = await rollupFactory.deploy(layer2ChainID)
        await rollupImplementation.deployed()

        const proxyAdminFactory = await ethers.getContractFactory("ProxyAdmin")
        const proxyAdmin = await proxyAdminFactory.deploy()
        await proxyAdmin.deployed()

        // The first argument stands for the legacy staking contract, which is not a Submitter.
        const initializer = rollupFactory.interface.encodeFunctionData("initialize", [
            owner.address,
            messageQueue.address,
            verifier.address,
            2 * 24 * 60 * 60,
            60 * 60,
            50,
        ])
        const proxyFactory = await ethers.getContractFactory("TransparentUpgradeableProxy")
        const rollupProxy = await proxyFactory.deploy(rollupImplementation.address, proxyAdmin.address, initializer)
        await rollupProxy.deployed()

        await setUintStorage(rollupProxy.address, lastFinalizedBatchIndexSlot, 5)
        await setUintStorage(rollupProxy.address, lastCommittedBatchIndexSlot, 7)
        // `initialize` starts the ring for new deployments. An existing deployment has not started it.
        await setUintStorage(rollupProxy.address, batchRingStateSlot, 0)

        if (submitterCutover) {
            const submitterFactory = await ethers.getContractFactory("Submitter")
            const submitterImplementation = await submitterFactory.deploy()
            await submitterImplementation.deployed()
            const submitterProxy = await proxyFactory.deploy(
                submitterImplementation.address,
                proxyAdmin.address,
                submitterFactory.interface.encodeFunctionData("initialize", [
                    owner.address,
                    rollupProxy.address,
                    minimumStake,
                    challengeDeposit,
                    rewardPercentage,
                ])
            )
            await submitterProxy.deployed()
            await (
                await proxyAdmin.upgradeAndCall(
                    rollupProxy.address,
                    rollupImplementation.address,
                    rollupFactory.interface.encodeFunctionData("initialize4", [submitterProxy.address, 7])
                )
            ).wait()
        }

        return {
            proxyAdminAddress: proxyAdmin.address,
            rollupProxyAddress: rollupProxy.address,
            rollupImplementationAddress: rollupImplementation.address,
        }
    }

    async function runAndCatch(deployment: { proxyAdminAddress: string; rollupProxyAddress: string }) {
        try {
            await run("upgradeRollupBatchRing", {
                proxyadminaddr: deployment.proxyAdminAddress,
                rollupproxyaddr: deployment.rollupProxyAddress,
            })
        } catch (error) {
            return error as Error
        }
        return undefined
    }

    it("starts the ring after the last committed batch and keeps the pending batches", async () => {
        const deployment = await deployRollupBeforeTheRing()
        const proxyAdmin = await ethers.getContractAt("ProxyAdmin", deployment.proxyAdminAddress)

        await run("upgradeRollupBatchRing", {
            proxyadminaddr: deployment.proxyAdminAddress,
            rollupproxyaddr: deployment.rollupProxyAddress,
        })

        const rollup = await ethers.getContractAt("Rollup", deployment.rollupProxyAddress)
        expect(await rollup.batchRingStartIndex()).to.equal(8)
        expect(await rollup.lastFinalizedBatchIndex()).to.equal(5)
        expect(await rollup.lastCommittedBatchIndex()).to.equal(7)
        expect(await rollup.legacyCutoverBatchIndex()).to.equal(7)
        expect(await rollup.LAYER_2_CHAIN_ID()).to.equal(layer2ChainID)
        expect(await proxyAdmin.getProxyImplementation(deployment.rollupProxyAddress)).not.to.equal(
            deployment.rollupImplementationAddress
        )
    })

    it("rejects a Rollup whose ring has already been started", async () => {
        const deployment = await deployRollupBeforeTheRing()
        await setUintStorage(deployment.rollupProxyAddress, batchRingStateSlot, 1)

        const failure = await runAndCatch(deployment)

        expect(failure?.message).to.contain("Rollup batch ring already started at batch 1")
    })

    it("rejects a Rollup with a reverted batch that has not been committed again", async () => {
        const deployment = await deployRollupBeforeTheRing()
        const revertedBatchSlot = ethers.utils.keccak256(
            ethers.utils.defaultAbiCoder.encode(["uint256", "uint256"], [8, legacyBlobVersionedHashesSlot])
        )
        await setStorage(deployment.rollupProxyAddress, revertedBatchSlot, "0x1234")

        const failure = await runAndCatch(deployment)

        expect(failure?.message).to.contain("Rollup batch 8 was reverted and must be committed again first")
    })

    it("rejects a Rollup that has not been cut over to the Submitter", async () => {
        const deployment = await deployRollupBeforeTheRing(false)

        const failure = await runAndCatch(deployment)

        expect(failure?.message).to.contain("Rollup Submitter preflight failed")
    })

    it("rejects a Rollup that still uses the legacy staking contract before deploying anything", async () => {
        const [owner] = await ethers.getSigners()
        const deployment = await deployRollupBeforeTheRing(false)
        const proxyAdmin = await ethers.getContractAt("ProxyAdmin", deployment.proxyAdminAddress)
        // The legacy staking contract has the rollupContract() getter of the Submitter and none of
        // its other functions.
        const legacyStakingFactory = await ethers.getContractFactory("MockLegacyL1Staking")
        const legacyStaking = await legacyStakingFactory.deploy(deployment.rollupProxyAddress)
        await legacyStaking.deployed()
        await setStorage(
            deployment.rollupProxyAddress,
            ethers.utils.hexValue(submitterContractSlot),
            legacyStaking.address
        )
        const nonceBefore = await owner.getTransactionCount()

        const failure = await runAndCatch(deployment)

        expect(failure?.message).to.contain("Rollup Submitter preflight failed")
        expect(await owner.getTransactionCount()).to.equal(nonceBefore)
        expect(await proxyAdmin.getProxyImplementation(deployment.rollupProxyAddress)).to.equal(
            deployment.rollupImplementationAddress
        )
    })

    it("reports success when a batch is reverted in the block of the upgrade", async () => {
        const deployment = await deployRollupBeforeTheRing()
        const rollup = await ethers.getContractAt("Rollup", deployment.rollupProxyAddress)
        // Give batch 7 a known header (version 0, batch index 7), so that the owner can revert it.
        const header7 = "0x00" + "0000000000000007" + "00".repeat(240)
        const committedBatch7Slot = ethers.utils.keccak256(
            ethers.utils.defaultAbiCoder.encode(["uint256", "uint256"], [7, committedBatchesSlot])
        )
        await setStorage(deployment.rollupProxyAddress, committedBatch7Slot, ethers.utils.keccak256(header7))

        // The transaction of the task that upgrades the proxy is mined in one block with a revert of
        // batch 7 after it. At the end of that block the last committed batch is 6, below the ring start.
        const [owner] = await ethers.getSigners()
        const revertBatch7 = {
            from: owner.address,
            to: deployment.rollupProxyAddress,
            data: rollup.interface.encodeFunctionData("revertBatch", [header7, 1]),
            gas: ethers.utils.hexValue(1_000_000),
        }
        const provider = network.provider
        const send = provider.send
        provider.send = async (method: string, params?: any[]) => {
            const isUpgrade =
                method === "eth_sendTransaction" &&
                params?.[0]?.to?.toLowerCase() === deployment.proxyAdminAddress.toLowerCase()
            if (!isUpgrade) {
                return send.call(provider, method, params)
            }
            await send.call(provider, "evm_setAutomine", [false])
            try {
                const upgradeHash = await send.call(provider, method, params)
                await send.call(provider, "eth_sendTransaction", [revertBatch7])
                await send.call(provider, "evm_mine", [])
                return upgradeHash
            } finally {
                await send.call(provider, "evm_setAutomine", [true])
            }
        }
        try {
            await run("upgradeRollupBatchRing", {
                proxyadminaddr: deployment.proxyAdminAddress,
                rollupproxyaddr: deployment.rollupProxyAddress,
            })
        } finally {
            provider.send = send
        }

        const upgradeBlock = await ethers.provider.getBlockWithTransactions("latest")
        expect(upgradeBlock.transactions.map((tx) => tx.to)).to.deep.equal([
            deployment.proxyAdminAddress,
            deployment.rollupProxyAddress,
        ])
        expect(await rollup.batchRingStartIndex()).to.equal(8)
        expect(await rollup.lastCommittedBatchIndex()).to.equal(6)
        expect(await rollup.highestRevertedBatchIndex()).to.equal(7)
    })

    it("reports success when an L1 reorg drops the last committed batch after preflight", async () => {
        const deployment = await deployRollupBeforeTheRing()
        const rollup = await ethers.getContractAt("Rollup", deployment.rollupProxyAddress)
        const provider = network.provider
        await setUintStorage(rollup.address, lastCommittedBatchIndexSlot, 6)
        const snapshot = await provider.send("evm_snapshot")
        await setUintStorage(rollup.address, lastCommittedBatchIndexSlot, 7)

        const lastCommittedCall = rollup.interface.encodeFunctionData("lastCommittedBatchIndex")
        const send = provider.send
        let preflightLastCommitted: number | undefined
        provider.send = async (method: string, params?: any[]) => {
            if (method === "eth_sendTransaction") {
                // Drop batch 7 just before the first transaction (deployment of the new implementation).
                provider.send = send
                expect(await send.call(provider, "evm_revert", [snapshot])).to.equal(true)
                await send.call(provider, "evm_mine", [])
            }
            const result = await send.call(provider, method, params)
            if (method === "eth_call" && params?.[0]?.data === lastCommittedCall) {
                preflightLastCommitted = ethers.BigNumber.from(result).toNumber()
            }
            return result
        }
        try {
            await run("upgradeRollupBatchRing", {
                proxyadminaddr: deployment.proxyAdminAddress,
                rollupproxyaddr: deployment.rollupProxyAddress,
            })
        } finally {
            provider.send = send
        }

        expect(preflightLastCommitted).to.equal(7)
        expect(await rollup.lastCommittedBatchIndex()).to.equal(6)
        const events = await rollup.queryFilter(rollup.filters.BatchRingStarted(), "latest")
        expect(events).to.have.length(1)
        expect(events[0].args?.startBatchIndex).to.equal(7)
        expect(await rollup.batchRingStartIndex()).to.equal(7)
    })

    it("does not take a batch committed during the preflight for a reverted one", async () => {
        const deployment = await deployRollupBeforeTheRing()
        const rollup = await ethers.getContractAt("Rollup", deployment.rollupProxyAddress)
        const blobVersionedHash8Slot = ethers.utils.keccak256(
            ethers.utils.defaultAbiCoder.encode(["uint256", "uint256"], [8, legacyBlobVersionedHashesSlot])
        )

        // Batch 8 is committed right after the task has read the last committed batch (7). The commit
        // stores the blob versioned hash of batch 8, which is also what a reverted batch 8 leaves behind.
        const lastCommittedCall = rollup.interface.encodeFunctionData("lastCommittedBatchIndex")
        const provider = network.provider
        const send = provider.send
        let committed = false
        provider.send = async (method: string, params?: any[]) => {
            const result = await send.call(provider, method, params)
            if (!committed && method === "eth_call" && params?.[0]?.data === lastCommittedCall) {
                committed = true
                // The commit is in a later block: hardhat_setStorageAt changes the state of the latest one.
                await send.call(provider, "evm_mine", [])
                await setStorage(deployment.rollupProxyAddress, blobVersionedHash8Slot, "0x1234")
                await setUintStorage(deployment.rollupProxyAddress, lastCommittedBatchIndexSlot, 8)
            }
            return result
        }
        try {
            await run("upgradeRollupBatchRing", {
                proxyadminaddr: deployment.proxyAdminAddress,
                rollupproxyaddr: deployment.rollupProxyAddress,
            })
        } finally {
            provider.send = send
        }

        expect(committed).to.equal(true)
        expect(await rollup.batchRingStartIndex()).to.equal(9)
        expect(await rollup.lastCommittedBatchIndex()).to.equal(8)
    })

    it("rejects a Rollup with too many unfinalized batches before deploying anything", async () => {
        const [owner] = await ethers.getSigners()
        const deployment = await deployRollupBeforeTheRing()
        const proxyAdmin = await ethers.getContractAt("ProxyAdmin", deployment.proxyAdminAddress)
        // 16383 unfinalized batches: the first batch in the ring could not be committed.
        await setUintStorage(deployment.rollupProxyAddress, lastCommittedBatchIndexSlot, 5 + 16383)
        const nonceBefore = await owner.getTransactionCount()

        const failure = await runAndCatch(deployment)

        expect(failure?.message).to.contain("Rollup has 16383 unfinalized batches, the ring holds 16383")
        expect(await owner.getTransactionCount()).to.equal(nonceBefore)
        expect(await proxyAdmin.getProxyImplementation(deployment.rollupProxyAddress)).to.equal(
            deployment.rollupImplementationAddress
        )
    })

    it("accepts a Rollup with one unfinalized batch less than the ring holds", async () => {
        const deployment = await deployRollupBeforeTheRing()
        await setUintStorage(deployment.rollupProxyAddress, lastCommittedBatchIndexSlot, 5 + 16382)

        await run("upgradeRollupBatchRing", {
            proxyadminaddr: deployment.proxyAdminAddress,
            rollupproxyaddr: deployment.rollupProxyAddress,
        })

        const rollup = await ethers.getContractAt("Rollup", deployment.rollupProxyAddress)
        expect(await rollup.batchRingStartIndex()).to.equal(5 + 16382 + 1)
        expect(await rollup.currentRingSize()).to.equal(1024)
        expect(await rollup.BATCH_RING_SIZE()).to.equal(16384)
    })
})

describe("Rollup implementation", () => {
    it("fits in the contract code size limit", async () => {
        // Neither the hardhat network of these tests nor the forge tests enforce the limit (EIP-170).
        const artifact = await artifacts.readArtifact("Rollup")

        expect(ethers.utils.hexDataLength(artifact.deployedBytecode)).to.be.at.most(24576)
    })
})
