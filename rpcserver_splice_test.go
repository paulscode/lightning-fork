package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

// TestSplicePermissions pins the permissions of the splice RPCs. Starting a
// splice moves funds between the wallet and a channel, so it needs on-chain
// and off-chain write, as opening and closing do: a macaroon with
// offchain:write alone (the dashboard's "Lightning wallet" preset promises it
// can't send on-chain) can't splice. Estimating is read-only.
func TestSplicePermissions(t *testing.T) {
	t.Parallel()

	perms := MainRPCServerPermissions()

	require.ElementsMatch(t, []bakery.Op{
		{Entity: "onchain", Action: "write"},
		{Entity: "offchain", Action: "write"},
	}, perms["/lnrpc.Lightning/SpliceChannel"])

	require.ElementsMatch(t, []bakery.Op{
		{Entity: "onchain", Action: "read"},
		{Entity: "offchain", Action: "read"},
	}, perms["/lnrpc.Lightning/EstimateSplice"])

	// The same as opening and closing a channel.
	require.ElementsMatch(t, perms["/lnrpc.Lightning/OpenChannel"],
		perms["/lnrpc.Lightning/SpliceChannel"])
	require.ElementsMatch(t, perms["/lnrpc.Lightning/CloseChannel"],
		perms["/lnrpc.Lightning/SpliceChannel"])
}

// TestSpliceRequestRanges checks the request's amount and fee rate are
// refused out of range before anything else is looked at: a mistyped rate
// would pay the channel's balance in fees.
func TestSpliceRequestRanges(t *testing.T) {
	t.Parallel()

	r := &rpcServer{}
	for _, tc := range []struct {
		amount int64
		rate   uint64
		rateKw uint64
		want   string
	}{
		{amount: -1, want: "negative amount"},
		{amount: btcutil.MaxSatoshi + 1, want: "most that can exist"},
		{amount: 100_000, rate: maxSpliceSatPerVByte + 1,
			want: "fee rate above"},
		{amount: 100_000, rateKw: maxSpliceSatPerKw + 1,
			want: "fee rate above"},
		{amount: 100_000, rate: 2, rateKw: 275,
			want: "sat_per_vbyte and sat_per_kw both set"},
	} {
		_, _, err := r.spliceRequest(
			nil, lnrpc.SpliceDirection_SPLICE_IN, tc.amount, false,
			tc.rate, tc.rateKw, 0, "", false, nil,
		)
		require.ErrorContains(t, err, tc.want)
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		// The estimate the same.
		_, err = r.EstimateSplice(t.Context(),
			&lnrpc.EstimateSpliceRequest{
				AmountSat: tc.amount, SatPerVbyte: tc.rate,
				SatPerKw: tc.rateKw,
			})
		require.ErrorContains(t, err, tc.want)
	}

	// The most in sat/kw is the most in sat/vbyte.
	require.NoError(t, checkSpliceRanges(100_000, 0, maxSpliceSatPerKw))
}

// TestSpliceFeeRateKw checks a rate in sat/kw is used as it is, between
// whole sat/vbyte, while one in sat/vbyte and a confirmation target work as
// before.
func TestSpliceFeeRateKw(t *testing.T) {
	t.Parallel()

	est := chainfee.NewStaticEstimator(3_000, 253)
	r := &rpcServer{server: &server{cc: &chainreg.ChainControl{
		PartialChainControl: &chainreg.PartialChainControl{
			FeeEstimator: est,
		},
	}}}

	rate, err := r.spliceFeeRate(0, 275, 0)
	require.NoError(t, err)
	require.Equal(t, chainfee.SatPerKWeight(275), rate)
	require.Equal(t, chainfee.SatPerKVByte(1_100), rate.FeePerKVByte())

	// Just above the relay fee, and just below it (refused later, as
	// below the minimum relay fee): as asked.
	for _, kw := range []uint64{254, 252} {
		rate, err = r.spliceFeeRate(0, kw, 0)
		require.NoError(t, err)
		require.EqualValues(t, kw, rate)
	}

	// 250 sat/kw is 1 sat/vbyte, raised to the relay fee as that is.
	rate, err = r.spliceFeeRate(0, 250, 0)
	require.NoError(t, err)
	require.Equal(t, chainfee.SatPerKWeight(253), rate)
	vb, err := r.spliceFeeRate(1, 0, 0)
	require.NoError(t, err)
	require.Equal(t, vb, rate)

	rate, err = r.spliceFeeRate(0, 0, 0)
	require.NoError(t, err)
	require.Equal(t, chainfee.SatPerKWeight(3_000), rate)
}
