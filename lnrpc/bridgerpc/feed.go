//go:build bridgerpc
// +build bridgerpc

package bridgerpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paulscode/lightning-fork-bridge/rate"
)

// priceSource is where the service gets the rate it trades at: the operator's
// own (ratebook) or the market's (feed).
type priceSource interface {
	// quoteRate is the rate to trade at now, or why there is none.
	quoteRate() (marketRate, error)

	// last is the most recent rate known, usable or not, and when it was
	// set or measured: what Status shows, and what the toBLAKE2b bounds
	// are converted at. Zero when there has never been one.
	last() (float64, time.Time)
}

// marketRate is a rate to trade at.
type marketRate struct {
	// rate is SHA256 coin per BLAKE2b coin: the operator's own, or the
	// middle of the market's book at the largest swap.
	rate float64

	// at is when it was set or measured.
	at time.Time

	// volatility is how far the market itself moved recently, as a
	// fraction, which the fee is widened by. Zero for a fixed rate, which
	// has no market to measure.
	volatility float64

	// sources is how many readings agreed on it: one for the operator's
	// own, two for the market cross-checked.
	sources int

	// toSHA256 and toBLAKE2b are what each direction trades at, read from
	// the side of the books it trades against (see forSide). Unset for a
	// fixed rate, which both directions trade at.
	toSHA256, toBLAKE2b sideRate

	// notes say what the market reading lacks or widened the fee for,
	// for Status: a venue not read, a timestamp missing, a book too thin.
	notes []string
}

// sideRate is what one direction trades at.
type sideRate struct {
	// rate is SHA256 coin per BLAKE2b coin, zero when unset.
	rate float64

	// extra is added to the fee: what the reading could not vouch for (a
	// book too thin for the largest swap, a venue's clock missing) and
	// how far the market is from its own day.
	extra float64

	// err is why the direction quotes nothing, when it does not.
	err error

	// latest is what the direction would trade at on the newest reading
	// alone, zero when unset: rate is a median of the last few, which
	// lags a sharp move by a reading or two (see forCheck).
	latest float64
}

// forSide is the rate a direction trades at and what its fee is widened by:
// paying out SHA256 coin for BLAKE2b coin (invert false) at what selling the
// largest swap's BLAKE2b coin into the bids fetches, on whichever venue
// fetches less; paying out BLAKE2b coin (invert true, the rate turned over
// afterwards) at what buying it from the asks costs, on whichever venue costs
// more. A venue moved on its own then moves nobody's price in their favour:
// whoever pushes BLAKE2b up on one exchange to sell it to the bridge is priced
// at the other. A fixed rate is the same both ways.
func (m marketRate) forSide(invert bool) (float64, float64, error) {
	s := m.toSHA256
	if invert {
		s = m.toBLAKE2b
	}
	if s.err != nil {
		return 0, 0, s.err
	}
	if s.rate <= 0 {
		return m.rate, 0, nil
	}

	return s.rate, s.extra, nil
}

// forCheck is the rate a direction is quoted at and a funded swap checked
// against just before it is paid: the direction's median rate (forSide) or
// the newest reading's, whichever is worse for the bridge. The median follows
// a sharp move a reading or two late; a quote made at it in between would be
// given back when funded, and one made before the move and funded just after
// it would otherwise pass the check at the price from before the move.
// Refusing gives the payer's funds back, so the stricter of the two costs no
// swap that is still worth paying.
func (m marketRate) forCheck(invert bool) (float64, error) {
	r, _, err := m.forSide(invert)
	if err != nil {
		return 0, err
	}
	s := m.toSHA256
	if invert {
		s = m.toBLAKE2b
	}
	// toSHA256 pays out SHA256 coin per BLAKE2b coin taken in: the lower
	// rate is worse for the bridge. toBLAKE2b is the rate turned over.
	if s.latest > 0 && ((!invert && s.latest < r) ||
		(invert && s.latest > r)) {

		r = s.latest
	}

	return r, nil
}

// quoteRate is the operator's rate while it is fresh.
func (b *ratebook) quoteRate() (marketRate, error) {
	r, at, err := b.usable()
	if err != nil {
		return marketRate{}, err
	}

	return marketRate{rate: r, at: at, sources: 1}, nil
}

// last is the operator's rate, fresh or not.
func (b *ratebook) last() (float64, time.Time) {
	return b.current()
}

// The market the feed follows.
//
// NonKYC is where BTCB2 trades, under the ticker XBT since 2026-12-01 (BTCB2
// before), and its XBT_BTC book is the price payers' own wallets check a
// service's quote against (the dashboard's reference rate). Its XBT_USDT book, over a BTC/USD price, is the cross-check: a
// different book that should say the same thing, and when it does not, one of
// them is wrong and there is no telling which. CoinCodex's price for the coin
// bounds both from outside the exchange: it has no book to trade at, but a
// price far from it is one not to trade at either. A second exchange, when
// there is one with a usable book (secondVenue), is kept beside the first, so
// that one exchange alone cannot be moved to move the price.
//
// Every price is read from a book at the largest swap's size, the
// volume-weighted price of trading that much against the side a direction
// trades against, rather than from a ticker's last trade and best orders: an
// order placed at the top of a book this thin and cancelled again moves a
// ticker, and moves a price read at size only by what it would really fill.
// Books are compared with each other (the cross-check on their middles, two
// venues side by side) at the smallest swap instead: two honest books of
// different depth read apart at a large size, and what one is worth against
// the other is their prices, not their depth. Read at the smallest swap
// rather than at the top, a dust order still moves the comparison only by
// what it fills.
const (
	// nonKYCBookURL is a NonKYC book, read 100 levels deep a side, and
	// nonKYCMarketURL its market: whether it trades, and its last price.
	nonKYCBookURL   = "https://api.nonkyc.io/api/v2/market/orderbook?"
	nonKYCMarketURL = "https://api.nonkyc.io/api/v2/market/getbysymbol/"

	// The venue priced from, the pair priced from, and the one
	// cross-checked against.
	venueDirect = "NonKYC"
	pairDirect  = "XBT_BTC"
	pairCross   = "XBT_USDT"

	// nonKYCCoinName is the coin NonKYC's pairDirect market must name. A
	// symbol says nothing about which coin it is: NonKYC renamed BTCB2 to
	// XBT once, and a symbol given up can be given to another coin, as
	// CoinCodex's BTCB2 already was. A market naming another coin is never
	// priced from.
	nonKYCCoinName = "Bitcoin Blake2B"

	// BTC/USD for the cross-check, the outside bound and a second venue in
	// dollars: CoinGecko's, then mempool.space's, and only when neither
	// can be read NonKYC's own BTC_USDT market, with the fee widened (see
	// btcUSD). CoinGecko and mempool.space refuse some Tor exits.
	coinGeckoRatesURL = "https://api.coingecko.com/api/v3/exchange_rates"
	mempoolPricesURL  = "https://mempool.space/api/v1/prices"
	pairBTCUSDT       = "BTC_USDT"

	// coinCodexURL is CoinCodex's price for the coin, in dollars. It lists
	// BTCB2 as BTCB21 (shown as XBT): its own "BTCB2" is another coin, so
	// the answer's slug is checked too.
	coinCodexURL  = "https://coincodex.com/api/coincodex/get_coin/BTCB21"
	coinCodexSlug = "bitcoin-blake2b"

	// feedUserAgent is the one Tor Browser sends: the sources are read
	// over Tor when the node uses it, and a name of its own would single
	// a bridge out among their users.
	feedUserAgent = "Mozilla/5.0 (Windows NT 10.0; rv:128.0) " +
		"Gecko/20100101 Firefox/128.0"
)

