//go:build bridgerpc
// +build bridgerpc

package bridgerpc

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/paulscode/lightning-fork-bridge/chainrate"
	"github.com/paulscode/lightning-fork-bridge/inventory"
	"github.com/paulscode/lightning-fork-bridge/margin"
	"github.com/paulscode/lightning-fork-bridge/quote"
	"github.com/paulscode/lightning-fork-bridge/rate"
	"github.com/paulscode/lightning-fork-bridge/runner"
)

// ErrConfig is returned for a configuration that cannot be used. It is
// separate from an operational failure because the two need different
// responses: this one needs an edit, not a retry.
var ErrConfig = errors.New("the bridge configuration cannot be used")

// Config is the primary configuration struct for the bridge RPC server. It
// contains all the items required for the server to carry out its duties.
// The fields with struct tags are meant to be parsed as normal configuration
// options, while if able to be populated, the latter fields MUST also be
// specified.
//
// Only the settings an operator actually knows are here. The numbers that
// decide whether a swap is safe (how long an HTLC must outlive the outgoing
// leg, how far a chain may surge, how stale a price may be) are derived or
// defaulted, because they are interdependent in ways that are easy to get
// wrong and expensive to get wrong. Where one is exposed at all it is under
// Advanced, and Validate checks the combination rather than each in turn.
type Config struct {
	// Enabled turns the bridge on. It is off by default and stays off
	// until an operator says otherwise: a node carrying this code is not
	// the same thing as a node offering to swap other people's money.
	Enabled bool `long:"enabled" description:"Offer cross-chain swaps between this chain and the SHA256 chain. Requires a node there and funded channels on both sides. Needs a full node backend (bitcoind); on neutrino, only with neutrino.connect set to your own node."`

	// SHA256RPCHost is the Lightning node on the SHA256 chain, as
	// host:port.
	//
	// A Lightning node, not a chain node: it talks to whatever SHA256 node
	// the operator already runs. Nothing here needs a second copy of a
	// chain.
	//
	// Named for the proof of work rather than for a currency. lnd's own
	// bitcoin.* options already mean the chain this node follows, which
	// here is the BLAKE2b one, so bitcoin.rpchost would be ambiguous in
	// the same config file as well as taking a side on a question this
	// code has no need to answer.
	SHA256RPCHost string `long:"sha256.rpchost" description:"The Lightning node on the SHA256 chain to bridge through, as host:port. This is a Lightning node, not a second chain node."`

	// SHA256HoldExpiryDelta is the SHA256 node's invoices.holdexpirydelta,
	// for an operator's own node set above lnd's default. Paying BLAKE2b
	// invoices, the payer's payment is held on that node, which gives up
	// on it this many blocks before it expires.
	SHA256HoldExpiryDelta uint32 `long:"sha256.holdexpirydelta" description:"The SHA256 node's invoices.holdexpirydelta, if it is set higher than lnd's default of 18 there. Paying BLAKE2b invoices, the payer's payment is held on that node, and the bridge must know how early that node gives up on it."`

	// LocalHoldExpiryDelta is this node's own invoices.holdexpirydelta,
	// set by the daemon before Validate so that the checks there use it.
	LocalHoldExpiryDelta uint32 `no-flag:"true"`

	// SHA256TLSCertPath is that node's TLS certificate.
	SHA256TLSCertPath string `long:"sha256.tlscertpath" description:"Path to the SHA256 node's TLS certificate."`

	// SHA256MacaroonPath is a macaroon for that node.
	SHA256MacaroonPath string `long:"sha256.macaroonpath" description:"Path to a macaroon for the SHA256 node: one baked with info and onchain read and invoices and offchain read and write (see docs/bridge.md), or its admin.macaroon."`

	// Supervised says the SHA256 node is the one this node runs for the
	// operator, rather than one they already had.
	//
	// The platform starts that node's process; this node gives it its
	// identity. Its seed is derived from this wallet (seed.go), so there
	// is nothing new to write down; this node creates its wallet, keeps
	// its unlock password, and bakes the narrow macaroon the bridge uses.
	// The address, certificate and macaroon settings above then default
	// to where that node keeps them, so turning this on is the whole of
	// the configuration.
	Supervised bool `long:"sha256.supervised" description:"Run the bridge's SHA256 Lightning node for the operator: its seed is derived from this node's wallet (nothing new to write down) and this node creates its wallet and credentials. The platform starts its process; see docs/bridge-sha256-node.md."`

	// SHA256Dir is the supervised node's lnd directory, as this process
	// sees it. It defaults to sha256-node under this node's own lnd
	// directory, so that whatever backs this node up takes that one too.
	SHA256Dir string `long:"sha256.dir" description:"The supervised SHA256 node's lnd directory, as this node sees it. Default: sha256-node under this node's lnd directory."`

	// SHA256PasswordFile and SHA256AdminMacaroonPath are where the
	// supervised node's unlock password and its own admin macaroon are.
	// They are derived, not configured: the platform starts that node with
	// the password file and the operator's tools reach it with the admin
	// macaroon, so both have to be where the documentation says.
	SHA256PasswordFile      string
	SHA256AdminMacaroonPath string

	// SHA256OperatorMacaroonPath is the console's macaroon for the
	// supervised node, beside the bridge's. Derived, never set.
	SHA256OperatorMacaroonPath string

	// Journal is where swaps are recorded.
	//
	// It holds preimages and the state of anything in flight, so it must be
	// covered by whatever backs up this node: losing it while a swap is
	// running loses the record of an HTLC that is still out there.
	Journal string `long:"journal" description:"Path to the swap journal. Defaults to bridge/swaps.journal under the network directory. Back this up: it records swaps in flight."`

	// ToSHA256 serves swaps that pay out on the SHA256 chain.
	ToSHA256 bool `long:"tosha256" description:"Serve swaps that receive on this chain and pay out on the SHA256 chain. Needs outbound capacity there."`

	// ToBLAKE2b serves swaps that pay out on this chain.
	ToBLAKE2b bool `long:"toblake2b" description:"Serve swaps that receive on the SHA256 chain and pay out on this chain. Needs outbound capacity here."`

	// RateSource is where the rate comes from.
	//
	// The market for the BLAKE2b coin is thin and moves a few percent in
	// minutes and tens of percent in a day, so the bridge follows it live
	// (feed.go) and quotes nothing while it cannot be read. A fixed rate
	// is for test networks, which have no market; on mainnet it is
	// refused (lnd's validateBridgeConfig).
	RateSource string `long:"ratesource" description:"Where the rate comes from. market (the default) follows the market live: NonKYC's XBT_BTC order book read at the largest swap, cross-checked against its XBT_USDT book over a BTC/USD price, with the fee widened while CoinCodex's price cannot be read or is far from it. It quotes nothing while the market cannot be read or the two books disagree. neoxa, the name of the market source before the Neoxa exchange closed, is taken as market. fixed, on test networks only, trades at a rate you set (fixedrate, or lncli bridge setrate)."`

	// FixedRate is what the bridge trades at with ratesource=fixed (test
	// networks only),
	// in outgoing units per incoming unit for the toSHA256 direction:
	// SHA256 coin per BLAKE2b coin.
	//
	// There is deliberately no default. A wrong rate loses money on every
	// swap and does it quietly, so the bridge refuses to guess one.
	FixedRate float64 `long:"fixedrate" description:"With ratesource=fixed (test networks only): what you will trade at, as SHA256 coin per BLAKE2b coin. No rate is assumed, since a wrong one loses money silently, so until one is set here or with lncli bridge setrate the bridge quotes nothing."`

	// Spread is the fee charged on top of the rate, in both directions
	// unless one of the per-direction fees says otherwise.
	Spread float64 `long:"spread" description:"Your fee, as a fraction on top of the rate, for both directions unless fee.tosha256 or fee.toblake2b says otherwise. Routing fees come out of it. Default 0.015 (1.5%)."`

	// FeeToSHA256 and FeeToBLAKE2b are the fee for one direction each,
	// over Spread.
	//
	// The two directions are not the same business: one spends what the
	// bridge holds on the SHA256 chain and the other puts it back, and an
	// operator who mines the BLAKE2b coin, say, may want SHA256 coin in
	// and charge less for the direction that brings it. The inventory
	// policy already moves both with the position; these move the base.
	FeeToSHA256  float64 `long:"fee.tosha256" description:"Your fee for swaps that pay out on the SHA256 chain, as a fraction (0.015 is 1.5%). Default: spread."`
	FeeToBLAKE2b float64 `long:"fee.toblake2b" description:"Your fee for swaps that pay out on this chain, as a fraction (0.015 is 1.5%). Default: spread."`

	// MaxVenueGap is how far apart two exchanges' books may be, per
	// direction, on the side it trades against read at the smallest swap,
	// before that direction stops quoting.
	//
	// Each direction already trades at the venue worse for its payer, so
	// a gap costs payers rather than the bridge; past this one of the two
	// is wrong or being moved by more than the fee and the payers' own
	// allowance can carry, and nothing is quoted. Their depth is not
	// compared: two honest books of different depth read apart at the
	// largest swap, and each direction pays for that at the worse one.
	// Unused while NonKYC is the only exchange with a usable book.
	MaxVenueGap float64 `long:"maxvenuegap" description:"Following the market, with a second exchange read beside NonKYC: how far apart their prices may be, as a fraction, before a direction stops quoting: their bids for swaps paying out SHA256 coin, their asks for the other way, read at the smallest swap. Each direction trades at whichever exchange is worse for its payer at the largest swap. No second exchange is read while none has a usable BTCB2 book. Default 0.04 (4%)."`

	// DriftBand, DriftWiden and DriftMax price a market away from the
	// median of its last day (the anchor): a fast move that a short window
	// would take for the new price.
	//
	// They widen the fee rather than stop quoting, which would be an
	// outage on every real move of a market that moves tens of percent
	// in a day, and only the direction that buys BLAKE2b coin at the moved
	// price: one above the anchor widens toSHA256, one below it toBLAKE2b.
	DriftBand  float64 `long:"drift.band" description:"Following the market: how far the price may be from the median of its last 24 hours, as a fraction, before the fee is widened. Default 0.10 (10%)."`
	DriftWiden float64 `long:"drift.widen" description:"Following the market: the share of the distance past drift.band added to the fee of the direction that buys at the moved price. Default 0.25: 20% from the median adds 2.5%."`
	DriftMax   float64 `long:"drift.max" description:"Following the market: how far from the median of its last 24 hours the price may be before the direction that buys at it stops quoting. Default 0.35 (35%)."`

	// FeedFallback is how the market is read when Tor cannot read it,
	// on a node that uses Tor: not at all (off, the default), directly,
	// or through a SOCKS5 proxy of the operator's. Reading around Tor
	// shows the exchange an address, this node's or the proxy's, so it is
	// never done unless the operator says so.
	FeedFallback string `long:"feedfallback" description:"Following the market on a node that uses Tor: how to read NonKYC and CoinCodex when Tor cannot, even on a new circuit, for whatever reason: NonKYC refusing Tor's exits (it has before), or NonKYC down, when every read tries the fallback too. off (the default) reads them only over Tor, and the bridge quotes nothing while NonKYC cannot be read. direct reads them from this node's own IP address, which they then see. socks5://host:port (or socks5://user:password@host:port, other characters than letters, digits and -._~!$&()*+,= in the user and password written %XX) reads them through that proxy, a VPN's for instance, which they see instead. CoinGecko and mempool.space are only ever read over Tor."`

	// MaxSwapMsat caps a single swap, in SHA256 millisatoshis.
	//
	// The same chain either way round, because an operator thinks in one
	// unit. The swap packages bound the outgoing leg in the units of
	// the chain that leg is on, which is a different unit per direction,
	// so this is converted for the direction that pays in BLAKE2b coin. One
	// number used raw for both would cap two different amounts of value:
	// at any plausible rate, a couple of hundred times apart.
	MaxSwapMsat uint64 `long:"maxswapmsat" description:"The most a single swap may be, in SHA256 millisatoshis. The same value is applied in both directions, converted at your rate."`

	// MinSwapMsat floors a single swap, in SHA256 millisatoshis.
	MinSwapMsat uint64 `long:"minswapmsat" description:"The least a single swap may be, in SHA256 millisatoshis. The same value is applied in both directions, converted at your rate."`

	// OutgoingCLTVLimit caps the total CLTV of the outgoing route, in
	// blocks of the outgoing chain.
	//
	// It has to cover the destination's own final hop delta plus every hop
	// in between. The swap packages default it to 80, which is what a
	// stock lnd asks for on the final hop alone, so a bridge using that
	// number cannot pay an ordinary invoice at all. Raising it is not
	// free: the incoming leg has to outlive the whole budget, so a larger
	// one demands more incoming CLTV, and past a point no incoming CLTV
	// within the cap is enough. Validate checks that combination.
	OutgoingCLTVLimit uint32 `long:"outgoingcltvlimit" description:"The most CLTV a payout route may use, in blocks of the outgoing chain. Must cover the destination's final hop delta plus the hops before it. Default 386 paying on the SHA256 chain, 218 on this one, the largest the timing margins allow."`

	// InventoryTargetMsat is the working balance each paying side is sized
	// against, in millisatoshis of that side's chain.
	//
	// Zero means derive it from what that side actually holds when the
	// bridge starts. That is the useful default: the shipped one is a
	// mainnet-sized half a bitcoin, and on a node holding less than its
	// floor the bridge refuses every swap while reporting only that it is
	// below a number the operator never chose.
	InventoryTargetMsat uint64 `long:"inventorytargetmsat" description:"The working balance each paying side is priced against. Zero derives it from what that side holds at startup."`

	// InventoryFloorMsat is how much of that is held back for swaps
	// already in flight. Zero derives it alongside the target.
	InventoryFloorMsat uint64 `long:"inventoryfloormsat" description:"How much of the working balance is reserved for swaps already in flight. Zero derives it from the target."`

	// RateMaxAge is how long a rate is used after it was set.
	//
	// A posted rate on a market this thin is the price, and the market
	// moves; one nobody has looked at for a day prices swaps against a
	// world that has gone. Past this the bridge refuses to quote until the
	// rate is set again.
	RateMaxAge time.Duration `long:"ratemaxage" description:"With ratesource=fixed: how long a rate is used after it was set; after that the bridge refuses to quote until the rate is set again. Default 1h."`

	// FundedGrace is how long a funded swap may wait to be paid past its
	// quote's expiry before it is given back.
	FundedGrace time.Duration `long:"fundedgrace" description:"How long a paid-for swap may wait to be delivered past its quote's expiry before the payer's funds are returned instead. Default 10m, at most 12m."`

	// MinRemainingLife is how long an invoice must still be payable for
	// the bridge to quote it.
	//
	// It can be short: an invoice that expires before the payout arrives
	// fails the payout, and the payer's funds come back. A quote is valid
	// for what is left of the invoice less the quote package's
	// QuoteReserve (10 seconds), so this is at least 20 seconds, which
	// leaves a quote 10 seconds to be paid in (minRemainingLifeFloor).
	MinRemainingLife time.Duration `long:"minremaininglife" description:"How long an invoice must still be payable for the bridge to quote it; with less it is refused as expires_soon. A quote on an invoice with little time left expires 10s before the invoice does. Default, and the least, 20s; at most 1h."`

	// MaxUnpaid, MaxInProgress and PerMinute limit each participant: a
	// caller whose macaroon has a root key of its own. The operator's own
	// macaroons are not limited.
	MaxUnpaid     int `long:"participant.maxunpaid" description:"How many quotes one participant may have unpaid at once. Default 2."`
	MaxInProgress int `long:"participant.maxinprogress" description:"How many swaps one participant may have unfinished at once. Default 4."`
	PerMinute     int `long:"participant.perminute" description:"How many quotes one participant may ask for per minute. Default 6."`

	// Deps is what the node provides.
	Deps *Deps
}

