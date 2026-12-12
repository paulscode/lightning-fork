# BOLT 12 offers

Lightning Fork can mint BOLT 12 offers, answer invoice requests for them
over onion messages, and fetch and pay other nodes' offers. The first of
these is what a miner needs to be paid over Lightning by a pool that pays to
offers, the way OCEAN does on the SHA256d chain and CONVOY is expected to on
this one.

Everything here is native to the node. There is no side-car and nothing to
run besides `lnd`.

## Being paid by a pool

1. Mint an offer with the description the pool asks for. OCEAN wants
   `OCEAN Payouts for <address>`, where the address is the payout address
   registered with the pool; a pool on this chain will say what it wants.
   Leave the amount out so the pool chooses it.

   ```
   lncli offer create --description "OCEAN Payouts for bc1q..."
   ```

   The response carries the offer as an `lno1...` string. Give that to the
   pool. The offer names this chain, so a node on another chain cannot use
   it.

2. Keep the node reachable. The pool sends its invoice requests over onion
   messages, which travel through Lightning peers. The node needs a channel
   with a peer that speaks onion messages, and that peer needs to be
   connected when a payout comes. If the node announces no address, the
   offer carries a blinded path through such a peer, so the pool can reach
   the node without knowing it; the node picks that peer when the offer is
   minted, and re-minting the offer later picks again.

3. Have a channel with inbound capacity for the payouts. A payout is an
   ordinary Lightning payment to an invoice the node issues for the request,
   with blinded payment paths so the pool never learns the node's channels.

Run `lncli offer invoices` to see the invoices issued for the offer and
whether each was settled, and `lncli offer list` for the count.

## An offer that doesn't name the node

An offer normally names the node by its id (`offer_issuer_id`), so anyone
holding the offer can look the node up, with its public channels. To hand
out an offer that doesn't name it, add `--no_issuer_id`:

```
lncli offer create --description "..." --no_issuer_id
```

The offer then carries one blinded path (it implies `--with_paths`), and
payers reach the node over that alone. BOLT 12 allows this for an offer with
paths: each invoice is signed by the node's blinded id on the path the
request came over, rather than by its node id, and the payer checks that
id against the path it used.

### What it hides, and what it doesn't

The path starts at one of the node's channel peers, its introduction node,
so anyone holding the offer knows the issuer is one of that peer's
neighbours. The node tries not to narrow that further:

- The offer has one path, not one per peer: several would name several
  neighbours, and few nodes neighbour them all.
- An invoice's payment path starts at the same peer and reaches the node in
  one hop. Its fees, CLTV deltas and HTLC limits are rounded to coarse steps
  (the base fee up to a multiple of 1000 msat, the fee rate up to 100 ppm,
  the deltas up to 20 blocks, the HTLC minimum up to a power of two but no
  more than the amount, the maximum down to a power of two), which makes
  the channel harder to pick out among the peer's channels. Payers pay a
  little more for it. When that peer can't pay the node the amount, or a
  value can't be rounded, the request is refused rather than answered with
  a path from elsewhere or with exact values.
- Replies to a request that came over one of the node's offer paths,
  invoices and errors alike, leave through the peer it came from. The route
  from there is found over announced channels and nodes only, as any node
  would find it, and where it comes back to this node the node carries the
  message on as a forwarding node would, after a short random wait for the
  hops it skipped. A reply with no such route is dropped. For an offer
  that names the node this applies to errors too; its invoices may still
  go another way.
- Requests over such a path have a rate limit and an error bound of their
  own, and the offer has its own invoice rate, bound on payable invoices
  and cache, which nothing sent another way, or for another offer, can use
  up. A path id is checked against the node's offers before any of this,
  so a path someone else built to the node, with a made-up path id, gets
  none of it.
- A payment to such an invoice must come over its blinded path. One sent
  straight to the node fails as if the payment hash were unknown (for any
  invoice with blinded paths, not only these).

What is left:

- The introduction node sees the requests and payments pass and knows they
  go to the node.
- The rounded maximum HTLC still gives the channel's size to within a
  factor of two, and a payer can learn how much the peer can send the node
  by asking for invoices of different amounts and seeing which are
  refused. Both rule out the peer's neighbours whose channels don't fit.
