//go:build bridgerpc
// +build bridgerpc

package bridgerpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// bridgerpc.feedfallback takes off, direct or a SOCKS5 proxy, and nothing
// else; an error never repeats a proxy's password.
func TestFeedFallbackParses(t *testing.T) {
	for _, c := range []struct {
		in     string
		direct bool
		proxy  string
		user   string
	}{
		{in: ""},
		{in: "off"},
		{in: " OFF "},
		{in: "direct", direct: true},
		{in: "Direct", direct: true},
		{in: "socks5://127.0.0.1:1080", proxy: "127.0.0.1:1080"},
		{in: "socks5h://vpn.lan:1080/", proxy: "vpn.lan:1080"},
		{
			in:    "socks5://me:secret@10.0.0.2:9999",
			proxy: "10.0.0.2:9999", user: "me",
		},
	} {
		fb, err := parseFeedFallback(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)

			continue
		}
		if fb.direct != c.direct || fb.proxy != c.proxy {
			t.Errorf("%q: %+v", c.in, fb)
		}
		if c.user != "" && (fb.auth == nil || fb.auth.User != c.user ||
			fb.auth.Password != "secret") {

			t.Errorf("%q: credentials %+v", c.in, fb.auth)
		}
		if fb.on() != (c.direct || c.proxy != "") {
			t.Errorf("%q: on %v", c.in, fb.on())
		}
		if strings.Contains(fb.String(), "secret") {
			t.Errorf("%q named as %q", c.in, fb.String())
		}
	}

	for _, in := range []string{
		"yes", "true", "tor", "http://127.0.0.1:8080",
		"socks4://127.0.0.1:1080", "socks5://127.0.0.1",
		"socks5://:1080", "socks5://127.0.0.1:1080/x",
		"socks5://127.0.0.1:1080?a=b", "127.0.0.1:1080",
		"socks5://me:secret@127.0.0.1",
	} {
		_, err := parseFeedFallback(in)
		if !errors.Is(err, ErrConfig) {
			t.Errorf("%q accepted: %v", in, err)

			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: the error shows the password: %v", in, err)
		}
	}
}

// Validate refuses a fallback it cannot read, the bridge on.
func TestValidateRefusesABadFeedFallback(t *testing.T) {
	c := usable()
	c.FeedFallback = "sometimes"
	if err := c.Validate(); !errors.Is(err, ErrConfig) ||
		!strings.Contains(err.Error(), "feedfallback") {

		t.Fatalf("Validate: %v", err)
	}
	c.FeedFallback = "direct"
	if err := c.Validate(); err != nil {
		t.Fatalf("direct: %v", err)
	}
	if !c.resolve().market.fallback.direct {
		t.Fatal("direct not resolved")
	}
}

// routeTest is a server standing in for every source: each way's dial is
// pointed at it or made to fail.
type routeTest struct {
	srv   *httptest.Server
	hits  atomic.Int32
	hang  *net.TCPListener
	block chan struct{}
}

func newRouteTest(t *testing.T) *routeTest {
	t.Helper()

	rt := &routeTest{block: make(chan struct{})}
	rt.srv = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			rt.hits.Add(1)
			fmt.Fprint(w, `{"ok":true}`)
		}))
	t.Cleanup(rt.srv.Close)

	// A listener that accepts and never answers: an exit that hangs.
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	rt.hang = l
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				<-rt.block
				c.Close()
			}()
		}
	}()
	t.Cleanup(func() {
		close(rt.block)
		l.Close()
	})

	return rt
}

// to dials the test server, whatever address is asked for.
func (rt *routeTest) to() dialFunc {
	return func(network, _ string, timeout time.Duration) (net.Conn,
		error) {

		return net.DialTimeout(network, rt.srv.Listener.Addr().String(),
			timeout)
	}
}

// hangs dials the listener that never answers.
func (rt *routeTest) hangs() dialFunc {
	return func(network, _ string, timeout time.Duration) (net.Conn,
		error) {

		return net.DialTimeout(network, rt.hang.Addr().String(),
			timeout)
	}
}

// refused fails every dial, as a refused exit does.
func refused(string, string, time.Duration) (net.Conn, error) {
	return nil, errors.New("general SOCKS server failure")
}

// The sources, as the feed asks for them, but over plain HTTP so that the test
// server can answer for them.
const (
	testNonKYC    = "http://api.nonkyc.io/api/v2/market/orderbook?symbol=BTCB2/BTC&limit=100"
	testCoinCodex = "http://coincodex.com/api/coincodex/get_coin/BTCB21"
	testCoinGecko = "http://api.coingecko.com/api/v3/exchange_rates"
)

