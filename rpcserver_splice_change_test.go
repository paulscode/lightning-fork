package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/interactivetx"
	"github.com/stretchr/testify/require"
)

// changeAddresses is a wallet's address source that records what it was
// asked for.
type changeAddresses struct {
	addrType lnwallet.AddressType
	change   bool
	account  string
}

func (c *changeAddresses) NewAddress(t lnwallet.AddressType, change bool,
	account string) (btcutil.Address, error) {

	c.addrType, c.change, c.account = t, change, account

	return btcutil.NewAddressTaproot(
		make([]byte, 32), &chaincfg.RegressionNetParams,
	)
}

// TestSpliceChangeP2TR checks a splice's change goes to a new P2TR change
// address of the default account, as a channel open's does, and that the
// estimate weighs the same change output, at the same dust limit.
func TestSpliceChangeP2TR(t *testing.T) {
	t.Parallel()

	src := &changeAddresses{}
	script, err := spliceChangeScript(src)()
	require.NoError(t, err)
	require.Equal(t, lnwallet.TaprootPubkey, src.addrType)
	require.True(t, src.change)
	require.Equal(t, lnwallet.DefaultAccountName, src.account)
	require.True(t, txscript.IsPayToTaproot(script))

	placeholder := p2trPlaceholder()
	require.True(t, txscript.IsPayToTaproot(placeholder))
	require.Len(t, placeholder, len(script))
	require.Equal(t,
		interactivetx.OutputWeight(script),
		interactivetx.OutputWeight(placeholder))

	// The dust limit of the placeholder is a P2TR output's, not the
	// P2WPKH one of before.
	dust := btcutil.Amount(mempool.GetDustThreshold(
		&wire.TxOut{PkScript: script},
	))
	require.Equal(t, btcutil.Amount(330), dust)
	require.Equal(t, dust, lnwallet.DustLimitForSize(len(placeholder)))
}