// DefaultRateMaxAge is how long a fixed rate (test networks only) is used when
// no limit is named.
const DefaultRateMaxAge = time.Hour

// The rate sources.
const (
	RateSourceMarket = "market"
	RateSourceFixed  = "fixed"

	// RateSourceNeoxa is what market was called while the Neoxa exchange
	// was its venue. Configurations that still say it follow the market.
	RateSourceNeoxa = "neoxa"
)

// DefaultFee is the fee each direction charges when the operator names none.
//
// Chosen against what payers allow by default: their check refuses a price
// more than 5% over the market, widened by the last hour's range, half the
// book's spread and what a quote's spread is above 1.5% (at most 5%). The
// inventory policy charges up to three times the fee on the draining side,
// so 1.5% tops out at 4.5%, all of its widening allowed; a higher base fee
// counts against the payer's premium. Below about 1%, what is left after the
// routing budget is smaller than an ordinary two-minute move of this market,
// and a quote funded a minute or two later would be given back often.
const DefaultFee = 0.015

// discountFloorOverRouting is how far above the routing budget the discounted
// direction's fee stays, at the most discount the inventory policy gives.
//
// Without it the default discount took the refilling direction below the
// routing budget when the paying side was nearly empty, and the quote refuses
// a fee that does not cover its own routing: the bridge refused the very
// swaps that would have refilled it.
const discountFloorOverRouting = 0.001