- The node's shared resources, such as how many onion messages it handles
  at once and how many delayed replies it holds, can be loaded by someone
  testing whether it is the issuer. The random wait makes replies only
  roughly alike in timing; many samples, at the rate the path's limit
  allows, could tell them apart.

The offer hides the node from people holding it; it does not stand up to a
determined, well-resourced observer. Pick an introduction node with many
neighbours and channels.

### Reaching it

The path is fixed when the offer is made. It starts at a channel peer that
relays onion messages, so the node needs such a peer then; without one the
offer is refused rather than made with no way to reach the node. For
invoices to be issued, that peer must also signal route blinding and have
more than one public channel, as any payment path's introduction node must. The offer
depends on that peer afterwards: if the channel closes or the peer stops
relaying, the offer can't be reached at all, where an offer that names the
node could still be. Make a new offer when that happens. `lncli offer list`
shows the peer each offer's paths start at (`path_introduction_nodes`), to
check against `lncli listchannels`.

A reply that can't be routed from the introduction node is not sent another
way (except an invoice for an offer that names the node), so a payer whose
reply path starts far from that peer may get no answer.

This needs the node key on the node itself: with a remote signer, which
can't sign as a blinded id, `--no_issuer_id` is refused.

## The same offer after a restore

An offer's identity is a function of its fields under a secret the node
derives from its seed. Minting an offer with the same description again
after restoring the node from seed produces the same `lno1...` string, and
the response says `"created": false`. An offer with blinded paths comes out
the same as long as the same peers are there to be its introduction nodes;
with other peers it is a new offer, and the old one still works. A request for an offer the node no
longer has a record of, but which verifies as its own, is also served and
the record restored. So a pool keeps paying to the string it already holds.

Offers minted before `0.21.3-beta-blake2b.12` are the exception. They do not
set `option_blake2b`, so no payer that has upgraded will request an invoice for
one, and the node disables them the first time it starts on this release, with
a log line for each. Minting the same description again gives a new string,
which is the one to give the pool. A disabled offer of that kind cannot be
enabled again.

Channel state is not part of this: a restored node still needs a channel to
receive on, as with any Lightning node. Nor is whether an offer had been
disabled: an offer restored from a request comes back enabled, and the log
says so.

## Paying an offer

```
lncli offer fetchinvoice lno1... --amount_msat 100000
lncli offer pay lno1... --amount_msat 100000
```

`fetchinvoice` sends an invoice request to the offer's issuer and returns
the signed invoice once it has been checked against the request; nothing is
paid. `pay` does the same and then pays the invoice, or pays an invoice
fetched earlier with `--invoice lni1...`. An offer with an amount needs no
`--amount_msat`; giving one raises the amount, as a tip, but cannot lower
it. An offer that sells by quantity takes `--quantity`.

A payment that fails may still settle, as any Lightning payment may, so a
failed `pay` reports the payment hash to track and the invoice it was
paying. Retry with `--invoice` and that invoice, not with the offer: paying
the offer again fetches a new invoice, and a retry that settles alongside
the first would pay twice. Paying the same invoice again after it settled
returns the first payment's preimage. Automation should fetch once and pay
the invoice.

The node needs a route to the issuer's introduction node for the request,
which it finds through the graph or, for a fetch it makes itself, by
connecting to the node at its announced address.

The invoice's payment paths start at the node's peers, under the node's
blinded path settings (`routing.blinding.*`). When no peer can start one,
because each peer's only channel is the one to this node or none of them
signals route blinding, the path starts at this node itself, padded with
dummy hops, so that the invoice is still issued; a payer then learns the
node id, which an offer without paths shows anyway.

When one of the invoice's payment paths starts at this node, because this
node is the issuer's channel peer, the router processes its own hop of the
path and pays on through that channel, splitting the payment into parts
when it has to. The same holds for a BOLT 11 invoice with blinded paths,
whichever way it is paid.

## From the dashboard

The StartOS and Umbrel packages ship a dashboard that does the same without
the command line. Its Lightning wallet card's Receive screen has an Invoice
/ Reusable offer switch: the offer form takes the description a pool
mandates, the amount (optional) and an expiry, and shows the minted offer as
a QR code and a string to copy. The Send field takes an offer next to an
invoice; the dashboard fetches an invoice for it, shows what the issuer
will be paid, asks for an amount when the offer leaves it open, and pays on
confirmation. A failed payment keeps the fetched invoice, so a retry pays
that invoice rather than fetching another. The Lightning offers page off the
wallet menu lists every offer the node minted with its QR code and
payments, and disables or enables it.

