// Package offerserve answers invoice requests for this node's offers: it
// checks a request against the offer it names, creates a Lightning invoice
// with blinded payment paths, wraps it as a signed BOLT 12 invoice and sends
// it back over the requester's reply path. This is the path a mining pool's
// payout takes.
package offerserve

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/lightninglabs/neutrino/cache/lru"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/offers"
	"github.com/lightningnetwork/lnd/onionmsg"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/lightningnetwork/lnd/zpay32"
	"golang.org/x/time/rate"
)

const (
	// DefaultInvoiceExpiry is how long an invoice issued for an offer is
	// payable.
	DefaultInvoiceExpiry = time.Hour

	// DefaultRequestsPerSecond and DefaultRequestBurst bound how many
	// requests the node answers, over all peers; DefaultPeerRequestsPerSecond
	// and DefaultPeerRequestBurst bound one peer. Each answered request
	// creates an invoice in the registry, so these are kept low.
	DefaultRequestsPerSecond     = 5
	DefaultRequestBurst          = 20
	DefaultPeerRequestsPerSecond = 1
	DefaultPeerRequestBurst      = 5

	// DefaultOfferRequestsPerSecond and DefaultOfferRequestBurst bound the
	// invoices made for one offer, so a flood naming one offer leaves the
	// node's budget to the others.
	DefaultOfferRequestsPerSecond = 1
	DefaultOfferRequestBurst      = 10

	// DefaultMaxPayableInvoices bounds the invoices issued for offers that
	// are still payable, over all offers. Each is an invoice in the
	// registry, and requests cost the requester nothing, so this is what
	// keeps a patient flood from growing the database without end.
	DefaultMaxPayableInvoices = 2000

	// errorsPerSecond and errorBurst bound the invoice_errors sent, over
	// all peers. Each goes out along a path the requester chose, so
	// without a bound of their own, requests arriving through many peers
	// would have this node send as many messages as it receives.
	errorsPerSecond = 2
	errorBurst      = 10

	// offerLimiters is how many offers' limiters are remembered.
	offerLimiters = 1000

	// noticeInterval is how often a peer is told that it is being rate
	// limited. Much slower than the limit itself: the point is to convert
	// a silent timeout into a fast failure, not to narrate every drop.
	noticeInterval = 10 * time.Second

	// peerLimiters is how many peers' limiters are remembered.
	peerLimiters = 1000

	// DefaultInvoiceRetention is how long an issued invoice's record is
	// kept after it can no longer be paid, unless it was settled.
	DefaultInvoiceRetention = 7 * 24 * time.Hour

	// pruneInterval is how often unpaid, expired records are pruned.
	pruneInterval = time.Hour

	// recentRequests is how many recent requests are remembered so a
	// repeated request gets its invoice again instead of a new one.
	recentRequests = 1000

	// invoiceSignatureTag is the BOLT 12 tag for an invoice signature.
	invoiceSignatureTag = "lightninginvoicesignature"
)

var (
	// ErrAmountRequired is sent back when neither the offer nor the
	// request says how much to invoice.
	ErrAmountRequired = errors.New("amount required")

	// ErrNoReplyPath is logged when a request carries no reply path, so
	// nothing can be sent back.
	ErrNoReplyPath = errors.New("request carries no reply path")

	// errRateLimited is returned by answer when a valid request is
	// dropped by a limit that is not the peer's own.
	errRateLimited = errors.New("rate limited")
)

// Messenger is what the server needs from the onion-message layer.
type Messenger interface {
	// OnInvoiceRequest registers the handler for delivered requests.
	OnInvoiceRequest(onionmsg.Handler)

	// Send sends a payload to a destination.
	Send(ctx context.Context, dest onionmsg.Destination,
		payload []*lnwire.FinalHopTLV, replyPath *lnwire.BlindedPath,
		opts ...onionmsg.SendOption) error
}

// Signer signs with a key the node holds, possibly on a remote signer.
type Signer interface {
	SignMessageSchnorr(keyLoc keychain.KeyLocator, msg []byte,
		doubleHash bool, taprootTweak []byte,
		tag []byte) (*schnorr.Signature, error)
}

// CreatedInvoice is the Lightning invoice created for a request.
type CreatedInvoice struct {
	// PaymentHash is the invoice's payment hash.
	PaymentHash [32]byte

	// Paths are the blinded payment paths to this node.
	Paths []*zpay32.BlindedPaymentPath

	// CreatedAt is when the invoice was created.
	CreatedAt time.Time

	// Expiry is how long after CreatedAt the invoice is payable.
	Expiry time.Duration

	// Features are the invoice's features.
	Features *lnwire.FeatureVector
}

