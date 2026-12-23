package lnwallet

import (
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
)

// SpliceCaps is what ApplySpliceCaps applied, in max_htlc_value_in_flight_msat:
// the cap the peer's HTLCs are held to (Ours), the one our new HTLCs may go up
// to with this peer (Theirs), the latter as of the channel's last connection
// (TheirsBefore) and at its opening (Opening), the one our new HTLCs keep on
// this connection if lower (Floor, zero for none), the cap our
// channel_update's max_htlc was last raised to (Advertised, zero for none),
// whether the peer applies the caps (PeerApplies), and the capacities of the
// fundings the channel's splices left, below its current one (Outgrown).
type SpliceCaps struct {
	Ours         lnwire.MilliSatoshi
	Theirs       lnwire.MilliSatoshi
	TheirsBefore lnwire.MilliSatoshi
	Opening      lnwire.MilliSatoshi
	Floor        lnwire.MilliSatoshi
	Advertised   lnwire.MilliSatoshi
	PeerApplies  bool
	Outgrown     []lnwire.MilliSatoshi
}

// FollowCapacity says a channel_update held to the capacity of a funding the
// channel has since outgrown (Outgrown) should rise with the capacity, up to
// the cap our new HTLCs go up to (Theirs): a peer whose cap is above the
// channel's capacity, as the Core Lightning port's is, never raises it, so
// nothing else would. Not while a floor holds our HTLCs lower.
func (c SpliceCaps) FollowCapacity() bool {
	return c.Floor == 0 && len(c.Outgrown) > 0
}

// Raised says the cap our new HTLCs may go up to rose at this connection.
func (c SpliceCaps) Raised() bool {
	return c.TheirsBefore != 0 && c.Theirs > c.TheirsBefore
}

// Advertise says a channel_update still at the opening cap, or at the one it
// was last raised to, should rise to Theirs now: it is above both, and
// nothing holds our HTLCs below it on this connection.
func (c SpliceCaps) Advertise() bool {
	return c.Floor == 0 && c.Theirs > max(c.Opening, c.Advertised)
}

// Withdraw says a channel_update we raised should come back to the opening
// cap: the peer no longer applies the caps, so our HTLCs no longer go above it.
func (c SpliceCaps) Withdraw() bool {
	return !c.PeerApplies && c.Advertised > c.Opening
}

// AdvertiseFrom is the max_htlc a channel_update may still be at to follow a
// rise: the opening cap, and the one it was last raised to.
func (c SpliceCaps) AdvertiseFrom() []lnwire.MilliSatoshi {
	from := []lnwire.MilliSatoshi{c.Opening}
	if c.Advertised != 0 && c.Advertised != c.Opening {
		from = append(from, c.Advertised)
	}

	return from
}

// RecordAdvertisedCap records the cap our channel_update was brought to after
// a splice (zero: the opening's), or that the operator's max_htlc was left as
// it is (SpliceCaps.Advertise, Withdraw): nothing is tried again until the
// cap changes past it. In one transaction with the read, as another
// connection's channel may be writing the record.
func (lc *LightningChannel) RecordAdvertisedCap(advertised lnwire.MilliSatoshi) {
	err := lc.channelState.UpdateSpliceReserves(
		func(r *channeldb.SpliceReserves) bool {
			if r.AdvertisedTheirCap == advertised {
				return false
			}
			r.AdvertisedTheirCap = advertised

			return true
		},
	)
	if err != nil {
		lc.log.Errorf("unable to record splice in-flight caps: %v",
			err)
	}
}