// The market's defaults: see Config.MaxVenueGap and the drift options.
const (
	DefaultMaxVenueGap = 0.04
	DefaultDriftBand   = 0.10
	DefaultDriftWiden  = 0.25
	DefaultDriftMax    = 0.35
)

// DefaultQuoteValidity is how long a quote's rate is honoured. A payer who
// funds it later than its quote asks for a new one; within it, a market that
// moves against the bridge is the bridge's, so it is kept short (a payer's
// wallet funds a quote within seconds of asking for it).
const DefaultQuoteValidity = time.Minute

// maxFundedGrace bounds bridgerpc.fundedgrace.
//
// It is not derived from the invoice's life. It once was, as the life a quote
// required less the validity and a minute, because a swap waiting out the
// whole grace had to find its invoice still payable; but invoices are now
// quoted with seconds left, which would leave no grace at all. The invoice is
// bounded per swap instead: past its quote's expiry a funded swap is paid only
// while its invoice has the runner's GateReserve left, and given back at once
// after, so a short invoice ends its swap's wait at its own expiry whatever
// the grace. What is left to bound is how long a payer's funds may be held
// for a swap the bridge cannot pay on a long-lived invoice, and that stays
// where it was documented.
const maxFundedGrace = 12 * time.Minute

// minRemainingLifeFloor and maxMinRemainingLife bound
// bridgerpc.minremaininglife.
//
// The floor is above what the quote package accepts (a quote valid for
// quote.MinValidity past its reserve): it leaves a quote at least
// minQuoteLife, since a quote with less cannot be paid by any wallet, and the
// dashboard pays only one with that much left. The ceiling is an hour, past
// which ordinary invoices, which live an hour, would all be refused.
const (
	minRemainingLifeFloor = 20 * time.Second
	maxMinRemainingLife   = time.Hour

	// minQuoteLife is the least a quote is valid for at the floor.
	minQuoteLife = 10 * time.Second
)