// Config holds what the server needs.
type Config struct {
	// Manager holds the offers.
	Manager *offers.Manager

	// Invoices records the invoices issued.
	Invoices *offers.InvoiceStore

	// Messenger delivers requests and sends invoices.
	Messenger Messenger

	// ChainHash is the chain requests must name.
	ChainHash [32]byte

	// NodeKey is the key published as invoice_node_id, which must be the
	// offer's issuer key, and its locator for signing.
	NodeKey keychain.KeyDescriptor

	// Signer signs invoices with NodeKey.
	Signer Signer

	// BlindedSigner signs the invoices of an offer that names no issuer
	// id, as this node's blinded node id on the path the request came
	// over. Nil where the node key is on a remote signer: such requests
	// are then refused.
	BlindedSigner BlindedSigner

	// AddInvoice creates a Lightning invoice with blinded payment paths
	// for the amount, payable for expiry.
	//
	// via, when set, is the peer the request came through, for an offer
	// that leaves the node id out: the invoice's payment paths then start
	// at that peer, which the payer knows already, and reach this node in
	// one real hop, with their values rounded so they don't show which
	// channel; nothing else is tried, as any other start would tell the
	// payer another of this node's neighbours, or this node itself.
	AddInvoice func(ctx context.Context, amountMsat uint64,
		description string, expiry time.Duration,
		via *btcec.PublicKey) (*CreatedInvoice, error)

	// InvoiceSettled reports whether the registry's invoice with the
	// payment hash was settled, for pruning records of invoices that
	// were not. Optional: without it nothing is pruned.
	InvoiceSettled func(ctx context.Context, hash [32]byte) (bool, error)

	// DeleteCanceledInvoice deletes the registry's invoice with the
	// payment hash if it was cancelled, as it is once it expires unpaid,
	// when its record is pruned. Optional: without it the registry keeps
	// those invoices.
	DeleteCanceledInvoice func(ctx context.Context, hash [32]byte) error

	// CancelInvoice cancels the registry's invoice with the payment hash.
	// It is used, with DeleteCanceledInvoice, to remove an invoice made
	// for a request that then failed before the invoice was sent and
	// recorded. Optional: without it such an invoice expires unpaid and
	// stays in the registry.
	CancelInvoice func(ctx context.Context, hash [32]byte) error

	// Clock is the source of time.
	Clock clock.Clock

	// InvoiceExpiry is how long issued invoices are payable; zero means
	// DefaultInvoiceExpiry.
	InvoiceExpiry time.Duration

	// RequestsPerSecond and RequestBurst bound how many requests are
	// answered over all peers; PeerRequestsPerSecond and PeerRequestBurst
	// bound one peer. Zero means the defaults.
	RequestsPerSecond     float64
	RequestBurst          int
	PeerRequestsPerSecond float64
	PeerRequestBurst      int

	// OfferRequestsPerSecond and OfferRequestBurst bound the invoices made
	// for one offer. Zero means the defaults.
	OfferRequestsPerSecond float64
	OfferRequestBurst      int

	// MaxPayableInvoices bounds the issued invoices still payable; zero
	// means DefaultMaxPayableInvoices.
	MaxPayableInvoices int

	// InvoiceRetention is how long the record of an invoice that was not
	// settled is kept after it expired; zero means the default.
	InvoiceRetention time.Duration
}

// Server answers invoice requests for this node's offers.
type Server struct {
	cfg     Config
	limiter *rate.Limiter

	// errLimiter bounds the invoice_errors sent, over all peers.
	errLimiter *rate.Limiter

	// peers holds a limiter per peer that has sent requests.
	peers *lru.Cache[[33]byte, *peerLimiter]

	// paths holds the limiters for requests that came over one of our
	// blinded paths, by the hash of the path id, in place of the
	// sending peer's: those requests all come from the path's
	// introduction node, and traffic from that peer that didn't come over
	// the path must not use up their budget, or a prober could tell from
	// the path's requests being refused that it had reached the issuer.
	// Only our own path ids make entries, so traffic from elsewhere
	// can't push these out either.
	paths *lru.Cache[[32]byte, *peerLimiter]

	// hidden holds, for each offer that leaves the node id out, the
	// limits and cache its requests use in place of the node's shared
	// ones, so that nothing done through other offers, or through any
	// other way into the node, shows in how its requests are answered.
	// Guarded by payableMu.
	hidden map[offers.OfferID]*hiddenPool

	// offers holds a limiter per offer that has been asked for invoices.
	offers *lru.Cache[offers.OfferID, *offerLimiter]

	// payableMu guards payable, when each issued invoice that may still be
	// payable expires, and the choice of an offer's limiter, so that
	// requests handled at once cannot together pass a bound or a limit.
	payableMu sync.Mutex
	payable   []time.Time

	// recent maps the hash of a request's bytes to the invoice sent for
	// it, so a repeated request gets the same invoice back.
	recent *lru.Cache[[32]byte, *recentInvoice]

	started sync.Once
	quit    chan struct{}
	wg      sync.WaitGroup
}

// peerLimiter is one peer's rate limiter, and a much tighter one governing
// how often we are willing to tell that peer it has been limited.
type peerLimiter struct {
	limiter *rate.Limiter

	// notices bounds the invoice_errors sent to this peer about its own
	// rate limiting. Telling a requester why it got nothing is worth an
	// onion message; telling a flooder, once per request, would make the
	// limiter into an amplifier for exactly the traffic it exists to
	// shed. So the first one over the limit is answered and the rest are
	// dropped as before.
	notices *rate.Limiter

	// errs, for a path's limiter, bounds the invoice_errors sent for
	// requests over that path, in place of the node's shared bound.
	errs *rate.Limiter
}

