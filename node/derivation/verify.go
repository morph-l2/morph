package derivation

import "errors"

// ErrBatchVerifyDivergence is wrapped by verification errors that represent
// a true "verifier reached a verdict of inconsistent" — i.e. the local
// chain disagrees with what L1 committed. Currently produced by verify_local's
// rebuildBlob, for kind blob_count_mismatch; its call site logs and retries
// without inspecting the sentinel.
//
// Transient or runtime errors (RPC down, tx parsing failure, encoding bug,
// ...) intentionally do NOT wrap this sentinel: they reflect "verifier could
// not run", not "verifier determined divergence".
//
// State root and withdrawal root mismatches are not errors: they are judged
// and reported by fault detection (fault_detection.go).
var ErrBatchVerifyDivergence = errors.New("batch verify: divergence verdict")
