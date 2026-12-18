import "@nomiclabs/hardhat-web3";
import "@nomiclabs/hardhat-ethers";
import "@nomiclabs/hardhat-waffle";

import { task } from "hardhat/config";
import { ethers } from "ethers";

import fs from "fs";
import { ContractFactoryName } from "../src/types"
import { predeploys } from "../src"

// yarn hardhat upgradeProxy --proxyaddr 0x0165878a594ca255338adfa4d48449f69242eb8f --newimpladdr 0x9a9f2ccfde556a7e9ff0848998aa4a0cfd8863ae --network l1
task("upgradeProxy")
    .addParam("proxyaddr")
    .addParam("newimpladdr")
    .setAction(async (taskArgs, hre) => {
        const ProxyFactory = await hre.ethers.getContractFactory('Proxy')
        const proxy = ProxyFactory.attach(taskArgs.proxyaddr)
        console.log("before upgrade the impl contract is :", await proxy.connect(hre.waffle.provider).callStatic.implementation({
            from: ethers.constants.AddressZero,
        }))
        const res = await proxy.upgradeTo(taskArgs.newimpladdr)

        const receipt = await res.wait()
        console.log(`receipt status : ${receipt.status}`)
        console.log("after upgrade the impl contract is :", await proxy.connect(hre.waffle.provider).callStatic.implementation({
            from: ethers.constants.AddressZero,
        }))
    });

task("upgradeProxyWithPorxyAdmin")
    .addParam("proxyadminaddr")
    .addParam("proxyaddr")
    .addParam("newimpladdr")
    .setAction(async (taskArgs, hre) => {
        const ProxyAdminFactory = await hre.ethers.getContractAt('TransparentUpgradeableProxy', taskArgs.proxyadminaddr)
        const proxyAdmin = ProxyAdminFactory.attach(taskArgs.proxyadminaddr)

        const ProxyFactory = await hre.ethers.getContractFactory('Proxy')
        const proxy = ProxyFactory.attach(taskArgs.proxyaddr)
        console.log("before upgrade the impl contract is :", await proxy.connect(hre.waffle.provider).callStatic.implementation({
            from: ethers.constants.AddressZero,
        }))

        const res = await proxyAdmin.upgrade(taskArgs.proxyaddr, taskArgs.newimpladdr)
        const receipt = await res.wait()
        console.log(`receipt status : ${receipt.status}`)
        console.log("after upgrade the impl contract is :", await proxy.connect(hre.waffle.provider).callStatic.implementation({
            from: ethers.constants.AddressZero,
        }))
    });

// Proxy__L1StandardBridge??
// Proxy__L1CrossDomainMessenger??

