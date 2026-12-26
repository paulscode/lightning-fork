# Lightning Fork on the Bitcoin BLAKE2b chain

Lightning Fork is a fork of `lnd` that follows the Bitcoin BLAKE2b chain: the
Bitcoin Knots v29.4.1 hard fork that replaced SHA256d proof of work with
BLAKE2b at mainnet height 961640 on 2026-08-30. This document is what a node
operator needs to know about how it differs from `lnd`, and why.

## What the chain changed, and what it did not

Four consensus changes shipped together:

- BLAKE2b proof of work, permanent.
- A 164-byte "header v2" block header (the classic 80 bytes followed by 84
  bytes of new fields), signalled by the top bit of the version word.
- An opt-in signature hash flag, `SIGHASH_UNIFIED`, permanent.
- Temporary data limits ("RDTS"): an 800,000 weight-unit block cap and
  script restrictions, expiring by median time past on 2027-09-01.

Three things deliberately did **not** change: the genesis block, the address
format (`bc1...`), and key derivation. Every hard problem below follows from
that. A node which has upgraded and one which has not share one genesis hash,
one network name and one address format, so nothing a Lightning node normally
checks can tell them apart.

## Chain identity

`lnd` identifies a network by its genesis hash: in the `init` handshake, in
`open_channel`, in gossip, in channel backups. This is Bitcoin, continuous
since 2009, with its proof of work changed and nothing else — so that hash is
the same one a node which has not upgraded carries, and on its own it would
make the two indistinguishable. The failure would not be an error message but
funds sent somewhere they cannot be settled.

So `chain_hash` stays the genesis hash both sides share, and the answer is
given in the four places it actually matters:

| What | Value | Used for |
| --- | --- | --- |
| Genesis hash and BOLT `chain_hash` | unchanged, and the same value a node which has not upgraded uses | `init` networks, `open_channel`, gossip, channel backups. **Says nothing about which rules a node follows, anywhere.** |
| `option_blake2b`, bit 512, even | set in `init` and `node_announcement` | Peering. A node that does not know the bit must hang up, per BOLT 1 |
| Gossip height floor | 961,640 (testnet4: 150,308) | `channel_announcement` below the activation is ignored; a channel below it already in the graph is treated as unannounced |
| `option_unified_sigs`, bit 514 | inside `channel_type` | Channels: both sides sign with `SIGHASH_UNIFIED` set |
| `option_blake2b` in the `9` field and the BOLT 12 vectors | bit 512, even | BOLT 11 invoices, and BOLT 12 offers, invoice requests and invoices. A payer which has not upgraded refuses them on the unknown even bit rather than attempting a payment it could not settle |
| Watchtower `Init` bit 512, even | set by every tower and client | Watchtower sessions. A tower which has not upgraded refuses on the unknown even bit, and this node refuses a tower or client that does not set 512 or 513 |