// DefaultFloorFraction is the share of the working balance held back for swaps
// already in flight, when the bounds are derived rather than configured. It is
// the ratio the shipped defaults use.
const DefaultFloorFraction = 10

// The route budgets when the operator names none, per direction: the most CLTV
// a payout's route may use, in blocks of the chain it pays on. Each is the
// largest the margin policy can carry within DefaultMaxIncomingBlocks with
// both chains at their target spacing (TestTheCLTVBudgetsAreTheLargestThatFit
// pins this): the incoming leg must outlive the outgoing one with that chain
// running SurgeFactor faster and the other StallFactor slower, plus an hour.
//
// toSHA256 pays on SHA256's Lightning network, where routes commonly need
// 300-800 blocks; 386 reaches most of it. Each swap is sized to the route its
// node finds (plus slack), not to the budget, so a short route asks a short
// hold of the payer. toBLAKE2b pays on this chain, whose blocks the policy
// lets run four times slower, so less fits.
const (
	DefaultOutgoingCLTVLimitToSHA256  = 386
	DefaultOutgoingCLTVLimitToBLAKE2b = 218
)

// DefaultMaxIncomingBlocks caps the CLTV a swap asks of the payer: lnd's
// 2016-block max_cltv_expiry, which every node on the payer's route enforces
// on the whole route, less payerRouteAllowance for the payer's own route to
// the bridge.
const DefaultMaxIncomingBlocks = 2016 - payerRouteAllowance

// payerRouteAllowance is three hops at lnd's default 80-block delta.
const payerRouteAllowance = 240

// maxSpread bounds what an operator may post as a fee.
//
// The limit is not a judgement about what a bridge may charge; it is where the
// derived policies stop making sense, since the inventory policy's widest
// spread is a multiple of the posted one and a spread of 1 is not a quote. It
// doubles as a units check, which is the likelier mistake.
const maxSpread = 0.2

// DefaultJournalName is where the journal lives under the network directory
// when the operator names no path.
const DefaultJournalName = "bridge/swaps.journal"