// ApplySpliceCaps sets a spliced channel's max_htlc_value_in_flight_msat, each
// side's, to those that apply with its current funding transaction as the
// reserve transaction (bolts#20): the greatest of the value each node set at
// opening and those it set in the splices that funding transaction is or
// spends. Called at each connection, after ApplySpliceReserves; like the
// reserves it takes effect at the channel_reestablish exchange, which this
// node applies as the channel loads.
//
// The caps in the channel's config never fall: every commitment is checked
// against them, HTLCs included that were offered under a higher one and are
// still in flight. What a cap that would fall limits instead is our new HTLCs
// (spliceCapFloor), checked only as we add one.
//
// The cap the peer may offer us rises with our records alone: accepting more
// is ours to decide. Our new HTLCs go up to the peer's only when the peer
// applies the caps too (peerApplies, its option_splice_inflight_cap): a peer
// that only records them, as earlier Lightning Fork releases do, still holds
// us to the opening's, and an HTLC above it would be refused there. When that
// cap rose at this connection, our new HTLCs keep the one before for it: a
// peer that sets the caps as its channel loads and completed the lock from our
// channel_reestablish switches one connection later.
func (lc *LightningChannel) ApplySpliceCaps(peerApplies bool) SpliceCaps {
	lc.Lock()
	defer lc.Unlock()

	lc.spliceCapFloor = 0
	lc.capPending = 0
	lc.peerAppliesCaps = peerApplies

	state := lc.channelState
	ours, theirs, _, err := state.SpliceMaxInFlight(
		state.CurrentFundingOutpoint(),
	)
	if err != nil {
		lc.log.Errorf("unable to read splice in-flight caps: %v", err)

		return SpliceCaps{}
	}
	opening, err := state.SpliceInFlight()
	if err != nil {
		lc.log.Errorf("unable to read splice in-flight caps: %v", err)

		return SpliceCaps{}
	}

	// A closed channel has none left to apply.
	if ours == 0 || theirs == 0 {
		return SpliceCaps{}
	}
	if !peerApplies {
		theirs = opening.OpeningTheirs
	}

	// The config's caps never fall, and a rise is written to the stored
	// channel at once: a restart before the next commitment would find
	// the lower one there otherwise.
	curTheirs, curOurs := state.MaxPendingAmounts()
	cfgTheirs, cfgOurs := max(theirs, curTheirs), max(ours, curOurs)
	if cfgTheirs != curTheirs || cfgOurs != curOurs {
		err := state.RaiseMaxPendingAmounts(cfgTheirs, cfgOurs)
		if err != nil {
			lc.log.Errorf("unable to store splice in-flight caps: %v",
				err)
		}
	}

	rec, found, err := state.FetchSpliceReserves()
	if err != nil {
		lc.log.Errorf("unable to read splice reserves: %v", err)
	}

	// Before any were recorded, our HTLCs went up to the opening's: no
	// earlier release changed it.
	before := rec.InForceTheirCap
	if before == 0 {
		before = opening.OpeningTheirs
	}
	caps := SpliceCaps{
		Ours: cfgOurs, Theirs: theirs, TheirsBefore: before,
		Opening:     opening.OpeningTheirs,
		Advertised:  rec.AdvertisedTheirCap,
		PeerApplies: peerApplies,
		Outgrown:    lc.outgrownCapacities(),
	}

	// Our new HTLCs: at most the peer's cap for them, which the config
	// may be above, and on the connection it rose at, the one before.
	if theirs < cfgTheirs {
		caps.Floor = theirs
	}
	if caps.Raised() {
		caps.Floor = before
		lc.log.Infof("splice in-flight caps now %v from the peer, %v "+
			"to it (was %v): our HTLCs keep the earlier one on "+
			"this connection", cfgOurs, theirs, before)
	}
	lc.spliceCapFloor = caps.Floor

	// Recorded once the channel_reestablish exchange has happened
	// (ApplyReestablishCaps): a connection that drops before it leaves the
	// rise to the next, which keeps the floor for it again.
	lc.capsAtLoad = fn.None[appliedCaps]()
	if err == nil && found {
		lc.capsAtLoad = fn.Some(appliedCaps{ours: cfgOurs, theirs: theirs})
	}

	return caps
}

// outgrownCapacities are the capacities, in msat, of the fundings the channel
// left in its splices that are below its current capacity: those a
// channel_update's max_htlc may still be held to after a splice-in. Called
// with the channel's lock held.
func (lc *LightningChannel) outgrownCapacities() []lnwire.MilliSatoshi {
	prevs, err := lc.channelState.PreviousFundings()
	if err != nil {
		lc.log.Errorf("unable to read previous fundings: %v", err)

		return nil
	}

	current := lnwire.NewMSatFromSatoshis(lc.channelState.Capacity)
	var out []lnwire.MilliSatoshi
	for _, p := range prevs {
		c := lnwire.NewMSatFromSatoshis(p.Capacity)
		if c < current && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}

	return out
}

// appliedCaps are the caps applied at a connection, to be recorded as the
// ones in force: the one the peer's HTLCs are held to, and the one our new
// HTLCs may go up to with this peer.
type appliedCaps struct {
	ours, theirs lnwire.MilliSatoshi
}