/*
Proxy__MorphPortal

cast call 0xdc64a140aa3e981100a9beca4e685f962f0cf6c9 "GUARDIAN()(address)" --rpc-url http://127.0.0.1:9545
0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266

cast call 0xdc64a140aa3e981100a9beca4e685f962f0cf6c9 "SYSTEM_CONFIG()(address)" --rpc-url http://127.0.0.1:9545
0x8A791620dd6260079BF849Dc5567aDC3F2FdC318

cast call 0xdc64a140aa3e981100a9beca4e685f962f0cf6c9 "l1Messenger()(address)" --rpc-url http://127.0.0.1:9545
0xCf7Ed3AccA5a467e9e704C703E8D87F634fB0Fc9

cast call 0xdc64a140aa3e981100a9beca4e685f962f0cf6c9 "ROLLUP()(address)" --rpc-url http://127.0.0.1:9545
0xB7f8BC63BbcaD18155201308C8f3540b07f84F5e

yarn hardhat upgradeMorphPortalImpl --guardian 0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266 \
--systemconfigproxyaddr 0x8A791620dd6260079BF849Dc5567aDC3F2FdC318 \
--rollupproxyaddr 0xB7f8BC63BbcaD18155201308C8f3540b07f84F5e \
--l1cdmproxyaddr 0xCf7Ed3AccA5a467e9e704C703E8D87F634fB0Fc9 --network l1

cast logs --from-block 0 --to-block `cast bn` --address 0x8a791620dd6260079bf849dc5567adc3f2fdc318 `cast sig-event "AdminChanged(address,address)"` --rpc-url http://127.0.0.1:9545

cast abi-decode --input "AnyFuncName(address,address)" 0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000005fbdb2315678afecb367f032d93f642f64180aa3

yarn hardhat upgradeProxyWithPorxyAdmin --proxyadminaddr 0x5FbDB2315678afecb367f032d93F642f64180aa3 \
--proxyaddr 0xdc64a140aa3e981100a9beca4e685f962f0cf6c9 --newimpladdr 0x4c5859f0F772848b2D91F1D83E2Fe57935348029 \
--network l1
*/
task("upgradeMorphPortalImpl")
    .addParam("guardian")
    .addParam("systemconfigproxyaddr")
    .addParam("rollupproxyaddr")
    .addParam("l1cdmproxyaddr")
    .setAction(async (taskArgs, hre) => {
        const guardian = taskArgs.guardian
        const systemconfigproxyaddr = taskArgs.systemconfigproxyaddr
        const rollupproxyaddr = taskArgs.rollupproxyaddr
        const l1cdmproxyaddr = taskArgs.l1cdmproxyaddr

        const MorphPortalFactory = await hre.ethers.getContractFactory("MorphPortal");
        const morphportalNewImpl = await MorphPortalFactory.deploy(
            guardian,
            true,
            systemconfigproxyaddr,
            rollupproxyaddr,
            l1cdmproxyaddr,
        );
        await morphportalNewImpl.deployed()
        console.log("new morphportalNewImpl contract address: ", morphportalNewImpl.address)
    })

/*
Proxy__MorphMintableERC20Factory

cast call 0xa513e6e4b8f2a923d98304ec87f64353c4d5c853 "BRIDGE()(address)" --rpc-url http://127.0.0.1:9545
0x9fE46736679d2D9a65F0992F2272dE9f3c7fa6e0

yarn hardhat upgradeMorphMintableERC20FactoryImpl --l1stbproxyaddr 0x9fE46736679d2D9a65F0992F2272dE9f3c7fa6e0 --network l1 

cast logs --from-block 0 --to-block `cast bn` --address 0xa513e6e4b8f2a923d98304ec87f64353c4d5c853 `cast sig-event "AdminChanged(address,address)"` --rpc-url http://127.0.0.1:9545

cast abi-decode --input "AnyFuncName(address,address)" 0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000005fbdb2315678afecb367f032d93f642f64180aa3

yarn hardhat upgradeProxyWithPorxyAdmin --proxyadminaddr 0x5FbDB2315678afecb367f032d93F642f64180aa3 \
--proxyaddr 0xa513e6e4b8f2a923d98304ec87f64353c4d5c853 --newimpladdr 0x2bdCC0de6bE1f7D2ee689a0342D76F52E8EFABa3 \
--network l1
*/
task("upgradeMorphMintableERC20FactoryImpl")
    .addParam("l1stbproxyaddr")
    .setAction(async (taskArgs, hre) => {
        const l1stbproxyaddr = taskArgs.l1stbproxyaddr

        const MorphMintableERC20FactoryFactory = await hre.ethers.getContractFactory("MorphMintableERC20Factory");
        const MorphMintableERC20FactoryNewImpl = await MorphMintableERC20FactoryFactory.deploy(l1stbproxyaddr);
        await MorphMintableERC20FactoryNewImpl.deployed()
        console.log("new MorphMintableERC20FactoryNewImpl contract address: ", MorphMintableERC20FactoryNewImpl.address)
    })

