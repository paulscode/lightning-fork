package lnwallet

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// capOf is a cap of the given number of bitcoin.
func capOf(btc int64) lnwire.MilliSatoshi {
	return lnwire.NewMSatFromSatoshis(btcutil.Amount(btc) *
		btcutil.SatoshiPerBitcoin)
}

// cappedSplice returns a pair whose splice adds 1000 BTC of Alice's, with
// in-flight caps set in its negotiation: Alice requires aliceCap of Bob, Bob
// bobCap of Alice. Both applied their reserves and caps at a connection
// before the splice; with lock, it has locked on both sides since.
func cappedSplice(t *testing.T, aliceCap, bobCap lnwire.MilliSatoshi,
	lock bool) (*LightningChannel, *LightningChannel, chainhash.Hash) {

	t.Helper()

	alice, bob, txid := splicedPair(t, 1_000*btcutil.SatoshiPerBitcoin, 0)
	set := func(lc *LightningChannel, ours, theirs lnwire.MilliSatoshi) {
		err := lc.channelState.UpdateSpliceRecord(txid,
			func(r *channeldb.SpliceRecord) error {
				if r.Negotiation == nil {
					r.Negotiation = &channeldb.SpliceNegotiation{}
				}
				r.Negotiation.OurMaxInFlight = ours
				r.Negotiation.TheirMaxInFlight = theirs

				return nil
			})
		require.NoError(t, err)
	}
	set(alice, aliceCap, bobCap)
	set(bob, bobCap, aliceCap)

	for _, lc := range []*LightningChannel{alice, bob} {
		lc.ApplySpliceReserves()
		lc.ApplySpliceCaps(true)
	}
	if lock {
		scid := lnwire.ShortChannelID{BlockHeight: 900_100, TxIndex: 4}
		require.NoError(t, alice.LockPendingFunding(txid, scid))
		require.NoError(t, bob.LockPendingFunding(txid, scid))
	}

	return alice, bob, txid
}

// reconnect applies reserves and caps on both sides, as at a connection,
// and the channel_reestablish exchange, both naming their current funding.
func reconnect(alice, bob *LightningChannel, aliceSeesBob,
	bobSeesAlice bool) (SpliceCaps, SpliceCaps) {

	aliceCaps, bobCaps := load(alice, bob, aliceSeesBob, bobSeesAlice)
	for _, lc := range []*LightningChannel{alice, bob} {
		cur := fn.Some(lc.channelState.CurrentFundingOutpoint().Hash)
		lc.ApplyReestablishCaps(cur, cur)
	}

	return aliceCaps, bobCaps
}

// load applies reserves and caps on both sides as the channels load for a
// connection that drops before the channel_reestablish exchange.
func load(alice, bob *LightningChannel, aliceSeesBob,
	bobSeesAlice bool) (SpliceCaps, SpliceCaps) {

	alice.ApplySpliceReserves()
	bob.ApplySpliceReserves()

	return alice.ApplySpliceCaps(aliceSeesBob),
		bob.ApplySpliceCaps(bobSeesAlice)
}