## Decoding

```
lncli offer decode lno1...
```

decodes an offer, an invoice request (`lnr1...`) or an invoice (`lni1...`)
and reports whether it names this chain, whether it passes the checks a
payer makes, and whether this node minted it. An offer that names no chain
is, by BOLT 12, for the chain that starts at the shared genesis block, so on
mainnet it is reported as for this chain (and on testnet, signet or regtest
as not).

## What the node does with a request

A request is served only when the offer it mirrors verifies as this node's,
it arrived the way the offer requires (over one of the offer's blinded
paths when it has them, and not over a blinded path when it has none), and
the offer is enabled and unexpired. A request that fails a check gets an
`invoice_error` with a short message; one for an offer that is not this
node's, or that came the wrong way, is ignored. A repeated request gets its
earlier invoice back rather than a new one, while that invoice lasts.

Requests without a reply path are ignored, since nothing could be sent
back. Limits keep a flood from filling the node's database:

- one request a second from any one peer (a burst of five);
- one new invoice a second for any one offer (a burst of ten), so a flood
  naming one offer leaves the others served, until the bound below is
  reached;
- five new invoices a second across all offers (a burst of twenty);
- at most 2000 invoices issued for offers and still payable at once. While
  that many are outstanding, requests for every offer are refused until some
  expire, at most an hour: a long flood can make offers unavailable for a
  while, but cannot fill the node's disk;
- two `invoice_error` replies a second, across all peers.

Only a valid request that needs a new invoice counts against the limits
shared with others, so neither malformed requests nor repeats use them up.
A requester over a limit is told so, now and then, rather than left to time
out.

Invoices issued for offers are payable for an hour and carry the node's
usual blinded payment paths, under the `routing.blinding.*` settings. Each
invoice is an invoice in the node's registry like any other. A week after an
unpaid one expires, the node deletes it from the registry along with the
record the offer layer keeps for it.

## Settings

Onion messages are on by default. With `protocol.no-onion-messages` the
node still mints offers but cannot serve or pay them: it says so at start,
and fetching or paying is refused with "onion messages are disabled".

The sub-server is built with the `offersrpc` build tag, which the release
builds carry. Its RPCs are under `offersrpc.Offers`, and over REST under
`/v2/offers`. The macaroon entities are `invoices` for minting, listing and
decoding, `offchain` read for fetching and `offchain` write for paying.

## Reaching the node

A pool's invoice request arrives as an onion message from a node that has
no channel with this one. lnd drops onion messages from such peers by
default (its channel-presence gate); here that gate is off, and the onion
message rate limiters bound what any peer can send. `protocol.onion-msg-channel-gate=true`
turns the gate back on. Requests this node sends carry a reply path that
starts at this node whenever the request goes straight to the node it is
for, so the reply meets no other node's gate.

## Compatibility

The offer, request and invoice formats follow BOLT 12 as implemented in
LND, Core Lightning and LDK, with this chain's hash in `offer_chains` and
`invreq_chain`. The onion messages follow BOLT 4. Which pools pay to offers
on this chain, and what description they ask for, is the pool's to say.

Core Lightning (`privkeyio/lightning`, from `v26.06.8-blake2b.5`) parses the
new block headers, sets `option_blake2b` at 512 in `init` and in its BOLT 11
and BOLT 12 artifacts, and carries the gossip floor at the activation height,
so the two nodes peer and each refuses the other's artifacts only when they
come from a node that has not upgraded. Both keep the shared chain hash and
the ordinary BOLT 11 prefixes, and that is deliberate on both counts: neither
is what says whether a node has upgraded. The patch series once kept under
`contrib/cln-chain-identity/` is how the gossip floor started; it has since
landed upstream, extended, as `privkeyio/lightning#1`.

The regtest lab has the two peer both ways, open a channel from each side,
pay each other's BOLT 11 invoices and BOLT 12 offers, route a payment through
a Lightning Fork node, and close cooperatively and by force. The flag-day
scenarios (`make flagday` and `scenario-flagday-upgrade.sh`) run against the
released `v26.06.8-blake2b.5` binaries, including a channel opened on the
earlier feature bits that resumes and closes with unified signatures after
both sides upgrade.
