//go:build bridgerpc
// +build bridgerpc

package bridgerpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// How the feed reaches the market.
//
// A node that uses Tor reads every source through Tor, clearnet ones too, so
// that an exchange is not handed the address of a node that keeps it to
// itself. An exchange can refuse Tor's exits, though, some of them or all, and
// it is the only market there is: a read that fails over Tor is tried again on
// a new circuit, which most likely leaves through another exit, and only then,
// when the operator has allowed it (bridgerpc.feedfallback), another way: from
// this node's own address, or through a proxy of the operator's.
//
// The fallback is for the sources the bridge cannot quote without: NonKYC's
// books and markets, and CoinCodex's bound, which widens the fee while it is
// missing. CoinGecko and mempool.space never use it: NonKYC's own BTC/USD
// stands in for them.

// dialFunc dials an address.
type dialFunc func(network, address string, timeout time.Duration) (net.Conn,
	error)

// feedNet is how the node reaches the world, for the feed.
type feedNet struct {
	// dial is the node's own way: through Tor whenever it uses Tor. Nil
	// dials directly.
	dial dialFunc

	// fresh dials through Tor on a circuit of its own, nil when the node
	// does not use Tor.
	fresh dialFunc
}

// Fallback settings (bridgerpc.feedfallback).
const (
	// feedFallbackOff, or nothing, reads over Tor only.
	feedFallbackOff = "off"

	// feedFallbackDirect reads from this node's own address.
	feedFallbackDirect = "direct"
)

// feedFallback is a parsed bridgerpc.feedfallback.
type feedFallback struct {
	// direct reads from this node's own address.
	direct bool

	// proxy is the SOCKS5 proxy to read through, host:port, and auth its
	// credentials, nil without.
	proxy string
	auth  *proxy.Auth
}

// on says the operator allows a fallback.
func (f feedFallback) on() bool {
	return f.direct || f.proxy != ""
}

// String names it for Status and the log, without the credentials.
func (f feedFallback) String() string {
	switch {
	case f.direct:
		return "directly"
	case f.proxy != "":
		return "through the proxy at " + f.proxy
	}

	return "not at all"
}

// parseFeedFallback reads bridgerpc.feedfallback: off (or nothing), direct,
// or socks5://[user:password@]host:port.
func parseFeedFallback(s string) (feedFallback, error) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", feedFallbackOff:
		return feedFallback{}, nil
	case feedFallbackDirect:
		return feedFallback{direct: true}, nil
	}

	bad := fmt.Errorf("%w: bridgerpc.feedfallback is off, direct or "+
		"socks5://host:port, not %q", ErrConfig, redactURL(s))
	u, err := url.Parse(s)
	if err != nil {
		return feedFallback{}, bad
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "socks5" && scheme != "socks5h" {
		return feedFallback{}, bad
	}
	if u.Host == "" || u.Port() == "" || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" ||
		u.Fragment != "" {

		return feedFallback{}, bad
	}
	fb := feedFallback{proxy: u.Host}
	if u.User != nil {
		pass, _ := u.User.Password()
		fb.auth = &proxy.Auth{User: u.User.Username(), Password: pass}
	}

	return fb, nil
}

// redactURL is s without a password, for an error message.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		if i := strings.LastIndex(s, "@"); i >= 0 {
			return "…" + s[i:]
		}

		return s
	}

	return u.Redacted()
}

// usesFallback says whether a source may be read through the fallback: the
// sources the bridge cannot quote without (see above).
func usesFallback(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "api.nonkyc.io", "coincodex.com":
		return true
	}

	return false
}

// The way a source was last read, for Status (market_route).
const (
	// routeDirect: the node does not use Tor, and read it, or tried to,
	// directly.
	routeDirect = "direct"

	// routeTor: read over Tor, on the node's circuit or a new one.
	routeTor = "tor"

	// routeFallback: Tor could not read it, and the fallback did.
	routeFallback = "fallback"

	// routeTorFailed: Tor could not read it, and no fallback is allowed.
	routeTorFailed = "tor_failed"

	// routeAllFailed: neither Tor nor the fallback could read it.
	routeAllFailed = "all_failed"
)

// feedRoute is one way to read a source.
type feedRoute struct {
	// name says how, in an error.
	name string

	// tor says it goes through Tor, fallback that it is the operator's
	// way around it.
	tor, fallback bool

	client *http.Client
}

// routes is every way the feed reads, in the order tried, and how each source
// was last read.
type routes struct {
	all []*feedRoute

	// tor says the node uses Tor; fallback what it falls back to.
	tor      bool
	fallback feedFallback

	mu sync.Mutex

	// last is how each URL was last read (route*), keyed without the
	// query, which changes with the time for the candles.
	last map[string]string
}

// newRoutes builds the ways to read, over n and the operator's fallback.
func newRoutes(n feedNet, fb feedFallback) *routes {
	rs := &routes{fallback: fb, last: make(map[string]string)}
	if n.fresh == nil {
		// Without Tor the node reads directly already: no fallback
		// is needed, nor a new circuit to ask for.
		rs.all = []*feedRoute{{name: "directly", client: feedClient(n.dial)}}

		return rs
	}
	rs.tor = true
	rs.all = []*feedRoute{
		{name: "over Tor", tor: true, client: feedClient(n.dial)},
		{
			name: "over Tor on a new circuit", tor: true,
			client: feedClient(n.fresh),
		},
	}
	switch {
	case fb.direct:
		rs.all = append(rs.all, &feedRoute{
			name: "directly", fallback: true,
			client: feedClient(nil),
		})

	case fb.proxy != "":
		rs.all = append(rs.all, &feedRoute{
			name: "through the proxy", fallback: true,
			client: feedClient(socksDial(fb)),
		})
	}

	return rs
}