// nonKYCBook is the URL of a NonKYC pair's book.
func nonKYCBook(pair string) string {
	return nonKYCBookURL + "symbol=" + strings.Replace(pair, "_", "/", 1) +
		"&limit=100"
}

// nonKYCCandles is the URL of the day to now of NonKYC's XBT_BTC market by
// the hour, which the day's anchor starts from (see anchorOf).
func nonKYCCandles(now time.Time) string {
	return fmt.Sprintf("https://api.nonkyc.io/api/v2/market/candles?"+
		"symbol=%s&resolution=60&from=%d&to=%d&countBack=24&"+
		"firstDataRequest=1", pairDirect, now.Add(-anchorWindow).Unix(),
		now.Unix())
}

// venue is a second exchange's BTCB2 book, read beside the first.
type venue struct {
	// name is the exchange's, pair the book's.
	name, pair string

	// url is the book's.
	url string

	// usd says the book is in dollars, read over BTC/USD; otherwise it is
	// in BTC, as the first.
	usd bool

	// parse reads the book.
	parse func(raw []byte, now time.Time) (book, error)
}

// secondVenue is the second exchange read beside NonKYC, nil while there is
// none: the only other BTCB2 market with a usable book, Neoxa's, closed after
// the exchange was breached, and a breached exchange's API is not one to price
// from. With none, each direction trades at NonKYC's book, which the
// cross-check and the outside bound still check.
var secondVenue *venue

// Timing.
const (
	// feedInterval is how often the market is read.
	feedInterval = 30 * time.Second

	// feedTimeout bounds one round of reading every source at once, each
	// way to read it included (see routes.fetch).
	feedTimeout = 20 * time.Second

	// feedFollowTimeout is kept on top of it for the reads that follow
	// the round when they are due, BTC/USD and the day's candles: a round
	// that used all of its time, Tor hanging until the fallback read the
	// book, must not leave them none.
	feedFollowTimeout = 10 * time.Second

	// smoothWindow is how far back readings are taken into the median
	// the bridge trades at: the last three or four. A median, not an
	// average: one odd reading moves it not at all, and it lags the
	// market by a reading at most, where a longer average would hand
	// anyone watching a stale price to trade against.
	smoothWindow = 100 * time.Second

	// stampMaxAge is how old a venue's own timestamp on a book or a
	// market may be. NonKYC stamps a book with the time it answered: one
	// minutes old is an old copy, whatever the request says. Generous,
	// because it compares the venue's clock with this node's.
	stampMaxAge = 5 * time.Minute

	// btcUSDInterval is how often BTC/USD is asked for. It moves slowly
	// beside BTCB2, and it is only the cross-check's and the second
	// venue's conversion.
	btcUSDInterval = 5 * time.Minute

	// btcUSDMaxAge is how long a BTC/USD reading is used: three tries,
	// so that one round of both sources failing is not a fallback.
	btcUSDMaxAge = 3 * btcUSDInterval

	// coinCodexInterval is how often CoinCodex is asked for its price,
	// and coinCodexMaxAge how old its own time on it may be. It updates
	// every few minutes.
	coinCodexInterval = 5 * time.Minute
	coinCodexMaxAge   = time.Hour

	// coinCodexKeep is how long a price CoinCodex gave is used as the
	// bound while it does not answer again: three tries. A bound kept
	// longer would refuse a market that moved slowly since, where
	// CoinCodex not answering at all only widens the fee.
	coinCodexKeep = 3 * coinCodexInterval

	// coinCodexMaxGap is how far NonKYC's price may be from CoinCodex's,
	// as a fraction, before the fee is widened as if CoinCodex could not
	// be read. Wide: CoinCodex follows the market minutes late, and a fast
	// move is the breaker's to stop. Past it, CoinCodex is no bound at
	// all: built on little volume, it has read 40% over the book one day
	// and 20% under it the next while the book traded where it said, and
	// refusing on it then closed the bridge for days. A broken book is
	// still caught by the cross-check against XBT_USDT and by the breaker.
	coinCodexMaxGap = 0.10

	// anchorWindow is how far back the anchor's median reaches, and
	// anchorEvery how often a reading is added to it.
	anchorWindow = 24 * time.Hour
	anchorEvery  = 5 * time.Minute

	// anchorMinSamples is how many readings an anchor needs before it
	// counts: an hour of them, or the day's candles.
	anchorMinSamples = 12

	// stuckAfter is how long a venue's book may stay exactly the same
	// while the other venue moves by stuckMove before it is taken for a
	// feed that stopped updating.
	stuckAfter = 10 * time.Minute
	stuckMove  = 0.005

	// maxFeedBody bounds a response.
	maxFeedBody = 1 << 20
)

// What the fee is widened by for what a reading cannot vouch for. Each is
// small beside the fee: the reading is still the best there is, and quoting
// nothing would be an outage for a doubt.
const (
	// unverifiedSpread is added while a venue's book has no timestamp of
	// its own, or has not changed while another book moved, or its market
	// cannot be read to confirm it trades, or CoinCodex cannot be read to
	// bound it, or BTC/USD comes from NonKYC's own market.
	unverifiedSpread = 0.005

	// thinBookSpread is added in full for a side of a book that could
	// fill none of the largest swap, in proportion for part of it: what
	// the rest would cost beyond the levels shown is not known.
	thinBookSpread = 0.05
)

var (
	// errNoReading is the feed before its first reading.
	errNoReading = errors.New("the market has not been read yet")

	// errFeedUnreadable is a source that could not be read.
	errFeedUnreadable = errors.New("the market could not be read")
)

// fetchFunc reads a URL.
type fetchFunc func(ctx context.Context, url string) ([]byte, error)