The bit numbers, the height floor and the unified signature hash are specified
in [lightning-blake2b/bolts](https://github.com/lightning-blake2b/bolts),
shared with privkeyio's Core Lightning:
[bolts#3](https://github.com/lightning-blake2b/bolts/pull/3) (512/513) and
[bolts#1](https://github.com/lightning-blake2b/bolts/pull/1) (514/515 and the
gossip rules), both merged on 2026-09-29. Earlier
builds emitted 68 and 70, which were never allocated to anything; moving to the
allocated pair is a flag day, because a build on either pair refuses one on the
other in both directions.

Two designs have been withdrawn: a `chain_hash` of its own, until
2026-09-17, and a BOLT 11 invoice prefix of its own, until 2026-09-19.
`docs/blake2b-chain-identity.md` section 8 explains both and what to do if you
ran either.

Consequences:

- **An invoice is not refused on its prefix any more.** This daemon used to
  mint `lnblake...` and refuse `lnbc...`; that was withdrawn, because the
  prefix is BOLT 11's currency field and a change of proof of work is not a
  change of currency. Both sides mint `lnbc...`, so an invoice from either
  decodes on either. What answers the question is `option_blake2b` as an even
  bit in the `9` field, which this daemon now sets and privkeyio's Core
  Lightning sets too. A payer which has not upgraded cannot read the bit and
  refuses the invoice outright, rather than failing later for want of a route.
  Invoices this daemon minted under the old prefix still decode, so that
  `listinvoices` keeps working across the upgrade.
- A node which has not upgraded never gets as far as sending `open_channel` or
  gossip: it disconnects at `init` on bit 512. A peer that stays connected
  without setting 512 or 513, such as a client that speaks the wire protocol
  only to reach a node's RPC, is kept, as BOLT 9 requires, but no channel is
  opened with it in either direction: `open_channel` from it is answered with
  `peer does not set option_blake2b`, and `openchannel` to it fails the same
  way. Its announcements would not be
  ignored on `chain_hash` grounds if they did arrive, because it sends the
  same `chain_hash` this node does; what covers them is the height floor for
  pre-activation channels and the funding output lookup for the rest.
- BOLT 12 artifacts are answered the same way. An offer names chains by
  `chain_hash`, so one written by a node which has not upgraded reads as valid
  and for this chain. `option_blake2b` is set in `offer_features`,
  `invreq_features` and `invoice_features`, and this node refuses an offer,
  request or invoice that does not carry it. See "Offers" in
  `docs/blake2b-chain-identity.md`.
- Channel backups (`channel.backup`) written by this daemon carry the shared
  chain hash, and backups written before the change carry the old value; both
  are accepted, per network. A backup from a Bitcoin `lnd` carries the same
  value too, so what keeps its channels out is `option_unified_sigs` in the
  channel type rather than the hash.

### The `init` networks list

BOLT 1 lets a node list the chains it serves in its `init` message. Core
Lightning sends it and drops a peer with no chain in common; `lnd` never
implemented it. Lightning Fork always sends its chain hash, and disconnects a
peer that lists chains without ours among them.

Since `chain_hash` is shared, that check says nothing about whether a peer has
upgraded; it only keeps out a node on some third chain entirely. Bit 512
answers it, and answers it from the other side, so it works whatever this node
is configured to do.

A peer that sends **no list at all** is kept. It used to be disconnected, on
the reasoning that `lnd` never sent the field so a silent peer was probably a
stock `lnd` node which had not upgraded. That was a heuristic standing in for a
mechanism: sending the list is optional in BOLT 1, so it also dropped client
applications that speak the wire protocol only to reach a node's RPC.
`--require-peer-networks` restores the old behaviour for an operator who wants
it. `--allow-peers-without-networks` is accepted and ignored, so a
configuration written before the change still starts.

## The activation-header check

Before the chain backend is used, and every five minutes afterwards, the
daemon reads the block header at the activation height from its Bitcoin node
and requires:

1. that the header is 164 bytes and carries the header-v2 bit;
2. that the block id this daemon computes for it is the id the node reports;
3. on mainnet, that the id is the pinned activation hash above.

Any failure, including an RPC error or a node that cannot serve the block,
is a refusal: the daemon does not start, or stops if the node changed chains
under it. A node that reports another network in `getblockchaininfo` (a
signet or regtest node behind a mainnet configuration) is refused at once
rather than waited for, since it would never reach the activation height. "Cannot tell" is never "probably fine". Only ordinary chain data is
used, so any node on either chain can answer.

The outcome is written to `chain-identity.json` next to `channel.backup` in
the network's data directory (for example
`~/.lnd/data/chain/bitcoin/mainnet/chain-identity.json`), so a wrapper can
show it before the RPC server is reachable. `--bitcoin.chain-identity-file`
moves it to any absolute path, for a wrapper that should read the outcome
without being given the directory that holds the wallet and macaroons. Once
confirmed, the file also carries `reduced_data`, the state of the chain's
temporary block-size reduction as the node reports it (`active`, `height`,
`expiry_time`), refreshed with every re-check and logged when it changes:

```json
{
  "state": "confirmed",
  "network": "mainnet",
  "chain_hash": "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
  "activation_height": 961640,
  "activation_hash": "0000000000000050c1e5f69672f459293be14f46e5a494e7a8c8541396f18eeb",
  "updated_at": "2026-09-12T23:00:00Z"
}
```

`state` is one of `waiting` (the node has not reached the activation height
yet; `node_headers` says where it is), `confirmed`, `refused` (`reason` says
why), or `skipped` (integration builds only).

Note that `lnd` unlocks the wallet before it builds the chain backend, so the
check runs after wallet creation or unlock.

## Upgrading past the chain_hash change

Releases `0.21.3-beta-blake2b.6` through `.9` advertised a `chain_hash` of
their own. Builds after 2026-09-17 advertise the genesis hash both sides
share. Two things follow, and an operator with channels needs both of them
before upgrading.

**Your channels are migrated, but back up first.** lnd keys channels by chain
hash, so a node that opened channels under the old value would otherwise fail
to start with `no chain bucket exists`. Channeldb migration 36 moves them, and
moves the resolver reports of closed channels with them. Migration 37 moves the
rest of what was stored under the old value: the contract resolutions and
timelocked outputs of a channel that is closing, without which a close in
progress at the upgrade would never be swept, and the chain hash each channel
in the graph records. Neither does anything on a database that never held such
state. It is one way: once migrated, the older release refuses to open the
database at all. lnd takes no backup of its own
before a migration, so copy `channel.db` out of
`data/graph/<network>/` while the node is stopped, before starting the new
build. If the migration finds anything it does not recognise it stops and
changes nothing, because the whole of it runs in one transaction.

**Upgrading is a flag day for whoever is on the other end of a channel.** While
one end has upgraded and the other has not, the two cannot peer at all: they
disagree about `chain_hash`, and the upgraded one sends an even feature bit the
other does not know. The channel stays intact and stops being usable until both
ends move, then resumes. Nothing in the migration can change this; it is what
changing a chain identifier costs. If you have channels, agree a time with your
peers rather than upgrading and hoping.

**Gossip signed before the change is kept, and signed again.** A public
channel's `channel_announcement`, and every `channel_update` made before the
upgrade, were signed over the old value. A node checks such a message under the
current chain hash and, failing that, under this network's old one and nothing
else, and takes a message that names the old value as naming this chain, so
those channels stay in its own graph and can be routed through.

It does not pass them on. Only this fork can check such a signature: every
other implementation checks it over the message as sent, and Core Lightning
answers each one with a `Bad node_signature` warning. From
`0.21.3-beta-blake2b.14` an announcement whose proof holds only under the old
value is kept out of what the node broadcasts and serves to peers, and so are
updates for such a channel: served ones, and other nodes' relayed ones. The
node's own updates for one of its channels are still broadcast, since the
peer on the other end routes by them.

Instead the channel is announced again. At startup the node finds every
channel of its own whose proof was made under the old value and signs its
half of a new one, over the message as it is sent now; when its peer, also on
`.14` or later, does the same, the new proof replaces the old and the channel
is announced to everyone. A peer on an earlier release, which still holds the
old proof as complete, answers with the whole old announcement; that fails the
check a replacement must pass, and the old proof stays until the peer
upgrades. A
node that learns a third party's channel this way replaces the old proof it
held with the new one. Channel updates need none of this: a node signs a fresh
one at least every two weeks, so any made before the change have long been
replaced.

Neither applies to a node with no channels, which can be upgraded whenever.

## Backends

`bitcoin.node=bitcoind`, pointed at a Bitcoin Knots v29.4.1 or later node
which has upgraded, and `bitcoin.node=neutrino` are supported. `btcd` cannot
follow the BLAKE2b proof of work and is refused at configuration time.

### neutrino

`neutrino` validates BLAKE2b proof of work itself (btcd's `blockchain`
package, from the network's `Blake2bHeight`). A peer serving the SHA256d chain
is refused at the activation height, where its headers are still v1, and is
banned for 48 hours (lnd sets neutrino's ban duration to that, whatever
`neutrino.banduration` says) so it is not dialled again meanwhile. A peer
named in `neutrino.connect` or `neutrino.addpeer` is only disconnected, with
an error saying what to check, so a wrong setting here (a regtest activation
height) cannot lock out your own node. On mainnet the light client also gets a
checkpoint at block 961640 with the activation block's hash, and once its
headers reach that height the same chain-identity check as with `bitcoind`
runs against them and writes `chain-identity.json`.

Peers: neutrino needs peers serving compact block filters, that is Knots nodes
on the BLAKE2b chain with `blockfilterindex=1` and `peerblockfilters=1`.
Mainnet and testnet4 use the SHA256 chain's DNS seeds, which return almost only
nodes on the SHA256d chain, so `neutrino.connect` is required there; `neutrino.addpeer`
alone is accepted with a warning, since it still mixes in seed peers. Point it
at your own Knots node if you have one.

What a light client does not check: it validates headers and proof of work,
not transactions or scripts. Neither the unified signature hash rule nor the
long coinbase maturity is enforced by it. With this chain's small hashrate a
miner can feed a neutrino node an invalid block more cheaply than on Bitcoin,
which is another reason to `neutrino.connect` to a Knots node you trust.

Channel announcements are checked against the chain by default on this fork
(`neutrino.validatechannels` defaults to true); `routing.assumechanvalid=true`
turns that off.

Fees: neutrino has no node to estimate fees from, so mainnet needs `fee.url`.
The public fee estimators follow the SHA256d chain; use one that serves this
chain.

On regtest and simnet `bitcoin.blake2b-activation-height` is required as with
`bitcoind`. On testnet4 neutrino uses btcd's built-in 150308, which
`bitcoin.blake2b-activation-height` overrides. Importing headers from a file
(`neutrino.blockheaderssource`, `neutrino.filterheaderssource`) is not
supported: the import reads 80-byte headers only.

## Configuration

| Option | Meaning |
| --- | --- |
| `bitcoin.blake2b-activation-height=N` | Required on regtest and simnet; must match the node's `-testactivationheight=blake2b@N`. On testnet4 it overrides the node-reported height, and the gossip floor, which is otherwise 150,308 as the spec fixes it. Refused on mainnet. |
| `bitcoin.chain-hash-override=<hex>` | Regtest only: advertise this chain hash instead of the built-in one, for interoperability testing. |
| `require-peer-networks` | Off by default; see above. Disconnects peers that send no networks list. `allow-peers-without-networks` is accepted and ignored, so configurations written before this still start. |
| `change-address-type=p2wkh\|p2tr` | Empty by default: lnd's own choice for each address it makes for itself (P2TR for the change of sends and channel opens and for sweeps, P2WKH for a splice's change, P2TR or P2WKH for a cooperative close depending on the peer). Set, every such address is of that type: the change of `SendCoins`/`SendMany`, channel opens, splices and `sendall`'s reserve, the sweeps of closed channels and anchors (and so `BumpFee`'s), cooperative close addresses (P2TR only with peers that allow any segwit version; P2WKH otherwise), the upfront shutdown address and the watchtower's reward address. `FundPsbt` keeps its `change_type` (P2WKH unless asked), and a splice request's `change_type` overrides it. |

