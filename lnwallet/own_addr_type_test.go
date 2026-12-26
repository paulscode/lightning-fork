package lnwallet

import (
	"testing"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/stretchr/testify/require"
)

// TestOwnAddrType checks the address type of the node's own new addresses:
// lnd's choice for each unless change-address-type sets one, and a
// cooperative close's P2TR only with a peer that allows it.
func TestOwnAddrType(t *testing.T) {
	t.Parallel()

	unset := &LightningWallet{}
	require.Equal(t, TaprootPubkey, unset.OwnAddrType(TaprootPubkey))
	require.Equal(t, WitnessPubKey, unset.OwnAddrType(WitnessPubKey))
	require.Equal(t, TaprootPubkey, unset.CloseAddrType(true))
	require.Equal(t, WitnessPubKey, unset.CloseAddrType(false))

	var none *LightningWallet
	require.Equal(t, TaprootPubkey, none.OwnAddrType(TaprootPubkey))

	p2wkh := &LightningWallet{
		Cfg: Config{OwnAddressType: fn.Some(WitnessPubKey)},
	}
	require.Equal(t, WitnessPubKey, p2wkh.OwnAddrType(TaprootPubkey))
	require.Equal(t, WitnessPubKey, p2wkh.CloseAddrType(true))
	require.Equal(t, WitnessPubKey, p2wkh.CloseAddrType(false))

	p2tr := &LightningWallet{
		Cfg: Config{OwnAddressType: fn.Some(TaprootPubkey)},
	}
	require.Equal(t, TaprootPubkey, p2tr.OwnAddrType(WitnessPubKey))
	require.Equal(t, TaprootPubkey, p2tr.CloseAddrType(true))
	require.Equal(t, WitnessPubKey, p2tr.CloseAddrType(false))
}
