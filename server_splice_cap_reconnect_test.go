package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestSpliceCapReconnect checks when the server lets a peer's connection be
// dropped so a channel's raised in-flight cap comes in: for a persistent peer
// or an inbound one, which will be reconnected, at most maxCapReconnects
// times for a channel and cap, counted again for a higher cap and apart for
// another channel.
func TestSpliceCapReconnect(t *testing.T) {
	t.Parallel()

	s := &server{
		persistentPeers: map[string]bool{},
		capReconnects:   map[wire.OutPoint]capReconnect{},
	}
	var persistent, other [33]byte
	persistent[0], other[0] = 2, 3
	s.persistentPeers[string(persistent[:])] = false
	cp := wire.OutPoint{Hash: chainhash.Hash{1}}
	cp2 := wire.OutPoint{Hash: chainhash.Hash{2}}
	const (
		cap1 = lnwire.MilliSatoshi(1_000)
		cap2 = lnwire.MilliSatoshi(2_000)
	)

	// Outbound and not persistent: nobody would reconnect it.
	require.False(t, s.spliceCapReconnect(other, false, cp, cap1))

	// Inbound: the peer dials again.
	require.True(t, s.spliceCapReconnect(other, true, cp2, cap1))

	for range maxCapReconnects {
		require.True(t, s.spliceCapReconnect(persistent, false, cp,
			cap1))
	}
	require.False(t, s.spliceCapReconnect(persistent, false, cp, cap1))

	// A higher cap from a later splice starts over.
	require.True(t, s.spliceCapReconnect(persistent, false, cp, cap2))
}