// TestSpliceCapsApplied checks a splice raising both caps, between two nodes
// that apply them: nothing changes until the splice locks and a connection
// applies it. On that connection each side accepts up to the new cap from
// the other, its own HTLCs keep the opening cap as a floor, and the rise is
// reported; on the next, its own HTLCs go up to the new cap.
func TestSpliceCapsApplied(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), false)
	require.Equal(t, opening, alice.channelState.RemoteChanCfg.MaxPendingAmount)
	require.Equal(t, opening, alice.channelState.LocalChanCfg.MaxPendingAmount)

	scid := lnwire.ShortChannelID{BlockHeight: 900_100, TxIndex: 4}
	txid := alice.pendingFundings[0].txid()
	require.NoError(t, alice.LockPendingFunding(txid, scid))
	require.NoError(t, bob.LockPendingFunding(txid, scid))

	// The connection the lock takes effect at.
	aliceCaps, _ := reconnect(alice, bob, true, true)
	require.Equal(t, SpliceCaps{
		Ours: capOf(500), Theirs: capOf(400), TheirsBefore: opening,
		Opening: opening, Floor: opening, PeerApplies: true,
		Outgrown: []lnwire.MilliSatoshi{opening},
	}, aliceCaps)
	require.True(t, aliceCaps.Raised())
	require.Equal(t, capOf(500),
		alice.channelState.RemoteChanCfg.MaxPendingAmount)
	require.Equal(t, capOf(400),
		alice.channelState.LocalChanCfg.MaxPendingAmount)
	require.Equal(t, opening, alice.spliceCapFloor)

	// Alice's own HTLC above the opening cap waits for the next
	// connection (her next HTLC ID is 3: splicedPair added 0 to 2); one
	// under it goes.
	big, _ := createHTLC(3, capOf(20))
	_, err := alice.AddHTLC(big, nil)
	require.ErrorIs(t, err, ErrMaxPendingAmount)
	small, _ := createHTLC(3, capOf(5))
	addAndReceiveHTLC(t, alice, bob, small, nil)
	require.NoError(t, ForceStateTransition(alice, bob))

	// The next connection: no floor, and the same HTLC goes; Bob, who
	// applies Alice's 400 BTC cap on her, takes it.
	aliceCaps, _ = reconnect(alice, bob, true, true)
	require.False(t, aliceCaps.Raised())
	require.Zero(t, alice.spliceCapFloor)

	htlc, _ := createHTLC(4, capOf(20))
	addAndReceiveHTLC(t, alice, bob, htlc, nil)
	require.NoError(t, ForceStateTransition(alice, bob))

	// Recorded, so a restart keeps it.
	rec, found, err := alice.channelState.FetchSpliceReserves()
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, capOf(500), rec.InForceOurCap)
	require.Equal(t, capOf(400), rec.InForceTheirCap)

	restarted, err := restartChannel(alice)
	require.NoError(t, err)
	restarted.ApplySpliceReserves()
	caps := restarted.ApplySpliceCaps(true)
	require.False(t, caps.Raised())
	require.Equal(t, capOf(400),
		restarted.channelState.LocalChanCfg.MaxPendingAmount)
}

// TestSpliceCapsPeerDoesNotApply checks a peer without
// option_splice_inflight_cap, which records the caps set in a splice but
// holds us to the opening's: our HTLCs stay under the opening cap, while we
// still raise the one we hold it to.
func TestSpliceCapsPeerDoesNotApply(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)

	aliceCaps, _ := reconnect(alice, bob, false, true)
	require.Equal(t, capOf(500), aliceCaps.Ours)
	require.Equal(t, opening, aliceCaps.Theirs)
	require.False(t, aliceCaps.Raised())
	require.Equal(t, opening, alice.channelState.LocalChanCfg.MaxPendingAmount)

	big, _ := createHTLC(3, capOf(20))
	_, err := alice.AddHTLC(big, nil)
	require.ErrorIs(t, err, ErrMaxPendingAmount)

	// The peer upgrades: the cap rises at that connection, the opening's
	// a floor for it.
	aliceCaps, _ = reconnect(alice, bob, true, true)
	require.True(t, aliceCaps.Raised())
	require.Equal(t, opening, aliceCaps.TheirsBefore)
	require.Equal(t, opening, alice.spliceCapFloor)
}

// TestSpliceCapsNeverSpliced checks that a channel never spliced keeps the
// caps of its opening, with no floor and nothing reported.
func TestSpliceCapsNeverSpliced(t *testing.T) {
	t.Parallel()

	alice, bob, err := CreateTestChannels(t, spliceChanTypes["anchors"])
	require.NoError(t, err)

	opening := alice.channelState.LocalChanCfg.MaxPendingAmount
	aliceCaps, _ := reconnect(alice, bob, true, true)
	require.Equal(t, opening, aliceCaps.Theirs)
	require.False(t, aliceCaps.Raised())
	require.Zero(t, alice.spliceCapFloor)
	require.Equal(t, opening, alice.channelState.LocalChanCfg.MaxPendingAmount)
}