// Size implements lru.CacheableValue.
func (p *peerLimiter) Size() (uint64, error) { return 1, nil }

// hiddenPool is what an offer without the node id has to itself: its rate
// limit, its invoices still payable, and its recent answers.
type hiddenPool struct {
	limiter *rate.Limiter
	payable []time.Time
	recent  *lru.Cache[[32]byte, *recentInvoice]
}

// hiddenRecent is how many recent requests are remembered for each offer
// without the node id.
const hiddenRecent = 200

// offerLimiter is one offer's rate limiter.
type offerLimiter struct {
	limiter *rate.Limiter
}

// Size implements lru.CacheableValue.
func (o *offerLimiter) Size() (uint64, error) { return 1, nil }

// recentInvoice is an invoice sent for a request, kept until it expires.
type recentInvoice struct {
	encoded []byte
	expiry  time.Time
}

// Size implements lru.CacheableValue.
func (r *recentInvoice) Size() (uint64, error) { return 1, nil }

// New returns a server.
func New(cfg Config) (*Server, error) {
	switch {
	case cfg.Manager == nil, cfg.Invoices == nil, cfg.Messenger == nil,
		cfg.Signer == nil, cfg.AddInvoice == nil:

		return nil, errors.New("offerserve: manager, invoice store, " +
			"messenger, signer and add-invoice hook required")
	case cfg.NodeKey.PubKey == nil:
		return nil, errors.New("offerserve: node key required")
	case cfg.ChainHash == [32]byte{}:
		return nil, errors.New("offerserve: chain hash required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.NewDefaultClock()
	}
	if cfg.InvoiceExpiry <= 0 {
		cfg.InvoiceExpiry = DefaultInvoiceExpiry
	}
	if cfg.RequestsPerSecond <= 0 {
		cfg.RequestsPerSecond = DefaultRequestsPerSecond
	}
	if cfg.RequestBurst <= 0 {
		cfg.RequestBurst = DefaultRequestBurst
	}
	if cfg.PeerRequestsPerSecond <= 0 {
		cfg.PeerRequestsPerSecond = DefaultPeerRequestsPerSecond
	}
	if cfg.PeerRequestBurst <= 0 {
		cfg.PeerRequestBurst = DefaultPeerRequestBurst
	}
	if cfg.OfferRequestsPerSecond <= 0 {
		cfg.OfferRequestsPerSecond = DefaultOfferRequestsPerSecond
	}
	if cfg.OfferRequestBurst <= 0 {
		cfg.OfferRequestBurst = DefaultOfferRequestBurst
	}
	if cfg.MaxPayableInvoices <= 0 {
		cfg.MaxPayableInvoices = DefaultMaxPayableInvoices
	}
	if cfg.InvoiceRetention <= 0 {
		cfg.InvoiceRetention = DefaultInvoiceRetention
	}

	return &Server{
		cfg: cfg,
		limiter: rate.NewLimiter(
			rate.Limit(cfg.RequestsPerSecond), cfg.RequestBurst,
		),
		errLimiter: rate.NewLimiter(errorsPerSecond, errorBurst),
		peers:      lru.NewCache[[33]byte, *peerLimiter](peerLimiters),
		paths:      lru.NewCache[[32]byte, *peerLimiter](peerLimiters),
		hidden:     make(map[offers.OfferID]*hiddenPool),
		offers: lru.NewCache[offers.OfferID, *offerLimiter](
			offerLimiters,
		),
		recent: lru.NewCache[[32]byte, *recentInvoice](recentRequests),
		quit:   make(chan struct{}),
	}, nil
}

// Start registers the server with the messenger and starts pruning.
func (s *Server) Start() error {
	s.started.Do(func() {
		s.loadPayable()
		s.cfg.Messenger.OnInvoiceRequest(s.Handle)
		if s.cfg.InvoiceSettled != nil {
			s.wg.Add(1)
			go s.pruneLoop()
		}
	})

	return nil
}

// Stop stops pruning; handlers stop with the messenger.
func (s *Server) Stop() error {
	select {
	case <-s.quit:
	default:
		close(s.quit)
	}
	s.wg.Wait()

	return nil
}

// noticeRateLimited reports whether this peer should be told, this time, that
// its request was dropped for rate limiting.
func (s *Server) noticeRateLimited(msg *request) bool {
	l := s.limiterFor(msg)
	if l.notices == nil {
		return false
	}

	return l.notices.Allow()
}

// allowPeer applies the per-peer limit: the sending peer's, or for a
// request that came over one of our blinded paths, that path's.
func (s *Server) allowPeer(msg *request) bool {
	return s.limiterFor(msg).limiter.Allow()
}

// limiterFor returns the limiter a request is held to, made if need be: its
// path's, when it came over one of ours, otherwise its peer's.
func (s *Server) limiterFor(msg *request) *peerLimiter {
	fresh := func() *peerLimiter {
		return &peerLimiter{
			limiter: rate.NewLimiter(
				rate.Limit(s.cfg.PeerRequestsPerSecond),
				s.cfg.PeerRequestBurst,
			),
			notices: rate.NewLimiter(
				rate.Every(noticeInterval), 1,
			),
		}
	}
	if msg.overPath {
		key := sha256.Sum256(msg.PathID)
		l, err := s.paths.Get(key)
		if err != nil {
			l = fresh()
			l.errs = rate.NewLimiter(errorsPerSecond, errorBurst)
			_, _ = s.paths.Put(key, l)
		}

		return l
	}
	l, err := s.peers.Get(msg.Peer)
	if err != nil {
		l = fresh()
		_, _ = s.peers.Put(msg.Peer, l)
	}

	return l
}

// hiddenPoolFor returns an offer without the node id's own pool, made if
// need be. The caller holds payableMu.
func (s *Server) hiddenPoolFor(id offers.OfferID) *hiddenPool {
	p, ok := s.hidden[id]
	if !ok {
		p = &hiddenPool{
			limiter: rate.NewLimiter(
				rate.Limit(s.cfg.OfferRequestsPerSecond),
				s.cfg.OfferRequestBurst,
			),
			recent: lru.NewCache[[32]byte, *recentInvoice](
				hiddenRecent,
			),
		}
		s.hidden[id] = p
	}

	return p
}

// recentFor returns the cache of recent answers a request's offer uses.
func (s *Server) recentFor(id offers.OfferID,
	hidden bool) *lru.Cache[[32]byte, *recentInvoice] {

	if !hidden {
		return s.recent
	}
	s.payableMu.Lock()
	defer s.payableMu.Unlock()

	return s.hiddenPoolFor(id).recent
}

// issuedHidden reports whether an issued invoice is for an offer without
// the node id, from the invoice itself, which repeats the offer's fields.
func issuedHidden(inv *offers.IssuedInvoice) bool {
	_, data, err := bolt12.Decode(inv.Bolt12)
	if err != nil {
		return false
	}
	decoded, err := bolt12.DecodeInvoice(data)
	if err != nil {
		return false
	}

	return !decoded.OfferIssuerID.IsSome()
}

// reserveHidden is reserve for an offer without the node id. The caller
// holds payableMu.
func (s *Server) reserveHidden(id offers.OfferID, now time.Time) (func(),
	error) {

	p := s.hiddenPoolFor(id)
	keep := p.payable[:0]
	for _, expiry := range p.payable {
		if expiry.After(now) {
			keep = append(keep, expiry)
		}
	}
	p.payable = keep
	if len(p.payable) >= s.cfg.MaxPayableInvoices {
		return nil, fmt.Errorf("%w: %d invoices still payable for "+
			"offer %v", errRateLimited, s.cfg.MaxPayableInvoices, id)
	}
	if !p.limiter.Allow() {
		return nil, fmt.Errorf("%w: offer %v", errRateLimited, id)
	}
	expiry := now.Add(s.cfg.InvoiceExpiry)
	p.payable = append(p.payable, expiry)

	return func() {
		s.payableMu.Lock()
		defer s.payableMu.Unlock()

		for i, e := range p.payable {
			if e.Equal(expiry) {
				p.payable = append(p.payable[:i], p.payable[i+1:]...)

				return
			}
		}
	}, nil
}

// loadPayable counts the issued invoices that may still be payable, so the
// bound holds across a restart.
func (s *Server) loadPayable() {
	issued, err := s.cfg.Invoices.List()
	if err != nil {
		log.Errorf("Listing issued invoices: %v", err)

		return
	}
	now := s.cfg.Clock.Now()

	s.payableMu.Lock()
	defer s.payableMu.Unlock()
	for _, inv := range issued {
		expiry := inv.CreatedAt.Add(s.cfg.InvoiceExpiry)
		if !expiry.After(now) {
			continue
		}
		if issuedHidden(inv) {
			p := s.hiddenPoolFor(inv.OfferID)
			p.payable = append(p.payable, expiry)

			continue
		}
		s.payable = append(s.payable, expiry)
	}
}

// reserve applies the limits on making an invoice for an offer, once the
// request has been found valid: the bound on payable invoices, the offer's
// own limit, and the node's. It is checked in that order so that a request
// refused by one does not use up the next. A request let through holds its
// place in the bound at once, so requests handled at the same time cannot
// together pass it; the returned function gives the place back if no invoice
// is made.
//
// An offer without the node id is held to limits of its own instead: its
// own bound on payable invoices and its own rate, with nothing shared with
// the node's other offers, so no use of those can be seen in its answers.
func (s *Server) reserve(id offers.OfferID, hidden bool) (func(), error) {
	now := s.cfg.Clock.Now()

	s.payableMu.Lock()
	defer s.payableMu.Unlock()

	if hidden {
		return s.reserveHidden(id, now)
	}

	keep := s.payable[:0]
	for _, expiry := range s.payable {
		if expiry.After(now) {
			keep = append(keep, expiry)
		}
	}
	s.payable = keep
	if len(s.payable) >= s.cfg.MaxPayableInvoices {
		return nil, fmt.Errorf("%w: %d invoices still payable",
			errRateLimited, s.cfg.MaxPayableInvoices)
	}

	l, err := s.offers.Get(id)
	if err != nil {
		l = &offerLimiter{
			limiter: rate.NewLimiter(
				rate.Limit(s.cfg.OfferRequestsPerSecond),
				s.cfg.OfferRequestBurst,
			),
		}
		_, _ = s.offers.Put(id, l)
	}
	if !l.limiter.Allow() {
		return nil, fmt.Errorf("%w: offer %v", errRateLimited, id)
	}
	if !s.limiter.Allow() {
		return nil, fmt.Errorf("%w: all offers", errRateLimited)
	}

	// Until the invoice it is for expires, which is InvoiceExpiry after
	// it is made, a moment from now.
	expiry := now.Add(s.cfg.InvoiceExpiry)
	s.payable = append(s.payable, expiry)

	return func() {
		s.payableMu.Lock()
		defer s.payableMu.Unlock()

		for i, e := range s.payable {
			if e.Equal(expiry) {
				s.payable = append(s.payable[:i], s.payable[i+1:]...)

				return
			}
		}
	}, nil
}

// pruneLoop drops the records of invoices that expired unpaid, once they
// are past the retention.
func (s *Server) pruneLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.Prune(context.Background())
		case <-s.quit:
			return
		}
	}
}

