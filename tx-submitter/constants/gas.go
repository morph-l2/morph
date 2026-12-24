package constants

// MinRollupTxGasBase covers a cold batch ring entry and growth (~867k gas
// on Amsterdam), before L1 messages and the configured gas limit buffer.
const MinRollupTxGasBase uint64 = 900_000