// TestSpliceCapsLockAtReestablish checks a lock completing at the
// channel_reestablish exchange, which a node applying caps as its channel
// loads hasn't applied yet: the peer, switching at the exchange, may offer
// up to the splice's cap at once, which is accepted from then on; our own
// HTLCs stay on the cap applied as the channel loaded.
func TestSpliceCapsLockAtReestablish(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, txid := cappedSplice(t, capOf(500), capOf(400), false)
	reconnect(alice, bob, true, true)
	require.Equal(t, opening, alice.channelState.RemoteChanCfg.MaxPendingAmount)

	alice.ApplyReestablishCaps(fn.Some(txid), fn.Some(txid))
	require.Equal(t, capOf(500),
		alice.channelState.RemoteChanCfg.MaxPendingAmount)
	require.Equal(t, opening, alice.channelState.LocalChanCfg.MaxPendingAmount)

	// A name that isn't a pending splice raises nothing.
	bob.ApplyReestablishCaps(fn.Some(chainhash.Hash{0x01}),
		fn.Some(chainhash.Hash{0x01}))
	require.Equal(t, opening, bob.channelState.RemoteChanCfg.MaxPendingAmount)
}

// TestSpliceCapsSubstitution checks a peer whose channel_reestablish names
// less than the lock it sent (it lost its record): a peer applying the caps
// holds us to the cap the named transaction gives, so our HTLCs keep that one
// on this connection, and the next connection drops it. A peer that doesn't
// apply them holds us to the opening's already, so nothing changes.
func TestSpliceCapsSubstitution(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	for _, applies := range []bool{true, false} {
		alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
		reconnect(alice, bob, applies, true)
		reconnect(alice, bob, applies, true)
		require.Zero(t, alice.spliceCapFloor)

		current := alice.channelState.CurrentFundingOutpoint().Hash
		funding := alice.channelState.FundingOutpoint.Hash
		alice.ApplyReestablishCaps(fn.Some(current), fn.Some(funding))
		if !applies {
			require.Zero(t, alice.spliceCapFloor)
			continue
		}
		require.Equal(t, opening, alice.spliceCapFloor)

		big, _ := createHTLC(3, capOf(20))
		_, err := alice.AddHTLC(big, nil)
		require.ErrorIs(t, err, ErrMaxPendingAmount)

		// Naming the splice itself substitutes nothing.
		alice.ApplySpliceCaps(true)
		alice.ApplyReestablishCaps(fn.Some(current), fn.Some(current))
		require.Zero(t, alice.spliceCapFloor)
	}
}

// TestSpliceCapsNeverFallWithHTLCsInFlight checks a peer that stops applying
// the caps (a downgrade, or splicing turned off) while an HTLC of ours above
// the opening cap is in flight: the cap in the channel's config stays where it
// was, so every commitment carrying that HTLC still passes on both sides, and
// only our new HTLCs keep to the opening cap.
func TestSpliceCapsNeverFallWithHTLCsInFlight(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
	reconnect(alice, bob, true, true)
	reconnect(alice, bob, true, true)

	htlc, _ := createHTLC(3, capOf(20))
	addAndReceiveHTLC(t, alice, bob, htlc, nil)
	require.NoError(t, ForceStateTransition(alice, bob))

	// A restart, then a connection with Bob no longer applying the caps.
	alice, err := restartChannel(alice)
	require.NoError(t, err)
	caps, _ := reconnect(alice, bob, false, true)
	require.Equal(t, capOf(400),
		alice.channelState.LocalChanCfg.MaxPendingAmount)
	require.Equal(t, opening, caps.Theirs)
	require.Equal(t, opening, alice.spliceCapFloor)
	require.False(t, caps.Advertise())

	// A commitment that carries the 20 BTC HTLC still goes through: Bob
	// fails one of the HTLCs splicedPair added.
	require.NoError(t, bob.FailHTLC(0, []byte("x"), nil, nil, nil))
	require.NoError(t, alice.ReceiveFailHTLC(0, []byte("x")))
	require.NoError(t, ForceStateTransition(bob, alice))

	// A new HTLC of Alice's above the opening cap waits.
	big, _ := createHTLC(4, capOf(1))
	_, err = alice.AddHTLC(big, nil)
	require.ErrorIs(t, err, ErrMaxPendingAmount)
}