// Where the supervised SHA256 node lives, and where this node keeps what it
// holds for it. These are part of the contract with the platform packages,
// which start that node with the password file and hand its admin macaroon to
// the operator's tools, and with docs/bridge-sha256-node.md.
const (
	// DefaultSha256DirName is the supervised node's lnd directory, under
	// this node's own.
	DefaultSha256DirName = "sha256-node"

	// Sha256SecretsDir is under the network directory, beside the
	// journal: the password and the bridge's macaroon for that node.
	Sha256SecretsDir = "bridge/sha256"

	// Sha256PasswordName is the supervised node's wallet unlock password.
	Sha256PasswordName = "wallet.password"

	// Sha256MacaroonName is the macaroon the bridge uses for it, baked
	// with only what the bridge calls (see bridgeMacaroonPermissions).
	Sha256MacaroonName = "bridge.macaroon"

	// Sha256OperatorMacaroonName is the macaroon for the operator's
	// console (the dashboard), baked beside the bridge's with only what
	// the console does with the node.
	Sha256OperatorMacaroonName = "operator.macaroon"

	// DefaultSupervisedRPCHost is where the supervised node's gRPC listens
	// when it shares this node's network namespace, as the StartOS package
	// runs it; a platform that cannot (Umbrel) names its address with
	// bridgerpc.sha256.rpchost. Clear of lnd's own 10009.
	DefaultSupervisedRPCHost = "127.0.0.1:10019"
)

// resolved is a Config with every derived value filled in.
//
// It is separate from Config so that the defaults are applied once, in one
// place, rather than at each use where one could be forgotten. Nothing reads
// the policies off Config directly.
type resolved struct {
	quote       quote.Policy
	margin      margin.Policy
	inventory   inventory.Policy
	rate        rate.Policy
	market      feedPolicy
	rateSource  string
	feeToSHA256 float64
	feeToB2B    float64

	// cltvToSHA256 and cltvToB2B are each direction's route budget.
	cltvToSHA256 uint32
	cltvToB2B    uint32
	b2bChain     chainrate.Params
	shaChain     chainrate.Params
	limits       quote.Limits
	rateMaxAge   time.Duration
	fundedGrace  time.Duration
}

// resolve applies the defaults and the operator's overrides.
func (c *Config) resolve() resolved {
	r := resolved{
		quote:     quote.DefaultPolicy,
		margin:    margin.DefaultPolicy,
		inventory: inventory.DefaultPolicy,
		rate:      rate.DefaultPolicy,
		b2bChain:  chainrate.BlakeParams,
		shaChain:  chainrate.BitcoinParams,
	}

	r.quote.Validity = DefaultQuoteValidity
	r.limits = quote.DefaultLimits
	if c.MaxUnpaid > 0 {
		r.limits.MaxUnpaid = c.MaxUnpaid
	}
	if c.MaxInProgress > 0 {
		r.limits.MaxInProgress = c.MaxInProgress
	}
	if c.PerMinute > 0 {
		r.limits.PerMinute = c.PerMinute
	}

	r.rateMaxAge = DefaultRateMaxAge
	if c.RateMaxAge > 0 {
		r.rateMaxAge = c.RateMaxAge
	}
	r.fundedGrace = runner.DefaultFundedGrace
	if c.FundedGrace > 0 {
		r.fundedGrace = c.FundedGrace
	}
	if c.MinRemainingLife > 0 {
		r.quote.MinRemainingLife = c.MinRemainingLife
	}

	r.margin.MaxIncomingBlocks = DefaultMaxIncomingBlocks

	// The incoming node gives up on a held invoice this many blocks before
	// its HTLC expires: this node paying SHA256 invoices, the SHA256 node
	// paying BLAKE2b ones. One policy serves both directions, so it takes
	// the larger of the two, and never fewer than lnd's default, which the
	// supervised SHA256 node runs with.
	r.margin.HoldExpiryDelta = margin.DefaultHoldExpiryDelta
	deltas := []uint32{c.LocalHoldExpiryDelta, c.SHA256HoldExpiryDelta}
	if c.Deps != nil {
		deltas = append(deltas, c.Deps.HoldExpiryDelta)
	}
	for _, d := range deltas {
		if d > r.margin.HoldExpiryDelta {
			r.margin.HoldExpiryDelta = d
		}
	}
	r.cltvToSHA256 = DefaultOutgoingCLTVLimitToSHA256
	r.cltvToB2B = DefaultOutgoingCLTVLimitToBLAKE2b
	if c.OutgoingCLTVLimit != 0 {
		r.cltvToSHA256, r.cltvToB2B = c.OutgoingCLTVLimit,
			c.OutgoingCLTVLimit
	}
	r.quote.OutgoingCLTVLimit = r.cltvToSHA256

	if c.InventoryTargetMsat != 0 {
		r.inventory.TargetOutgoingMsat = c.InventoryTargetMsat
		r.inventory.FloorOutgoingMsat =
			c.InventoryTargetMsat / DefaultFloorFraction
	}
	if c.InventoryFloorMsat != 0 {
		r.inventory.FloorOutgoingMsat = c.InventoryFloorMsat
	}

	if c.MaxSwapMsat != 0 {
		r.quote.MaxSwapMsat = c.MaxSwapMsat
	}
	if c.MinSwapMsat != 0 {
		r.quote.MinSwapMsat = c.MinSwapMsat
	}
	r.rateSource = c.RateSource
	if r.rateSource == "" || r.rateSource == RateSourceNeoxa {
		r.rateSource = RateSourceMarket
	}

	// The feed's oracle measures; the fee is added per direction (see
	// pricer). Its base spread is therefore none, and its cap bounds only
	// what the market's own movement adds.
	r.rate.BaseSpread = 0
	r.rate.MaxSpread = maxVolatilitySpread

	// A move larger than the fee can widen for is not priced at all: the
	// breaker trips at the widening's cap. With the breaker at 20% and the
	// widening capped at 10%, a market pushed 10-19% inside the window was
	// still quoted, at the pushed price, for whoever pushed it.
	if r.rate.BreakerMove > maxVolatilitySpread {
		r.rate.BreakerMove = maxVolatilitySpread
	}

	r.market = feedPolicy{
		rate: r.rate, sizeMsat: r.quote.MaxSwapMsat,
		minSizeMsat: r.quote.MinSwapMsat,
		maxVenueGap: orDefault(c.MaxVenueGap, DefaultMaxVenueGap),
		driftBand:   orDefault(c.DriftBand, DefaultDriftBand),
		driftWiden:  orDefault(c.DriftWiden, DefaultDriftWiden),
		driftMax:    orDefault(c.DriftMax, DefaultDriftMax),
	}
	// Validate refuses one that cannot be read; resolved alone, it is
	// off.
	r.market.fallback, _ = parseFeedFallback(c.FeedFallback)

	both := DefaultFee
	if c.Spread > 0 {
		both = c.Spread
	}
	r.feeToSHA256, r.feeToB2B = both, both
	if c.FeeToSHA256 > 0 {
		r.feeToSHA256 = c.FeeToSHA256
	}
	if c.FeeToBLAKE2b > 0 {
		r.feeToB2B = c.FeeToBLAKE2b
	}

	return r
}

