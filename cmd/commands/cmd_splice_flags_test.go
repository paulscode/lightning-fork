package commands

import (
	"flag"
	"testing"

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

// TestSpliceFeeRateFlags checks the fee rate flags: a rate in sat/vbyte or
// in sat/kw, not both.
func TestSpliceFeeRateFlags(t *testing.T) {
	t.Parallel()

	parse := func(args ...string) (uint64, uint64, error) {
		set := flag.NewFlagSet("splice", flag.ContinueOnError)
		for _, f := range spliceFlags {
			f.Apply(set)
		}
		require.NoError(t, set.Parse(args))

		return spliceFeeRate(cli.NewContext(nil, set, nil))
	}

	vb, kw, err := parse("--sat_per_kw=275")
	require.NoError(t, err)
	require.Zero(t, vb)
	require.EqualValues(t, 275, kw)

	vb, kw, err = parse("--sat_per_vbyte=2")
	require.NoError(t, err)
	require.EqualValues(t, 2, vb)
	require.Zero(t, kw)

	_, _, err = parse("--sat_per_vbyte=2", "--sat_per_kw=275")
	require.ErrorContains(t, err, "not both")
}