/*
Proxy__L1ERC721Bridge

cast call 0x2279b7a0a67db372996a5fab50d91eaa73d2ebe6 "MESSENGER()(address)" --rpc-url http://127.0.0.1:9545
0xCf7Ed3AccA5a467e9e704C703E8D87F634fB0Fc9

cast call 0x2279b7a0a67db372996a5fab50d91eaa73d2ebe6 "OTHER_BRIDGE()(address)" --rpc-url http://127.0.0.1:9545
0x4200000000000000000000000000000000000014

yarn hardhat upgradeL1ERC721BridgeImpl --l1cdmproxyaddr 0xCf7Ed3AccA5a467e9e704C703E8D87F634fB0Fc9 --otherbridgeaddr 0x4200000000000000000000000000000000000014 --network l1

cast logs --from-block 0 --to-block `cast bn` --address 0x2279b7a0a67db372996a5fab50d91eaa73d2ebe6 `cast sig-event "AdminChanged(address,address)"` --rpc-url http://127.0.0.1:9545

cast abi-decode --input "AnyFuncName(address,address)" 0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000005fbdb2315678afecb367f032d93f642f64180aa3

yarn hardhat upgradeProxyWithPorxyAdmin --proxyadminaddr 0x5FbDB2315678afecb367f032d93F642f64180aa3 \
--proxyaddr 0x2279b7a0a67db372996a5fab50d91eaa73d2ebe6 --newimpladdr 0x7bc06c482DEAd17c0e297aFbC32f6e63d3846650 \
--network l1
*/
task("upgradeL1ERC721BridgeImpl")
    .addParam("l1cdmproxyaddr")
    .addParam("otherbridgeaddr")
    .setAction(async (taskArgs, hre) => {
        const l1cdmproxyaddr = taskArgs.l1cdmproxyaddr
        const otherbridgeaddr = taskArgs.otherbridgeaddr

        const L1ERC721BridgeFactory = await hre.ethers.getContractFactory("L1ERC721Bridge");
        const L1ERC721BridgeNewImpl = await L1ERC721BridgeFactory.deploy(l1cdmproxyaddr, otherbridgeaddr);
        await L1ERC721BridgeNewImpl.deployed()
        console.log("new L1ERC721BridgeNewImpl contract address: ", L1ERC721BridgeNewImpl.address)
    })

/*
Proxy__SystemConfig

yarn hardhat upgradeSystemConfigImpl --syscfgproxyaddr 0x8a791620dd6260079bf849dc5567adc3f2fdc318 --network l1

cast logs --from-block 0 --to-block `cast bn` --address 0x2279b7a0a67db372996a5fab50d91eaa73d2ebe6 `cast sig-event "AdminChanged(address,address)"` --rpc-url http://127.0.0.1:9545

cast abi-decode --input "AnyFuncName(address,address)" 0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000005fbdb2315678afecb367f032d93f642f64180aa3

yarn hardhat upgradeProxyWithPorxyAdmin --proxyadminaddr 0x5FbDB2315678afecb367f032d93F642f64180aa3 \
--proxyaddr 0x8a791620dd6260079bf849dc5567adc3f2fdc318 --newimpladdr 0x4ed7c70f96b99c776995fb64377f0d4ab3b0e1c1 \
--network l1
*/
task("upgradeSystemConfigImpl")
    .addParam("syscfgproxyaddr")
    .setAction(async (taskArgs, hre) => {

        const syscfgFactory = await hre.ethers.getContractFactory('SystemConfig')
        const syscfg = syscfgFactory.attach(taskArgs.syscfgproxyaddr)

        const owner = await syscfg.connect(hre.waffle.provider).callStatic.owner({
            from: ethers.constants.AddressZero,
        })
        const overhead = await syscfg.connect(hre.waffle.provider).callStatic.overhead({
            from: ethers.constants.AddressZero,
        })
        const scalar = await syscfg.connect(hre.waffle.provider).callStatic.scalar({
            from: ethers.constants.AddressZero,
        })
        const batcherHash = await syscfg.connect(hre.waffle.provider).callStatic.batcherHash({
            from: ethers.constants.AddressZero,
        })
        const gasLimit = await syscfg.connect(hre.waffle.provider).callStatic.gasLimit({
            from: ethers.constants.AddressZero,
        })
        const p2pSequencerAddress = "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc"
        const resourceConfig = await syscfg.connect(hre.waffle.provider).callStatic.resourceConfig({
            from: ethers.constants.AddressZero,
        })

        const SyscfgNewImpl = await syscfgFactory.deploy(owner, overhead, scalar, batcherHash, gasLimit, p2pSequencerAddress, resourceConfig);
        await SyscfgNewImpl.deployed()
        console.log("new SyscfgNewImpl contract address: ", SyscfgNewImpl.address)
    })

