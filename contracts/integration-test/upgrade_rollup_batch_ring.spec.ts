import { expect } from "chai"
import { ethers, network, run } from "hardhat"

describe("upgradeRollupBatchRing", () => {
    const layer2ChainID = 900
    const lastFinalizedBatchIndexSlot = 157
    const lastCommittedBatchIndexSlot = 158
    // Legacy blob versioned hashes, keyed by batch index.
    const legacyBlobVersionedHashesSlot = 173
    // batchRingStartIndex (low 8 bytes) and highestRevertedBatchIndex (next 8 bytes).
    const batchRingStateSlot = 175
    const minimumStake = ethers.utils.parseEther("1")
    const challengeDeposit = ethers.utils.parseEther("2")
    const rewardPercentage = 25

    async function setStorage(address: string, slot: string, value: string): Promise<void> {
        await network.provider.send("hardhat_setStorageAt", [address, slot, ethers.utils.hexZeroPad(value, 32)])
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
})