// withFallback is routes over n and fb, with the fallback's own dial pointed
// at dial: the fallback's direct way would otherwise reach the real host.
func withFallback(n feedNet, fb feedFallback, dial dialFunc) *routes {
	rs := newRoutes(n, fb)
	for _, r := range rs.all {
		if r.fallback {
			r.client = feedClient(dial)
		}
	}

	return rs
}

func fetchIn(t *testing.T, rs *routes, url string,
	within time.Duration) ([]byte, error) {

	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()

	return rs.fetch(ctx, url)
}

// A node without Tor reads directly, once, with no fallback to fall back to.
func TestWithoutTorTheFeedReadsDirectly(t *testing.T) {
	rt := newRouteTest(t)
	rs := newRoutes(feedNet{dial: rt.to()}, feedFallback{direct: true})
	if len(rs.all) != 1 || rs.all[0].tor || rs.all[0].fallback {
		t.Fatalf("ways %+v", rs.all)
	}
	if _, err := fetchIn(t, rs, testNonKYC, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := rs.lastRoute(testNonKYC); got != routeDirect {
		t.Errorf("route %q", got)
	}

	rs = newRoutes(feedNet{dial: refused}, feedFallback{})
	if _, err := fetchIn(t, rs, testNonKYC, 5*time.Second); err == nil {
		t.Fatal("read with every dial failing")
	} else if strings.Contains(hintFor(err).Error(), "feedfallback") {
		t.Errorf("a node without Tor is pointed at the fallback: %v",
			hintFor(err))
	}
	if got := rs.lastRoute(testNonKYC); got != routeDirect {
		t.Errorf("route %q", got)
	}
}

// An exit refused, the read is made again on a new circuit, and is still a
// read over Tor: the fallback is not used while Tor can read.
func TestARefusedExitIsTriedAgainOnANewCircuit(t *testing.T) {
	rt := newRouteTest(t)
	var fallbackUsed atomic.Bool
	rs := withFallback(feedNet{dial: refused, fresh: rt.to()},
		feedFallback{direct: true},
		func(n, a string, d time.Duration) (net.Conn, error) {
			fallbackUsed.Store(true)

			return rt.to()(n, a, d)
		})

	body, err := fetchIn(t, rs, testNonKYC, 5*time.Second)
	if err != nil || !strings.Contains(string(body), "ok") {
		t.Fatalf("%q, %v", body, err)
	}
	if fallbackUsed.Load() {
		t.Error("the fallback was used while Tor could read")
	}
	if got := rs.lastRoute(testNonKYC); got != routeTor {
		t.Errorf("route %q", got)
	}
}

// Tor unable to read and no fallback allowed: nothing is read any other way,
// and the error says what the operator can do.
func TestWithoutAFallbackTorIsTheOnlyWay(t *testing.T) {
	rs := newRoutes(feedNet{dial: refused, fresh: refused}, feedFallback{})
	if len(rs.all) != 2 {
		t.Fatalf("ways %+v", rs.all)
	}
	for _, r := range rs.all {
		if !r.tor || r.fallback {
			t.Fatalf("a way not over Tor: %+v", r)
		}
	}
	_, err := fetchIn(t, rs, testNonKYC, 5*time.Second)
	if err == nil {
		t.Fatal("read")
	}
	msg := hintFor(err).Error()
	if !strings.Contains(msg, "over Tor:") ||
		!strings.Contains(msg, "new circuit") ||
		!strings.Contains(msg, "bridgerpc.feedfallback") {

		t.Errorf("error %q", msg)
	}
	if got := rs.lastRoute(testNonKYC); got != routeTorFailed {
		t.Errorf("route %q", got)
	}
}

// Tor unable to read NonKYC or CoinCodex, the fallback reads them; never
// CoinGecko or mempool.space, which NonKYC stands in for.
func TestTheFallbackReadsOnlyWhatTheBridgeNeeds(t *testing.T) {
	rt := newRouteTest(t)
	var fallbackUsed atomic.Int32
	rs := withFallback(feedNet{dial: refused, fresh: refused},
		feedFallback{proxy: "127.0.0.1:1"},
		func(n, a string, d time.Duration) (net.Conn, error) {
			fallbackUsed.Add(1)

			return rt.to()(n, a, d)
		})

	for _, url := range []string{testNonKYC, testCoinCodex} {
		if _, err := fetchIn(t, rs, url, 5*time.Second); err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		if got := rs.lastRoute(url); got != routeFallback {
			t.Errorf("%s: route %q", url, got)
		}
	}
	if fallbackUsed.Load() != 2 {
		t.Errorf("the fallback dialled %d times", fallbackUsed.Load())
	}

	_, err := fetchIn(t, rs, testCoinGecko, 5*time.Second)
	if err == nil || fallbackUsed.Load() != 2 {
		t.Fatalf("CoinGecko read around Tor: %v", err)
	}
	if got := rs.lastRoute(testCoinGecko); got != routeTorFailed {
		t.Errorf("CoinGecko: route %q", got)
	}

	// The fallback failing too.
	rs = withFallback(feedNet{dial: refused, fresh: refused},
		feedFallback{direct: true}, refused)
	if _, err := fetchIn(t, rs, testNonKYC, 5*time.Second); err == nil {
		t.Fatal("read")
	} else if strings.Contains(hintFor(err).Error(), "feedfallback") {
		t.Errorf("hint with the fallback on: %v", hintFor(err))
	}
	if got := rs.lastRoute(testNonKYC); got != routeAllFailed {
		t.Errorf("route %q", got)
	}
}

// A way that hangs leaves the next its share of the reading's time.
func TestAHangingExitLeavesTheNextWayTime(t *testing.T) {
	rt := newRouteTest(t)
	rs := withFallback(feedNet{dial: rt.hangs(), fresh: rt.hangs()},
		feedFallback{direct: true}, rt.to())

	start := time.Now()
	if _, err := fetchIn(t, rs, testNonKYC, 3*time.Second); err != nil {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	if took := time.Since(start); took > 2900*time.Millisecond {
		t.Errorf("took %v", took)
	}
	if got := rs.lastRoute(testNonKYC); got != routeFallback {
		t.Errorf("route %q", got)
	}

	// Without a fallback the new circuit gets the second half.
	rs = newRoutes(feedNet{dial: rt.hangs(), fresh: rt.to()},
		feedFallback{})
	if _, err := fetchIn(t, rs, testNonKYC, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := rs.lastRoute(testNonKYC); got != routeTor {
		t.Errorf("route %q", got)
	}
}

// The reading's error names the way out when Tor alone could not read the
// price, and Status says how it was read.
func TestTheFeedSaysTorCouldNotReadThePrice(t *testing.T) {
	m := newMarket(feedStart)
	f := testFeed(t, m)
	f.routes = newRoutes(feedNet{dial: refused, fresh: refused},
		feedFallback{})
	book := nonKYCBook(pairDirect)
	f.fetch = func(ctx context.Context, url string) ([]byte, error) {
		if url == book {
			f.routes.recordState(url, routeTorFailed)

			return nil, &routeError{
				msg:   "over Tor: HTTP 403",
				state: routeTorFailed,
			}
		}

		return m.fetch(ctx, url)
	}
	f.read(context.Background())
	_, err := f.quoteRate()
	if !errors.Is(err, errFeedUnreadable) ||
		!strings.Contains(err.Error(), "bridgerpc.feedfallback") {

		t.Fatalf("quoteRate: %v", err)
	}
	if got := f.marketRoute(); got != routeTorFailed {
		t.Errorf("market route %q", got)
	}

	// Read through the fallback: the reading says so.
	f.routes.fallback = feedFallback{direct: true}
	f.fetch = func(ctx context.Context, url string) ([]byte, error) {
		if url == book {
			f.routes.recordState(url, routeFallback)
		}

		return m.fetch(ctx, url)
	}
	f.read(context.Background())
	got, err := f.quoteRate()
	if err != nil {
		t.Fatal(err)
	}
	if !hasNote(got, "read directly, not over Tor") {
		t.Errorf("notes %q", got.notes)
	}
	if r := f.marketRoute(); r != routeFallback {
		t.Errorf("market route %q", r)
	}
}

// Tor is given most of a reading's time, the fallback a few seconds of it.
func TestTorIsGivenMostOfTheTime(t *testing.T) {
	tor1 := &feedRoute{tor: true}
	tor2 := &feedRoute{tor: true}
	fb := &feedRoute{fallback: true}
	s := time.Second
	for _, c := range []struct {
		left time.Duration
		ways []*feedRoute
		want time.Duration
	}{
		{20 * s, []*feedRoute{tor1, tor2, fb}, 8 * s},
		{12 * s, []*feedRoute{tor2, fb}, 8 * s},
		{4 * s, []*feedRoute{fb}, 4 * s},
		{20 * s, []*feedRoute{tor1, tor2}, 10 * s},
		{10 * s, []*feedRoute{tor2}, 10 * s},
		{6 * s, []*feedRoute{tor1, tor2, fb}, 2 * s},
		{20 * s, []*feedRoute{{}}, 20 * s},
	} {
		if got := share(c.left, c.ways); got != c.want {
			t.Errorf("%v over %d ways: %v, wanted %v", c.left,
				len(c.ways), got, c.want)
		}
	}
}
