package channeldb

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwire"
)

// spliceReservesKey, in a channel's bucket, holds its SpliceReserves.
var spliceReservesKey = []byte("splice-reserves")

// SpliceReserves records a spliced channel's reserves across connections:
// those it applied at its last connection, and, after a connection at which
// they changed, the ones before the change. BOLT 2 has a receiver accept an
// update_add_htlc or update_fee the earlier reserves allow until it receives
// its peer's first commitment_signed after the change, on that connection or
// a later one: updates sent again on reconnecting were added under them, and
// failing one would close the connection on every reconnection. It has to
// survive a restart for the same reason.
type SpliceReserves struct {
	// InForceLocal and InForceRemote are our reserve and the peer's as
	// applied at the channel's last connection.
	InForceLocal  btcutil.Amount
	InForceRemote btcutil.Amount

	// OpeningLocal and OpeningRemote are the reserves of the channel's
	// opening, as recorded the first time: a channel never spliced keeps
	// them. The channel's config can be written with other reserves
	// applied in memory, so they are not read back from it.
	OpeningLocal  btcutil.Amount
	OpeningRemote btcutil.Amount

	// PeerCommitSeen is set once the peer's first commitment_signed since
	// the reserves changed has been received and revoked for, while the
	// leniency lasts: from then on its updates meet the current reserves,
	// on this connection or a later one.
	PeerCommitSeen bool

	// InForceOurCap and InForceTheirCap are the
	// max_htlc_value_in_flight_msat applied at the channel's last
	// connection: the one the peer may offer us and the one we may offer
	// it. Zero when not recorded yet (before this was kept), which means
	// the opening's.
	InForceOurCap   lnwire.MilliSatoshi
	InForceTheirCap lnwire.MilliSatoshi

	// AdvertisedTheirCap is the cap our channel_update's max_htlc was
	// last raised to after a splice, or left as the operator set it: a
	// max_htlc still at it (or at the opening cap) follows the next rise,
	// and nothing is tried again until there is one. Zero for none.
	AdvertisedTheirCap lnwire.MilliSatoshi

	// Lenient holds, from a connection at which the reserves changed
	// until the leniency it owes is over, every set of reserves in force
	// since the peer's last commitment_signed before the change, oldest
	// first. Empty otherwise.
	Lenient []ReservePair
}

// ReservePair is our channel reserve and the peer's.
type ReservePair struct {
	Local  btcutil.Amount
	Remote btcutil.Amount
}

// MaxLenientReserves bounds SpliceReserves.Lenient: each entry is a change
// of reserves, one per splice lock, with no commitment_signed from the peer
// in between, which a splice's own negotiation already makes rare.
const MaxLenientReserves = 8

// FetchSpliceReserves returns the channel's SpliceReserves, or false if it
// has none (never spliced, or spliced before they were recorded).
func (c *OpenChannel) FetchSpliceReserves() (SpliceReserves, bool, error) {
	c.RLock()
	defer c.RUnlock()

	var (
		r     SpliceReserves
		found bool
	)
	if c.Db == nil {
		return r, false, nil
	}

	err := kvdb.View(c.Db.backend, func(tx kvdb.RTx) error {
		chanBucket, err := fetchChanBucket(
			tx, c.IdentityPub, &c.FundingOutpoint, c.ChainHash,
		)
		switch {
		case errors.Is(err, ErrNoChanDBExists),
			errors.Is(err, ErrNoActiveChannels),
			errors.Is(err, ErrChannelNotFound):

			return nil

		case err != nil:
			return err
		}

		value := chanBucket.Get(spliceReservesKey)
		if value == nil {
			return nil
		}

		r, err = decodeSpliceReserves(value)
		if err != nil {
			return err
		}
		found = true

		return nil
	}, func() {
		r, found = SpliceReserves{}, false
	})

	return r, found, err
}

// PutSpliceReserves records the channel's SpliceReserves. A channel not yet
// saved, or one without a database (as in tests), keeps nothing.
//
// The in-flight cap fields (InForceOurCap, InForceTheirCap,
// AdvertisedTheirCap) are kept as stored: they are written only through
// UpdateSpliceReserves, and a record read before one of those writes, from
// the reserves' own code on another connection's channel, would otherwise
// undo it.
func (c *OpenChannel) PutSpliceReserves(r SpliceReserves) error {
	c.Lock()
	defer c.Unlock()

	if c.Db == nil {
		return nil
	}

	return kvdb.Update(c.Db.backend, func(tx kvdb.RwTx) error {
		chanBucket, err := fetchChanBucketRw(
			tx, c.IdentityPub, &c.FundingOutpoint, c.ChainHash,
		)
		switch {
		case errors.Is(err, ErrNoChanDBExists),
			errors.Is(err, ErrNoActiveChannels),
			errors.Is(err, ErrChannelNotFound):

			return nil

		case err != nil:
			return err
		}

		w := r
		if old := chanBucket.Get(spliceReservesKey); old != nil {
			stored, err := decodeSpliceReserves(old)
			if err != nil {
				return err
			}
			w.InForceOurCap = stored.InForceOurCap
			w.InForceTheirCap = stored.InForceTheirCap
			w.AdvertisedTheirCap = stored.AdvertisedTheirCap
		}
		value, err := encodeSpliceReserves(w)
		if err != nil {
			return err
		}

		return chanBucket.Put(spliceReservesKey, value)
	}, func() {})
}