// recordCapsInForce records the caps in force after the channel_reestablish
// exchange, which the next connection compares against to tell a rise.
func (lc *LightningChannel) recordCapsInForce(c appliedCaps) {
	err := lc.channelState.UpdateSpliceReserves(
		func(r *channeldb.SpliceReserves) bool {
			if r.InForceOurCap == c.ours &&
				r.InForceTheirCap == c.theirs {

				return false
			}
			r.InForceOurCap, r.InForceTheirCap = c.ours, c.theirs

			return true
		},
	)
	if err != nil {
		lc.log.Errorf("unable to record splice in-flight caps: %v",
			err)
	}
}

// ApplyReestablishCaps takes the transactions both channel_reestablish
// messages name in my_current_funding_locked, as ApplyReestablishReserves does
// for the reserves, before any update of this connection.
//
// Both naming a pending splice is a lock that completes now. A peer switching
// at the exchange holds itself to that splice's cap from now on, and may
// offer up to it at once: we accept that much from here (only ever more). Our
// own HTLCs stay on the cap applied as the channel loaded, below that splice's
// or equal to it, until the next connection.
//
// The peer naming less than the lock it sent us (it lost its record) holds us
// to the cap that transaction gives, if it applies the caps at all: our own
// HTLCs keep that one on this connection.
//
// Then it records the caps in force from this exchange: those applied as the
// channel loaded, with a completing lock's for the HTLCs the peer offers. For
// ours, the one applied as the channel loaded: nothing shows the peer
// received our channel_reestablish, and one that sets the caps as its channel
// loads and completes the lock from it switches only at its next load, so the
// next connection keeps the floor for that splice's cap. Nothing is recorded
// when the peer named less than it locked.
//
// Last, it notes whether a later connection lets our new HTLCs go higher than
// this one does (SendingCapPending), unless the peer named less than it
// locked: its next channel_reestablish may do the same.
func (lc *LightningChannel) ApplyReestablishCaps(ours,
	theirs fn.Option[chainhash.Hash]) {

	lc.Lock()
	defer lc.Unlock()

	loaded := lc.capsAtLoad
	lc.capsAtLoad = fn.None[appliedCaps]()
	substituted, namedLess := false, false

	// The peer's cap on our HTLCs from a splice whose lock completes at
	// this exchange, which a later connection brings in.
	var locking lnwire.MilliSatoshi
	defer func() {
		lc.capPending = 0
		loaded.WhenSome(func(c appliedCaps) {
			if substituted {
				return
			}
			lc.recordCapsInForce(c)
			if !namedLess {
				lc.notePendingCap(max(c.theirs, locking))
			}
		})
	}()

	state := lc.channelState
	capsFor := func(op wire.OutPoint) (lnwire.MilliSatoshi,
		lnwire.MilliSatoshi, bool) {

		o, t, known, err := state.SpliceMaxInFlight(op)
		if err != nil {
			lc.log.Errorf("unable to read splice in-flight caps: "+
				"%v", err)

			return 0, 0, false
		}

		return o, t, known && o != 0 && t != 0
	}

	// A lock completing at this exchange.
	if ours.IsSome() && theirs.IsSome() &&
		ours.UnsafeFromSome() == theirs.UnsafeFromSome() {

		txid := ours.UnsafeFromSome()
		for _, p := range lc.pendingFundings {
			if p.txid() != txid {
				continue
			}
			o, t, ok := capsFor(p.OutPoint)
			if ok && lc.peerAppliesCaps {
				locking = t
			}
			loaded = fn.MapOption(func(c appliedCaps) appliedCaps {
				if ok {
					c.ours = max(c.ours, o)
				}

				return c
			})(loaded)
			local, cur := state.MaxPendingAmounts()
			if ok && o > cur {
				err := state.RaiseMaxPendingAmounts(local, o)
				if err != nil {
					lc.log.Errorf("unable to store splice "+
						"in-flight caps: %v", err)
				}
				lc.log.Infof("splice in-flight caps: the lock of "+
					"%v completes at this channel_reestablish; "+
					"the peer may offer %v from now (was %v)",
					txid, o, cur)
			}
		}
	}

	// The peer naming less than the lock it sent us, if it holds us to the
	// caps at all.
	if !lc.peerAppliesCaps {
		return
	}
	current := state.CurrentFundingOutpoint()
	original := state.FundingOutpoint
	if current == original {
		return
	}
	named := theirs.UnwrapOr(original.Hash)
	if named == current.Hash {
		return
	}
	for _, p := range lc.pendingFundings {
		if p.txid() == named {
			return
		}
	}
	namedOp := original
	if named != original.Hash {
		prevs, err := state.PreviousFundings()
		if err != nil {
			lc.log.Errorf("unable to read previous fundings: %v", err)

			return
		}
		found := false
		for _, p := range prevs {
			if p.OutPoint.Hash == named {
				namedOp, found = p.OutPoint, true
			}
		}

		// A transaction we don't know: the peer's cap from it is
		// the opening's at least, which every chain starts from.
		if !found {
			namedOp = original
		}
	}
	namedLess = true
	_, t, ok := capsFor(namedOp)
	if !ok {
		return
	}
	cur, _ := state.MaxPendingAmounts()
	if lc.spliceCapFloor != 0 {
		cur = min(cur, lc.spliceCapFloor)
	}
	if t < cur {
		substituted = true
		lc.spliceCapFloor = t
		lc.log.Infof("splice in-flight caps: the peer's "+
			"channel_reestablish names %v, not the funding it "+
			"locked; our HTLCs keep the cap that gives, %v, on this "+
			"connection", named, t)
	}
}