// feedPolicy is what the feed is told.
type feedPolicy struct {
	// rate is the oracle's: freshness, cross-check, breaker.
	rate rate.Policy

	// sizeMsat is the largest swap, in SHA256 millisatoshis: the size the
	// books are read at.
	sizeMsat uint64

	// minSizeMsat is the smallest swap, in SHA256 millisatoshis: the size
	// the books are compared with each other at.
	minSizeMsat uint64

	// maxVenueGap is how far apart the two venues' middles may be, as a
	// fraction, before the directions stop quoting.
	maxVenueGap float64

	// driftBand, driftWiden and driftMax price a market away from its
	// day's median: within driftBand nothing, past it driftWiden of the
	// excess is added to the fee, and past driftMax the direction that
	// would buy at the moved price stops quoting.
	driftBand, driftWiden, driftMax float64

	// fallback is how to read NonKYC and CoinCodex when Tor cannot
	// (bridgerpc.feedfallback): not at all unless the operator allows it.
	fallback feedFallback
}

// feed follows the market.
type feed struct {
	fetch fetchFunc
	now   func() time.Time

	// routes is how fetch reaches the market, and how each source was
	// last read.
	routes *routes

	policy feedPolicy
	oracle *rate.Oracle

	// second is the second venue, nil without one (secondVenue).
	second *venue

	// onReading is called after every reading that produced a rate, for
	// the server to bring up a direction held for want of one. Outside
	// the lock.
	onReading func()

	// measureMu keeps one reading at a time, and guards what only a
	// reading touches: BTC/USD, CoinCodex's price, the anchor's start,
	// the stuck books.
	measureMu sync.Mutex
	usd       usdReading
	usdTried  time.Time
	cc        usdReading
	ccRead    time.Time
	ccTried   time.Time
	booted    bool
	bootTried time.Time
	stuck     [2]stuckBook

	mu sync.Mutex

	// readings are the recent good ones, oldest first.
	readings []poll

	// anchor is the day's readings, one per anchorEvery, oldest first.
	anchor []rate.Reading

	// cross is the cross-check's last value, for Status.
	cross float64

	// err is why the last reading produced no rate, nil when it did.
	// unsafe says it was a refusal on the numbers (the books disagree,
	// the breaker tripped, a ticker stopped) rather than a source that
	// did not answer: that stops quoting at once, where an unanswered
	// reading leaves the last good one usable until it is too old.
	err    error
	unsafe bool
}

// poll is one reading of the market, in SHA256 coin per BLAKE2b coin.
type poll struct {
	at time.Time

	// direct is NonKYC's XBT_BTC book at the largest swap, and second
	// the second venue's (in BTC), zero when it was not read.
	direct, second depth

	// mid is the middle of direct: what the breaker and Status follow.
	mid float64

	// volatility is the oracle's measure at this reading.
	volatility float64

	// extra is what the fee is widened by in both directions for what
	// this reading could not vouch for, and notes say what.
	extra float64
	notes []string
}

// depth is a book read at the largest swap.
type depth struct {
	// bid is what selling it fetches per coin, ask what buying it costs,
	// each over as much of it as the book could fill.
	bid, ask float64

	// bidShort and askShort are the fraction of it each side could not
	// fill.
	bidShort, askShort float64

	// smallBid and smallAsk are the book read at the smallest swap: what
	// it is compared with other books on.
	smallBid, smallAsk float64
}

func (d depth) mid() float64 {
	return (d.bid + d.ask) / 2
}

// scaled is the book in another unit, the price divided by per.
func (d depth) scaled(per float64) depth {
	d.bid /= per
	d.ask /= per
	d.smallBid /= per
	d.smallAsk /= per

	return d
}

// usdReading is a price in dollars and where and when it was read.
type usdReading struct {
	value  float64
	at     time.Time
	source string
}

// stuckBook follows a venue whose book stays the same.
type stuckBook struct {
	// seen is the book last read, and since when it has been so, and
	// other the other venue's middle then.
	seen  depth
	since time.Time
	other float64

	// same is since when the book has been seen, whatever the other
	// venue did.
	same time.Time
}

// newFeed builds a feed reading through n: the node's own way, so that a node
// set to reach the world through Tor reads the market through Tor too, with
// the operator's fallback (policy.fallback) when Tor cannot. A zero n dials
// directly.
func newFeed(policy feedPolicy, n feedNet) (*feed, error) {
	oracle, err := rate.New(policy.rate)
	if err != nil {
		return nil, err
	}
	rs := newRoutes(n, policy.fallback)

	return &feed{
		fetch: marketFetch(rs), routes: rs, now: time.Now,
		policy: policy, oracle: oracle, second: secondVenue,
	}, nil
}

// marketFetch builds what the feed reads with: rs's fetch, except in tests,
// which must not reach the network.
var marketFetch = func(rs *routes) fetchFunc {
	return rs.fetch
}

// run reads the market until ctx ends.
func (f *feed) run(ctx context.Context) {
	tick := time.NewTicker(feedInterval)
	defer tick.Stop()

	for {
		f.read(ctx)

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// read takes one reading of the market.
func (f *feed) read(ctx context.Context) {
	f.measureMu.Lock()
	defer f.measureMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, feedTimeout+feedFollowTimeout)
	defer cancel()

	p, cross, err, unsafe := f.measure(ctx)
	f.boot(ctx)

	f.mu.Lock()
	wasErr := f.err
	f.err, f.unsafe = err, unsafe
	if cross > 0 {
		f.cross = cross
	}
	if unsafe {
		// A refusal on the numbers (the books disagree, the breaker
		// tripped, a ticker stopped) voids the readings before it: a
		// fetch that merely fails next must not bring the pre-move
		// price back while it is still fresh. The next good reading
		// starts the median again, and the breaker, kept by the
		// oracle, refuses until it clears.
		f.readings = nil
	}
	if err == nil {
		f.readings = append(f.readings, p)
		// Twice the window is all the median and Status need.
		cut := 0
		for cut < len(f.readings)-1 &&
			p.at.Sub(f.readings[cut].at) > 2*smoothWindow {

			cut++
		}
		f.readings = f.readings[cut:]

		if n := len(f.anchor); n == 0 ||
			p.at.Sub(f.anchor[n-1].At) >= anchorEvery {

			f.anchor = append(f.anchor, rate.Reading{
				OutgoingPerIncoming: p.mid, At: p.at,
			})
		}
		cut = 0
		for cut < len(f.anchor) &&
			p.at.Sub(f.anchor[cut].At) > anchorWindow {

			cut++
		}
		f.anchor = f.anchor[cut:]
	}
	f.mu.Unlock()

	switch {
	case err != nil && (wasErr == nil ||
		wasErr.Error() != err.Error()):

		log.Warnf("Bridge market rate: %v", err)

	case err == nil && wasErr != nil:
		log.Infof("Bridge market rate: reading again, %g SHA256 coin "+
			"per BLAKE2b coin", p.mid)
	}

	if err == nil && f.onReading != nil {
		f.onReading()
	}
}

// sources is one round of fetches, read at once.
type sources struct {
	book, market, cross, second, coinCodex         []byte
	bookErr, marketErr, crossErr, secondErr, ccErr error

	// askedCoinCodex says CoinCodex was asked this round.
	askedCoinCodex bool
}

// fetchAll reads every per-reading source in parallel, and CoinCodex when it
// is due: over Tor each takes a second or more, and one that hangs must not
// take the others' time.
func (f *feed) fetchAll(ctx context.Context, now time.Time) sources {
	var s sources
	var wg sync.WaitGroup
	get := func(url string, body *[]byte, err *error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*body, *err = f.fetch(ctx, url)
		}()
	}
	get(nonKYCBook(pairDirect), &s.book, &s.bookErr)
	get(nonKYCMarketURL+pairDirect, &s.market, &s.marketErr)
	get(nonKYCBook(pairCross), &s.cross, &s.crossErr)
	if v := f.second; v != nil {
		get(v.url, &s.second, &s.secondErr)
	}
	if f.ccTried.IsZero() || now.Sub(f.ccTried) >= coinCodexInterval {
		f.ccTried = now
		s.askedCoinCodex = true
		get(coinCodexURL, &s.coinCodex, &s.ccErr)
	}
	wg.Wait()

	// CoinCodex's answer is kept whatever the rest of the reading does,
	// since it is asked only every few minutes.
	if s.askedCoinCodex {
		if v, at, err := parseCoinCodex(s.coinCodex, s.ccErr,
			now); err != nil {

			log.Debugf("Bridge market rate: the outside bound: %v",
				err)
		} else {
			f.cc = usdReading{v, at, "CoinCodex"}
			f.ccRead = now
		}
	}

	return s
}