// Prune drops the records of invoices that expired unpaid and are past the
// retention. Exported for tests.
func (s *Server) Prune(ctx context.Context) {
	if s.cfg.InvoiceSettled == nil {
		return
	}
	issued, err := s.cfg.Invoices.List()
	if err != nil {
		log.Errorf("Listing issued invoices to prune: %v", err)

		return
	}
	cutoff := s.cfg.Clock.Now().Add(
		-s.cfg.InvoiceExpiry - s.cfg.InvoiceRetention,
	)
	for _, inv := range issued {
		if !inv.CreatedAt.Before(cutoff) {
			continue
		}
		settled, err := s.cfg.InvoiceSettled(ctx, inv.PaymentHash)
		if err != nil || settled {
			continue
		}
		if s.cfg.DeleteCanceledInvoice != nil {
			err := s.cfg.DeleteCanceledInvoice(ctx, inv.PaymentHash)
			if err != nil {
				log.Errorf("Deleting expired invoice %x: %v",
					inv.PaymentHash, err)

				continue
			}
		}
		if err := s.cfg.Invoices.Delete(inv.PaymentHash); err != nil {
			log.Errorf("Pruning issued invoice %x: %v",
				inv.PaymentHash, err)
		}
	}
}

// Handle answers one delivered invoice request. It is the messenger's
// handler, exported for tests.
func (s *Server) Handle(ctx context.Context, in *onionmsg.Inbound) {
	if in.InvoiceRequest == nil {
		return
	}
	// Whether it came over one of our offers' paths, checked rather than
	// taken from the path id, which anyone can put in a path to us.
	msg := &request{
		Inbound:  in,
		overPath: s.cfg.Manager.OverOfferPath(in.InvoiceRequest, in.PathID),
	}
	// Nothing can be sent back without a reply path, so nothing is
	// done: no invoice is made for a request that cannot be answered.
	if msg.ReplyPath == nil {
		log.Debugf("Ignoring invoice request from peer %x: %v",
			msg.Peer, ErrNoReplyPath)

		return
	}
	// The peer's own limit comes first and costs nothing to check. The
	// limits shared with others are applied in answer, once the request
	// is known to be valid and to need a new invoice, so that neither
	// garbage nor a repeated request can use them up.
	if !s.allowPeer(msg) {
		s.rateLimited(ctx, msg, errRateLimited)

		return
	}

	encoded, err := s.answer(ctx, msg.Inbound)
	if errors.Is(err, errRateLimited) {
		s.rateLimited(ctx, msg, err)

		return
	}
	if err != nil {
		var reject *rejection
		if errors.As(err, &reject) {
			log.Infof("Refusing invoice request from peer %x: %v",
				msg.Peer, reject.cause)
			s.sendError(ctx, msg, reject.message)

			return
		}
		log.Warnf("Ignoring invoice request from peer %x: %v",
			msg.Peer, err)

		return
	}
	// The request matched its offer, so whether the offer names the
	// node is known: only then may the invoice take another way when the
	// peer it came from can't carry it.
	named := msg.InvoiceRequest.OfferIssuerID.IsSome()
	err = s.reply(ctx, msg, onionmsg.TypeInvoice, encoded, named)
	if err != nil {
		log.Warnf("Sending invoice for request from peer %x: %v",
			msg.Peer, err)
	}
}

