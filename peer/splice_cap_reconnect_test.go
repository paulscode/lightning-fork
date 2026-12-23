package peer

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// capReconnectTiming shortens the waits of the reconnection for a raised
// in-flight cap for a test, restoring them after it.
func capReconnectTiming(t *testing.T, wait time.Duration) {
	delay, retry, w := capReconnectDelay, capReconnectRetry,
		capReconnectWait
	capReconnectDelay = 10 * time.Millisecond
	capReconnectRetry = 10 * time.Millisecond
	capReconnectWait = wait
	t.Cleanup(func() {
		capReconnectDelay, capReconnectRetry = delay, retry
		capReconnectWait = w
	})
}

// disconnected says the peer's connection was dropped.
func disconnected(p *Brontide) bool {
	return atomic.LoadInt32(&p.disconnect) == 1
}

// TestSendingCapPendingReconnects checks the reconnection for a cap a splice
// raised: the connection is dropped once it is idle, a busy one waits, the
// server is asked once per connection with the channel and the cap, and a
// refusal leaves the connection up.
//
// Not parallel: it shortens package-wide waits.
func TestSendingCapPendingReconnects(t *testing.T) {
	capReconnectTiming(t, time.Hour)

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	peer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	require.Empty(t, peer.capReconnectBusy())

	type ask struct {
		chanPoint wire.OutPoint
		next      lnwire.MilliSatoshi
	}
	asked := make(chan ask, 4)
	peer.cfg.SpliceCapReconnect = func(_ [33]byte, _ bool,
		cp wire.OutPoint, next lnwire.MilliSatoshi) bool {

		asked <- ask{cp, next}

		return true
	}

	// A close under way keeps it waiting.
	peer.activeChanCloses.Store(chanID, makeNegotiateCloser(nil))
	require.Contains(t, peer.capReconnectBusy(), "closing")
	peer.sendingCapPending(chanPoint, 1_000, 2_000)
	peer.sendingCapPending(chanPoint, 1_000, 2_000)
	require.Never(t, func() bool {
		return len(asked) > 0 || disconnected(peer)
	}, 100*time.Millisecond, 10*time.Millisecond)

	// Idle: asked once, then dropped.
	peer.activeChanCloses.Delete(chanID)
	require.Eventually(t, func() bool {
		return disconnected(peer)
	}, timeout, 10*time.Millisecond)
	require.Equal(t, ask{chanPoint, 2_000}, <-asked)
	require.Empty(t, asked)
}

// TestSendingCapPendingRefusedOrBusy checks a reconnection the server
// refuses, and one given up after the connection stayed busy: the connection
// stays up in both, and a channel with an update not yet signed is busy.
//
// Not parallel: it shortens package-wide waits.
func TestSendingCapPendingRefusedOrBusy(t *testing.T) {
	capReconnectTiming(t, time.Hour)

	// Bounds an HTLC fits in, in place of the harness's random ones.
	bounds := func(a, b *channeldb.OpenChannel) {
		for _, c := range []*channeldb.ChannelConfig{
			&a.LocalChanCfg, &a.RemoteChanCfg,
			&b.LocalChanCfg, &b.RemoteChanCfg,
		} {
			c.ChannelStateBounds = channeldb.ChannelStateBounds{
				MaxPendingAmount: lnwire.NewMSatFromSatoshis(
					a.Capacity,
				),
				MinHTLC:          1,
				MaxAcceptedHtlcs: 483,
			}
		}
	}
	harness, err := createTestPeerWithChannel(t, bounds)
	require.NoError(t, err)
	peer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	// No server hook: nothing.
	peer.sendingCapPending(chanPoint, 1_000, 2_000)
	require.False(t, peer.capReconnect.Load())

	refused := make(chan struct{}, 1)
	peer.cfg.SpliceCapReconnect = func(_ [33]byte, _ bool,
		_ wire.OutPoint, _ lnwire.MilliSatoshi) bool {

		refused <- struct{}{}

		return false
	}
	peer.sendingCapPending(chanPoint, 1_000, 2_000)
	_, err = fn.RecvOrTimeout(refused, timeout)
	require.NoError(t, err)
	require.Never(t, func() bool {
		return disconnected(peer)
	}, 100*time.Millisecond, 10*time.Millisecond)

	// An HTLC of the peer's not yet signed.
	ch, ok := peer.activeChannels.Load(chanID)
	require.True(t, ok)
	htlc := &lnwire.UpdateAddHTLC{
		PaymentHash: [32]byte{1},
		Amount:      lnwire.NewMSatFromSatoshis(10_000),
		Expiry:      500,
	}
	_, err = ch.ReceiveHTLC(htlc)
	require.NoError(t, err)
	require.Contains(t, peer.capReconnectBusy(), "in flight")

	// Busy past the wait: given up, without asking.
	capReconnectWait = 0
	peer.capReconnect.Store(false)
	peer.sendingCapPending(chanPoint, 1_000, 2_000)
	require.Never(t, func() bool {
		return len(refused) > 0 || disconnected(peer)
	}, 200*time.Millisecond, 10*time.Millisecond)
}