Everything else is `lnd` as documented upstream. Data directories, macaroon
paths, `lncli` and the RPC surface are unchanged; `lncli getinfo` reports
`chain: bitcoin`, `network: mainnet` and a version string ending in
`-blake2b.<n>`.

## Replay protection

Coins that existed before height 961640 exist on both chains, and a
signature made the ordinary way is valid on both: a transaction spending
such coins on one chain can be copied to the other, where it spends their
twins. The BLAKE2b chain's answer is an opt-in signature hash,
`SIGHASH_UNIFIED` (hash type bit `0x20`): a signature that carries it
commits to a message no other chain computes (a BIP341-shaped message under
the tag `UnifiedSighash`, covering every spent output and a script type
byte), so it is invalid anywhere the fork is not active, and the bit itself
is committed to, so it cannot be stripped.

Lightning Fork opts in for everything it signs alone: on-chain sends from
its wallet, channel funding inputs it contributes, sweeps of its own outputs
after a close, second-level HTLC transactions it broadcasts, justice
transactions it broadcasts itself, and anchors. Those transactions cannot be
replayed on the SHA256d chain, whichever coins they spend. Taproot key-path
spends, which normally carry no hash type byte, carry `ALL|UNIFIED` (`0x21`)
and are one byte longer.

Signatures a peer verifies are a different matter, because both sides have to
compute the same digest: commitment signatures, the HTLC signatures exchanged
with the peer, and cooperative closes. Those follow the channel type. A channel
that negotiated `option_unified_sigs` signs them `0x21`, or `0xa3` for the
peer's half of a second-level HTLC on an anchor channel; a channel that did not
signs them the way BOLT 3 already says, so a peer that has never heard of the
opt-in stays able to verify.