// removeInvoice cancels and deletes a registry invoice that was never
// handed out.
func (s *Server) removeInvoice(ctx context.Context, hash [32]byte) {
	if s.cfg.CancelInvoice == nil {
		return
	}
	if err := s.cfg.CancelInvoice(ctx, hash); err != nil {
		log.Warnf("Cancelling unsent invoice %x: %v", hash, err)

		return
	}
	if s.cfg.DeleteCanceledInvoice == nil {
		return
	}
	if err := s.cfg.DeleteCanceledInvoice(ctx, hash); err != nil {
		log.Warnf("Deleting unsent invoice %x: %v", hash, err)
	}
}

// reply sends a payload back over the request's reply path. A request that
// came over one of our blinded paths is answered through the peer it came
// from, the path's introduction node, which the requester already knows:
// routed the usual way, the reply could go straight to a reply path that
// starts at a node connected to us, telling its owner which node answered
// an offer that hides the node id. Only with mayReroute, for an invoice of
// an offer that names the node, is the usual way tried when that fails.
// Errors are never rerouted: before the offer is matched, the request's
// own claim that the offer names the node can't be trusted.
func (s *Server) reply(ctx context.Context, msg *request,
	typ tlv.Type, encoded []byte, mayReroute bool) error {

	dest := onionmsg.Destination{Path: msg.ReplyPath}
	payload := []*lnwire.FinalHopTLV{{TLVType: typ, Value: encoded}}
	if !msg.overPath {
		return s.cfg.Messenger.Send(ctx, dest, payload, nil)
	}
	peer, err := btcec.ParsePubKey(msg.Peer[:])
	if err != nil {
		return fmt.Errorf("peer key: %w", err)
	}
	err = s.cfg.Messenger.Send(
		ctx, dest, payload, nil, onionmsg.FirstHop(peer),
	)
	if err != nil && mayReroute {
		log.Debugf("Reply through peer %x failed (%v); routing it "+
			"the usual way", msg.Peer, err)

		return s.cfg.Messenger.Send(ctx, dest, payload, nil)
	}

	return err
}