// orDefault is v, or def when v is unset.
func orDefault(v, def float64) float64 {
	if v > 0 {
		return v
	}

	return def
}

// maxVolatilitySpread caps what the market's own movement adds to the fee.
// Payers allow the last hour's range up to 10% on top of their premium, and
// this is measured over a shorter window, so it stays inside what they allow.
const maxVolatilitySpread = 0.10

// inventoryFor is the inventory policy for a direction charging fee.
//
// The operator's fee is a floor, not a ceiling: the inventory policy widens it
// for how drained the paying side is. Its fields are scaled together rather
// than one overwritten, because they are not independent: the discount must be
// no larger than the base or what a rebalance costs, and the maximum must
// cover that cost. Setting the base alone breaks all three for any fee below
// the default. Scaling preserves the ratios the defaults were chosen with.
//
// The discount is then held so the discounted fee still clears the routing
// budget (discountFloorOverRouting).
func (r resolved) inventoryFor(fee float64) inventory.Policy {
	p := r.inventory
	scale := fee / inventory.DefaultPolicy.BaseSpread
	p.BaseSpread *= scale
	p.MaxSpread *= scale
	p.MaxDiscount *= scale
	p.RebalanceCost *= scale

	most := fee - r.quote.FeeFraction - discountFloorOverRouting
	if most < 0 {
		most = 0
	}
	if p.MaxDiscount > most {
		p.MaxDiscount = most
	}

	return p
}

// Validate checks that this configuration would actually serve swaps.
//
// It checks the combination rather than each number in turn, because the ones
// that matter are only wrong together. Writing an example configuration for the
// standalone daemon produced one that refused every swap while every individual
// value looked reasonable, and a later pass found a second pair with the same
// shape. Both are checked here.
//
// Called before anything is served, so that an operator learns at startup
// rather than from a swap that silently never happens.
// canReachSha256Node is whether there is a SHA256 node configured to dial,
// enabled or not: a supervised one, or an address with a macaroon.
func (c *Config) canReachSha256Node() bool {
	if c.Supervised {
		return c.SHA256PasswordFile != "" && c.SHA256RPCHost != ""
	}

	return c.SHA256RPCHost != "" && c.SHA256MacaroonPath != ""
}