That channel type is what closes the replay hole for bilateral signatures, and
BOLT 2 now requires it on every new channel: a node that signs under the
opt-in, which is every node on mainnet, opens no channel without it and fails
an `open_channel` whose `channel_type` lacks it or that has none. A peer that
cannot sign under it can still connect, route and keep the channels it has, but
gets no new one. It is not the only
thing standing in the way, though, for a channel this node funds. Its funding
inputs are signed with the opt-in like every other on-chain spend, so the
funding transaction cannot be replayed on the SHA256d chain and the funding
output never exists there, whichever coins paid for it. Nothing is left on that
side for a cooperative close or a revoked commitment to spend, even on a
channel type without the opt-in. The exceptions are funding transactions this
node does not sign: one signed elsewhere without the bit and let through with
`--bitcoin.allow-legacy-sighash`, see below, and a channel opened with a
`chan_point_shim`, whose funding transaction is built and broadcast entirely
outside this node and is never checked here.

Simple taproot channels, which are off by default (`--protocol.simple-taproot-chans`),
never carry `option_unified_sigs`, and neither does the taproot overlay type
Taproot Assets channels use. Their commitment and closing signatures are
MuSig2 partial signatures under `SIGHASH_DEFAULT`, which has no hash type byte
to carry the bit, and opting them in would be a change to the wire format that
nobody has specified. Under the requirement above a node that signs under the
opt-in therefore neither opens nor accepts a new one, until that change is
specified; one opened earlier keeps working, bound to this chain by its
funding transaction alone.

The justice transactions handed to a watchtower are signed the legacy way,
because the tower reconstructs their witnesses without a hash type byte. That
is safe for a reason worth stating: such a transaction spends an output created
by a commitment transaction that was itself signed with the opt-in, so on the
SHA256d chain that output does not exist and there is nothing to replay
against.

What does matter is which chain the tower watches. A tower learns it only from
the genesis hash in the watchtower `Init` message, which does not tell the two
apart, so up to `.13` a client would open sessions with a stock SHA256d tower,
and that tower would watch a chain where the breaches it guards against never
appear. From `.14` every tower and client of this fork sets an even bit 512 in
its `Init`: a stock tower or client refuses it at the handshake, and this node
refuses one that sets neither 512 nor 513. A tower running an earlier Lightning
Fork release does not set it either, so update a tower together with its
clients.

A channel funded before the fork is the one thing this cannot protect: its
funding output exists on both chains, and its commitment transactions carry
the protocol's hash types. The daemon lists every such channel at startup,
at WARN, with the advice to close it and open a new one, which this node funds
with the opt-in and so cannot be replayed, whatever coins pay for it. Restoring a stock LND seed here recovers the on-chain wallet
only; its pre-fork coins are the same keys on both chains, and spending them
here with the opt-in leaves their SHA256d twins untouched.