// rateLimited drops a request over a limit.
func (s *Server) rateLimited(ctx context.Context, msg *request,
	cause error) {

	log.Warnf("Dropping invoice request from peer %x: %v", msg.Peer,
		cause)

	// Say so, occasionally. A requester that gets nothing back cannot
	// tell being rate limited from the issuer being gone, the message
	// being lost, or its own reply path being broken, so it waits out its
	// whole timeout for something decided here in microseconds. One
	// invoice_error turns that into an immediate, legible failure. The
	// notice limiter keeps this from answering a flood.
	if s.noticeRateLimited(msg) {
		s.sendError(ctx, msg, "rate limited: too many invoice "+
			"requests, try again shortly")
	}
}

// request is a delivered invoice request, with whether it came over one of
// the blinded paths of the offer it is for.
type request struct {
	*onionmsg.Inbound

	// overPath says the path id is the offer's path secret: the request
	// came over one of that offer's paths. Its replies then leave
	// through the peer it came from, and it is held to that path's
	// limits rather than the peer's.
	overPath bool
}

// rejection is a failure the requester is told about, in words that give
// nothing away, with the real cause for the log.
type rejection struct {
	message string
	cause   error
}

func (r *rejection) Error() string { return r.cause.Error() }

func (r *rejection) Unwrap() error { return r.cause }

func reject(message string, cause error) error {
	return &rejection{message: message, cause: cause}
}

