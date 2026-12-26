package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/interactivetx"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// changeAddresses is a wallet's address source that records what it was
// asked for, and makes addresses of that type.
type changeAddresses struct {
	addrType lnwallet.AddressType
	change   bool
	account  string
}

func (c *changeAddresses) NewAddress(t lnwallet.AddressType, change bool,
	account string) (btcutil.Address, error) {

	c.addrType, c.change, c.account = t, change, account
	if t == lnwallet.TaprootPubkey {
		return btcutil.NewAddressTaproot(
			make([]byte, 32), &chaincfg.RegressionNetParams,
		)
	}

	return btcutil.NewAddressWitnessPubKeyHash(
		make([]byte, 20), &chaincfg.RegressionNetParams,
	)
}

// TestSpliceChangeType checks a splice's change goes to a new change
// address of the default account, P2WKH unless the request asks for P2TR,
// and that the estimate weighs the same change output, at the same dust
// limit.
func TestSpliceChangeType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rpc      lnrpc.SpliceChangeType
		addrType lnwallet.AddressType
		name     string
		dust     btcutil.Amount
	}{
		{lnrpc.SpliceChangeType_SPLICE_CHANGE_DEFAULT,
			lnwallet.WitnessPubKey, "p2wkh", 294},
		{lnrpc.SpliceChangeType_SPLICE_CHANGE_P2WKH,
			lnwallet.WitnessPubKey, "p2wkh", 294},
		{lnrpc.SpliceChangeType_SPLICE_CHANGE_P2TR,
			lnwallet.TaprootPubkey, "p2tr", 330},
	}
	for _, tc := range tests {
		kind, err := spliceChangeType(tc.rpc)
		require.NoError(t, err)

		src := &changeAddresses{}
		script, err := spliceChangeScript(src)(kind)
		require.NoError(t, err)
		require.Equal(t, tc.addrType, src.addrType)
		require.True(t, src.change)
		require.Equal(t, lnwallet.DefaultAccountName, src.account)
		require.Equal(t, tc.addrType == lnwallet.TaprootPubkey,
			txscript.IsPayToTaproot(script))
		require.Equal(t, tc.addrType == lnwallet.WitnessPubKey,
			txscript.IsPayToWitnessPubKeyHash(script))
		require.Equal(t, tc.name, changeTypeName(kind))

		placeholder := changePlaceholder(kind)
		require.Len(t, placeholder, len(script))
		require.Equal(t,
			interactivetx.OutputWeight(script),
			interactivetx.OutputWeight(placeholder))

		dust := btcutil.Amount(mempool.GetDustThreshold(
			&wire.TxOut{PkScript: script},
		))
		require.Equal(t, tc.dust, dust)
		require.Equal(t, dust,
			lnwallet.DustLimitForSize(len(placeholder)))
	}

	_, err := spliceChangeType(lnrpc.SpliceChangeType(7))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