func (c *Config) Validate() error {
	if !c.Enabled {
		return nil
	}

	if !c.ToSHA256 && !c.ToBLAKE2b {
		return fmt.Errorf("%w: the bridge is enabled but neither "+
			"direction is, so it would refuse every swap; set "+
			"bridgerpc.tosha256, bridgerpc.toblake2b, or both",
			ErrConfig)
	}
	if c.Supervised && c.SHA256PasswordFile == "" {
		return fmt.Errorf("%w: the supervised SHA256 node's paths were "+
			"not derived; this is a bug in how the bridge was "+
			"configured, not something to set", ErrConfig)
	}
	if c.SHA256RPCHost == "" {
		return fmt.Errorf("%w: no Lightning node on the SHA256 chain; "+
			"set bridgerpc.sha256.rpchost to the node that holds "+
			"your channels there", ErrConfig)
	}
	if c.SHA256MacaroonPath == "" {
		return fmt.Errorf("%w: no macaroon for the SHA256 node; set "+
			"bridgerpc.sha256.macaroonpath", ErrConfig)
	}
	if c.FixedRate < 0 || math.IsNaN(c.FixedRate) ||
		math.IsInf(c.FixedRate, 0) {

		return fmt.Errorf("%w: bridgerpc.fixedrate must be a positive "+
			"number of SHA256 coin per BLAKE2b coin, or left out to "+
			"set it later (lncli bridge setrate); got %g", ErrConfig,
			c.FixedRate)
	}
	if c.RateMaxAge < 0 || c.FundedGrace < 0 || c.MaxUnpaid < 0 ||
		c.MaxInProgress < 0 || c.PerMinute < 0 {

		return fmt.Errorf("%w: a negative limit means nothing; leave "+
			"it out for the default", ErrConfig)
	}
	if c.Spread < 0 {
		return fmt.Errorf("%w: a negative spread (%g) pays people to "+
			"use the bridge", ErrConfig, c.Spread)
	}

	if c.FundedGrace > maxFundedGrace {
		return fmt.Errorf("%w: fundedgrace %v holds a payer's funds "+
			"longer than the bridge allows for a swap it cannot pay; at "+
			"most %v", ErrConfig, c.FundedGrace, maxFundedGrace)
	}
	if life := c.MinRemainingLife; life != 0 &&
		(life < minRemainingLifeFloor || life > maxMinRemainingLife) {

		return fmt.Errorf("%w: bridgerpc.minremaininglife %v is outside "+
			"%v..%v: a quote is valid for what is left of the invoice "+
			"less %v, so less than %v leaves a payer under %v to pay "+
			"it, and more than %v refuses invoices that could be paid",
			ErrConfig, c.MinRemainingLife, minRemainingLifeFloor,
			maxMinRemainingLife, quote.DefaultPolicy.QuoteReserve,
			minRemainingLifeFloor, minQuoteLife, maxMinRemainingLife)
	}
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"fee.tosha256", c.FeeToSHA256}, {"fee.toblake2b", c.FeeToBLAKE2b},
	} {
		if f.v < 0 || math.IsNaN(f.v) {
			return fmt.Errorf("%w: a negative fee (bridgerpc.%s %g) "+
				"pays people to use the bridge", ErrConfig, f.name,
				f.v)
		}
		if f.v >= maxSpread {
			return fmt.Errorf("%w: bridgerpc.%s of %g means %.0f%%, "+
				"which is almost certainly not what was meant: "+
				"this is a fraction, so one percent is 0.01. The "+
				"most this accepts is %g", ErrConfig, f.name, f.v,
				f.v*100, maxSpread)
		}
	}
	switch c.RateSource {
	case "", RateSourceMarket, RateSourceNeoxa, RateSourceFixed:
	default:
		return fmt.Errorf("%w: bridgerpc.ratesource is %q; it takes "+
			"%s or %s", ErrConfig, c.RateSource, RateSourceMarket,
			RateSourceFixed)
	}
	if c.Spread >= maxSpread {
		// Far more likely to be a unit mistake than an intention. The
		// spread is a fraction, so a one percent fee is 0.01, and
		// someone who meant that and typed 1 would otherwise have
		// configured a bridge that keeps everything.
		return fmt.Errorf("%w: a spread of %g means %.0f%%, which is "+
			"almost certainly not what was meant: this is a "+
			"fraction, so one percent is 0.01. The most this "+
			"accepts is %g", ErrConfig, c.Spread, c.Spread*100,
			maxSpread)
	}

	for _, f := range []struct {
		name string
		v    float64
	}{
		{"maxvenuegap", c.MaxVenueGap}, {"drift.band", c.DriftBand},
		{"drift.widen", c.DriftWiden}, {"drift.max", c.DriftMax},
	} {
		if f.v < 0 || f.v >= 1 || math.IsNaN(f.v) {
			return fmt.Errorf("%w: bridgerpc.%s is a fraction "+
				"between 0 and 1 (0.04 is 4%%), or left out for "+
				"the default; got %g", ErrConfig, f.name, f.v)
		}
	}

	r := c.resolve()

	if r.quote.MaxSwapMsat < r.quote.MinSwapMsat {
		return fmt.Errorf("%w: the most a swap may be (%d msat) is "+
			"below the least (%d msat), so every swap is refused",
			ErrConfig, r.quote.MaxSwapMsat, r.quote.MinSwapMsat)
	}
	if err := r.quote.Valid(); err != nil {
		return fmt.Errorf("%w: %w", ErrConfig, err)
	}
	if !r.margin.Valid() {
		return fmt.Errorf("%w: the margin policy is unusable (a hold "+
			"expiry delta of %d blocks, from invoices.holdexpirydelta "+
			"or bridgerpc.sha256.holdexpirydelta, must be under %d)",
			ErrConfig, r.margin.HoldExpiryDelta,
			r.margin.MaxIncomingBlocks)
	}
	for _, fee := range []float64{r.feeToSHA256, r.feeToB2B} {
		if err := r.inventoryFor(fee).Valid(); err != nil {
			return fmt.Errorf("%w: %w", ErrConfig, err)
		}
	}
	if !r.rate.Valid() {
		return fmt.Errorf("%w: the rate policy is unusable", ErrConfig)
	}
	if _, err := parseFeedFallback(c.FeedFallback); err != nil {
		return err
	}
	if r.market.driftBand >= r.market.driftMax {
		return fmt.Errorf("%w: bridgerpc.drift.band (%g) must be below "+
			"bridgerpc.drift.max (%g), or the fee is never widened "+
			"before quoting stops", ErrConfig, r.market.driftBand,
			r.market.driftMax)
	}
	if !r.b2bChain.Valid() || !r.shaChain.Valid() {
		return fmt.Errorf("%w: a chain observer is unusable", ErrConfig)
	}

	// The spread the operator asked for must be one the bridge can
	// actually charge. Under it, every swap loses the difference.
	if c.Spread > 0 && c.Spread <= r.quote.FeeFraction {
		return fmt.Errorf("%w: a spread of %g does not cover the %g "+
			"this bridge budgets for routing fees, so it would lose "+
			"money on every swap", ErrConfig, c.Spread,
			r.quote.FeeFraction)
	}
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"fee.tosha256", c.FeeToSHA256}, {"fee.toblake2b", c.FeeToBLAKE2b},
	} {
		if f.v > 0 && f.v <= r.quote.FeeFraction {
			return fmt.Errorf("%w: bridgerpc.%s of %g does not "+
				"cover the %g this bridge budgets for routing "+
				"fees, so it would lose money on every swap",
				ErrConfig, f.name, f.v, r.quote.FeeFraction)
		}
	}

	// A larger hold expiry delta shrinks each quote's route budget to fit
	// (MaxOutgoingBlocks), so the default budgets are checked as they stand
	// with lnd's default delta; budgets the operator chose are checked with
	// the delta they will run with, since those are meant as given.
	if c.OutgoingCLTVLimit == 0 {
		r.margin.HoldExpiryDelta = margin.DefaultHoldExpiryDelta
	}

	return c.checkReachable(r)
}

