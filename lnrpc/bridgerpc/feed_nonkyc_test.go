//go:build bridgerpc
// +build bridgerpc

package bridgerpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/paulscode/lightning-fork-bridge/rate"
)

// newNonKYCMarket is the fake market with NonKYC's BTCB2_BTC book as well, at
// 0.00602 bid and 0.00608 ask: inside Neoxa's, so that each direction trades
// at Neoxa's while Neoxa is taken as the second venue.
func newNonKYCMarket(now time.Time) *market {
	m := newMarket(now)
	m.nonKYCDirect(0.00602, 0.00608)
	m.nonKYC(0.00602*fakeUSD, 0.00608*fakeUSD)

	return m
}

// nonKYCDirect gives NonKYC's BTCB2_BTC book a deep level each side.
func (m *market) nonKYCDirect(bid, ask float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.body[nonKYCDirectURL] = fmt.Sprintf(`{"symbol":"BTCB2/BTC",`+
		`"timestamp":%d,"bids":%s,"asks":%s}`, m.now.UnixMilli(),
		levels([]level{{bid, 1000}}, true),
		levels([]level{{ask, 1000}}, true))
}

// noNeoxa takes every one of Neoxa's sources away.
func (m *market) noNeoxa() {
	for _, url := range []string{
		bookURL(pairDirect), bookURL(pairUSDC),
		neoxaTickerURL + pairDirect, neoxaTickerURL + pairBTCUSDC,
		neoxaCandlesURL,
	} {
		m.fail(url)
	}
}

// nonKYCFeed is a feed over m with ratesource=nonkyc.
func nonKYCFeed(t *testing.T, m *market) *feed {
	t.Helper()

	c := usable()
	c.RateSource = RateSourceNonKYC

	return testFeedWith(t, m, c.resolve().market)
}

// With ratesource=nonkyc and Neoxa gone, the bridge goes on quoting from
// NonKYC's BTCB2_BTC book, each direction at its own side, and says it has no
// second venue.
func TestNonKYCQuotesWithoutNeoxa(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	m.noNeoxa()
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if !near(got.rate, 0.00605) {
		t.Errorf("rate %g, wanted NonKYC's middle 0.00605", got.rate)
	}
	if r, extra := sideOf(t, got, false); !near(r, 0.00602) || extra != 0 {
		t.Errorf("toSHA256 at %g (+%g), wanted the bid 0.00602", r,
			extra)
	}
	if r, extra := sideOf(t, got, true); !near(r, 0.00608) || extra != 0 {
		t.Errorf("toBLAKE2b at %g (+%g), wanted the ask 0.00608", r,
			extra)
	}
	if !hasNote(got, "prices on NonKYC alone") {
		t.Errorf("notes %q", got.notes)
	}
	if cross := f.crossCheck(); !near(cross, 0.00605) {
		t.Errorf("cross-check %g", cross)
	}
}

// Neoxa answering and agreeing with itself is the second venue: each
// direction trades at the worse of the two for its payer.
func TestNonKYCTakesNeoxaAsTheSecondVenue(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if hasNote(got, "second venue") {
		t.Errorf("notes %q", got.notes)
	}
	// Neoxa's bid 0.006 is under NonKYC's, its ask 0.00606 under too.
	if r, _ := sideOf(t, got, false); !near(r, 0.006) {
		t.Errorf("toSHA256 at %g, wanted Neoxa's bid 0.006", r)
	}
	if r, _ := sideOf(t, got, true); !near(r, 0.00608) {
		t.Errorf("toBLAKE2b at %g, wanted NonKYC's ask 0.00608", r)
	}
}

// Neoxa's two books apart is a Neoxa not taken, not a bridge stopped.
func TestNonKYCLeavesOutANeoxaThatDisagreesWithItself(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	// BTCB2_USDC over BTC/USD at 0.0066, 10% over its BTCB2_BTC book.
	m.set(pairUSDC, 561, 566)
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if !hasNote(got, "Neoxa is not taken") ||
		!hasNote(got, "prices on NonKYC alone") {

		t.Errorf("notes %q", got.notes)
	}
	if r, _ := sideOf(t, got, false); !near(r, 0.00602) {
		t.Errorf("toSHA256 at %g, wanted NonKYC's bid 0.00602", r)
	}
}

// A Neoxa whose ticker has stopped is left out too.
func TestNonKYCLeavesOutAStoppedNeoxa(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	f := nonKYCFeed(t, m)
	m.advance(10 * time.Minute)
	// The ticker as it was ten minutes ago.
	m.mu.Lock()
	m.body[neoxaTickerURL+pairDirect] = fmt.Sprintf(`{"success":true,`+
		`"pair":%q,"ticker":{"lastPrice":0.006,"bestBid":0.006,`+
		`"bestAsk":0.00606,"computedAt":%d}}`, pairDirect,
		feedStart.UnixMilli())
	m.mu.Unlock()

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if !hasNote(got, "ticker has not changed") {
		t.Errorf("notes %q", got.notes)
	}
	if r, _ := sideOf(t, got, false); !near(r, 0.00602) {
		t.Errorf("toSHA256 at %g, wanted NonKYC's bid 0.00602", r)
	}
}