The opt-in is on by default and cannot be turned off on mainnet
(`--bitcoin.no-unified-sighash` is accepted on regtest, simnet and testnet4
for interoperability testing; a development build, which does not opt in,
refuses to start on mainnet). The hash type comes from the chain, not from
the request: a PSBT input that declares nothing or one of the usual
defaults is signed with the opt-in, and one that declares any other hash type
(`SIGHASH_ALL|ANYONECANPAY`, `NONE`, `SINGLE`) has the bit added, which keeps
what it commits to. That holds whether the wallet funds it, signs it, or
finalizes it, and whether the input carries a witness UTXO or only the
transaction it spends; what the wallet has signed is checked again before it
is handed back. In a PSBT workflow the party declaring a hash type is often
the counterparty, and a declaration without the bit would otherwise get it a
signature replayable on the SHA256d chain. A PSBT or funding
transaction that arrives with signatures made elsewhere without the bit,
partial or already finalized, is refused, since the whole transaction
would be replayable; `--bitcoin.allow-legacy-sighash` overrides that for an
operator who knows the coins exist on one chain only.

A node used as the remote signer for a watch-only Lightning Fork must run with
`--bitcoin.allow-legacy-sighash`. The watch-only node decides every hash type,
and asks for the legacy one on purpose in two places: the justice signatures
it hands a watchtower, and the commitment signatures of a channel opened
without `option_unified_sigs`. A signer that raised those to the unified hash
would return signatures over a digest nobody checks against, so the watch-only
node compares the hash type of every signature it gets back with the one it
asked for, and refuses a mismatch with a message that names this option.

The option turns the PSBT opt-in off for everything that node signs, not only
for what the watch-only node asks: its own `FundPsbt`, `SignPsbt` and
`FinalizePsbt` calls sign with whatever hash type a PSBT declares, plain
`SIGHASH_ALL` included, and those transactions are replayable on the SHA256d
chain. Keep a remote signer for signing only, and spend from the watch-only
node, whose sends opt in before they reach the signer.

A splice works with a remote signer the same way: the watch-only node asks for
the shared input's signature with the `0x21` hash type, compares the hash type
it gets back, and checks the signature against that digest before its
`tx_signatures` leave, since after that the splice can't be dropped. A
signer that applies a policy to what it signs (rather than signing what the
watch-only node asks) has no rules for splices, and would need them before
it can take part in one.

Two things stay as they were. Bare and P2SH inputs, which the wallet never
hands out addresses for, are signed with `SIGHASH_ALL`: the legacy signer
has no way to opt in, and a legacy digest with the bit appended is what
the chain rejects. Sweeps whose descriptors were stored before this
version keep the hash type they were stored with, which the chain still
accepts; they opt in once the channel they belong to is resolved and new
descriptors are written.

## Long coinbase maturity

