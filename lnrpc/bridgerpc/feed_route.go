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
	"regexp"
	"strconv"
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

// feedProxyPattern is the only form of proxy taken: socks5:// (or socks5h://),
// an optional user and password, a host name or IPv4 address, and a port. An
// IPv6 address in brackets is not taken: url.Parse checks what is inside them
// in ways the dashboards' pattern could not match. The
// dashboards check a proxy against the same pattern before they write it, so
// that one they accept is never refused here, which would keep LND from
// starting. Characters in the user and password other than these are written
// %XX.
var feedProxyPattern = regexp.MustCompile(`^(?i:socks5h?)://` +
	`(?:((?:[A-Za-z0-9\-._~!$&()*+,=]|%[0-9A-Fa-f]{2})+)` +
	`(?::((?:[A-Za-z0-9\-._~!$&()*+,=]|%[0-9A-Fa-f]{2})*))?@)?` +
	`([A-Za-z0-9](?:[A-Za-z0-9\-.]*[A-Za-z0-9])?)` +
	`:([0-9]{1,5})/?$`)

// maxProxyCredential is the longest user or password SOCKS5 carries.
const maxProxyCredential = 255

// parseFeedFallback reads bridgerpc.feedfallback: off (or nothing), direct,
// or socks5://[user[:password]@]host:port.
func parseFeedFallback(s string) (feedFallback, error) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", feedFallbackOff:
		return feedFallback{}, nil
	case feedFallbackDirect:
		return feedFallback{direct: true}, nil
	}

	bad := fmt.Errorf("%w: bridgerpc.feedfallback is off, direct or "+
		"socks5://host:port (or socks5://user:password@host:port, "+
		"with other characters than letters, digits and -._~!$&()*+,= "+
		"in them written %%XX), not %q", ErrConfig, redactURL(s))
	m := feedProxyPattern.FindStringSubmatch(s)
	if m == nil {
		return feedFallback{}, bad
	}
	if port, err := strconv.Atoi(m[4]); err != nil || port < 1 ||
		port > 65535 {

		return feedFallback{}, bad
	}
	u, err := url.Parse(s)
	if err != nil {
		return feedFallback{}, bad
	}
	fb := feedFallback{proxy: u.Host}
	if u.User != nil {
		pass, _ := u.User.Password()
		name := u.User.Username()
		if name == "" || len(name) > maxProxyCredential ||
			len(pass) > maxProxyCredential {

			return feedFallback{}, bad
		}
		fb.auth = &proxy.Auth{User: name, Password: pass}
	}

	return fb, nil
}

// redactURL is s without a user or password, for an error message.
func redactURL(s string) string {
	if i := strings.LastIndex(s, "@"); i >= 0 {
		if j := strings.Index(s, "://"); j >= 0 && j < i {
			return s[:j+3] + "[redacted]" + s[i:]
		}

		return "[redacted]" + s[i:]
	}

	return s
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
			client: fallbackClient(feedClient(nil)),
		})

	case fb.proxy != "":
		rs.all = append(rs.all, &feedRoute{
			name: "through the proxy", fallback: true,
			client: fallbackClient(feedContextClient(socksDial(fb))),
		})
	}

	return rs
}

// fallbackClient is c following a redirect only to a source the fallback is
// for: the operator allowed NonKYC and CoinCodex to be read around Tor, not
// wherever they send the reader.
func fallbackClient(c *http.Client) *http.Client {
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || !usesFallback(req.URL.String()) {
			return fmt.Errorf("not following a redirect to %s around "+
				"Tor", req.URL.Hostname())
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}

		return nil
	}

	return c
}

// socksDial dials through the operator's SOCKS5 proxy, which resolves the name
// itself, so that this node's resolver is not asked either. With the read's
// context, so that the handshake ends with it: a proxy that accepts and never
// answers would otherwise hold a goroutine and a connection for every read.
func socksDial(fb feedFallback) contextDial {
	return func(ctx context.Context, network, address string) (net.Conn,
		error) {

		d, err := proxy.SOCKS5("tcp", fb.proxy, fb.auth, &net.Dialer{})
		if err != nil {
			return nil, err
		}
		cd, ok := d.(proxy.ContextDialer)
		if !ok {
			return nil, errors.New("the SOCKS5 dialer takes no context")
		}

		return cd.DialContext(ctx, network, address)
	}
}

// contextDial dials an address within ctx.
type contextDial func(ctx context.Context, network, address string) (
	net.Conn, error)

// feedClient is an HTTP client dialling with dial, directly when nil.
func feedClient(dial dialFunc) *http.Client {
	if dial == nil {
		return feedContextClient(nil)
	}

	return feedContextClient(func(ctx context.Context, network,
		address string) (net.Conn, error) {

		timeout := feedTimeout
		if d, ok := ctx.Deadline(); ok {
			timeout = time.Until(d)
		}

		return dial(network, address, timeout)
	})
}

// feedContextClient is an HTTP client dialling with dial, directly when nil.
func feedContextClient(dial contextDial) *http.Client {
	transport := &http.Transport{
		TLSHandshakeTimeout: feedTimeout,
		MaxIdleConns:        4,
		IdleConnTimeout:     2 * feedInterval,
	}
	if dial != nil {
		transport.DialContext = dial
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
		errs = append(errs, fmt.Sprintf("%s: %v", r.name,
			withoutAddresses(err)))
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

// withoutAddresses is err's text without the addresses a network error names:
// read around Tor, the local one is this node's own, or the proxy's, which
// Status, the log and getdebuginfo would otherwise show to anyone allowed to
// read them.
func withoutAddresses(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Op + ": " + withoutAddresses(op.Err)
	}

	return err.Error()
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