// measure reads every source and decides.
func (f *feed) measure(ctx context.Context) (poll, float64, error, bool) {
	now := f.now()
	round, cancel := context.WithTimeout(ctx, feedTimeout)
	src := f.fetchAll(round, now)
	cancel()
	p := poll{at: now}
	note := func(extra float64, format string, args ...any) {
		p.extra += extra
		p.notes = append(p.notes, fmt.Sprintf(format, args...))
	}

	if src.bookErr != nil {
		err := fmt.Errorf("%w: %s's %s market: %v",
			errFeedUnreadable, venueDirect, pairDirect,
			hintFor(src.bookErr))

		return poll{}, 0, err, false
	}
	direct, err := parseNonKYCBook(src.book, pairDirect, now)
	if err != nil {
		// A book answered with an old time is an old copy: the
		// market is not being read, and the price before it is no
		// better than the copy.
		return poll{}, 0, err, errors.Is(err, rate.ErrStale)
	}

	// The largest swap in BLAKE2b coin, at the top of the book: the size
	// every book is read at; and the smallest, the size they are compared
	// with each other at.
	top := (direct.bids[0].price + direct.asks[0].price) / 2
	size := float64(f.policy.sizeMsat) / 1e11 / top
	if !positive(size) {
		// No largest swap: the top of the book.
		size = 1e-12
	}
	small := float64(f.policy.minSizeMsat) / 1e11 / top
	if !positive(small) {
		small = 1e-12
	}
	small = math.Min(small, size)
	read := func(b book) depth {
		d := b.at(size)
		d0 := b.at(small)
		d.smallBid, d.smallAsk = d0.bid, d0.ask

		return d
	}
	p.direct = read(direct)
	p.mid = p.direct.mid()
	if f.routes.lastRoute(nonKYCBook(pairDirect)) == routeFallback {
		note(0, "%s's %s book was read %s, not over Tor, which "+
			"could not reach it (bridgerpc.feedfallback)",
			venueDirect, pairDirect, f.routes.fallback)
	}
	if direct.at0.IsZero() {
		note(unverifiedSpread, "%s's %s book carries no time to "+
			"confirm it is current; fee widened %.1f%%", venueDirect,
			pairDirect, unverifiedSpread*100)
	}

	// The market itself: a book left standing while the exchange has
	// paused trading cannot be traded at, however current it looks.
	switch m, err := parseNonKYCMarket(src.market, src.marketErr,
		pairDirect); {

	case err != nil:
		log.Debugf("Bridge market rate: %v", err)
		note(unverifiedSpread, "%s's %s market could not be read to "+
			"confirm it is trading; fee widened %.1f%%", venueDirect,
			pairDirect, unverifiedSpread*100)

	case !strings.EqualFold(strings.TrimSpace(m.PrimaryName),
		nonKYCCoinName):

		// The symbol now names another coin: its book is not this
		// coin's price, however well it reads, and the readings
		// before it are not quoted from either while it does.
		err := fmt.Errorf("%w: %s's %s market is for %q, not %s",
			errFeedUnreadable, venueDirect, pairDirect,
			m.PrimaryName, nonKYCCoinName)

		return poll{}, 0, err, true

	case !m.trading():
		err := fmt.Errorf("%w: %s has paused trading on its %s "+
			"market", rate.ErrStale, venueDirect, pairDirect)

		return poll{}, 0, err, true
	}

	usd, usdNote, err := f.btcUSD(ctx, now)
	if err != nil {
		return poll{}, 0, fmt.Errorf("the cross-check: %w", err),
			errors.Is(err, rate.ErrStale)
	}
	if usdNote != "" {
		note(unverifiedSpread, "%s; fee widened %.1f%%", usdNote,
			unverifiedSpread*100)
	}

	if src.crossErr != nil {
		err := fmt.Errorf("the cross-check: %w: %s's %s market: %v",
			errFeedUnreadable, venueDirect, pairCross,
			hintFor(src.crossErr))

		return poll{}, 0, err, false
	}
	crossBook, err := parseNonKYCBook(src.cross, pairCross, now)
	if err != nil {
		return poll{}, 0, fmt.Errorf("the cross-check: %w", err),
			errors.Is(err, rate.ErrStale)
	}
	// Compared at the smallest swap: the dollar book is thinner, and read
	// at the largest its depth alone would count as disagreement.
	usdt := read(crossBook).scaled(usd)
	cross := (usdt.smallBid + usdt.smallAsk) / 2
	direct0 := (p.direct.smallBid + p.direct.smallAsk) / 2
	if gap := math.Abs(direct0-cross) / math.Min(direct0, cross); gap >
		f.policy.rate.MaxDisagreement {

		err := fmt.Errorf("%w: %s's %s market says %.8g; its %s "+
			"market over BTC/USD says %.8g, %.1f%% apart, more "+
			"than the %.1f%% allowed", rate.ErrDisagreement,
			venueDirect, pairDirect, direct0, pairCross, cross,
			gap*100, f.policy.rate.MaxDisagreement*100)

		return poll{}, cross, err, true
	}

	// The second venue, when there is one and it answers, is kept beside
	// the price (see forSide). When it does not, the bridge prices on
	// NonKYC rather than stop for another exchange's outage, and says so.
	if v := f.second; v != nil {
		var b book
		err := src.secondErr
		if err == nil {
			b, err = v.parse(src.second, now)
		}
		switch {
		case err != nil:
			log.Debugf("Bridge market rate: the second venue: %v",
				err)

		case v.usd:
			p.second = read(b).scaled(usd)

		default:
			p.second = read(b)
		}
		if err == nil && b.at0.IsZero() {
			note(unverifiedSpread, "%s's %s book carries no time "+
				"to confirm it is current; fee widened %.1f%%",
				v.name, v.pair, unverifiedSpread*100)
		}
	}

	// A book that has not changed at all while another moved has probably
	// stopped being updated, whatever its clock says. NonKYC's XBT_BTC
	// book is compared with the second venue's when it is read, else with
	// NonKYC's own dollar book.
	other, otherName := cross, venueDirect+"'s "+pairCross
	if p.second.bid > 0 {
		other, otherName = p.second.mid(), f.second.name+"'s"
	}
	if f.stillFor(0, p.direct, other, now) {
		note(unverifiedSpread, "%s's %s book has not changed in %v "+
			"while %s moved; fee widened %.1f%%", venueDirect,
			pairDirect, stuckAfter, otherName, unverifiedSpread*100)
	}
	if p.second.bid > 0 && f.stillFor(1, p.second, p.mid, now) {
		note(unverifiedSpread, "%s's %s book has not changed in %v "+
			"while %s's moved; fee widened %.1f%%",
			f.second.name, f.second.pair, stuckAfter,
			venueDirect, unverifiedSpread*100)
	}

	// The breaker and the market's movement follow the middle of NonKYC's
	// book; each direction's own side is applied in quoteRate.
	r, err := f.oracle.Update(now, []rate.Observation{{
		Source: "nonkyc " + pairDirect, OutgoingPerIncoming: p.mid,
		At: now,
	}})
	if err != nil {
		return poll{}, cross, err, true
	}
	p.volatility = r.Volatility

	// CoinCodex checks the price from outside the exchange, widening the
	// fee while it cannot be read or reads far from the book. After the
	// breaker, which a fast move must still trip: CoinCodex follows the
	// market minutes late.
	if !positive(f.cc.value) || now.Sub(f.cc.at) > coinCodexMaxAge ||
		now.Sub(f.ccRead) > coinCodexKeep {

		note(unverifiedSpread, "CoinCodex's price could not be read "+
			"to bound %s's; fee widened %.1f%%", venueDirect,
			unverifiedSpread*100)
	} else {
		bound := f.cc.value / usd
		if gap := math.Abs(direct0-bound) / math.Min(direct0,
			bound); gap > coinCodexMaxGap {

			note(unverifiedSpread, "%s's %s market says "+
				"%.8g; CoinCodex's price over BTC/USD says "+
				"%.8g, %.1f%% apart, more than the %.0f%% "+
				"it bounds; fee widened %.1f%%",
				venueDirect, pairDirect, direct0, bound,
				gap*100, coinCodexMaxGap*100,
				unverifiedSpread*100)
		}
	}

	return p, cross, nil, false
}