// checkReachable is the case that produced a configuration refusing every swap
// while every number in it looked fine.
//
// The outgoing CLTV budget, the settlement allowance and the incoming chain's
// surge factor combine into a CLTV the incoming leg must carry. Planning for
// the full surge this chain has shown, with a budget that suits ordinary
// destinations, needs thousands of blocks against a cap in the low thousands,
// and refuses everything.
//
// It asks margin.RequiredIncomingBlocks rather than recomputing the rule.
// A second implementation that drifted from the real one would either pass a
// configuration that refuses every swap or refuse one that works, and the
// whole point of checking at startup is to be right about it. What is
// approximated here is only the input: at startup no block has been observed,
// so the bounds each chain would show while running exactly at its target
// spacing stand in.
//
// That makes this an optimistic check. A chain running slower than target
// needs more incoming blocks than this predicts, and the run-time check in
// margin is what catches that, per swap, with observed numbers. Passing here
// means "this cannot be dismissed on the numbers", not "this will always
// quote".
func (c *Config) checkReachable(r resolved) error {
	for _, dir := range []struct {
		name string

		enabled bool

		// in is the chain the payer pays on, out the chain the bridge
		// pays on. The CLTV budget is spent on the outgoing chain and
		// has to be outlived on the incoming one.
		in, out chainrate.Params

		budget uint32
	}{
		{"toSHA256", c.ToSHA256, r.b2bChain, r.shaChain, r.cltvToSHA256},
		{"toBLAKE2b", c.ToBLAKE2b, r.shaChain, r.b2bChain, r.cltvToB2B},
	} {
		if !dir.enabled {
			continue
		}

		inBounds, err := atTargetSpacing(dir.in)
		if err != nil {
			return fmt.Errorf("%w: %s incoming chain: %w",
				ErrConfig, dir.name, err)
		}
		outBounds, err := atTargetSpacing(dir.out)
		if err != nil {
			return fmt.Errorf("%w: %s outgoing chain: %w",
				ErrConfig, dir.name, err)
		}

		_, err = margin.RequiredIncomingBlocks(inBounds, margin.Leg{
			Bounds: outBounds,
			Blocks: dir.budget,
		}, r.margin)
		if err != nil {
			return fmt.Errorf("%w: %s would refuse every swap: "+
				"%w. Lower the outgoing CLTV budget (%d "+
				"blocks), shorten the settlement allowance "+
				"(%v), or raise the incoming block cap (%d)",
				ErrConfig, dir.name, err,
				dir.budget,
				r.margin.Settlement, r.margin.MaxIncomingBlocks)
		}
	}

	return nil
}

// atTargetSpacing is the bounds a chain would show while running exactly at
// its target: as fast as its surge factor allows, as slow as its stall factor
// does.
func atTargetSpacing(p chainrate.Params) (margin.Bounds, error) {
	if p.TargetSpacing <= 0 || p.SurgeFactor <= 0 || p.StallFactor <= 0 {
		return margin.Bounds{}, errors.New("the chain parameters " +
			"describe no usable block spacing")
	}

	b := margin.Bounds{
		Fast: time.Duration(float64(p.TargetSpacing) / p.SurgeFactor),
		Slow: time.Duration(float64(p.TargetSpacing) * p.StallFactor),
	}
	if !b.Valid() {
		return margin.Bounds{}, fmt.Errorf("the chain parameters give "+
			"unusable bounds %v..%v", b.Fast, b.Slow)
	}

	return b, nil
}

// feedNet is how the rate feed reaches the world: the node's own way, and a
// new Tor circuit when the node uses Tor. Without Deps (tests), directly.
func (c *Config) feedNet() feedNet {
	if c.Deps == nil {
		return feedNet{}
	}

	return feedNet{dial: c.Deps.Dial, fresh: c.Deps.DialFresh}
}