// notePendingCap sets capPending to next, the cap our new HTLCs may go up to
// from a later connection, if it is above the one they keep on this one.
// Called with the channel's lock held, after the channel_reestablish exchange.
func (lc *LightningChannel) notePendingCap(next lnwire.MilliSatoshi) {
	if !lc.peerAppliesCaps {
		return
	}
	if now := lc.sendCap(); next > now {
		lc.capPending = next
		lc.log.Infof("splice in-flight caps: our HTLCs keep %v on "+
			"this connection; %v from a later one", now, next)
	}
}

// SendingCapPending returns, after this connection's channel_reestablish
// exchange, the cap our new HTLCs keep on this connection and the higher one
// a later connection lets them go up to (bolts#20's sending cap, one exchange
// behind a rise), with true when there is such a cap: the connection a rise
// came in at, or one at which a splice's lock completed. A reconnection
// brings it in. False when the peer named less than it had locked: its next
// channel_reestablish may do the same.
func (lc *LightningChannel) SendingCapPending() (lnwire.MilliSatoshi,
	lnwire.MilliSatoshi, bool) {

	lc.RLock()
	defer lc.RUnlock()

	if lc.capPending == 0 {
		return 0, 0, false
	}

	return lc.sendCap(), lc.capPending, true
}

// sendCap is the most our HTLCs may have in flight on this connection: the
// cap in the channel's config, or the sending floor below it. Called with the
// channel's lock held.
func (lc *LightningChannel) sendCap() lnwire.MilliSatoshi {
	sendCap := lc.channelState.LocalChanCfg.MaxPendingAmount
	if lc.spliceCapFloor != 0 && lc.spliceCapFloor < sendCap {
		sendCap = lc.spliceCapFloor
	}

	return sendCap
}

// capFloorAllows checks the HTLCs we offer, an add of ours among them, against
// the sending floor of this connection (spliceCapFloor), if there is one.
func (lc *LightningChannel) capFloorAllows(
	offered []*paymentDescriptor) error {

	if lc.spliceCapFloor == 0 {
		return nil
	}
	var total lnwire.MilliSatoshi
	for _, entry := range offered {
		if entry.isAdd() {
			total += entry.Amount
		}
	}
	if total > lc.spliceCapFloor {
		return fmt.Errorf("%w: %v offered, above the %v our HTLCs keep "+
			"on this connection", ErrMaxPendingAmount, total,
			lc.spliceCapFloor)
	}

	return nil
}

// LimitsInForce returns, for this connection, the channel reserves in force,
// ours (the highest our own updates keep to) and the peer's, and the most our
// HTLCs may have in flight: the cap in
// the channel's config, or the sending floor below it. A splice can change
// the reserves as the channel loads and at the channel_reestablish exchange,
// while the stored channel only takes them at the next commitment, and the
// floor is never stored.
func (lc *LightningChannel) LimitsInForce() (btcutil.Amount, btcutil.Amount,
	lnwire.MilliSatoshi) {

	lc.RLock()
	defer lc.RUnlock()

	local := lc.channelState.LocalChanCfg
	remote := lc.channelState.RemoteChanCfg
	sendCap := lc.sendCap()

	// Our own updates also keep the floor's reserves on this connection
	// (a change at it, a lock completing at the exchange): what we can
	// spend is the balance above the highest of them.
	ourReserve := local.ChanReserve
	for _, f := range lc.spliceFloor {
		ourReserve = max(ourReserve, f.local)
	}

	return ourReserve, remote.ChanReserve, sendCap
}