// A sane Neoxa too far from NonKYC still holds back the direction that would
// trade at the gap, as NonKYC does with ratesource=neoxa.
func TestNonKYCVenueGapStopsADirection(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	// Neoxa 6% under NonKYC, its two books together.
	m.set(pairDirect, 0.00566, 0.0057)
	m.ticker(pairDirect, 0.00568, 0.00566, 0.0057)
	m.set(pairUSDC, 0.00566*fakeUSD, 0.0057*fakeUSD)
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = got.forSide(false)
	if !errors.Is(err, rate.ErrDisagreement) ||
		!strings.Contains(err.Error(), "NonKYC (0.00602) and Neoxa") {

		t.Errorf("toSHA256 with the venues 6%% apart: %v", err)
	}
}

// NonKYC's two books apart stop quoting at once.
func TestNonKYCRefusesWhenItsBooksDisagree(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	f := nonKYCFeed(t, m)
	f.read(context.Background())

	// BTCB2_USDT over BTC/USD at 0.0066, 9% over the direct book.
	m.nonKYC(561, 566)
	m.advance(30 * time.Second)
	f.read(context.Background())

	_, err := f.quoteRate()
	if !errors.Is(err, rate.ErrDisagreement) ||
		!strings.Contains(err.Error(), "NonKYC's BTCB2_BTC") {

		t.Fatalf("want a disagreement, got %v", err)
	}
}

// NonKYC's book with an old time of its own is a market that has stopped.
func TestNonKYCStopsOnAStaleBook(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	f := nonKYCFeed(t, m)
	m.nonKYCDirect(0.00602, 0.00608)
	m.mu.Lock()
	m.now = m.now.Add(10 * time.Minute)
	m.mu.Unlock()

	f.read(context.Background())
	if _, err := f.quoteRate(); !errors.Is(err, rate.ErrStale) {
		t.Fatalf("want stale, got %v", err)
	}
}

// Without CoinGecko and mempool.space, BTC/USD is NonKYC's own BTC_USDT book,
// never Neoxa's, and the fee is widened for it.
func TestNonKYCFallsBackToItsOwnBTCUSD(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	m.noNeoxa()
	m.coinGecko(0)
	m.mempool(0)
	m.mu.Lock()
	m.body[nonKYCBTCUSDTURL] = fmt.Sprintf(`{"symbol":"BTC/USDT",`+
		`"timestamp":%d,"bids":%s,"asks":%s}`, m.now.UnixMilli(),
		levels([]level{{fakeUSD - 10, 1}}, true),
		levels([]level{{fakeUSD + 10, 1}}, true))
	m.mu.Unlock()
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if !hasNote(got, "NonKYC's own BTC_USDT") {
		t.Errorf("notes %q", got.notes)
	}
	if _, extra := sideOf(t, got, false); !near(extra, unverifiedSpread) {
		t.Errorf("toSHA256 widened %g, wanted %g", extra,
			unverifiedSpread)
	}
	if m.asked[neoxaTickerURL+pairBTCUSDC] != 0 {
		t.Error("asked Neoxa for BTC/USD")
	}
}

// The day's median starts from NonKYC's hourly bars.
func TestNonKYCStartsTheDayFromItsCandles(t *testing.T) {
	m := newNonKYCMarket(feedStart)
	m.noNeoxa()
	var bars []string
	for i := 24; i > 0; i-- {
		at := feedStart.Add(-time.Duration(i) * time.Hour)
		bars = append(bars, fmt.Sprintf(`{"time":%d,"open":0.005,`+
			`"high":0.005,"low":0.005,"close":0.005,"volume":1}`,
			at.UnixMilli()))
	}
	m.mu.Lock()
	m.body[nonKYCCandlesURL] = `{"bars":[` + strings.Join(bars, ",") +
		`],"meta":{}}`
	m.mu.Unlock()
	f := nonKYCFeed(t, m)

	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	// toSHA256 at 0.00602 is 20.4% over 0.005: 0.25 of 10.4%.
	if _, extra := sideOf(t, got, false); !near(extra, 0.026) {
		t.Errorf("toSHA256 widened %g, wanted 0.026", extra)
	}
}

// nonkyc is a market source: accepted, and followed live.
func TestNonKYCIsAMarketSource(t *testing.T) {
	t.Parallel()

	c := usable()
	c.RateSource = RateSourceNonKYC
	c.FixedRate = 0
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	r := c.resolve()
	if !followsMarket(r.rateSource) || r.market.source != RateSourceNonKYC {
		t.Errorf("source %q, market %q", r.rateSource, r.market.source)
	}
	if followsMarket(RateSourceFixed) {
		t.Error("a fixed rate follows the market")
	}
}