// answer produces the encoded invoice for a request, or an error: a
// rejection to reply to, or anything else to ignore.
func (s *Server) answer(ctx context.Context,
	msg *onionmsg.Inbound) ([]byte, error) {

	ir := msg.InvoiceRequest
	raw := msg.Records[uint64(onionmsg.TypeInvoiceRequest)]
	h := sha256.New()
	h.Write(raw)
	if msg.PathKey != nil {
		h.Write(msg.PathKey.SerializeCompressed())
	}
	var key [32]byte
	copy(key[:], h.Sum(nil))

	// The reader checks for our chain, including the signature.
	err := bolt12.ValidateInvoiceRequestRead(
		ir, s.cfg.ChainHash, bolt12.Blake2bFeatures,
	)
	if err != nil {
		if errors.Is(err, bolt12.ErrUnsupportedChain) {
			return nil, reject("wrong chain", err)
		}

		return nil, reject("invalid invoice request", err)
	}

	// A payer which has not upgraded cannot settle an invoice for this
	// node, so it is told rather than sent one.
	if err := bolt12.CheckBlake2b(
		ir.InvreqFeatures, "invoice request",
	); err != nil {
		return nil, reject("invalid invoice request", err)
	}

	// The offer it is for, and whether it came the right way. Before the
	// cache: a request that didn't come over the offer's paths must get
	// no answer at all, or replaying a request's bytes to other nodes
	// would show which one issued an offer that hides its node id.
	record, _, err := s.cfg.Manager.OfferForRequest(ir, msg.PathID)
	switch {
	case err == nil:
	case errors.Is(err, offers.ErrNotOurOffer),
		errors.Is(err, offers.ErrWrongPath):

		// The spec says to ignore these.
		return nil, err

	case errors.Is(err, offers.ErrOfferDisabled),
		errors.Is(err, offers.ErrOfferExpired):

		return nil, reject("offer is no longer available", err)

	default:
		return nil, reject("offer is not available", err)
	}

	// The request matched the offer, so it says truly whether the offer
	// names the node.
	hidden := !ir.OfferIssuerID.IsSome()

	// The same request again, over the same path, gets the same invoice
	// while it lasts. The path is part of the key: for an offer without
	// the node id the invoice is signed as the node's blinded id on that
	// path, so another path needs its own.
	recent := s.recentFor(record.ID, hidden)
	if cached, err := recent.Get(key); err == nil &&
		s.cfg.Clock.Now().Before(cached.expiry) {

		return cached.encoded, nil
	}

	// An offer without the node id needs the blinded signer; refused
	// before any invoice is made for it.
	if hidden && s.cfg.BlindedSigner == nil {
		return nil, reject("cannot issue an invoice right now",
			ErrNoBlindedSigner)
	}

	amount, err := invoiceAmount(ir)
	if err != nil {
		return nil, reject(err.Error(), err)
	}
	quantity := uint64(ir.InvreqQuantity.ValOpt().UnwrapOr(0))

	release, err := s.reserve(record.ID, hidden)
	if err != nil {
		return nil, err
	}
	var via *btcec.PublicKey
	if hidden {
		via, err = btcec.ParsePubKey(msg.Peer[:])
		if err != nil {
			release()

			return nil, fmt.Errorf("peer key: %w", err)
		}
	}
	created, err := s.cfg.AddInvoice(
		ctx, amount, record.Description, s.cfg.InvoiceExpiry, via,
	)
	if err != nil {
		release()

		return nil, reject("cannot issue an invoice right now",
			fmt.Errorf("add invoice: %w", err))
	}
	// A failure from here on leaves an invoice no one was given: its slot
	// is freed and the registry's invoice removed.
	abandon := func(cause error) error {
		release()
		s.removeInvoice(ctx, created.PaymentHash)

		return reject("cannot issue an invoice right now", cause)
	}
	inv, err := s.buildInvoice(ir, created, msg.PathKey)
	if err != nil {
		return nil, abandon(fmt.Errorf("build invoice: %w", err))
	}
	encoded, err := inv.Encode()
	if err != nil {
		return nil, abandon(fmt.Errorf("encode invoice: %w", err))
	}
	str, err := bolt12.Encode(offers.InvoiceHRP, encoded)
	if err != nil {
		return nil, abandon(fmt.Errorf("bech32 encode: %w", err))
	}

	var payer *btcec.PublicKey
	ir.InvreqPayerID.WhenSome(
		func(r tlv.RecordT[tlv.TlvType88, *btcec.PublicKey]) {
			payer = r.Val
		},
	)
	err = s.cfg.Invoices.Put(&offers.IssuedInvoice{
		PaymentHash: created.PaymentHash,
		OfferID:     record.ID,
		PayerID:     payer,
		AmountMsat:  amount,
		Quantity:    quantity,
		CreatedAt:   created.CreatedAt.Truncate(time.Second).UTC(),
		Bolt12:      str,
	})
	if err != nil {
		log.Errorf("Recording invoice %x for offer %v: %v",
			created.PaymentHash, record.ID, err)
	}
	if err := s.cfg.Manager.CountInvoice(record.ID); err != nil {
		log.Errorf("Counting invoice for offer %v: %v", record.ID, err)
	}
	_, _ = recent.Put(key, &recentInvoice{
		encoded: encoded,
		expiry:  created.CreatedAt.Add(created.Expiry),
	})

	log.Infof("Issued invoice %x for %d msat on offer %v (%q) to payer %x",
		created.PaymentHash, amount, record.ID, record.Description,
		pubKeyBytes(payer))

	return encoded, nil
}

// invoiceAmount is what the request asks to be invoiced: its own amount,
// else the offer's amount times the quantity.
func invoiceAmount(ir *bolt12.InvoiceRequest) (uint64, error) {
	if amount := uint64(ir.InvreqAmount.ValOpt().UnwrapOr(0)); amount != 0 {
		return amount, nil
	}
	offerAmount := uint64(ir.OfferAmount.ValOpt().UnwrapOr(0))
	if offerAmount == 0 {
		return 0, ErrAmountRequired
	}
	quantity := uint64(ir.InvreqQuantity.ValOpt().UnwrapOr(1))
	if quantity == 0 {
		quantity = 1
	}
	if offerAmount > (1<<63)/quantity {
		return 0, errors.New("amount overflows")
	}

	return offerAmount * quantity, nil
}

