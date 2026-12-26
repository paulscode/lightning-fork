package lnd

import (
	"testing"

	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestChangeAddressType checks change-address-type's values: empty leaves
// lnd's own choice (and btcwallet's change scope), p2wkh and p2tr set the
// address type and the change key scope, and anything else is refused.
func TestChangeAddressType(t *testing.T) {
	t.Parallel()

	none, err := parseChangeAddressType("")
	require.NoError(t, err)
	require.True(t, none.IsNone())
	require.Nil(t, changeKeyScope(none))

	p2wkh, err := parseChangeAddressType("p2wkh")
	require.NoError(t, err)
	require.Equal(t, fn.Some(lnwallet.WitnessPubKey), p2wkh)
	require.Equal(t, &waddrmgr.KeyScopeBIP0084, changeKeyScope(p2wkh))

	p2tr, err := parseChangeAddressType("p2tr")
	require.NoError(t, err)
	require.Equal(t, fn.Some(lnwallet.TaprootPubkey), p2tr)
	require.Equal(t, &waddrmgr.KeyScopeBIP0086, changeKeyScope(p2tr))

	_, err = parseChangeAddressType("np2wkh")
	require.ErrorContains(t, err, "unknown change-address-type")
}