// TestSpliceCapsAdvertise checks when the channel_update may follow a rise:
// not on the connection it rose at, where our HTLCs keep the earlier cap, but
// at the connections after, from the opening cap, until it is recorded as done;
// then not again until the cap rises past it, and from it.
func TestSpliceCapsAdvertise(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
	caps, _ := reconnect(alice, bob, true, true)
	require.True(t, caps.Raised())
	require.False(t, caps.Advertise())

	// Not done yet (the edge not found): tried again.
	for range 2 {
		caps, _ = reconnect(alice, bob, true, true)
		require.True(t, caps.Advertise())
		require.Equal(t, capOf(400), caps.Theirs)
		require.Equal(t, []lnwire.MilliSatoshi{opening},
			caps.AdvertiseFrom())
	}

	// Done: not tried again, whatever the operator sets since.
	alice.RecordAdvertisedCap(capOf(400))
	caps, _ = reconnect(alice, bob, true, true)
	require.False(t, caps.Advertise())
	require.Equal(t, capOf(400), caps.Advertised)

	// A later rise goes from the opening cap or the one advertised.
	caps.Theirs = capOf(800)
	require.True(t, caps.Advertise())
	require.Equal(t, []lnwire.MilliSatoshi{opening, capOf(400)},
		caps.AdvertiseFrom())
}

// TestSpliceCapsFollowCapacity checks a splice-in with caps above the
// channel's capacity, as the Core Lightning port sets them: neither cap rising
// moves a channel_update held to the opening capacity, so from the connection
// after the lock it follows the capacity instead, up to the cap our HTLCs go
// up to. Not before the lock, and not on a channel never spliced.
func TestSpliceCapsFollowCapacity(t *testing.T) {
	t.Parallel()

	alice, bob, _ := cappedSplice(t, capOf(1_000_000), capOf(1_000_000),
		false)
	opening := lnwire.NewMSatFromSatoshis(alice.channelState.Capacity)
	caps, _ := reconnect(alice, bob, true, true)
	require.False(t, caps.FollowCapacity())

	scid := lnwire.ShortChannelID{BlockHeight: 900_100, TxIndex: 4}
	txid := alice.pendingFundings[0].txid()
	require.NoError(t, alice.LockPendingFunding(txid, scid))
	require.NoError(t, bob.LockPendingFunding(txid, scid))
	require.Greater(t, lnwire.NewMSatFromSatoshis(
		alice.channelState.Capacity), opening)

	// On the connection the caps rise at, the floor holds our HTLCs: not
	// yet.
	caps, _ = reconnect(alice, bob, true, true)
	require.False(t, caps.FollowCapacity())

	caps, _ = reconnect(alice, bob, true, true)
	require.True(t, caps.FollowCapacity())
	require.Equal(t, []lnwire.MilliSatoshi{opening}, caps.Outgrown)
	require.Equal(t, capOf(1_000_000), caps.Theirs)

	// A channel never spliced has nothing it outgrew.
	a, b, err := CreateTestChannels(t, spliceChanTypes["anchors"])
	require.NoError(t, err)
	caps, _ = reconnect(a, b, true, true)
	require.False(t, caps.FollowCapacity())
}

// TestSpliceCapsStoredWhenApplied checks that a raised cap is written to the
// stored channel as it is applied, not only with the next commitment: Alice
// offers an HTLC above the opening cap and restarts before Bob's
// commitment_signed reaches her, and Bob no longer applies the caps at the
// next connection. Without the write, her cap would fall back to the stored
// opening one and Bob's commitment carrying her HTLC would be refused.
func TestSpliceCapsStoredWhenApplied(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
	reconnect(alice, bob, true, true)

	// Stored at the connection that applied it, before any commitment.
	stored, err := restartChannel(alice)
	require.NoError(t, err)
	require.Equal(t, capOf(400),
		stored.channelState.LocalChanCfg.MaxPendingAmount)
	require.Equal(t, capOf(500),
		stored.channelState.RemoteChanCfg.MaxPendingAmount)

	reconnect(alice, bob, true, true)
	htlc, _ := createHTLC(3, capOf(20))
	addAndReceiveHTLC(t, alice, bob, htlc, nil)
	aliceSig, err := alice.SignNextCommitment(ctxb)
	require.NoError(t, err)
	require.NoError(t, bob.ReceiveNewCommitment(aliceSig.CommitSigs))
	bobRev, _, _, err := bob.RevokeCurrentCommitment()
	require.NoError(t, err)
	_, _, err = alice.ReceiveRevocation(bobRev)
	require.NoError(t, err)

	alice, err = restartChannel(alice)
	require.NoError(t, err)
	alice.ApplySpliceReserves()
	caps := alice.ApplySpliceCaps(false)
	require.Equal(t, opening, caps.Theirs)

	bobSig, err := bob.SignNextCommitment(ctxb)
	require.NoError(t, err)
	require.NoError(t, alice.ReceiveNewCommitment(bobSig.CommitSigs))
}