// socksDial dials through the operator's SOCKS5 proxy, which resolves the name
// itself, so that this node's resolver is not asked either.
func socksDial(fb feedFallback) dialFunc {
	return func(network, address string, timeout time.Duration) (net.Conn,
		error) {

		d, err := proxy.SOCKS5("tcp", fb.proxy, fb.auth,
			&net.Dialer{Timeout: timeout})
		if err != nil {
			return nil, err
		}

		return d.Dial(network, address)
	}
}

// feedClient is an HTTP client dialling with dial, directly when nil.
func feedClient(dial dialFunc) *http.Client {
	transport := &http.Transport{
		TLSHandshakeTimeout: feedTimeout,
		MaxIdleConns:        4,
		IdleConnTimeout:     2 * feedInterval,
	}
	if dial != nil {
		transport.DialContext = func(ctx context.Context, network,
			address string) (net.Conn, error) {

			timeout := feedTimeout
			if d, ok := ctx.Deadline(); ok {
				timeout = time.Until(d)
			}

			return dial(network, address, timeout)
		}
	}

	return &http.Client{Transport: transport, Timeout: feedTimeout}
}

// get reads url over c.
func get(ctx context.Context, c *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", feedUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	return io.ReadAll(io.LimitReader(resp.Body, maxFeedBody))
}

// fetch reads url each way in turn until one answers. Each way is given a
// share of what is left of ctx's time (share), so that one that hangs leaves
// the next its turn; one that fails drops its idle connections, so that the
// next read over it opens another (over Tor, on the node's circuit or, with
// stream isolation, a new one).
func (rs *routes) fetch(ctx context.Context, rawURL string) ([]byte, error) {
	ways := rs.all
	if !usesFallback(rawURL) {
		ways = nil
		for _, r := range rs.all {
			if !r.fallback {
				ways = append(ways, r)
			}
		}
	}

	var errs []string
	for i, r := range ways {
		actx, cancel := ctx, context.CancelFunc(func() {})
		if d, ok := ctx.Deadline(); ok {
			actx, cancel = context.WithTimeout(
				ctx, share(time.Until(d), ways[i:]),
			)
		}
		body, err := get(actx, r.client, rawURL)
		cancel()
		if err == nil {
			rs.record(rawURL, r)

			return body, nil
		}
		r.client.CloseIdleConnections()
		errs = append(errs, fmt.Sprintf("%s: %v", r.name, err))
		if ctx.Err() != nil {
			break
		}
	}

	state := routeAllFailed
	switch {
	case !rs.tor:
		state = routeDirect
	case !rs.fallback.on() || !usesFallback(rawURL):
		state = routeTorFailed
	}
	rs.recordState(rawURL, state)

	return nil, &routeError{msg: strings.Join(errs, "; "), state: state}
}

// fallbackReserve is the time kept back for the fallback while Tor is tried:
// a direct read, or one through a nearby proxy, takes well under a second, and
// a read over Tor takes several, so Tor is given the rest rather than an equal
// share that a slow but working circuit could run out of, sending the read
// around Tor when it did not need to go.
const fallbackReserve = 4 * time.Second

// share is how much of left the first of ways is given: the fallback, last,
// all of it; a way over Tor an equal share of what is left less the
// fallback's reserve, when one follows, or an equal share of all of it when
// too little is left to keep one.
func share(left time.Duration, ways []*feedRoute) time.Duration {
	if len(ways) == 0 {
		return left
	}
	if ways[0].fallback {
		return left
	}
	n, fallback := 0, false
	for _, r := range ways {
		if r.fallback {
			fallback = true
		} else {
			n++
		}
	}
	switch {
	case fallback && left > 2*fallbackReserve:
		left -= fallbackReserve

	case fallback:
		// Too little left to keep a reserve: an equal share each.
		n++
	}

	return left / time.Duration(n)
}

// routeError is a source no way could read.
type routeError struct {
	msg string

	// state is route*: routeDirect for a node that does not use Tor.
	state string
}

func (e *routeError) Error() string {
	return e.msg
}

// torRefusalHint is added to the error of a NonKYC read Tor could not make,
// with no fallback allowed: what the operator can do about it.
const torRefusalHint = "if NonKYC is refusing Tor, bridgerpc.feedfallback " +
	"can read it another way, which shows NonKYC this node's IP address " +
	"or a proxy's"

// hintFor is err with the hint, when Tor alone could not read the source.
func hintFor(err error) error {
	var re *routeError
	if errors.As(err, &re) && re.state == routeTorFailed {
		return fmt.Errorf("%w (%s)", err, torRefusalHint)
	}

	return err
}

func (rs *routes) record(rawURL string, r *feedRoute) {
	state := routeDirect
	switch {
	case r.fallback:
		state = routeFallback
	case r.tor:
		state = routeTor
	}
	rs.recordState(rawURL, state)
}

func (rs *routes) recordState(rawURL, state string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	rs.last[sourceKey(rawURL)] = state
}

// lastRoute is how url was last read, empty when it has not been.
func (rs *routes) lastRoute(rawURL string) string {
	if rs == nil {
		return ""
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()

	return rs.last[sourceKey(rawURL)]
}

// sourceKey is url without its query's times: the same source each read.
func sourceKey(rawURL string) string {
	if i := strings.Index(rawURL, "&from="); i >= 0 {
		return rawURL[:i]
	}

	return rawURL
}