// stillFor reports whether venue i's book has stayed exactly d for stuckAfter
// while the other venue's middle, now other, moved by more than stuckMove.
// Without the other venue there is nothing to compare with.
func (f *feed) stillFor(i int, d depth, other float64, now time.Time) bool {
	s := &f.stuck[i]
	if d != s.seen {
		*s = stuckBook{seen: d, since: now, other: other, same: now}

		return false
	}
	if s.other <= 0 {
		s.since, s.other = now, other

		return false
	}

	return now.Sub(s.since) >= stuckAfter && other > 0 &&
		math.Abs(other/s.other-1) > stuckMove
}

// level is one price in a book and how much stands at it.
type level struct {
	price, quantity float64
}

// book is one side and the other of a venue's book, best first.
type book struct {
	bids, asks []level

	// at0 is when the venue says it is from, zero when it does not say.
	at0 time.Time
}

// at reads the book at size: what selling it into the bids fetches per coin,
// and buying it from the asks costs, each over as much as the book holds.
func (b book) at(size float64) depth {
	bid, bidFilled := fill(b.bids, size)
	ask, askFilled := fill(b.asks, size)

	return depth{
		bid: bid, ask: ask,
		bidShort: 1 - bidFilled/size, askShort: 1 - askFilled/size,
	}
}

// fill is the volume-weighted price of taking size from levels, best first,
// and how much of it they held.
//
// It is summed as the distance from the best price, so that a size the best
// level holds reads exactly that price whatever the size: the sizes move with
// the market, and a book that has not changed must read the same (stillFor).
func fill(levels []level, size float64) (float64, float64) {
	var got, cost float64
	for _, l := range levels {
		take := math.Min(l.quantity, size-got)
		got += take
		cost += take * (l.price - levels[0].price)
		if got >= size {
			break
		}
	}

	return levels[0].price + cost/got, got
}

// flexNum is a number sent as a JSON number or a string, as NonKYC sends
// them.
type flexNum float64

func (n *flexNum) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		// NonKYC sends an empty string for a price it does not have.
		*n = 0

		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*n = flexNum(v)

	return nil
}

// rawLevel is a level as NonKYC sends it.
type rawLevel struct {
	Price    flexNum `json:"price"`
	Quantity flexNum `json:"quantity"`
}

// sides orders a book's raw levels best first and makes it a book, named name
// in the log: a level without a positive price and quantity is skipped, and
// while the best bid is at or over the best ask both are dropped. Neither says
// which of them is wrong, and dropping both only takes depth from each side,
// which reads the book worse for whoever trades with the bridge, not better.
// One bad level does not discard the rest; a book left with an empty side is
// no book.
func sides(name string, rawBids, rawAsks []rawLevel) (book, bool) {
	var b book
	skipped := 0
	for _, side := range []struct {
		raw []rawLevel
		out *[]level
	}{{rawBids, &b.bids}, {rawAsks, &b.asks}} {
		for _, r := range side.raw {
			p, q := float64(r.Price), float64(r.Quantity)
			if !positive(p) || !positive(q) {
				skipped++

				continue
			}
			*side.out = append(*side.out, level{p, q})
		}
	}
	sort.Slice(b.bids, func(i, j int) bool {
		return b.bids[i].price > b.bids[j].price
	})
	sort.Slice(b.asks, func(i, j int) bool {
		return b.asks[i].price < b.asks[j].price
	})
	crossed := 0
	for len(b.bids) > 0 && len(b.asks) > 0 &&
		b.bids[0].price >= b.asks[0].price {

		b.bids, b.asks = b.bids[1:], b.asks[1:]
		crossed++
	}
	if skipped > 0 || crossed > 0 {
		log.Debugf("Bridge market rate: %s's book: skipped %d levels "+
			"without a positive price and quantity, dropped %d "+
			"crossed pairs of levels", name, skipped, crossed)
	}

	return b, len(b.bids) > 0 && len(b.asks) > 0
}