// TestSpliceCapsWithdraw checks a peer that stops applying the caps after our
// channel_update was raised: it is brought back to the opening cap, once, and
// raised again when the peer applies them again.
func TestSpliceCapsWithdraw(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
	reconnect(alice, bob, true, true)
	caps, _ := reconnect(alice, bob, true, true)
	require.True(t, caps.Advertise())
	alice.RecordAdvertisedCap(caps.Theirs)

	caps, _ = reconnect(alice, bob, false, true)
	require.False(t, caps.Advertise())
	require.True(t, caps.Withdraw())
	alice.RecordAdvertisedCap(0)

	caps, _ = reconnect(alice, bob, false, true)
	require.False(t, caps.Withdraw())

	// The peer applies them again: from the opening cap, after the
	// connection the cap rises at.
	caps, _ = reconnect(alice, bob, true, true)
	require.True(t, caps.Raised())
	require.False(t, caps.Advertise())
	caps, _ = reconnect(alice, bob, true, true)
	require.True(t, caps.Advertise())
	require.Equal(t, []lnwire.MilliSatoshi{opening}, caps.AdvertiseFrom())
}

// TestSpliceCapsDropBeforeExchange checks a connection that drops after the
// channel loads but before the channel_reestablish exchange: the rise isn't
// recorded, so the next connection keeps the floor for it again, since the
// peer may not have seen our lock yet.
func TestSpliceCapsDropBeforeExchange(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)

	aliceCaps, _ := load(alice, bob, true, true)
	require.True(t, aliceCaps.Raised())
	require.Equal(t, opening, alice.spliceCapFloor)

	aliceCaps, _ = reconnect(alice, bob, true, true)
	require.True(t, aliceCaps.Raised(), "the rise counts again")
	require.Equal(t, opening, alice.spliceCapFloor)

	aliceCaps, _ = reconnect(alice, bob, true, true)
	require.False(t, aliceCaps.Raised())
	require.Zero(t, alice.spliceCapFloor)
}

// TestSpliceCapsLockAtExchangeNextConnection checks a lock completing at the
// channel_reestablish exchange: the cap the peer may offer us is recorded,
// but ours keeps the floor on the next connection, since the peer may not
// have received our channel_reestablish and may complete the lock only as
// its channel loads then; from the one after, our HTLCs go up to it.
func TestSpliceCapsLockAtExchangeNextConnection(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, txid := cappedSplice(t, capOf(500), capOf(400), false)

	// The lock completes as the two reconnect.
	load(alice, bob, true, true)
	alice.ApplyReestablishCaps(fn.Some(txid), fn.Some(txid))
	scid := lnwire.ShortChannelID{BlockHeight: 900_100, TxIndex: 4}
	require.NoError(t, alice.LockPendingFunding(txid, scid))
	require.NoError(t, bob.LockPendingFunding(txid, scid))

	rec, found, err := alice.channelState.FetchSpliceReserves()
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, capOf(500), rec.InForceOurCap)
	require.Equal(t, opening, rec.InForceTheirCap)

	aliceCaps, _ := reconnect(alice, bob, true, true)
	require.True(t, aliceCaps.Raised())
	require.Equal(t, opening, alice.spliceCapFloor)

	aliceCaps, _ = reconnect(alice, bob, true, true)
	require.False(t, aliceCaps.Raised())
	require.Zero(t, alice.spliceCapFloor)
	htlc, _ := createHTLC(3, capOf(20))
	addAndReceiveHTLC(t, alice, bob, htlc, nil)
	require.NoError(t, ForceStateTransition(alice, bob))
}

