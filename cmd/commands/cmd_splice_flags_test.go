package commands

import (
	"flag"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

// TestSpliceEstimateFlags checks the estimate doesn't offer force_low_fee,
// which its request can't carry, and keeps every other splice flag.
func TestSpliceEstimateFlags(t *testing.T) {
	t.Parallel()

	flags := estimateFlags()
	require.Len(t, flags, len(spliceFlags)-1)
	for _, f := range flags {
		require.NotEqual(t, "force_low_fee", f.GetName())
	}
}

// TestSpliceChangeTypeFlag checks --change_type maps to the RPC's change
// types and refuses anything else.
func TestSpliceChangeTypeFlag(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]lnrpc.SpliceChangeType{
		"":      lnrpc.SpliceChangeType_SPLICE_CHANGE_DEFAULT,
		"p2wkh": lnrpc.SpliceChangeType_SPLICE_CHANGE_P2WKH,
		"p2tr":  lnrpc.SpliceChangeType_SPLICE_CHANGE_P2TR,
	} {
		set := flag.NewFlagSet("in", flag.ContinueOnError)
		set.String("change_type", "", "")
		require.NoError(t, set.Parse([]string{"--change_type=" + value}))
		got, err := spliceChangeType(cli.NewContext(nil, set, nil))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	set := flag.NewFlagSet("in", flag.ContinueOnError)
	set.String("change_type", "", "")
	require.NoError(t, set.Parse([]string{"--change_type=p2pkh"}))
	_, err := spliceChangeType(cli.NewContext(nil, set, nil))
	require.ErrorContains(t, err, "unknown change_type")
}