// nonKYCBookReply is a NonKYC book as it sends it.
type nonKYCBookReply struct {
	Symbol    string     `json:"symbol"`
	Timestamp int64      `json:"timestamp"`
	Bids      []rawLevel `json:"bids"`
	Asks      []rawLevel `json:"asks"`
}

// parseNonKYCBook reads one of NonKYC's books, pair XBT_BTC or XBT_USDT.
// NonKYC stamps a book with the time it answered: one stamped long ago is an
// old copy, refused as stale.
func parseNonKYCBook(raw []byte, pair string, now time.Time) (book, error) {
	var nb nonKYCBookReply
	symbol := strings.Replace(pair, "_", "/", 1)
	if err := json.Unmarshal(raw, &nb); err != nil ||
		(nb.Symbol != "" && nb.Symbol != symbol) {

		return book{}, fmt.Errorf("%w: %s's %s market answered with "+
			"something other than its book", errFeedUnreadable,
			venueDirect, pair)
	}
	b, ok := sides(venueDirect+"'s "+pair, nb.Bids, nb.Asks)
	if !ok {
		return book{}, fmt.Errorf("%w: %s's %s market has no usable "+
			"book", errFeedUnreadable, venueDirect, pair)
	}
	if nb.Timestamp > 0 {
		b.at0 = time.UnixMilli(nb.Timestamp)
		if now.Sub(b.at0) > stampMaxAge {
			return book{}, fmt.Errorf("%w: %s's %s book is from %s",
				rate.ErrStale, venueDirect, pair,
				b.at0.UTC().Format(time.RFC3339))
		}
	}

	return b, nil
}

// nonKYCMarketReply is the part of a NonKYC market the feed reads.
type nonKYCMarketReply struct {
	Symbol      string  `json:"symbol"`
	PrimaryName string  `json:"primaryName"`
	LastPrice   flexNum `json:"lastPrice"`
	BestBid     flexNum `json:"bestBid"`
	BestAsk     flexNum `json:"bestAsk"`
	IsActive    bool    `json:"isActive"`
	IsPaused    bool    `json:"isPaused"`
	PauseBuys   bool    `json:"pauseBuys"`
	PauseSells  bool    `json:"pauseSells"`
	UpdatedAt   int64   `json:"updatedAt"`
}

// trading says the market takes orders both ways.
func (m nonKYCMarketReply) trading() bool {
	return m.IsActive && !m.IsPaused && !m.PauseBuys && !m.PauseSells
}

// parseNonKYCMarket reads one of NonKYC's markets.
func parseNonKYCMarket(raw []byte, fetchErr error, pair string) (
	nonKYCMarketReply, error) {

	if fetchErr != nil {
		return nonKYCMarketReply{}, fmt.Errorf("%w: %s's %s market: %v",
			errFeedUnreadable, venueDirect, pair, fetchErr)
	}
	var m nonKYCMarketReply
	if err := json.Unmarshal(raw, &m); err != nil ||
		m.Symbol != strings.Replace(pair, "_", "/", 1) {

		return nonKYCMarketReply{}, fmt.Errorf("%w: %s's %s market "+
			"answered with something other than the market",
			errFeedUnreadable, venueDirect, pair)
	}

	return m, nil
}

// marketPrice reads one of NonKYC's markets as a price: the middle of its last
// trade, best bid and best ask, or the last trade alone without a usable
// book. Only BTC/USD's last fallback reads a market as a price.
func (f *feed) marketPrice(ctx context.Context, pair string,
	now time.Time) (float64, error) {

	raw, err := f.fetch(ctx, nonKYCMarketURL+pair)
	m, err := parseNonKYCMarket(raw, err, pair)
	if err != nil {
		return 0, err
	}
	if !m.trading() {
		return 0, fmt.Errorf("%w: %s has paused trading on its %s "+
			"market", rate.ErrStale, venueDirect, pair)
	}
	if m.UpdatedAt > 0 {
		updated := time.UnixMilli(m.UpdatedAt)
		if now.Sub(updated) > stampMaxAge {
			return 0, fmt.Errorf("%w: %s's %s market has not "+
				"changed since %s", rate.ErrStale, venueDirect,
				pair, updated.UTC().Format(time.RFC3339))
		}
	}

	last := float64(m.LastPrice)
	bid, ask := float64(m.BestBid), float64(m.BestAsk)
	if !positive(last) {
		return 0, fmt.Errorf("%w: %s's %s market has no last price",
			errFeedUnreadable, venueDirect, pair)
	}
	if !positive(bid) || !positive(ask) || bid > ask {
		return last, nil
	}
	prices := []float64{last, bid, ask}
	sort.Float64s(prices)

	return prices[1], nil
}

// parseCoinCodex reads CoinCodex's dollars per coin, and the time it gives
// with them. An answer for any coin but this one, or one older than
// coinCodexMaxAge, is not read.
func parseCoinCodex(raw []byte, fetchErr error, now time.Time) (float64,
	time.Time, error) {

	if fetchErr != nil {
		return 0, time.Time{}, fmt.Errorf("CoinCodex: %w", fetchErr)
	}
	var cc struct {
		Slug       string  `json:"slug"`
		Price      flexNum `json:"last_price_usd"`
		LastUpdate string  `json:"last_update"`
	}
	if json.Unmarshal(raw, &cc) != nil || cc.Slug != coinCodexSlug ||
		!positive(float64(cc.Price)) {

		return 0, time.Time{}, errors.New("CoinCodex answered " +
			"without this coin's price")
	}
	// Its time is UTC, without a zone.
	at, err := time.Parse(time.DateTime, cc.LastUpdate)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("CoinCodex's price carries "+
			"no time: %q", cc.LastUpdate)
	}
	if age := now.Sub(at); age > coinCodexMaxAge ||
		age < -stampMaxAge {

		return 0, time.Time{}, fmt.Errorf("CoinCodex's price is from "+
			"%s", at.Format(time.RFC3339))
	}

	return float64(cc.Price), at, nil
}

