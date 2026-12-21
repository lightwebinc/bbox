# bbox user guide

How to send someone a private message that several independent hosts keep
for them, read your own box, acknowledge what you read, pay inside a
message, and be paid for answering questions. New here? Start with
[QUICKSTART.md](../QUICKSTART.md). Every command, flag and message is in
[usage.md](usage.md), every default and cap in [limits.md](limits.md),
running a host in [host.md](host.md), and the normative reference in
[spec.md](spec.md). Every key, txid, office and hostname below is
illustrative.

## 1. What this is

A mailbox someone else runs can lose your mail, show it to others, or claim
it never arrived, and you cannot tell which. bbox gives a box several
keepers and lets you check each of them. A sender seals a message to your
identity key and hands it to overlay hosts that carry your **office**. Each
host keeps a copy and answers questions about your box. Your client asks
every host it knows, checks every answer against block headers it chooses
itself, and shows you where they disagree.

What a host can do: withhold an envelope, which reading from several hosts
exposes. What it cannot do: forge an envelope, alter one, read one (the body
is encrypted to you), or answer one you acknowledged as if it were still
open. What is public: who wrote to whom, when, in which box, and how large
the envelope is.

What it costs: a sender pays about 6 satoshis an envelope at the default
fee, the network's rate (its share of a funding tree); a recipient pays the same for a receipt;
reading the box is free on every conforming host. A host may charge for
history (section 9).

## 2. Install

- **Go**: `go install github.com/lightwebinc/bbox/cmd/bbox@latest` (Go
  1.27.2 or later).