// TestSpliceLimitsInForce checks what listchannels reports for a connection:
// the sending floor below the cap in the config on the connection it rose
// at, the cap itself from the next, and the reserves applied as the channel
// loaded.
func TestSpliceLimitsInForce(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)

	reconnect(alice, bob, true, true)
	local, remote, sendCap := alice.LimitsInForce()
	require.Equal(t, opening, sendCap)
	require.Equal(t, capOf(400),
		alice.channelState.LocalChanCfg.MaxPendingAmount)
	require.Equal(t, alice.channelState.LocalChanCfg.ChanReserve, local)
	require.Equal(t, alice.channelState.RemoteChanCfg.ChanReserve, remote)

	reconnect(alice, bob, true, true)
	_, _, sendCap = alice.LimitsInForce()
	require.Equal(t, capOf(400), sendCap)

	// The peer drops the bit: the opening's for our new HTLCs.
	reconnect(alice, bob, false, true)
	_, _, sendCap = alice.LimitsInForce()
	require.Equal(t, opening, sendCap)
}

// TestSpliceCapsSendingCapPending checks what a connection reports, after its
// channel_reestablish exchange, of a higher cap a later connection lets our
// HTLCs go up to: on the connection a rise comes in at, the cap before it and
// the new one, and nothing from the next; at a lock completing at the
// exchange, the splice's cap, again on the connection after it, which takes
// the rise; nothing when the connection drops before the exchange, the peer
// doesn't apply the caps, or its channel_reestablish named less than it
// locked.
func TestSpliceCapsSendingCapPending(t *testing.T) {
	t.Parallel()

	opening := capOf(10)
	pending := func(lc *LightningChannel, now,
		next lnwire.MilliSatoshi) {

		t.Helper()
		gotNow, gotNext, ok := lc.SendingCapPending()
		require.True(t, ok)
		require.Equal(t, now, gotNow)
		require.Equal(t, next, gotNext)
	}
	none := func(lc *LightningChannel) {
		t.Helper()
		_, _, ok := lc.SendingCapPending()
		require.False(t, ok)
	}

	// A rise at the connection: one reconnection brings it in.
	alice, bob, _ := cappedSplice(t, capOf(500), capOf(400), true)
	none(alice)
	load(alice, bob, true, true)
	none(alice)
	reconnect(alice, bob, true, true)
	pending(alice, opening, capOf(400))
	pending(bob, opening, capOf(500))
	reconnect(alice, bob, true, true)
	none(alice)
	none(bob)

	// A lock completing at the exchange: two.
	alice, bob, txid := cappedSplice(t, capOf(500), capOf(400), false)
	load(alice, bob, true, true)
	alice.ApplyReestablishCaps(fn.Some(txid), fn.Some(txid))
	pending(alice, opening, capOf(400))
	scid := lnwire.ShortChannelID{BlockHeight: 900_100, TxIndex: 4}
	require.NoError(t, alice.LockPendingFunding(txid, scid))
	require.NoError(t, bob.LockPendingFunding(txid, scid))
	reconnect(alice, bob, true, true)
	pending(alice, opening, capOf(400))
	reconnect(alice, bob, true, true)
	none(alice)

	// A peer that doesn't apply the caps holds us to the opening's on
	// every connection.
	alice, bob, _ = cappedSplice(t, capOf(500), capOf(400), true)
	reconnect(alice, bob, false, true)
	none(alice)
	reconnect(alice, bob, false, true)
	none(alice)

	// The peer naming less than it locked: its next channel_reestablish
	// may do the same, so nothing is promised.
	alice, bob, _ = cappedSplice(t, capOf(500), capOf(400), true)
	load(alice, bob, true, true)
	current := alice.channelState.CurrentFundingOutpoint().Hash
	funding := alice.channelState.FundingOutpoint.Hash
	alice.ApplyReestablishCaps(fn.Some(current), fn.Some(funding))
	none(alice)

	// Never spliced.
	alice, bob, _ = cappedSplice(t, capOf(500), capOf(400), false)
	reconnect(alice, bob, true, true)
	none(alice)
}
