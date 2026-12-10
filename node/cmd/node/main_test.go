package main

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"morph-l2/node/alpenglow"
)

// TestDevnetFixtures loads the validator set and the validator keys that the
// docker devnet installs into its nodes, the way the node itself loads them:
// the set must pass its proof-of-possession checks, and the key in node<N>
// must be validator N, since the devnet's node directories are in that order.
func TestDevnetFixtures(t *testing.T) {
	docker := filepath.Join("..", "..", "..", "ops", "docker")

	validators, err := alpenglow.LoadValidators(filepath.Join(docker, "validators.json"))
	require.NoError(t, err)
	require.Equal(t, 4, validators.Len())

	for i := 0; i < validators.Len(); i++ {
		key, err := alpenglow.LoadKeyFile(filepath.Join(docker, fmt.Sprintf("node%d", i), "validator_key.json"))
		require.NoError(t, err)
		require.Equal(t, i, validators.IndexOf(key.PublicKey()))
		require.Equal(t, uint64(1), validators.Stake(i))
	}
}