// btcUSD is dollars per BTC, and a note when it is not from an outside source.
//
// CoinGecko is asked at most every btcUSDInterval, and mempool.space when it
// does not answer; either one's answer is used for btcUSDMaxAge. Only when
// both have failed for that long is NonKYC's own BTC_USDT market used, which
// the note says, for the fee to be widened: the same exchange then prices
// both sides of the cross-check, which is less of one.
func (f *feed) btcUSD(ctx context.Context, now time.Time) (float64, string,
	error) {

	if f.usdTried.IsZero() || now.Sub(f.usdTried) >= btcUSDInterval {
		f.usdTried = now
		if v, err := f.coinGecko(ctx); err == nil {
			f.usd = usdReading{v, now, "CoinGecko"}
		} else if v, err2 := f.mempool(ctx, now); err2 == nil {
			f.usd = usdReading{v, now, "mempool.space"}
		} else {
			log.Debugf("Bridge market rate: BTC/USD: %v; %v", err,
				err2)
		}
	}
	if positive(f.usd.value) && now.Sub(f.usd.at) <= btcUSDMaxAge {
		return f.usd.value, "", nil
	}

	v, err := f.marketPrice(ctx, pairBTCUSDT, now)
	if err != nil {
		return 0, "", hintFor(err)
	}

	return v, "BTC/USD is " + venueDirect + "'s own " + pairBTCUSDT +
		" market: CoinGecko and mempool.space could not be read", nil
}

// coinGecko is CoinGecko's dollars per BTC.
func (f *feed) coinGecko(ctx context.Context) (float64, error) {
	raw, err := f.fetch(ctx, coinGeckoRatesURL)
	if err != nil {
		return 0, fmt.Errorf("CoinGecko: %w", err)
	}
	var cg struct {
		Rates map[string]struct {
			Value float64 `json:"value"`
		} `json:"rates"`
	}
	// The rates are per BTC, so the dollar's is dollars per BTC.
	if json.Unmarshal(raw, &cg) != nil || !positive(cg.Rates["usd"].Value) {
		return 0, errors.New("CoinGecko answered without a dollar rate")
	}

	return cg.Rates["usd"].Value, nil
}

// mempoolMaxAge is how old mempool.space's own time on its prices may be. It
// updates them every few minutes.
const mempoolMaxAge = time.Hour

// mempool is mempool.space's dollars per BTC.
func (f *feed) mempool(ctx context.Context, now time.Time) (float64, error) {
	raw, err := f.fetch(ctx, mempoolPricesURL)
	if err != nil {
		return 0, fmt.Errorf("mempool.space: %w", err)
	}
	var mp struct {
		Time int64   `json:"time"`
		USD  float64 `json:"USD"`
	}
	if json.Unmarshal(raw, &mp) != nil || !positive(mp.USD) {
		return 0, errors.New("mempool.space answered without a " +
			"dollar price")
	}
	if mp.Time > 0 && now.Sub(time.Unix(mp.Time, 0)) > mempoolMaxAge {
		return 0, fmt.Errorf("mempool.space's price is from %s",
			time.Unix(mp.Time, 0).UTC().Format(time.RFC3339))
	}

	return mp.USD, nil
}