/*
Proxy__SystemDictator

yarn hardhat upgradeSystemDictatorImpl --network l1

yarn hardhat upgradeProxy --proxyaddr 0x610178da211fef7d417bc0e6fed39f05609ad788 --newimpladdr 0xFD471836031dc5108809D173A067e8486B9047A3 --network l1
*/
task("upgradeSystemDictatorImpl")
    .setAction(async (taskArgs, hre) => {
        const SystemDictatorFactory = await hre.ethers.getContractFactory("SystemDictator");
        const SystemDictatorNewImpl = await SystemDictatorFactory.deploy();
        await SystemDictatorNewImpl.deployed()
        console.log("new SystemDictatorNewImpl contract address: ", SystemDictatorNewImpl.address)
    })

/*
One-time Submitter cutover for an existing Rollup. The task deploys the new
implementation, checks the cutover gates, and calls ProxyAdmin.upgradeAndCall
with initialize4(address,uint256) in the same transaction.
*/
task("upgradeRollupProxy")
    .addParam("proxyadminaddr")
    .addParam("rollupproxyaddr")
    .addParam("submitterproxyaddr")
    .addParam("submitteroperatoraddr")
    .addParam("expectedcutoverbatchindex")
    .setAction(async (taskArgs, hre) => {
        if (
            !hre.ethers.utils.isAddress(taskArgs.proxyadminaddr) ||
            !hre.ethers.utils.isAddress(taskArgs.rollupproxyaddr) ||
            !hre.ethers.utils.isAddress(taskArgs.submitterproxyaddr) ||
            !hre.ethers.utils.isAddress(taskArgs.submitteroperatoraddr) ||
            taskArgs.proxyadminaddr === hre.ethers.constants.AddressZero ||
            taskArgs.rollupproxyaddr === hre.ethers.constants.AddressZero ||
            taskArgs.submitterproxyaddr === hre.ethers.constants.AddressZero ||
            taskArgs.submitteroperatoraddr === hre.ethers.constants.AddressZero
        ) {
            throw new Error("invalid ProxyAdmin, Rollup, Submitter, or active operator address")
        }

        const ProxyAdminFactory = await hre.ethers.getContractFactory("ProxyAdmin")
        const proxyAdmin = ProxyAdminFactory.attach(taskArgs.proxyadminaddr)
        const RollupFactory = await hre.ethers.getContractFactory("Rollup")
        const rollup = await hre.ethers.getContractAt("Rollup", taskArgs.rollupproxyaddr)
        const layer2ChainID = await rollup.LAYER_2_CHAIN_ID()
        let expectedCutover: ethers.BigNumber
        try {
            expectedCutover = hre.ethers.BigNumber.from(taskArgs.expectedcutoverbatchindex)
        } catch {
            throw new Error("invalid expected cutover batch index")
        }
        if (expectedCutover.lt(0)) {
            throw new Error("invalid expected cutover batch index")
        }
        const lastCommitted = await rollup.lastCommittedBatchIndex()
        const lastFinalized = await rollup.lastFinalizedBatchIndex()
        if (!lastCommitted.eq(expectedCutover)) {
            throw new Error(`Rollup cutover batch mismatch: expected=${expectedCutover} committed=${lastCommitted}`)
        }
        if (await rollup.inChallenge()) {
            throw new Error("Rollup has a challenge in progress")
        }
        if (!(await rollup.revertReqIndex()).isZero()) {
            throw new Error("Rollup has a pending revert request")
        }

        const submitterCode = await hre.ethers.provider.getCode(taskArgs.submitterproxyaddr)
        if (submitterCode === "0x") {
            throw new Error("Submitter proxy has no code")
        }
        const submitter = await hre.ethers.getContractAt("Submitter", taskArgs.submitterproxyaddr)
        let configuredRollup: string
        let configuredOwner: string
        let minimumStake: ethers.BigNumber
        let challengeDeposit: ethers.BigNumber
        let rewardPercentage: ethers.BigNumber
        let operatorIsActive: boolean
        try {
            ;[configuredRollup, configuredOwner, minimumStake, challengeDeposit, rewardPercentage, operatorIsActive] =
                await Promise.all([
                    submitter.rollupContract(),
                    submitter.owner(),
                    submitter.minimumStake(),
                    submitter.challengeDeposit(),
                    submitter.rewardPercentage(),
                    submitter.isActive(taskArgs.submitteroperatoraddr),
                ])
        } catch (error) {
            const reason = error instanceof Error ? error.message : String(error)
            throw new Error(`Submitter semantic preflight failed: ${reason}`)
        }
        if (configuredRollup.toLowerCase() !== taskArgs.rollupproxyaddr.toLowerCase()) {
            throw new Error(
                `Submitter rollup mismatch: expected=${taskArgs.rollupproxyaddr} actual=${configuredRollup}`
            )
        }
        if (
            configuredOwner === hre.ethers.constants.AddressZero ||
            minimumStake.isZero() ||
            challengeDeposit.isZero() ||
            rewardPercentage.isZero() ||
            rewardPercentage.gt(100)
        ) {
            throw new Error("Submitter owner or parameters are invalid")
        }
        if (!operatorIsActive) {
            throw new Error(`Submitter operator is not active: ${taskArgs.submitteroperatoraddr}`)
        }

        const rollupNewImpl = await RollupFactory.deploy(layer2ChainID)
        await rollupNewImpl.deployed()
        console.log("new rollupNewImpl contract address: ", rollupNewImpl.address)

        const initializer = RollupFactory.interface.encodeFunctionData("initialize4", [
            taskArgs.submitterproxyaddr,
            expectedCutover,
        ])
        const res = await proxyAdmin.upgradeAndCall(taskArgs.rollupproxyaddr, rollupNewImpl.address, initializer)
        const rec = await res.wait()
        const configuredSubmitter = await rollup.submitterContract()
        if (configuredSubmitter.toLowerCase() !== taskArgs.submitterproxyaddr.toLowerCase()) {
            throw new Error("Rollup Submitter cutover verification failed")
        }
        const configuredCutover = await rollup.legacyCutoverBatchIndex()
        if (!configuredCutover.eq(expectedCutover)) {
            throw new Error(
                `Rollup legacy cutover verification failed: expected=${expectedCutover} actual=${configuredCutover}`
            )
        }
        const configuredChainID = await rollup.LAYER_2_CHAIN_ID()
        if (!configuredChainID.eq(layer2ChainID)) {
            throw new Error(
                `Rollup L2 chain ID verification failed: expected=${layer2ChainID} actual=${configuredChainID}`
            )
        }
        console.log(
            `upgrade Rollup and initialize Submitter dependency ${rec.status === 1}; ` +
                `cutover=${configuredCutover} finalized=${lastFinalized} l2ChainID=${configuredChainID}`
        )
    })