// buildInvoice makes the signed BOLT 12 invoice for a request from the
// Lightning invoice created for it.
func (s *Server) buildInvoice(ir *bolt12.InvoiceRequest,
	created *CreatedInvoice,
	pathKey *btcec.PublicKey) (*bolt12.Invoice, error) {

	if len(created.Paths) == 0 {
		return nil, errors.New("invoice has no blinded payment paths")
	}
	amount, err := invoiceAmount(ir)
	if err != nil {
		return nil, err
	}

	inv := bolt12.NewInvoiceFromRequest(ir)
	var (
		paths lnwire.BlindedPaths
		infos bolt12.BlindedPayInfos
	)
	for _, p := range created.Paths {
		path, info, err := convertPaymentPath(p)
		if err != nil {
			return nil, err
		}
		paths.Paths = append(paths.Paths, *path)
		infos.Infos = append(infos.Infos, *info)
	}
	inv.InvoicePaths = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType160](paths),
	)
	inv.InvoiceBlindedPay = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType162](infos),
	)
	inv.InvoiceCreatedAt = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType164](
			bolt12.TUint64(created.CreatedAt.Unix()),
		),
	)
	inv.InvoiceRelativeExp = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType166](
			bolt12.TUint32(created.Expiry / time.Second),
		),
	)
	inv.InvoicePaymentHash = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType168](created.PaymentHash),
	)
	inv.InvoiceAmount = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType170](bolt12.TUint64(amount)),
	)
	// option_blake2b always, so a payer which has not upgraded refuses the
	// invoice on the unknown even bit rather than attempting a payment it
	// could not settle. option_basic_mpp only when the invoice allows it.
	invFeatures := bolt12.Blake2bVector()
	if created.Features != nil &&
		created.Features.HasFeature(lnwire.MPPOptional) {

		invFeatures = bolt12.Blake2bVector(lnwire.MPPOptional)
	}
	inv.InvoiceFeatures = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType174](*invFeatures),
	)
	// BOLT 12: invoice_node_id is offer_issuer_id, or, for an offer that
	// names none, the final blinded_node_id of the path the request came
	// over, which is this node blinded by that path's factor here.
	hidden := !ir.OfferIssuerID.IsSome()
	nodeID := s.cfg.NodeKey.PubKey
	if hidden {
		if s.cfg.BlindedSigner == nil {
			return nil, ErrNoBlindedSigner
		}
		var err error
		nodeID, err = s.cfg.BlindedSigner.BlindedNodeID(pathKey)
		if err != nil {
			return nil, fmt.Errorf("blinded node id: %w", err)
		}
	}
	inv.InvoiceNodeID = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType176](nodeID),
	)

	root, err := bolt12.MerkleRoot(inv.AllRecords())
	if err != nil {
		return nil, fmt.Errorf("invoice merkle root: %w", err)
	}
	var sig *schnorr.Signature
	if hidden {
		sig, err = s.cfg.BlindedSigner.SignBlinded(
			pathKey, root[:], []byte(invoiceSignatureTag),
		)
	} else {
		sig, err = s.cfg.Signer.SignMessageSchnorr(
			s.cfg.NodeKey.KeyLocator, root[:], false, nil,
			[]byte(invoiceSignatureTag),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}
	var sigBytes [64]byte
	copy(sigBytes[:], sig.Serialize())
	inv.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240](sigBytes),
	)

	// The checks a payer will make, before anything leaves.
	if err := bolt12.VerifyInvoice(inv); err != nil {
		return nil, fmt.Errorf("invoice signature: %w", err)
	}
	if err := bolt12.ValidateInvoiceWriteOnChain(
		inv, s.cfg.ChainHash,
	); err != nil {
		return nil, fmt.Errorf("invoice does not validate: %w", err)
	}
	if err := bolt12.ValidateInvoiceAgainstRequest(inv, ir); err != nil {
		return nil, fmt.Errorf("invoice does not answer the request: "+
			"%w", err)
	}

	return inv, nil
}

// convertPaymentPath turns a blinded payment path as the invoice registry
// builds it into the BOLT 12 pair of a blinded path and its payment info.
func convertPaymentPath(p *zpay32.BlindedPaymentPath) (*lnwire.BlindedPath,
	*bolt12.BlindedPayInfo, error) {

	if len(p.Hops) == 0 || p.FirstEphemeralBlindingPoint == nil {
		return nil, nil, errors.New("blinded payment path without hops")
	}
	// The first hop's blinded node id is the introduction node's real
	// id.
	intro, err := lnwire.NewPubkeyIntro(p.Hops[0].BlindedNodePub)
	if err != nil {
		return nil, nil, err
	}
	path := &lnwire.BlindedPath{
		IntroductionNode: intro,
		BlindingPoint:    p.FirstEphemeralBlindingPoint,
	}
	for _, h := range p.Hops {
		path.Hops = append(path.Hops, lnwire.BlindedHop{
			BlindedNodeID: h.BlindedNodePub,
			EncryptedData: h.CipherText,
		})
	}
	info := &bolt12.BlindedPayInfo{
		FeeBaseMsat:               p.FeeBaseMsat,
		FeeProportionalMillionths: p.FeeRate,
		CltvExpiryDelta:           p.CltvExpiryDelta,
		HtlcMinimumMsat:           p.HTLCMinMsat,
		HtlcMaximumMsat:           p.HTLCMaxMsat,
	}
	if p.Features != nil && p.Features.RawFeatureVector != nil {
		info.Features = *p.Features.RawFeatureVector.Clone()
	} else {
		info.Features = *lnwire.NewRawFeatureVector()
	}

	return path, info, nil
}

// sendError sends an invoice_error back over the reply path, if there is
// one.
func (s *Server) sendError(ctx context.Context, msg *request,
	text string) {

	if msg.ReplyPath == nil {
		return
	}
	allow := s.errLimiter.Allow
	if msg.overPath {
		allow = s.limiterFor(msg).errs.Allow
	}
	if !allow() {
		log.Debugf("Not telling peer %x %q: too many invoice errors",
			msg.Peer, text)

		return
	}
	encoded, err := (&onionmsg.InvoiceError{Message: text}).Encode()
	if err != nil {
		log.Errorf("Encoding invoice error: %v", err)

		return
	}
	err = s.reply(ctx, msg, onionmsg.TypeInvoiceError, encoded, false)
	if err != nil {
		log.Debugf("Sending invoice error to peer %x: %v", msg.Peer,
			err)
	}
}

func pubKeyBytes(k *btcec.PublicKey) []byte {
	if k == nil {
		return nil
	}

	return k.SerializeCompressed()
}