// boot starts the anchor from the day's hourly candles, so that a node just
// started is anchored too. Tried at most every anchorEvery until it works.
// Called with measureMu held.
func (f *feed) boot(ctx context.Context) {
	now := f.now()
	if f.booted || (!f.bootTried.IsZero() &&
		now.Sub(f.bootTried) < anchorEvery) {

		return
	}
	f.bootTried = now

	raw, err := f.fetch(ctx, nonKYCCandles(now))
	if err != nil {
		log.Debugf("Bridge market rate: the day's candles: %v", err)

		return
	}
	// Each bar's time is its start, in milliseconds.
	var c struct {
		Bars []struct {
			Time  int64   `json:"time"`
			Close flexNum `json:"close"`
		} `json:"bars"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Bars == nil {
		log.Debugf("Bridge market rate: the day's candles answered " +
			"with something else")

		return
	}

	var past []rate.Reading
	for _, k := range c.Bars {
		at := time.UnixMilli(k.Time)
		if !positive(float64(k.Close)) || now.Sub(at) > anchorWindow ||
			at.After(now) {

			continue
		}
		past = append(past, rate.Reading{
			OutgoingPerIncoming: float64(k.Close), At: at,
		})
	}
	sort.Slice(past, func(i, j int) bool {
		return past[i].At.Before(past[j].At)
	})

	f.mu.Lock()
	defer f.mu.Unlock()
	// Before the readings already taken, none of which they overlap.
	var first time.Time
	if len(f.anchor) > 0 {
		first = f.anchor[0].At
	}
	keep := past[:0]
	for _, r := range past {
		if first.IsZero() || r.At.Before(first) {
			keep = append(keep, r)
		}
	}
	f.anchor = append(keep, f.anchor...)
	f.booted = true
}

func positive(v float64) bool {
	return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
}

// quoteRate is the median of the recent readings, while the newest is fresh,
// with each direction priced from its own side of the books.
func (f *feed) quoteRate() (marketRate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil && f.unsafe {
		return marketRate{}, f.err
	}
	if len(f.readings) == 0 {
		if f.err != nil {
			return marketRate{}, f.err
		}

		return marketRate{}, errNoReading
	}

	newest := f.readings[len(f.readings)-1]
	if age := f.now().Sub(newest.at); age > f.policy.rate.MaxAge {
		why := ""
		if f.err != nil {
			why = fmt.Sprintf(" (%v)", f.err)
		}

		return marketRate{}, fmt.Errorf("%w: the market was last read "+
			"%v ago, and the bridge trades only on a reading at most "+
			"%v old%s", rate.ErrStale, age.Round(time.Second),
			f.policy.rate.MaxAge, why)
	}

	of := func(get func(poll) float64) float64 {
		var recent []float64
		for _, p := range f.readings {
			if v := get(p); v > 0 &&
				newest.at.Sub(p.at) <= smoothWindow {

				recent = append(recent, v)
			}
		}

		return median(recent)
	}
	direct := depth{
		bid:      of(func(p poll) float64 { return p.direct.bid }),
		ask:      of(func(p poll) float64 { return p.direct.ask }),
		bidShort: newest.direct.bidShort,
		askShort: newest.direct.askShort,
	}
	direct.smallBid = of(func(p poll) float64 { return p.direct.smallBid })
	direct.smallAsk = of(func(p poll) float64 { return p.direct.smallAsk })
	second := depth{
		bid: of(func(p poll) float64 { return p.second.bid }),
		ask: of(func(p poll) float64 { return p.second.ask }),
		smallBid: of(func(p poll) float64 {
			return p.second.smallBid
		}),
		smallAsk: of(func(p poll) float64 {
			return p.second.smallAsk
		}),
	}
	for i := len(f.readings) - 1; i >= 0; i-- {
		if f.readings[i].second.bid > 0 {
			second.bidShort = f.readings[i].second.bidShort
			second.askShort = f.readings[i].second.askShort

			break
		}
	}

	m := marketRate{
		rate: of(func(p poll) float64 { return p.mid }), at: newest.at,
		volatility: newest.volatility, sources: 2,
		notes: append([]string(nil), newest.notes...),
	}
	if v := f.second; v != nil && second.bid <= 0 {
		m.notes = append(m.notes, fmt.Sprintf("the second venue (%s) "+
			"is not being read, so the bridge prices on %s alone",
			v.name, venueDirect))
	}
	anchor := f.anchorOf()
	if anchor <= 0 {
		m.notes = append(m.notes, "the day's median is not known yet, "+
			"so the fee is not widened for the market's distance "+
			"from it")
	}

	var notes []string
	m.toSHA256, notes = f.side(false, direct, second, anchor, newest.extra)
	m.notes = append(m.notes, notes...)
	m.toBLAKE2b, notes = f.side(true, direct, second, anchor, newest.extra)
	m.notes = append(m.notes, notes...)

	// What each direction would trade at on the newest reading alone,
	// for the check before paying (see forCheck).
	m.toSHA256.latest, _, _ = f.worseVenue(false, newest.direct,
		newest.second)
	m.toBLAKE2b.latest, _, _ = f.worseVenue(true, newest.direct,
		newest.second)

	return m, nil
}

// side prices one direction from the books: toSHA256 (invert false) sells
// BLAKE2b coin into the bids, toBLAKE2b buys it from the asks, each at the
// worse of the two venues for its payer when there is a second (secondVenue).
//
// Past maxVenueGap between the venues' sides it trades against, read at the
// smallest swap (the bids for toSHA256, the asks for toBLAKE2b), the
// direction quotes nothing: one of them is wrong, or being moved, by more than
// the fee can carry; the other direction goes on. Their depth is not
// compared: each direction already trades at the worse of the two read at
// the largest swap. A side of a
// book too thin for the largest swap widens the fee for what it could not
// fill. And a market far from its day's median widens the fee of the
// direction that would buy at the moved price, by driftWiden of the distance
// past driftBand; past driftMax that direction quotes nothing. The other
// direction sells at the moved price, which is the payer's risk, not the
// bridge's.
func (f *feed) side(invert bool, direct, second depth, anchor,
	extra float64) (sideRate, []string) {

	name := "toSHA256"
	if invert {
		name = "toBLAKE2b"
	}

	at, other := direct.smallBid, second.smallBid
	if invert {
		at, other = direct.smallAsk, second.smallAsk
	}
	if at > 0 && other > 0 {
		if gap := math.Abs(at-other) / math.Min(at, other); gap >
			f.policy.maxVenueGap {

			err := fmt.Errorf("%w: %s quotes nothing while "+
				"%s (%.8g) and %s (%.8g) are %.1f%% "+
				"apart, more than the %.1f%% allowed",
				rate.ErrDisagreement, name, venueDirect, at,
				f.secondName(), other, gap*100,
				f.policy.maxVenueGap*100)

			return sideRate{err: err}, nil
		}
	}
	pick, short, venue := f.worseVenue(invert, direct, second)

	var notes []string
	if short > 0 {
		widen := thinBookSpread * short
		extra += widen
		notes = append(notes, fmt.Sprintf("%s: %s's book holds %.0f%% "+
			"of the largest swap on the side it trades against; "+
			"fee widened %.2f%%", name, venue, (1-short)*100,
			widen*100))
	}

	if anchor > 0 {
		// How far the market is above its day (positive), for the
		// direction buying BLAKE2b coin, or below it, for the one
		// selling it.
		drift, way := pick/anchor-1, "above"
		if invert {
			drift, way = 1-pick/anchor, "below"
		}
		if drift > f.policy.driftMax {
			err := fmt.Errorf("%w: %s quotes nothing while the "+
				"market (%.8g) is %.1f%% %s its day's median "+
				"(%.8g), more than the %.1f%% allowed",
				rate.ErrBroken, name, pick, drift*100, way,
				anchor, f.policy.driftMax*100)

			return sideRate{err: err}, notes
		}
		if drift > f.policy.driftBand {
			widen := f.policy.driftWiden *
				(drift - f.policy.driftBand)
			extra += widen
			notes = append(notes, fmt.Sprintf("%s: the market is "+
				"%.1f%% %s its day's median; fee widened "+
				"%.2f%%", name, drift*100, way, widen*100))
		}
	}

	return sideRate{rate: pick, extra: extra}, notes
}

// worseVenue is the side of the two books a direction trades against and
// which is worse for its payer (see forSide): the lower bid for toSHA256
// (invert false), the higher ask for toBLAKE2b; and the fraction of the
// largest swap that side could not fill, and the venue's name. A second
// book not read (zero) is not taken.
func (f *feed) worseVenue(invert bool, direct, second depth) (float64,
	float64, string) {

	pick, short := direct.bid, direct.bidShort
	other, otherShort := second.bid, second.bidShort
	if invert {
		pick, short = direct.ask, direct.askShort
		other, otherShort = second.ask, second.askShort
	}
	if other > 0 && ((!invert && other < pick) ||
		(invert && other > pick)) {

		return other, otherShort, f.secondName()
	}

	return pick, short, venueDirect
}

// secondName is the second venue's name, empty without one.
func (f *feed) secondName() string {
	if v := f.second; v != nil {
		return v.name
	}

	return ""
}

// anchorOf is the median of the day's readings, or zero with too few to
// say. Called with mu held.
func (f *feed) anchorOf() float64 {
	if len(f.anchor) < anchorMinSamples {
		return 0
	}
	vals := make([]float64, len(f.anchor))
	for i, r := range f.anchor {
		vals[i] = r.OutgoingPerIncoming
	}

	return median(vals)
}

// median is the median of vals, or zero when there are none. It sorts vals.
func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sort.Float64s(vals)
	mid := vals[len(vals)/2]
	if len(vals)%2 == 0 {
		mid = (vals[len(vals)/2-1] + mid) / 2
	}

	return mid
}

// last is the newest reading, fresh or not.
func (f *feed) last() (float64, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.readings) == 0 {
		return 0, time.Time{}
	}
	r := f.readings[len(f.readings)-1]

	return r.mid, r.at
}

// crossCheck is the cross-check's last value, for Status.
func (f *feed) crossCheck() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cross
}

// marketRoute is how NonKYC's books were last read (route*), for Status: the
// XBT_BTC book, the price, unless the XBT_USDT book, the cross-check read
// with it every time, went worse, so that a refusal for want of the
// cross-check is not shown beside "tor". Empty before either has been read,
// and for a feed that does not read the network.
func (f *feed) marketRoute() string {
	rank := map[string]int{
		routeDirect: 1, routeTor: 2, routeFallback: 3,
		routeTorFailed: 4, routeAllFailed: 5,
	}
	route := f.routes.lastRoute(nonKYCBook(pairDirect))
	if cross := f.routes.lastRoute(nonKYCBook(pairCross)); rank[cross] >
		rank[route] {

		route = cross
	}

	return route
}