/*
One-time switch of an existing Rollup to the per-batch storage ring. The task
checks the preconditions, deploys the new implementation, and calls
ProxyAdmin.upgradeAndCall with initialize5() in the same transaction. Batches
committed before the upgrade keep their data in the legacy mappings until they
are finalized, so submissions do not have to stop.
*/
task("upgradeRollupBatchRing")
    .addParam("proxyadminaddr")
    .addParam("rollupproxyaddr")
    .setAction(async (taskArgs, hre) => {
        if (
            !hre.ethers.utils.isAddress(taskArgs.proxyadminaddr) ||
            !hre.ethers.utils.isAddress(taskArgs.rollupproxyaddr) ||
            taskArgs.proxyadminaddr === hre.ethers.constants.AddressZero ||
            taskArgs.rollupproxyaddr === hre.ethers.constants.AddressZero
        ) {
            throw new Error("invalid ProxyAdmin or Rollup address")
        }

        // Rollup.BATCH_RING_SIZE. Checked against the new implementation once it is deployed.
        const batchRingSize = 16384 // Hard limit, not the current size: the first commit can grow the ring.
        // Storage slot of batchRingStartIndex (low 8 bytes) and highestRevertedBatchIndex.
        const batchRingStateSlot = 175

        const ProxyAdminFactory = await hre.ethers.getContractFactory("ProxyAdmin")
        const proxyAdmin = ProxyAdminFactory.attach(taskArgs.proxyadminaddr)
        const RollupFactory = await hre.ethers.getContractFactory("Rollup")
        const rollup = await hre.ethers.getContractAt("Rollup", taskArgs.rollupproxyaddr)
        // Every preflight check reads the state of one block. Read at different blocks, a batch that
        // is committed in between would be taken for a reverted batch that awaits its recommit.
        const preflight = { blockTag: await hre.ethers.provider.getBlockNumber() }
        const layer2ChainID = await rollup.LAYER_2_CHAIN_ID(preflight)

        // Read from storage: an implementation that predates the ring has no batchRingStartIndex
        // getter, and a failed call could not be told apart from a failed request.
        const ringState = await hre.ethers.provider.getStorageAt(
            taskArgs.rollupproxyaddr,
            batchRingStateSlot,
            preflight.blockTag
        )
        const ringStart = hre.ethers.BigNumber.from(ringState).mask(64)
        if (!ringStart.isZero()) {
            throw new Error(`Rollup batch ring already started at batch ${ringStart}`)
        }

        // initialize5 makes initialize4 unusable, so the Submitter cutover must be done already.
        try {
            const submitter = await hre.ethers.getContractAt("Submitter", await rollup.submitterContract(preflight))
            const configuredRollup: string = await submitter.rollupContract(preflight)
            if (configuredRollup.toLowerCase() !== taskArgs.rollupproxyaddr.toLowerCase()) {
                throw new Error(`Submitter is configured for Rollup ${configuredRollup}`)
            }
            // The call initialize5 makes. The legacy staking contract has a rollupContract() getter as
            // well, but it does not answer this one.
            await submitter.isActive(hre.ethers.constants.AddressZero, preflight)
        } catch (error) {
            const reason = error instanceof Error ? error.message : String(error)
            throw new Error(`Rollup Submitter preflight failed: ${reason}`)
        }

        const lastCommitted = await rollup.lastCommittedBatchIndex(preflight)
        const lastFinalized = await rollup.lastFinalizedBatchIndex(preflight)
        // A reverted batch keeps its blob versioned hash in the legacy mapping. It has to be committed
        // again before its index moves to the ring.
        const nextBatchIndex = lastCommitted.add(1)
        if ((await rollup.batchBlobVersionedHashes(nextBatchIndex, preflight)) !== hre.ethers.constants.HashZero) {
            throw new Error(`Rollup batch ${nextBatchIndex} was reverted and must be committed again first`)
        }

        // The first batch in the ring can only be committed while fewer than BATCH_RING_SIZE - 1
        // batches await finalization.
        if (lastCommitted.sub(lastFinalized).gte(batchRingSize - 1)) {
            throw new Error(
                `Rollup has ${lastCommitted.sub(lastFinalized)} unfinalized batches, the ring holds ${batchRingSize - 1}`
            )
        }

        const rollupNewImpl = await RollupFactory.deploy(layer2ChainID)
        await rollupNewImpl.deployed()
        console.log("new rollupNewImpl contract address: ", rollupNewImpl.address)
        const ringSize = await rollupNewImpl.BATCH_RING_SIZE()
        if (!ringSize.eq(batchRingSize)) {
            throw new Error(`Rollup implementation has a ring of ${ringSize} entries, expected ${batchRingSize}`)
        }

        const initializer = RollupFactory.interface.encodeFunctionData("initialize5")
        const res = await proxyAdmin.upgradeAndCall(taskArgs.rollupproxyaddr, rollupNewImpl.address, initializer)
        const rec = await res.wait()

        // Batches may have been committed between the preflight and the upgrade, and committed or
        // reverted after it, so the start index is checked against the event of this transaction.
        const ringStarted = rec.logs
            .filter((log) => log.address.toLowerCase() === taskArgs.rollupproxyaddr.toLowerCase())
            .map((log) => {
                try {
                    return RollupFactory.interface.parseLog(log)
                } catch {
                    return undefined
                }
            })
            .find((parsed) => parsed?.name === "BatchRingStarted")
        const configuredRingStart = hre.ethers.BigNumber.from(await rollup.batchRingStartIndex())
        if (
            !ringStarted ||
            !configuredRingStart.eq(ringStarted.args.startBatchIndex) ||
            configuredRingStart.lt(nextBatchIndex)
        ) {
            throw new Error(
                `Rollup batch ring verification failed: start=${configuredRingStart} ` +
                    `event=${ringStarted?.args.startBatchIndex} committed before=${lastCommitted}`
            )
        }
        const configuredChainID = await rollup.LAYER_2_CHAIN_ID()
        if (!configuredChainID.eq(layer2ChainID)) {
            throw new Error(
                `Rollup L2 chain ID verification failed: expected=${layer2ChainID} actual=${configuredChainID}`
            )
        }
        const currentSize = await rollup.currentRingSize()
        console.log(
            `upgrade Rollup and start the batch ring ${rec.status === 1}; ` +
                `ringStart=${configuredRingStart} ringSize=${currentSize} maxRingSize=${ringSize} finalized=${lastFinalized} ` +
                `l2ChainID=${configuredChainID}`
        )
    })