Knots 29.4.2 deployed a temporary rule
([bitcoinknots/bitcoin#419](https://github.com/bitcoinknots/bitcoin/pull/419))
that raises the wait on newly mined coins from 100 blocks to 6480, roughly 45
days at a ten minute block target, for coinbases from block 973440. Knots 29.4.3
(#468) keeps that for those coinbases and holds every coinbase from block 979919
on for 180 days, 25920 blocks, until RDTS expires: a coinbase whose block's
parent has a median time past at or after 2027-09-01 needs 100 again. Knots'
release notes say the wait may be extended to 350 days, and made contingent on
mining through the miner's own DATUM Gateway.

**Open channels are not affected.** A Lightning transaction spends the P2WSH
funding output, not a coinbase, so the rule never touches a commitment, an HTLC
or a close. There is nothing to do about existing channels and no reason to
close one over this.

### The rule has two faces

Consensus refuses a spend only for coins mined at or after a rule's start
height, and the 45-day rule only inside its deployment window (spends included
from block 973440 to 979919). Relay is blunter: an upgraded node requires 6480
blocks of *every* coinbase mined before block 979919, whatever height it was
mined at, and keeps requiring it after that window closed; a coinbase from block
979919 on needs 25920. Knots' own wallet follows relay rather than consensus.

Two consequences that surprise people:

- A coinbase mined well before the fork, buried 200 blocks deep, is a
  consensus-valid spend that no upgraded node will relay.
- The relay rule is not gated by the tip's height, only by the coin's. A node
  starts enforcing it the moment it is upgraded, not at the flag day.

### What this node does

A channel funded by a coinbase transaction is refused by the side that did
not fund it, as BOLT 2 requires of a node following these rules: once the
funding confirms, `funding/manager.go` forgets the channel and tells the peer,
the way it does when a funding never confirms. For the whole relay wait no
commitment transaction of such a channel could be broadcast while its HTLCs
expired, and the node not funding it has nothing in it to lose, unless the
funder pushed it an amount at opening (`push_amt`), which it gives up with the
channel. Zero-conf channels are exempt, since they already rest on trust in
the funder.

As the funder, the coinbase is this node's own, and `funding/manager.go`
waits the relay depth, not the consensus depth, before marking the channel
usable. Waiting the shorter of the two would let you open a channel whose
commitment and close transactions cannot relay, and a channel you cannot
close on time is worse than one you cannot open yet. A peer following these
rules refuses such a channel anyway, so in practice the coins are better
spent on an ordinary channel once they mature. The depth comes from
`chaincfg.Params.RelayCoinbaseMaturityAt(height)` in btcd-blake2b, for the
height the coinbase was mined at, which returns the ordinary 100 blocks on any
network without the deployment.

The wait is for the chain to reach a height, not for a confirmation count.
That is not a style choice: `chainntnfs` refuses any confirmation request
above `MaxNumConfs`, which is 144, so asking for 6480 or 25920 fails the registration
and leaves the channel pending for good with one line in the log. Builds up
to and including `0.21.3-beta-blake2b.10` had exactly that bug; it was found
by running the rule for real rather than a scaled stand-in, which is the whole
argument for doing so.

### The node's own wallet

The wallet spends a coinbase output only once a spend of it will relay: on
mainnet 6480 confirmations for a coinbase mined before block 979919 and 25920
for one from it, not 100. Coin selection happens inside
`github.com/btcsuite/btcwallet`, which upstream filters every coinbase output
against one `chainParams.CoinbaseMaturity`. One number cannot hold both depths,
so lnd builds against a btcwallet fork
([paulscode/btcwallet-blake2b](https://github.com/paulscode/btcwallet-blake2b),
`wallet/coinbase_maturity.go`) where every spendability decision asks
`Wallet.CoinbaseMaturity`, the depth for each coinbase's own height from
btcd-blake2b's `RelayCoinbaseMaturityWithEnd`, and leaves `CoinbaseMaturity`
at 100. lnd asks the same method for the transaction list, the maturing
coins and a coinbase-funded channel.

Once RDTS has expired, a coinbase mined from the first block whose parent's
median time past reached 2027-09-01 needs 100 blocks again, as in Knots. The
wallet finds that block itself, by the same binary search Knots does over the
chain backend's headers, once a new block's time comes within two hours of the
expiry; until it has, and after a reorg until it finds it again, every
coinbase keeps the long depth, so a coin is never offered early.

Every path that selects coins follows: `SendOutputs`, `CreateSimpleTx`,
`FundPsbt`, `ListUnspentWitness`, and so channel opens funded from the node
wallet. Until then the coin is in none of the wallet's spendable balances,
the same as a coinbase younger than 100 blocks anywhere else;
`lncli walletbalance` reports it as `immature_coinbase_balance`, and it becomes
spendable at the relay depth, when it counts in the wallet's balances again.

To see when: in `lncli listchaintxns` a block's reward is marked `coinbase`,
with `spendable_height`, the first block a spend of it can be mined in. The
wallet offers it once the chain is one block short of that. `lncli listunspent
--include_immature` lists the rewards still maturing, marked
`immature_coinbase` with the same `spendable_height`, after the spendable
coins; without the flag they are left out, as callers take every listed coin
to be spendable.

Releases up to `0.21.3-beta-blake2b.12` offered such a coin after 100
confirmations, and releases up to `0.21.4-beta-blake2b.21.2` after 6480 for
a coinbase from block 979919. A send or channel open built from it was refused
by the first node it reached; nothing was lost, the operation failed.

## Resizing channels (splicing)

A channel can take more funds from the wallet, or give some of its balance
back, without closing: the funding output is spent by a splice transaction
that creates the channel's new one, and the channel keeps working while it
confirms. This follows BOLT 2's splicing (feature bits 62/63), the same
protocol the Core Lightning port speaks.

It is off by default. `protocol.splice=true` turns it on; the dashboard's
**Resize Channels** setting and StartOS's **Channel Settings** write it.
Turning it on raises the channel database to a version that releases
without splicing refuse to open, at the first start with it, so a node
that has run with splicing can't go back to an older version. Turning it
off again stops new splices; one already in progress finishes first.

What a splice needs:

- The peer supports splicing too, and is online.
- The channel has chain-bound signatures (`option_unified_sigs`). Taproot
  channels, and channels usable before their first confirmation, can't be
  spliced.
- The node is caught up with the chain.

From the command line:

```sh
lncli splice estimate in --chan_point=<txid:index> --amt=<sats>
lncli splice in  --chan_point=<txid:index> --amt=<sats> [--sat_per_vbyte=N] [--utxo=<txid:index> ...]
lncli splice out --chan_point=<txid:index> --amt=<sats> [--addr=<address>]
```

`--max` takes what the wallet can spend, or what the channel lets go,
after the fee. `--utxo` (repeatable; `outpoints` in the RPC) limits the
coins a splice in may spend to those: the amount comes from them, or with
`--max` all of them go in. The coins left out count towards what the
wallet keeps for fee-bumping its anchor channels' closes, so the chosen ones
needn't keep it back themselves. Change from a splice in goes to a new P2WKH
change address of the wallet (or of the type `change-address-type` sets), or a
P2TR one with `--change_type=p2tr` (`change_type` in the RPC); the estimate
weighs a change output of that type and says which in `change_type`. Without
`--addr` funds moved out go to a new address of the wallet (P2TR, or
`change-address-type`'s); a channel opened with a close address only moves
funds there.
The amount moved out is what arrives; the fee comes from this node's side
of the channel. `lncli listchannels` shows a splice in progress as
`pending_splice` (its state, confirmations and lock depth, the relay
status), and the last one that ended as `last_splice`.

**When it counts.** Both nodes send `splice_locked` at their lock depth:
six confirmations here, or the channel's own if larger; when the peer
adds coins, deeper, up to the depth of the hold on them below (36 by
default), the larger the coins it adds (their value, not only what it
leaves in the channel: a reorganisation double-spending any of them
undoes the splice). From then on the
channel is on the new funding output. The old one stays watched for 144
blocks in case of a reorganisation.

**Coins the peer put in.** A peer that adds its own coins could spend
them through this node once the splice locks and then reorganise the
chain to double-spend its inputs. Until such a splice has 36
confirmations (`protocol.splice-peer-input-confs`), HTLCs from the peer
that would draw on those coins are failed back with
`temporary_channel_failure`. Payments to the peer, and the peer's other
funds, are unaffected.

**How much can be in flight.** A channel limits the total value of HTLCs
each side may have in flight at once (`max_htlc_value_in_flight_msat`),
set at opening from the channel's size. A splice now raises it with the
new capacity (lightning-blake2b/bolts#20): each node says in the splice
what it will accept, as it would at opening for the new size, and it takes
effect at the first reconnection after the splice locks, with the new
reserves. It never goes down. A limit set lower at opening (an `openchannel`
`--remote_max_value_in_flight_msat`, or a channel acceptor) is raised by the
next splice to the usual one for the new size.

- This node accepts up to its new value from any peer once the splice
  counts.
- It offers up to the peer's new value only to a peer that applies these
  values itself (feature `splice-inflight-cap`, bits 516/517). Earlier
  Lightning Fork releases recorded the values but kept holding the peer to
  the opening's, so with them this node keeps to the opening's too.
- On the connection the limit rises at, this node's own new HTLCs keep the
  earlier one; from the next, they go up to the new one (from the one
  after, when the splice locks as the two reconnect), and a
  `channel_update` whose `max_htlc` was the earlier limit is sent again with
  the new one. A `max_htlc` you set to something else stays as you set it,
  and `lncli updatechanpolicy` can now set it up to the new limit (on the
  connection the limit rises at, only up to the earlier one).
- A `max_htlc` held to the channel's capacity rather than to the peer's
  limit, as with a Core Lightning peer, whose limit is above the capacity,
  rises with the capacity after a splice-in, from the connection after the
  splice locks, so the channel's own payments can use the new size in one
  HTLC. It goes no higher than the limit this node's HTLCs keep to.
  Channels spliced before this release follow at their next connection.
- If the peer stops applying the values (it goes back to an earlier
  release, or turns splicing off), this node's new HTLCs keep to the
  opening's limit again, while the ones already in flight stay valid, and
  a `max_htlc` it raised goes back to the opening's (unless you set
  `min_htlc` above that, when it stays as it is).
- `lncli listchannels` shows, under `local_constraints`, the limit this
  node's own new HTLCs keep to on the current connection, and the reserves
  in force there, which a splice can change before the next commitment
  stores them.
- Going back to an earlier release keeps the higher limits already applied
  for the peer's HTLCs and this node's.

Only splices made while both nodes ran Lightning Fork 0.21.8-beta-blake2b.24.4
or later carry these values; a channel spliced before keeps its opening limit
until its next splice.

**A node without output lookup.** A node on Neutrino can't check the coins
a peer adds to a splice, so it refuses a splice-in started by its peer at
`splice_init`, saying why. Splices it starts, and the peer's splice-outs,
work as usual.

**Replacements.** The peer may replace a pending splice, its own or one
this node started, at a fee rate at least as high (`tx_init_rbf`); the
Core Lightning port does so when its user splices while one is pending.
One that pays less in total is kept all the same: it won't relay, and the
transaction it replaces confirms instead. This node takes part: adding nothing to the peer's
splice, and to its own the same coins, or the same amount to the same
destination, paying for them at the new rate. Every transaction stays a
candidate until one confirms, which is then the splice. This node doesn't
start replacements itself yet.

**Not supported.** Funding a splice from a PSBT.
More than one splice of a channel at a time. Splices of the peer's that
take the channel above `maxchansize`.

**Limits.** Splices peers start are limited across the node: one per
peer, five in all, and a channel whose peer ended three without locking
within a day refuses more until the next day. A peer that breaks a splice
after this node signed it (bad signatures after ours, or an abort after
both sides signed) is refused further splices on that channel until a
restart.

**A failed splice.** When a coin in a splice is spent by another
transaction, six confirmations deep, the splice can never confirm:
`pending_splice` shows it as `dead`. It stays on the channel, as it does
on the peer's side, until the channel closes: the channel keeps working at
its old size, but no new splice can start, and what the splice was moving
out of this node's balance can't be sent in payments meanwhile. A
cooperative close works and pays out the full balance. If a
reorganisation takes the other transaction out and the splice confirms
after all, it locks as any. A splice the peer abandons after this node
signed it, before signing it itself, is shown as failed too, and kept, as
the peer could still publish it. The channel can then take no update
(the peer's commitments leave the splice out), so the node stops
sending payments and fee updates through it and closes it on its own:
cooperatively, or by force if payments were in flight, as those could
never be settled. If the peer still holds an earlier transaction of the
splice, signed by both, the node waits for that one to confirm instead,
and the channel then goes on as usual. Should the peer publish the
abandoned splice and it confirm in place of the cooperative close, the
node force closes on the splice's output.

**A stuck splice.** A splice transaction is offered to the backend again
at every block until it confirms. If its fee rate is too low to confirm,
and it pays this node an output (change from adding funds, or funds moved
to this wallet), that output can pay for a child with a higher fee:
`lncli wallet bumpfee --sat_per_vbyte=N <splice txid>:<output index>`.
The channel keeps working at its old size meanwhile.

**Channel reserves after a splice.** After a splice, each side's reserve
is 1% of the new capacity (or the opener's dust limit, if larger), as the
splicing text in the specification has it. It takes effect at the next
connection, not at the lock. Updates the peer sends again on that
connection were added under the old reserves, and a peer that completed
the lock from this node's `channel_reestablish` may keep the old reserves
for the whole connection. So on that connection the peer's updates are
accepted when the old reserves allow them, and on the next one until the
peer's first `commitment_signed` there; a resent HTLC doesn't close the
connection on every reconnection, and an HTLC under the old reserves
doesn't fail the channel. This node's own updates on that connection meet
both the new reserves and the old ones, so they can't trip a peer that
switches at a different point. When both nodes name a splice whose lock
completes as they reconnect, this node's updates also meet that splice's
reserves on its funding.

A peer that reconnects naming less than the lock it sent (after restoring
from a channel backup, or losing its record in a crash) keeps this node on
the new reserves, but its own updates are accepted on that connection
under the reserves of the transaction it named, or of the channel's
funding transaction if it named none or one this node doesn't know. This
node's own updates on that connection meet those reserves as well as the
new ones, as such a peer may hold them to the reserves it named.

The node keeps a small record per channel for this (the reserves applied
at each connection), from the first connection with this release on. A
channel spliced before that takes the reserve of the funding its last
splice replaced as the earlier one. The next splice ends the leniency,
except that on the connection at which the reserves changed the peer's
updates stay acceptable under the reserves from before the change for the
rest of that connection.

**Backups and towers.** A channel backup made after a splice carries the
channel's funding outputs in a trailer older versions skip, so a restore
on this version finds the channel on its current output; restored from a
backup older than a splice, the channel is flagged and the peer's
commitment found by the output it pays this node. Watchtower backups
cover the commitments on every funding output of a channel while a splice
is pending.

## A funding output spent by an unrecognised transaction

A channel's funding output can only be spent with both peers' signatures.
lnd recognises three kinds of spend: one of the channel's commitment
transactions, current or revoked, ours or the peer's; and a cooperative close
this node negotiated. Peers that support splicing can also spend it with a
splice, which moves the channel to a new funding output without closing it.

Up to `0.21.4-beta-blake2b.18` lnd took any spend whose first input had a
final or replaceable sequence number for a cooperative close, and any other
unknown spend for a peer's commitment it had lost track of. A splice is
neither. Treated as a close, the new funding output would no longer be
watched; treated as a lost commitment, lnd would start a recovery that sweeps
the wrong outputs.

From `0.21.4-beta-blake2b.19`, a spend is a cooperative close only if this
node sent or received a shutdown for the channel (both closers record it
before signing anything). A channel restored from a static backup has no
record of that, so for it the spend must also pay this node's wallet and
create no P2WSH output (a splice always creates one, the channel's new
funding output). A spend that is neither shaped like a commitment nor such
a close leaves the channel open but flagged `ChanStatusFundingSpentUnknown`:

- `lncli pendingchannels` lists it under `waiting_close_channels`, with
  `ChanStatusFundingSpentUnknown` in `chan_status_flags` and no closing
  transaction;
- its link is taken out of the switch as soon as the spend is seen, so no
  payment is sent over it;
- nothing is broadcast or swept for it, and `lncli closechannel` refuses it.

The likely cause is a splice made with a node that supports it, followed by a
move of the node's data, or a restore of its channel backup, to an older
Lightning Fork. Update
Lightning Fork from the StartOS Marketplace, the Umbrel App Store or the
release page; a version that recognises the spend clears the flag. As a last
resort, `lncli abandonchannel --i_know_what_i_am_doing` makes the node
forget the channel. Use it only
once you know what the spending transaction is: the channel may still hold
your funds on a new output, and a forgotten channel's funds are only
recoverable by hand.

## Verifying the constants yourself

```sh
bitcoin-cli getblockhash 961640
# 0000000000000050c1e5f69672f459293be14f46e5a494e7a8c8541396f18eeb
bitcoin-cli getblockheader $(bitcoin-cli getblockhash 961640) false | wc -c
# 329: 164 bytes of header as hex, plus a newline
curl -s https://mempool.guide/api/block-height/961640
```