- **Release tarball**: a static binary for linux or darwin, amd64 or arm64,
  with `SHA256SUMS`, from the
  [releases page](https://github.com/lightwebinc/bbox/releases).
- **Container image**: `ghcr.io/lightwebinc/bbox` (the command),
  `ghcr.io/lightwebinc/bbox-host` (a host), and
  `ghcr.io/lightwebinc/bbox-devchain` (a local regtest chain for
  development); `make docker-build` builds them from a checkout. Mount a
  named volume at `/home/nonroot/.bbox` and pass settings as `BBOX_<KEY>`
  variables ([configuration.md](configuration.md)).
- **From source**: `make bbox` builds `bin/bbox`. The only direct
  dependencies are go-sdk and bcommon, both pinned.

`bbox -version` prints the version. `bbox doctor` reads your settings and
home and asks every configured endpoint whether it answers; it changes
nothing, and is the first thing to run when something is wrong.

## 3. Concepts

| Word | What it is |
| --- | --- |
| **Identity** | A key in a home (`~/.bbox`). It is your address: senders seal to it, hosts index your box by it |
| **Office** | `<name>_<suffix>`, for example `support_qzxkvbmwtr`: a readable name and ten random letters drawn once, so nobody else's office shares its topic `tm_bbox_support_qzxkvbmwtr`. Hosts carry offices; a recipient reads in one |
| **Box** | A label inside your office (`inbox` by default, or `invoices`, `alerts`...). A sender picks it; you list one box or all of them |
| **Envelope** | One message: a BRC-169 envelope signed by the sender's derived key, with the body, any payment and any references encrypted to you (BRC-78) |
| **Carrier** | The unmined transaction an envelope rides in. It spends one output of the sender's mined **funding tree**, so it verifies by SPV without paying for block space. One funding output carries one answered envelope, ever |
| **Receipt** | Your signed acknowledgement of up to 64 envelopes, itself a carrier on your own funding tree. Every host that applies it stops answering those envelopes as open |
| **Sweep** | A mined transaction that spends funding outputs. Every carrier on a swept output is retracted: honest hosts stop answering it. It is how a sender takes an envelope back |
| **Host** | An overlay host carrying the office's topic and the `ls_bbox` lookup service. A replica, not an authority |
| **Plane or unicast** | How a publisher reaches the hosts: once to a facade on the multicast plane, which delivers to every subscribed host and repairs loss; or to each host itself (section 11) |
| **Terms route** | A host's own HTTP listener for priced questions: BRC-104 authentication, a 402 with the price, a BRC-29 payment (section 9) |
| **Payee** | The identity a host is paid to. Payments are recorded by the host and settled by the payee (section 12) |

## 4. Configuration

Settings come from global flags, then `BBOX_<KEY>` variables, then the
config file (`$BBOX_HOME/config`, else `~/.bbox/config`), then defaults.
The file is one `key = value` per line; an unknown key is an error, never
ignored. The hosts have no default: a default would send your envelopes,
or your questions, to a server nobody configured. You need no node:

```text
# ~/.bbox/config
network      = main
office       = support_qzxkvbmwtr
facade       = https://host-a.example.com
hosts        = https://host-a.example.com,https://host-b.example.com
history_host = https://terms.host-a.example.com
```

Three chain services have public defaults on `main` and `test`:

| Key | Default | What it is |
| --- | --- | --- |
| `header_url` | `woc:main` | the header source every proof is checked against: the public WhatsOnChain API, every header's work checked here |
| `chain` | `woc:main` | where transactions, proofs and spends are read: WhatsOnChain. A proof it gives must verify against your headers; its word that an output is unspent is trusted |
| `settle` | `arcade:main` | where mined transactions go: GorillaPool's public arcade, its verdict held to the chain view's spends |

Your own services are better, and each is one setting:
`chain = asset:https://node.example.com` (a Teranode node, which removes
the trust in WhatsOnChain's "unspent"), `header_url =
bhs:https://headers.example.com` (a block-headers-service you run, with
`header_token`), `settle = arcade:https://arcade.example.com` (an arcade
you run), or `arc:`, `rpc:` and `tcp:` legs. On testnet set `network =
test`; the defaults become `woc:test` and `arcade:test`. The miner fee is
the network's rate, 100 satoshis per 1000 bytes (`fee_rate`), or the rate
the broadcaster publishes (`fee_source = arc`). The full table is in
[configuration.md](configuration.md).

## 5. Getting started

```console
$ bbox init
created /home/user/.bbox
identity     02c6...9a1e
fund address 1Kq3...Vb7 (main)
```

**Fund the home from your own wallet.** Send a small amount of BSV (10,000
satoshis is about fifteen hundred envelopes) to the fund address `init`
printed, from any wallet you hold coin in. When the payment has one
confirmation, import it by its txid. `fund -txid` reads the transaction
and its proof from `chain`, checks the proof against `header_url`, and
adds every output paying the fund address to the home's pool:

```console
$ bbox fund -txid 5e1f...77ab
imported 1 of 1 output(s) paying 1Kq3...Vb7, 10000 sat, mined at height 970041; pool 1 output(s), 10000 sat
$ bbox doctor                          # the pool, and every endpoint answering
$ bbox office new support              # once, as a recipient
office support_qzxkvbmwtr
topic  tm_bbox_support_qzxkvbmwtr
host   BBOX_OFFICES=support_qzxkvbmwtr
key    02f1...3b07
send   support_qzxkvbmwtr/02f1...3b07
link   bfinger link add contact bbox:support_qzxkvbmwtr/02f1...3b07
```

Or, without waiting for a block, hand over the payment as the BEEF your
wallet gives you: `bbox fund -beef payment.beef` (`-` reads standard
input; binary or hex). It needs no lookup at all: a mined payment's proof
is checked against `header_url`, and one not mined yet is taken when every
transaction it spends carries a proof and its scripts verify. Its coin is
spendable once it mines, which a later command notices by itself.
`-mined-only` (`fund_mined_only = true`) takes mined payments only.

**Or let your BRC-100 wallet pay.** With a desktop wallet on the same
machine, `bbox fund -pay 20000 -wallet json+http://127.0.0.1:3321` asks it
to pay the fund address (it may ask you to approve) and takes the payment
at once. `bbox withdraw -wallet ...` shows what it would pay back to that
wallet, and `withdraw -yes` pays it: only coin that is mined and free, to
the wallet's own key. Coin paid to one of your context keys goes back
with `withdraw -key KEY -yes` (or `-key all`), one transaction per key,
so the keys stay unlinked on the chain. Set `wallet_url` to skip the flag. To keep the
identity key itself in that wallet, set `wallet = wire:<URL>` before
`bbox init`, and check the identity it prints against the one your
wallet shows before you answer `y`; the home then holds only its coin pool
and state ([usage.md](usage.md#your-own-brc-100-wallet)).

`bbox fund` without `-txid` or `-beef` mines coinbase through a node's
`generatetoaddress`. Coinbase: only on a regtest chain you run
(development and tests); it is refused on `main`, and no public node
answers it. Use it only in the development sandbox
([QUICKSTART.md](../QUICKSTART.md)).

The office has a key of its own, which your wallet makes and which does
not name your identity (the coins that pay for its messages come from your
one pool, so a careful observer can still tie them to you): give senders the `send` line (`office/key`), or show it
under your bfinger name with the `link` line. The hosts that carry the
office you tell them out of band (or in a published profile). A host
operator adds the `host` line to the host's configuration. `bbox keys` lists
every key the home acts under.

## 6. Sending

```console
$ bbox send support_qzxkvbmwtr/03a1...77c2 -m 'the invoice is attached' \
    -ref https://files.example.com/inv-7.pdf,4f2a...9c1d,48211
sent    8b0e...12fa
office  support_qzxkvbmwtr
to      03a1...77c2
from    0247...e2aa
box     inbox
```

Each person you write to sees a different key of yours (`from`), made by
your wallet for them alone, so two people you write to cannot tell they
hear from the same sender; their replies come to that key, and `list` and
`read` read them. `-identity` (or `send_from = identity`) writes from your
identity key instead.

The message is at most 16 KiB; larger content goes by reference, with its
SHA-256 and length (and its key, when the file is encrypted), inside the
encrypted message. On the plane keep it under 6 KiB: a larger envelope is
more packets, which are lost more often over distance (`warning:` says so).

`send` checks its own message against the recipient's rules and its own
carrier against the host's before anything leaves the machine, so what a
host or the recipient would refuse is never sent. The carrier is written to
your home before it is published: if the command stops part way, `doctor`
names it and the next `send`, `ack` or `drop` publishes the same bytes
first. A second carrier is never made on the same funding output.

The same holds for a funding tree. If a command stops while it is minting
one, the next `send`, `ack` or `drop` asks the node what became of it and
tells you: `funding tree ... is recovered` when the tree reached the chain
(nothing is lost), or `... never reached the chain: its fee coin ... is
unspent and back in the pool` when it did not. You have nothing to do; if
the node cannot be asked, the command says so and the next one asks again.

## 7. Reading and acknowledging

```console
$ bbox list
2026-01-05T10:02:11Z  8b0e...12fa  from 02c6...9a1e  box inbox  1874B  [https://host-a.example.com, https://host-b.example.com]
1 envelope(s) in the inbox of support_qzxkvbmwtr, 2 of 2 host(s) answering
$ bbox read 8b0e...12fa
$ bbox ack 8b0e...12fa
acknowledged 1 envelope(s) in support_qzxkvbmwtr with receipt 1c7d...0b3e
```

Every host in `hosts` is asked; every envelope is checked (the host's own
admission rules, the signatures, SPV of its funding tree against your
`header_url`, the office, that it is to you) before it is shown. A host
that answers something that does not verify is named and nothing it
answered is shown (exit 3): what you see comes from the hosts whose
answers verify. Hosts that answer different sets are reported
host by host (exit 3); the union is shown, never merged silently.

**A host that lacks an envelope** another host has (it was off the plane,
or a unicast sender did not reach it) can be filled by anyone who holds
the envelope, since it verifies on its own:

```console
$ bbox list -fill
host https://host-b.example.com: DISAGREES: it does not answer 1 envelope(s) another host answered: 8b0e...12fa
host https://host-b.example.com: filled 1 of 1 envelope(s) it lacked
```

`read` decrypts, applies your checks in the spec's order, and filters
everything the sender wrote before it reaches your terminal: control
characters, escape sequences, bidirectional and zero-width characters are
removed. A message your key cannot open is shown as `UNDECRYPTABLE`, never
as empty.

`list` and `read` read as every key the home holds that a message may be
to: your identity, the office's key when the office is yours, and each key
you keep for someone you wrote to. `-to KEY` reads as one of them.

`ack` writes one receipt for up to 64 envelopes you read, as the key each
was read as. Hosts that apply
it stop answering those envelopes to the free questions, everywhere at
once; they keep them, for as long as their policy says, for `history`.

## 8. Payments inside an envelope

```console
$ bbox send 03a1...77c2 -m 'a coffee' -pay 5000
$ bbox read 3f9a...c410               # as the recipient
payment  5000 sat in 77d2...e1a0: acceptable until 2026-01-06T09:02:11Z; take it with bbox internalize 3f9a...c410
$ bbox internalize 3f9a...c410
internalized 5000 sat from 02c6...9a1e: payment 77d2...e1a0, pool 3 output(s), 105000 sat
acknowledged 3f9a...c410 with receipt 5a0c...9d12
```

The payment is a BRC-29 transaction to a key derived for you, sealed inside
the encrypted message. The sender never broadcasts it; nobody but you can
see it. `internalize` checks it and broadcasts it. With an arcade
settlement leg and a payment at or below `accept_threshold_sats` (25,000,000
sat by default), it is received as soon as the network takes it and the
node shows no other spend of its inputs: the envelope is acknowledged at
once, and running `internalize` again after it mines puts it in your pool.
A larger payment waits for its block, then goes into your pool, and the
envelope is acknowledged. Take it promptly: until it
mines, the sender can still spend the coin elsewhere, and is entitled to
an hour after `expires` (one day by default). A payment the sender
double-spent is reported as reclaimed or double-spent (exit 1).

A payment to an office's key, or to a key kept for one sender, is taken
the same way, into the same pool.

If you paid and the recipient never took the payment, `bbox reclaim` takes
the coins back once more than an hour has passed since the envelope
expired, provided the chain shows them unspent. It never acts on a missing
receipt, only on the chain.

## 9. Priced questions

The inbox, a box, a sender's envelopes, receipts and sweeps are free on
every conforming host, always. A host may price `history`: what it still
keeps that is no longer open (acknowledged, expired).

```console
$ bbox terms
service ls_bbox, terms 1
history        5 sat a question
history-after  5 sat a question
$ bbox history
paid 5 sat to 03d4f2a9c1b7 in 0e8f...4c21, broadcast by the host for its payee to settle
```

`history` speaks BRC-104 to the host's terms route (`history_host`), is
answered 402 with the price, pays it from your pool (BRC-29, unbroadcast,
in the `x-bsv-payment` header) and asks again. It never pays more than
`-max-sats` (1000 by default) for one question, and never pays for a free
class whatever a host says. One payment buys one page; `-all` asks every
page, and `-budget` (16000 sat unless you say otherwise) bounds what they
add up to.

One question is paid for once. A host that asks for a second payment is
refused. A payment that was sent is kept as made even when the host does
not answer: it is recorded in your home before it leaves, and its coin is
never put back in the pool, where your next payment would spend it twice.

## 10. Taking an envelope back

```console
$ bbox drop 8b0e...12fa
retracted 1 funding output(s) of 6a41...e3b0: sweep 9e2c...5f18 mined at height 1710, published to support_qzxkvbmwtr
retraction reaches honest hosts only: it is not erasure, and a copy anyone kept stays a copy
```

`drop` mines a sweep of the envelope's funding output and publishes it to
every host. After that no honest host answers the envelope, read or not,
and the output can never carry another one (a host answers one carrier per
funding output, for its life). It is not erasure: whoever already read or
copied it keeps that copy.

A drop waits for a block. If the sweep could not be settled (the leg was
unreachable, busy, gave no verdict, or refused it while nothing else spends
its inputs) it stays in flight, `doctor` says so, and the next `drop`
finishes it first. Only when the node shows one of its inputs spent by
another transaction is it marked `FAILED`; its fee coin goes back to your
pool when the node shows it unspent, and `drop` builds a new sweep at once:
a failed sweep never blocks you.

An envelope another copy of your home already took back is passed over, and
its sweep recorded as done. Work an earlier command left unfinished (an
envelope a host has not taken) does not stop a drop.

## 11. Plane or unicast

| | plane | unicast |
| --- | --- | --- |
| You submit each object | once, to `facade` | to every host in `hosts` |
| Other hosts receive it | from the plane, which repairs loss | only from you, or from whoever copies it across (`list -fill`) |
| A host that was down | receives what it missed from the plane | misses it until someone submits it again |
| An envelope or a receipt counts as published | once `quorum` of the hosts named answer it by lookup (name them in `hosts`) | once `quorum` hosts took it |
| Sweeps | to the facade, and directly to each other host named that does not answer it from the plane; all must answer it | to every host named; all must take it |
| Settings | `facade`, and `hosts` for reading | `mode = unicast`, `hosts`, `quorum` |

On the plane a host off it learns of a sweep only because the client also
sends it directly to each host named that does not answer it from the plane
within a few seconds. In unicast an object counts once
`quorum` hosts take it; a host that answers it admitted nothing is checked
by a lookup, since a duplicate and a refusal look the same.

## 12. Being paid: the payee

A host that prices a question records each payment in its
`payments.jsonl` and broadcasts it. A small payment is answered once the
network took it, a large one (over 25,000,000 sat by default) only once it
mines. **Until it mines, the payer can still race a conflicting spend.**
The payee settles on a schedule:

```console
$ bbox -home /srv/payee payee settle /var/lib/bbox/payments.jsonl
settled 0e8f...4c21: 5 sat for history from 03a1b2c3d4e5
1 payment(s) settled, 5 sat; 0 settled before; 0 not settled; 0 refused (0 before); pool 1 output(s), 5 sat
```

One run takes every host's ledger, broadcasts every new payment, then
waits for them together (about one block, however many). A payment its
payer already double-spent is reported once as `REFUSED, NEVER SETTLES`,
recorded, and passed over afterwards: the question was answered and the
payee has nothing for it. That is the price of the window between
answering and settling, and why the window should be short.
[host.md](host.md) covers the host side: the key, the ledger, backups.

## 13. Limits

The defaults keep a client inside what hosts and the plane carry well;
the caps are where a setting stops making sense. The ones you meet first:

| Setting | Default | Cap |
| --- | --- | --- |
| Envelope content | small | 16 KiB; plane warns above 6 KiB |
| References per message | none | 32 |
| Funding tree outputs | 32 | 1000; plane warns above 100 |
| Send rate | 1 a second | 20 a second |
| Hosts | none | 16; unicast warns above 5 |
| Price paid for one question | at most 1000 sat | `-max-sats` |
| Paid by one command in all | at most 16000 sat | `-budget` |
| Payments settled at once | 16 | 64 |

The full table, with the reasons and the measurements behind them, is
[limits.md](limits.md).

## 14. Troubleshooting

Run `bbox doctor` first: it shows the home, the pool, the tree, anything
persisted and not yet published, a sweep in flight or failed, and whether
every endpoint answers.

| Exit | Meaning | What to do |
| --- | --- | --- |
| 0 | done; everything asked verified and the hosts agree | nothing |
| 1 | refused: a message or payment your checks refuse, a paid history page holding what does not verify, the network refused a sweep or a payment, or a host asked to be paid twice for one question | read the message: it names the host or the reason. A refused sweep is marked failed; drop again |
| 2 | usage, configuration, transport, a quorum not met, a price over `-max-sats` or `-budget`, or a sweep a leg refused that may still mine | fix the named setting; what was persisted is sent or published by the next command |
| 3 | incomplete: hosts disagree, a host answered something that does not verify (named, not shown), a host could not be asked, no host answers what you named, or a budget ran out before the history was read to its end | `list -fill` copies across what one host lacks; a host that is down answers later |

Common messages:

- `fee input: ... no spendable output`: fund the home (send coin to the
  fund address, then `bbox fund -txid TXID` or `bbox fund -beef FILE`). If it
  says coins are change not yet mined, wait for a block. If it says a
  funding tree minted ahead holds a coin and has not settled, run the
  command again: the change returns once the tree settles.
- `a sweep is still in flight`: the previous drop did not finish; `bbox
  drop` again finishes it.
- `host ...: DISAGREES`: one host lacks an envelope another has; `bbox list
  -fill`.
- `host ...: REFUSED`: a host answered something that does not verify (bytes
  changed on the way, or by the host). It is not shown; what you see comes
  from the other hosts. Look at the named host.
- `none verifies against the header source`: every envelope the hosts
  answered was refused. Check `header_url` (`bbox doctor`) before blaming
  the hosts; after a reorganization a configured `chain` (the default on
  main and test) replaces stale proofs.
- `1 of 2 host(s) named answer it and 2 must`: on the plane, a host named
  does not hold what you sent. It is kept, and the next command publishes
  it first; a lower `quorum` counts it published with fewer hosts.
- `it is kept as made and its coins are not reused`: a payment for a
  priced question was sent and the host did not answer. Ask again later;
  the next payment spends another coin.
- `the history is not read to its end`: `history -all` reached its
  `-budget`. Give it a larger one, or go on with the `-after` it names.
- `another bbox command is using the home`: one command that writes a
  home at a time; wait for the other, or give it its own home.
- `homelock: the home ... is leased to the host ...`: the home is used from
  another host. If nothing there uses it any more, run one command with
  `-take-lease` to move it here ([usage.md](usage.md#one-host-at-a-time)).
- `NOT SETTLED` from `payee settle`: the payment did not mine in time; the
  next run tries again.

## 15. Where to go next

- [examples.md](examples.md): commands for the common tasks.
- [usage.md](usage.md): every command and flag.
- [configuration.md](configuration.md): every setting.
- [architecture.md](architecture.md): the components and the data flow.
- [host.md](host.md): run a host, price a question, settle, back up.
- [limits.md](limits.md): every default and cap, and why.
- [spec.md](spec.md) and [frozen.md](frozen.md): the protocol, and what
  cannot change once published.