// UpdateSpliceReserves reads, changes and writes the channel's SpliceReserves
// in one transaction, so a write from another connection's channel can't come
// in between. update returns false to leave the record as it was. A channel
// with no record, not yet saved, or without a database keeps nothing.
func (c *OpenChannel) UpdateSpliceReserves(
	update func(r *SpliceReserves) bool) error {

	c.Lock()
	defer c.Unlock()

	if c.Db == nil {
		return nil
	}

	return kvdb.Update(c.Db.backend, func(tx kvdb.RwTx) error {
		chanBucket, err := fetchChanBucketRw(
			tx, c.IdentityPub, &c.FundingOutpoint, c.ChainHash,
		)
		switch {
		case errors.Is(err, ErrNoChanDBExists),
			errors.Is(err, ErrNoActiveChannels),
			errors.Is(err, ErrChannelNotFound):

			return nil

		case err != nil:
			return err
		}

		value := chanBucket.Get(spliceReservesKey)
		if value == nil {
			return nil
		}
		r, err := decodeSpliceReserves(value)
		if err != nil {
			return err
		}
		if !update(&r) {
			return nil
		}
		value, err = encodeSpliceReserves(r)
		if err != nil {
			return err
		}

		return chanBucket.Put(spliceReservesKey, value)
	}, func() {})
}

func encodeSpliceReserves(r SpliceReserves) ([]byte, error) {
	if len(r.Lenient) > MaxLenientReserves {
		r.Lenient = r.Lenient[len(r.Lenient)-MaxLenientReserves:]
	}

	var b bytes.Buffer
	err := WriteElements(&b, uint64(r.InForceLocal),
		uint64(r.InForceRemote), uint64(r.OpeningLocal),
		uint64(r.OpeningRemote), r.PeerCommitSeen,
		uint8(len(r.Lenient)))
	if err != nil {
		return nil, err
	}
	for _, p := range r.Lenient {
		err := WriteElements(&b, uint64(p.Local), uint64(p.Remote))
		if err != nil {
			return nil, err
		}
	}

	// The caps follow, which a build before them doesn't read.
	err = WriteElements(&b, uint64(r.InForceOurCap),
		uint64(r.InForceTheirCap), uint64(r.AdvertisedTheirCap))
	if err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

func decodeSpliceReserves(value []byte) (SpliceReserves, error) {
	var (
		r                     SpliceReserves
		local, remote         uint64
		openLocal, openRemote uint64
		n                     uint8
	)
	rd := bytes.NewReader(value)
	err := ReadElements(rd, &local, &remote, &openLocal, &openRemote,
		&r.PeerCommitSeen, &n)
	if err != nil {
		return r, fmt.Errorf("splice reserves: %w", err)
	}
	r.OpeningLocal = btcutil.Amount(openLocal)
	r.OpeningRemote = btcutil.Amount(openRemote)
	if n > MaxLenientReserves {
		return r, fmt.Errorf("splice reserves: %d lenient sets", n)
	}
	r.InForceLocal = btcutil.Amount(local)
	r.InForceRemote = btcutil.Amount(remote)
	for i := uint8(0); i < n; i++ {
		var l, rm uint64
		if err := ReadElements(rd, &l, &rm); err != nil {
			return r, fmt.Errorf("splice reserves: %w", err)
		}
		r.Lenient = append(r.Lenient, ReservePair{
			Local: btcutil.Amount(l), Remote: btcutil.Amount(rm),
		})
	}

	// Caps, if recorded: a record from before them ends here.
	if rd.Len() > 0 {
		var ourCap, theirCap uint64
		if err := ReadElements(rd, &ourCap, &theirCap); err != nil {
			return r, fmt.Errorf("splice reserves: %w", err)
		}
		r.InForceOurCap = lnwire.MilliSatoshi(ourCap)
		r.InForceTheirCap = lnwire.MilliSatoshi(theirCap)
	}
	if rd.Len() > 0 {
		var prior uint64
		if err := ReadElements(rd, &prior); err != nil {
			return r, fmt.Errorf("splice reserves: %w", err)
		}
		r.AdvertisedTheirCap = lnwire.MilliSatoshi(prior)
	}

	return r, nil
}
