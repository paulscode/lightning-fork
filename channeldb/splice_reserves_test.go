package channeldb

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestSpliceReservesEncoding checks the record round-trips, keeps only the
// newest MaxLenientReserves sets, and refuses a count above it.
func TestSpliceReservesEncoding(t *testing.T) {
	t.Parallel()

	r := SpliceReserves{
		InForceLocal: 1_010_000, InForceRemote: 1_010_000,
		OpeningLocal: 10_000, OpeningRemote: 20_000,
		PeerCommitSeen:     true,
		Lenient:            []ReservePair{{Local: 10_000, Remote: 20_000}},
		InForceOurCap:      500_000_000,
		InForceTheirCap:    400_000_000,
		AdvertisedTheirCap: 300_000_000,
	}
	b, err := encodeSpliceReserves(r)
	require.NoError(t, err)
	got, err := decodeSpliceReserves(b)
	require.NoError(t, err)
	require.Equal(t, r, got)

	none, err := encodeSpliceReserves(SpliceReserves{InForceLocal: 5})
	require.NoError(t, err)
	got, err = decodeSpliceReserves(none)
	require.NoError(t, err)
	require.Empty(t, got.Lenient)

	var many SpliceReserves
	for i := 0; i < MaxLenientReserves+3; i++ {
		many.Lenient = append(many.Lenient, ReservePair{
			Local: btcutil.Amount(i), Remote: btcutil.Amount(i),
		})
	}
	b, err = encodeSpliceReserves(many)
	require.NoError(t, err)
	got, err = decodeSpliceReserves(b)
	require.NoError(t, err)
	require.Len(t, got.Lenient, MaxLenientReserves)
	require.Equal(t, btcutil.Amount(3), got.Lenient[0].Local)

	b[33] = MaxLenientReserves + 1
	_, err = decodeSpliceReserves(b)
	require.Error(t, err)
}

// TestSpliceReservesCapsCompat checks the in-flight caps follow the rest of
// the record: one written before them reads with none (the opening's), and a
// build before them, reading only what it knows, gets the rest unchanged.
func TestSpliceReservesCapsCompat(t *testing.T) {
	t.Parallel()

	r := SpliceReserves{
		InForceLocal: 1_010_000, InForceRemote: 1_010_000,
		OpeningLocal: 10_000, OpeningRemote: 20_000,
		Lenient:            []ReservePair{{Local: 10_000, Remote: 20_000}},
		InForceOurCap:      lnwire.MilliSatoshi(500_000_000),
		InForceTheirCap:    lnwire.MilliSatoshi(400_000_000),
		AdvertisedTheirCap: lnwire.MilliSatoshi(300_000_000),
	}
	b, err := encodeSpliceReserves(r)
	require.NoError(t, err)

	// Without the caps' 24 bytes: as an older build wrote it.
	old := b[:len(b)-24]
	got, err := decodeSpliceReserves(old)
	require.NoError(t, err)
	want := r
	want.InForceOurCap, want.InForceTheirCap = 0, 0
	want.AdvertisedTheirCap = 0
	require.Equal(t, want, got)

	// A record that ends after the two caps reads with none advertised.
	got, err = decodeSpliceReserves(b[:len(b)-8])
	require.NoError(t, err)
	want = r
	want.AdvertisedTheirCap = 0
	require.Equal(t, want, got)

	// A cut-off cap is an error, not a zero.
	_, err = decodeSpliceReserves(b[:len(b)-3])
	require.Error(t, err)
}

// TestPutSpliceReservesKeepsCaps checks that a whole-record write from the
// reserves' code keeps the in-flight cap fields as stored, which only
// UpdateSpliceReserves writes: a record read before such a write would
// otherwise undo it.
func TestPutSpliceReservesKeepsCaps(t *testing.T) {
	t.Parallel()

	fullDB, err := MakeTestDB(t)
	require.NoError(t, err)
	channel := createTestChannel(t, fullDB.ChannelStateDB(), openChannelOption())

	stale := SpliceReserves{InForceLocal: 1_000, InForceRemote: 1_000}
	require.NoError(t, channel.PutSpliceReserves(stale))

	require.NoError(t, channel.UpdateSpliceReserves(
		func(r *SpliceReserves) bool {
			r.InForceTheirCap = 400_000_000
			r.AdvertisedTheirCap = 400_000_000

			return true
		},
	))

	// The reserves' code writes the record it read before.
	stale.PeerCommitSeen = true
	require.NoError(t, channel.PutSpliceReserves(stale))

	got, found, err := channel.FetchSpliceReserves()
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, got.PeerCommitSeen)
	require.Equal(t, lnwire.MilliSatoshi(400_000_000), got.InForceTheirCap)
	require.Equal(t, lnwire.MilliSatoshi(400_000_000),
		got.AdvertisedTheirCap)
}