/*
Proxy__GasOracle

EnableCurie

yarn hardhat gasOracleEnableCurie --gasoracleproxyaddr 0x530000000000000000000000000000000000000f --network l2
*/
task("gasOracleEnableCurie")
    .addParam("gasoracleproxyaddr")
    .setAction(async (taskArgs, hre) => {
        if (!hre.ethers.utils.isAddress(taskArgs.gasoracleproxyaddr)) {
            console.log(
                `GasOracle proxy address check failed ${taskArgs.gasoracleproxyaddr}`
            )
            return
        }

        let iGasOracle = await hre.ethers.getContractAt("GasPriceOracle", taskArgs.gasoracleproxyaddr)
        let isCurie = await iGasOracle.isCurie()

        if (isCurie) {
            console.log("Already set isCurie")
            return
        }

        // enable curie
        const res = await iGasOracle.enableCurie()
        const rec = await res.wait()
        isCurie = await iGasOracle.isCurie()
        console.log(`Enable curie ${isCurie === true ? "succeed" : "failed"}`)
    })

/*
Proxy__GasOracle

yarn hardhat gasOracleProxy-upgrade --l2config ../ops/l2-genesis/deploy-config/qanet-deploy-config.json  --network qanetl2
*/

task("gasOracleProxy-upgrade")
    .addParam("l2config")
    .setAction(async (taskArgs, hre) => {
        const data = fs.readFileSync(taskArgs.l2config);
        // @ts-ignore
        const l2Config = JSON.parse(data);

        const GasPriceOracleFactory = await hre.ethers.getContractFactory("GasPriceOracle")
        const gasOracleProxyNewImpl = await GasPriceOracleFactory.deploy(l2Config.gasPriceOracleOwner)
        await gasOracleProxyNewImpl.deployed()
        let blockNumber = await hre.ethers.provider.getBlockNumber()
        console.log(`GasPriceOracle new impl deploy at ${gasOracleProxyNewImpl.address} and height ${blockNumber}`)

        const ProxyAdminFactory = await hre.ethers.getContractFactory(ContractFactoryName.ProxyAdmin)
        const proxyAdmin = ProxyAdminFactory.attach(predeploys.ProxyAdmin)
        let res = await proxyAdmin.upgrade(predeploys.GasPriceOracle, gasOracleProxyNewImpl.address)
        let rec = await res.wait()
        console.log(`upgrade gasOracleProxy ${rec.status == 1 ? "success" : "failed"}`)
    })
