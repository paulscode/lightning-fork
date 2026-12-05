package lnwallet

import (
	"fmt"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
)

// SpliceCaps is what ApplySpliceCaps applied: the max_htlc_value_in_flight_msat
// the peer may offer us (Ours) and the one we may offer the peer (Theirs), and
// the one we offered under at the channel's last connection (TheirsBefore).
type SpliceCaps struct {
	Ours         lnwire.MilliSatoshi
	Theirs       lnwire.MilliSatoshi
	TheirsBefore lnwire.MilliSatoshi
}

// Raised says the cap our own HTLCs are held to rose at this connection.
func (c SpliceCaps) Raised() bool {
	return c.TheirsBefore != 0 && c.Theirs > c.TheirsBefore
}

// ApplySpliceCaps sets a spliced channel's max_htlc_value_in_flight_msat, each
// side's, to those that apply with its current funding transaction as the
// reserve transaction (bolts#20): the greatest of the value each node set at
// opening and those it set in the splices that funding transaction is or
// spends. Called at each connection, after ApplySpliceReserves, like the
// reserves it takes effect at the channel_reestablish exchange; this node
// applies it as the channel loads.
//
// The cap the peer may offer us rises with our records alone: accepting more
// is ours to decide. The one our own HTLCs are held to rises only when the
// peer applies the caps too (peerApplies, its option_splice_inflight_cap): a
// peer that only records them, as earlier Lightning Fork releases do, still
// holds us to the opening's cap, and an HTLC above it would be refused there.
//
// When the cap our HTLCs are held to rose at this connection, the one before
// stays our sending floor for it (spliceCapFloor): a peer that sets the caps
// as its channel loads and completed the lock from our channel_reestablish
// switches one connection later.
func (lc *LightningChannel) ApplySpliceCaps(peerApplies bool) SpliceCaps {
	lc.Lock()
	defer lc.Unlock()

	lc.spliceCapFloor = 0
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

	state.RemoteChanCfg.MaxPendingAmount = ours
	state.LocalChanCfg.MaxPendingAmount = theirs

	rec, found, err := state.FetchSpliceReserves()
	if err != nil {
		lc.log.Errorf("unable to read splice reserves: %v", err)

		return SpliceCaps{Ours: ours, Theirs: theirs}
	}

	// Before any were recorded, the caps applied were the opening's: no
	// earlier release changed them.
	before := rec.InForceTheirCap
	if before == 0 {
		before = opening.OpeningTheirs
	}
	caps := SpliceCaps{Ours: ours, Theirs: theirs, TheirsBefore: before}
	if caps.Raised() {
		lc.spliceCapFloor = before
		lc.log.Infof("splice in-flight caps now %v from the peer, %v "+
			"to it (was %v): our HTLCs keep the earlier one on "+
			"this connection", ours, theirs, before)
	}

	if !found || (rec.InForceOurCap == ours &&
		rec.InForceTheirCap == theirs) {

		return caps
	}
	rec.InForceOurCap, rec.InForceTheirCap = ours, theirs
	if err := state.PutSpliceReserves(rec); err != nil {
		lc.log.Errorf("unable to record splice in-flight caps: %v",
			err)
	}

	return caps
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
func (lc *LightningChannel) ApplyReestablishCaps(ours,
	theirs fn.Option[chainhash.Hash]) {

	lc.Lock()
	defer lc.Unlock()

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
			o, _, ok := capsFor(p.OutPoint)
			cur := state.RemoteChanCfg.MaxPendingAmount
			if ok && o > cur {
				state.RemoteChanCfg.MaxPendingAmount = o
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
	_, t, ok := capsFor(namedOp)
	if !ok {
		return
	}
	cur := state.LocalChanCfg.MaxPendingAmount
	if lc.spliceCapFloor != 0 {
		cur = min(cur, lc.spliceCapFloor)
	}
	if t < cur {
		lc.spliceCapFloor = t
		lc.log.Infof("splice in-flight caps: the peer's "+
			"channel_reestablish names %v, not the funding it "+
			"locked; our HTLCs keep the cap that gives, %v, on this "+
			"connection", named, t)
	}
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
