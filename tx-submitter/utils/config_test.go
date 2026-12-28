package utils

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"

	"morph-l2/tx-submitter/flags"
)

func TestValidateBatchSealingConfig(t *testing.T) {
	require.Error(t, validateBatchSealingConfig(0, 0))
	require.NoError(t, validateBatchSealingConfig(1, 0))
	require.NoError(t, validateBatchSealingConfig(0, 1))
	require.NoError(t, validateBatchSealingConfig(1, 1))
}

func TestMaxL1MessagesPerBatchConfig(t *testing.T) {
	require.Contains(t, flags.Flags, flags.MaxL1MessagesPerBatchFlag)
	require.Zero(t, flags.MaxL1MessagesPerBatchFlag.Value)
	t.Setenv("TX_SUBMITTER_MAX_L1_MESSAGES_PER_BATCH", "256")
	set := flag.NewFlagSet("submitter", flag.ContinueOnError)
	flags.MaxL1MessagesPerBatchFlag.Apply(set)
	set.Uint64(flags.BatchTimeoutFlag.Name, 60, "")
	ctx := cli.NewContext(cli.NewApp(), set, nil)
	cfg, err := NewConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(256), cfg.MaxL1MessagesPerBatch)

	require.NoError(t, set.Parse([]string{"--max_l1_messages_per_batch=65535"}))
	cfg, err = NewConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(65535), cfg.MaxL1MessagesPerBatch)

	require.NoError(t, set.Parse([]string{"--max_l1_messages_per_batch=65536"}))
	_, err = NewConfig(ctx)
	require.ErrorContains(t, err, "max_l1_messages_per_batch must not exceed 65535")
}
