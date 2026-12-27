# The bbox command

`bbox` sends and reads bbox envelopes ([spec.md](spec.md)). A sender seals
a message to a recipient's identity key, in a box of an office the
recipient reads, and publishes it: once on the plane, or to every host. A
recipient lists and reads its box from one or several hosts, checking every
answer itself against block headers it chooses, acknowledges what it read
with a signed receipt, and takes a payment that rode inside an envelope into
its wallet. A reader pays a host's 402 for the priced history question, and
a host's payee settles the payments the host recorded.

```text
  sender home                                         overlay hosts (tm_bbox_<office>, ls_bbox)
  ───────────                                         ─────────────────────────────────────────
  init ─▶ fund ─▶ send ──carrier(E)──────────────────▶ facade (mode plane) or each host (unicast)
                  │  └─funding tree, mined first──▶ settlement leg ─▶ chain
                  └─ drop ─▶ sweep, mined ─▶ facade and every host named
  recipient home
  ──────────────
  list, read ◀── ls_bbox answers of every host;  compared, and checked against header_url
  ack ──carrier(R)──▶ facade or each host
  internalize ─▶ the payment inside: checked, broadcast by the settlement leg, pooled; then ack
  history ──BRC-104, 402, BRC-29 payment──▶ the host's terms route (history_host)
  host's payee
  ────────────
  payee settle payments.jsonl ─▶ each payment: checked, broadcast, pooled
```

## Build

Go 1.27.2 or later, or Docker.

```console
$ make bbox              # bin/bbox
$ go build ./cmd/bbox    # or directly
$ make docker-build      # ghcr.io/lightwebinc/bbox and bbox-devchain (regtest, development), locally
$ go install github.com/lightwebinc/bbox/cmd/bbox@latest
```

In the image the home is `/home/nonroot/.bbox`; mount a named volume there
(`-v bbox-home:/home/nonroot/.bbox`) and pass settings as `BBOX_<KEY>`
variables.

## Commands

| Command | Needs a home | Needs | What it does |
| --- | --- | --- | --- |
| `init` | creates it | nothing | identity key and empty coin pool; prints the identity (the address senders seal to) and the fund address |
| `fund -txid TXID` | yes | `chain`, `header_url` (defaults on main and test) | imports a payment you sent from your own wallet to the fund address, once it is mined and its proof checks: how a home on mainnet or testnet is funded |
| `fund -beef FILE\|-` | yes | `header_url` | imports that payment as the BEEF your wallet hands over, with no lookup; one not mined yet is held until it mines, or refused with `-mined-only` |
| `fund -pay SATS [-wallet URL]` | yes | `header_url`; a BRC-100 wallet on this machine | has your BRC-100 wallet pay the fund address and imports what it answers, as `fund -beef` does ([below](#your-own-brc-100-wallet)) |
| `withdraw [-sats N \| -key KEY\|all] [-yes]` | yes | `chain`, `settle`, `header_url`; that wallet | pays the pool's free coin back to that wallet (`-key`: one context key's coins, one transaction per key): a preview without `-yes`; `-redeliver TXID` hands an earlier withdrawal over again |
| `fund [-blocks N] [-batch N] [-rescan]` | yes | `rpc`, `chain = asset:URL` | coinbase: only on a regtest chain you run (development and tests). Mines coinbase to the fund address through `generatetoaddress`, or with `-rescan` re-reads recent blocks for coinbase the pool lacks. Refused on network `main` |
| `office new <name>` | optional | nothing | draws the 10-letter random suffix; prints the office, its topic, and the host's `BBOX_OFFICES` line; with a home, also the office's own key, the `OFFICE/KEY` a sender gives `send`, and the bfinger link line |
| `office list` | yes | nothing | the offices this home created, each with its key |
| `keys` | yes | nothing | the keys this home acts under: its identity, each office's key and each key kept for one recipient, with their labels |
| `send <recipient> [box]` | yes | `office`; `facade` (plane) or `hosts` (unicast); `settle`, `chain`, `header_url` (defaults on main and test) | seals a message, with an optional payment and references, and publishes it |
| `drop <txid>...` | yes | as `send` | retracts sent envelopes: sweeps their funding outputs, and publishes the sweep once it mines. Work an earlier command left unfinished does not stop it |
| `reclaim [txid...]` | yes | as `send` | spends the coins of a payment the recipient did not take back to the home, more than an hour after its envelope expired, and releases its held change |
| `list` | optional | `office`, `hosts`, `header_url` | the open envelopes in the inbox, one box or from one sender, from every host, compared; `-fill` copies an envelope a host lacks across to it |
| `read [txid...]` | yes | as `list` | verifies, decrypts and prints envelopes, and records them for `ack` and `internalize`; `-raw TXID` writes one body's exact bytes to a file or pipe |
| `ack <txid>...` | yes | as `send` | acknowledges envelopes read, one receipt per 64; one whose payment is not taken only with `-force` |
| `internalize <txid>` | yes | as `list`, and `chain`, `settle` | takes the payment inside an envelope into the wallet, then acknowledges it; on a home on a wallet of its own, a payment to the identity goes to that wallet |
| `history` | yes | `office`, `history_host`, `header_url`, `chain`, `settle` | the priced question: pays the host's 402 from the pool, prints what the host keeps that is no longer open; one page, or every page with `-all`. One payment a question, at most `-max-sats`, and at most `-budget` in all |
| `terms [URL]` | no | `history_host` or URL | prints a host's terms document |
| `payee key -out FILE` | yes | nothing | writes `BBOX_PAYEE_KEY` for this home's identity to a new file, mode 0600 |
| `payee settle <payments.jsonl>...` | yes, the payee's, with an embedded wallet | `header_url`, `chain`, `settle` | internalizes every payment in a host's ledger this home has not: all broadcast, then awaited together (`-in-flight`) |
| `doctor` | optional | nothing | the home's state, the chain services and fee rate in force, and whether the headers, settlement leg, hosts and priced host answer; reads only |
| `version` | no | nothing | prints the version |

`<recipient>`, `-from` and `-to` are identity keys, 66 lowercase hex
characters. An office is always the full identifier `<name>_<suffix>`; the
readable name alone is refused. A txid is 64 lowercase hex characters, in
display order. `bbox <command> -h` prints a command's flags.

## Configuration

Settings come from, highest first: the global flags, `BBOX_<KEY>` in the
environment, the config file (`~/.bbox/config` by default), and the
defaults. No node is needed: on `main` and `test` the header source and
the chain view default to WhatsOnChain (`woc:main`, `woc:test`) and the
settlement leg to GorillaPool's public arcade (`arcade:main`,
`arcade:test`); a node of your own (`chain = asset:URL`) is the better
option. The hosts and the facade have no default on purpose: a default
would send an envelope, or a question, to a server nobody configured, so a
command that needs one and finds none exits 2 naming the key. Every key, flag and variable, with its
default, and example files for mainnet, testnet and unicast, are in
[configuration.md](configuration.md). Every limit on these settings and on
the flags below, with its reason, is in [limits.md](limits.md).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | done, or everything asked verified and the hosts agree |
| 1 | refused: a message or a payment the recipient's checks refuse, a paid `history` page that holds what does not verify (the one host asked, named), a sweep or a payment the network refuses, or a host that asks for a second payment for one question |
| 2 | usage, configuration, local or transport error, a quorum not met, a price over `-max-sats` or `-budget`, or a sweep a leg refused that may still mine (it stays in flight); what was persisted is sent or published by the next command |
| 3 | incomplete: the hosts disagree, a host answered something that does not verify (it is named and not shown), a host could not be asked, no host answers what was named, a budget ran out before the history was read to its end, or an output to sweep is spent by a transaction not yet mined. It proves nothing either way |

## An identity and its home

```console
$ bbox init
created /home/user/.bbox
identity     02c6...9a1e
fund address 1Kq3...Vb7 (main)
$ bbox fund -txid 5e1f...77ab        # after sending coin from your own wallet to 1Kq3...Vb7
imported 1 of 1 output(s) paying 1Kq3...Vb7, 10000 sat, mined at height 970041; pool 1 output(s), 10000 sat
```

Or hand over the payment as the BEEF your wallet gives you, with no lookup
and no wait for a block:

```console
$ bbox fund -beef payment.beef
imported 1 of 1 output(s) paying 1Kq3...Vb7, 10000 sat, not mined yet: held until it mines, when a later command collects its proof; pool 1 output(s), 10000 sat
```

An unmined payment is taken only when every transaction it spends carries
a proof your headers hold and its scripts verify against them; its coin is
spendable once it mines. `-mined-only` (`fund_mined_only = true`) refuses
it instead.

`fund -txid`, and `fund -beef` when `chain` is set, leave out an output the
chain view shows spent already, and say so.

The home (mode 0700) holds the identity key (`identity.json`), the coin
pool (`wallet.json`, basket `bbox fund`), the state (`state.json`), a
lock (`lock`): one command that writes it at a time, and a lease (`lease`):
one host that uses it ([below](#one-host-at-a-time)). The lock is taken before the
wallet is opened: the coin pool is read whole and written back whole, so a
pool read before the lock could put back coins another command spent. The identity key is the
recipient's address: a sender seals to it, and a host indexes by it. The
fund address is the home's funding key (`[1, "bbox message"]`, key id
`fund`) for the configured network: a mainnet address on `main`, a
testnet address on `test` and `regtest`. A home is funded by sending coin
from your own wallet to it and importing the payment with `fund -txid` or
`fund -beef`, or with `fund -pay` from a BRC-100 wallet ([below](#your-own-brc-100-wallet)).
`fund -blocks` mines coinbase to it (coinbase: only on a regtest chain you
run, for development and tests), and refuses a mainnet address on a test
network and every network `main`.

### One host at a time

A home holds coin and the record of what it spent, so it is used from one
host at a time; two hosts would each spend what the other already spent.
The lock excludes other commands on the same host only: it does not reach
across hosts on a shared or synchronized file tree. So every command that
takes the lock also checks the file `lease`, which names the host that uses
the home; the first writes it, and it stays when the command ends. A
command on another host is refused (exit 2) with the name of the host that
holds the lease.

To move a home to another host:

1. Stop every command that uses it on the old host, the payee's
   `payee settle` included.
2. Bring the files across (wait for the synchronized folder, or copy the
   whole directory).
3. Run the next command that takes the lock on the new host once with
   `-take-lease`, for example `bbox -take-lease fund -txid TXID` or
   `bbox -take-lease send RECIPIENT -m TEXT`. Later commands need no flag.

A host with no lasting identity of its own, above all a container (a new
host name each time it is made), sets `host_id` (`-host-id`,
`BBOX_HOST_ID`) to a value that stays the same across restarts. Set it in
the environment or in a config file kept outside the home, never in the
home's own config file (`$BBOX_HOME/config`, `~/.bbox/config`): that file
moves with the home, so two hosts would read as one and the lease would
refuse neither; a `host_id` read from a config file inside the home is
refused (exit 2). A lease
taken under a `host_id` is that identity's alone, so the first run with a
new or changed `host_id` takes the lease with `-take-lease`.

The lease is a record, not an arbiter: two hosts that start on a home with
no lease in the same moment can both succeed, and on a tree that is copied
rather than shared a host sees the other's lease only once it has been
copied. The rules are bcommon's
[`homelock`](https://github.com/lightwebinc/bcommon/blob/main/docs/configuration.md#home-lock-homelock).

The state is written before anything leaves the machine. A carrier is
persisted, with the funding output it spends marked used, before it is
submitted: a command that stops part way leaves it in the outbox, `doctor`
names it, and the next `send`, `ack` or `drop` publishes the same bytes
first. A second carrier is never made on a funding output
(a host answers one carrier per funding output for its life). Every piece
of unfinished work is tried, whatever became of the one before it: a sweep
that cannot be sent does not keep an envelope from the hosts. The command
then stops on the first failure (exit 2), except `drop`, which goes on.

A coin leaves `wallet.json` the moment it is taken, before the transaction
that spends it is recorded in `state.json`. While a command that spends is
running, the state records the pool as it stood (`taking`); a command that
ends clears it. The next command after one that stopped in between asks
the chain view about a coin in that record that neither file accounts for: one
the node shows unspent goes back in the pool, one it shows spent is
reported, and one it cannot answer for is looked at again next time.

A funding tree has a record of its own. Before a tree reaches the
settlement leg, the state records it with the coin it spends
(`pendingTrees`), and the save that records the tree as adopted drops that
record. A command that stopped in between, while the tree was on its way
to the chain or, minted ahead, before the command ended, leaves the
record, and `doctor` names it (`tree ... signed for coin ... and not
recorded as minted`). The next `send`, `ack` or `drop` asks the node what
became of the tree before it spends anything, and says what it found:

| The node shows | The command does | It says |
| --- | --- | --- |
| the tree, its coin not spent by another transaction, and the current tree is used up or there is none | adopts the tree and takes its unspent change into the pool | `funding tree ... is recovered` |
| the tree, its coin not spent by another transaction, and the current tree still has outputs | holds the tree, behind any tree already held, takes its change, and adopts it when the trees before it run out; the record stays until then | `funding tree ... is recovered and waits for the switch` |
| no such tree, and the coin unspent | puts the coin back in the pool and keeps the record for one more command; the second such answer drops it | `... never reached the chain: its fee coin ... is unspent and back in the pool`, then `its record is kept for one more command` |
| no such tree, and the coin spent by another transaction | drops the record | `... never reached the chain: its fee coin ... is spent by ...` |
| the tree, with no proof, and the coin spent by another transaction | drops the record and adopts nothing: the tree lost a double spend and never mines, though the node still serves it | `... lost a double spend: the node still serves it, without a proof, and its fee coin ... is spent by ...` |
| the tree, with no proof, and it cannot say who spent the coin | keeps the record and goes on; the next command asks again | `... could not be settled now (...): its record is kept and the next command asks again` |
| nothing: it cannot be asked, or cannot say | keeps the record and goes on; the next command asks again | `... could not be settled now (...): its record is kept and the next command asks again` |

A tree that reaches the node after its coin went back is found by the next
command, which adopts it and takes the coin, now spent, out of the pool
(`... its fee coin ... is spent and is taken out of the pool`). Several
trees found on the chain while the current tree has outputs are all held,
and are spent one after the other, in the order of their records. A command
that only reads (`list`, `history`, `doctor`, and `read` when it
acknowledges nothing) asks nothing about a tree and needs no node for it.
What is left open is in [limits.md](limits.md).

The home pays for its trees from its own pool. A deployment that funded
trees through a BRC-100 wallet instead (bcommon's `Trees.Fund`) would not
be covered by any of this: such a wallet chooses the coins, signs and
broadcasts inside one call, so there is no moment before the broadcast to
record the tree in, and a run that stopped after the broadcast and before
the tree was adopted would leave a tree only that wallet knows.

The proof a home keeps of a funding tree is the one it was given when the
tree mined. The kept proof is checked against `header_url` before an
output of the tree is spent or swept; one that no longer verifies (a
reorganization mined the tree again elsewhere) is replaced by the tree's
current proof from `chain`, in the home too.

## Offices

```console
$ bbox office new support
office support_qzxkvbmwtr
topic  tm_bbox_support_qzxkvbmwtr
host   BBOX_OFFICES=support_qzxkvbmwtr
key    02f1...3b07
send   support_qzxkvbmwtr/02f1...3b07
link   bfinger link add contact bbox:support_qzxkvbmwtr/02f1...3b07
```

`<name>` is 1 to 31 lowercase letters and single underscores; the suffix is
ten letters drawn uniformly at random, once. It keeps unrelated offices off
each other's topic; it is not a secret. The `host` line is what a host that
carries the office sets (docs/host.md).

With a home, the office gets a key of its own, made by the home's wallet
from the label `bbox/office/<office>` (spec section 6.5): senders write to
it, and the home reads and acknowledges as it there, so the office does not
show the home's identity key. `send` is what a sender gives `bbox send`,
and `link` is the line that shows the office under a bfinger name. A
recipient tells its senders the office and its key (or that line), and in
mode unicast its hosts, out of band. The office is also queued for the
principal's sealed index in the home (bcommon `principal`); borg's `index`
verbs with `-app-home` commit it.

## Keys

```console
$ bbox keys
identity  03c9...51d0
from      0247...e2aa  02f1...3b07
office    02f1...3b07  support_qzxkvbmwtr
```

A home acts under its identity key and under context keys its wallet makes
from a label: one per office it made, and one per recipient it writes to.
The home keeps each label and public key (`state.json`, under `keys`), never
a private key: the wallet makes each again from its label. Each key's
envelopes and receipts spend funding trees of its own; their fees come from
the home's one pool. `keys` prints them.

What the keys keep apart is limited. No key can be derived from another
or from the identity key, so a key alone ties nothing together. But every
key's funding trees are paid from the home's one pool: each tree's fee
input and change are locked to the home's one fund key, and every carrier
hands its recipient its tree. So two recipients who compare what they
received can tell they hear from one sender, and anyone watching the chain
can tie the trees to one home. A home that must keep two relationships
apart uses two homes.

Only the wallet that holds the home's root makes a key again. The home
records each key's label; a home that is lost has lost that list, and the
key with it, unless the principal's sealed index holds the entry (bcommon
`principal`, committed by borg's `index` verbs). `doctor` flags a key whose
entry is still only queued, or not queued at all; every command that
spends queues a key that is missing.

## Sending

```console
$ bbox send support_qzxkvbmwtr/03a1...77c2 -m 'the invoice is attached' \
    -ref https://files.example.com/inv-7.pdf,4f2a...9c1d,48211
sent    8b0e...12fa
office  support_qzxkvbmwtr
to      03a1...77c2
from    0247...e2aa
box     inbox
```

The recipient is a key, or `OFFICE/KEY` as an office's owner gives it (the
office is then that one). The envelope is from a key this home keeps for
that recipient alone (`bbox/from/<recipient>`, spec section 6.5): two
recipients cannot tell they hear from one sender, and the recipient replies
to that key. `-identity`, or `send_from = identity` in the configuration,
sends from the home's identity key instead, as bbox 0.10 did.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-m TEXT`, `-file PATH` | standard input | the message body |
| `[box]` (positional) | `box`, else `inbox` | the recipient's box: 1 to 50 lowercase letters, digits and single underscores, starting with a letter |
| `-office OFFICE` | `office` | the office |
| `-pay SATS` | none | a BRC-29 payment of SATS to the recipient, inside the encrypted message |
| `-ref URL,SHA256,LENGTH[,KEY]` | none | a reference to content too large for an envelope, at most 32: an `https://` or `uhrp://` locator, the SHA-256 of the bytes as fetched, their length, and when they are encrypted their AES-256 key (64 hex) |
| `-expires DUR` | none; `24h` with `-pay` | the envelope's life; at least `2h` with a payment, at most `720h` |
| `-rate R` | `1` | envelopes a second at most, at most `20` |
| `-tree-count N` | `tree_count` | outputs of a new funding tree |
| `-identity` | `send_from` | send from the home's identity key, not the key kept for this recipient |

The body, the payment and the references are encrypted to the recipient
(BRC-78) inside a BRC-169 envelope signed by the sender's derived key. Who
wrote to whom, when, in which box and office, and the envelope's size, are
public to every host on the office. `send` applies the recipient's rules
to its own message before it seals it, and the host's rules to its own
carrier before it persists it: what a host or the recipient would refuse is
not sent.

A carrier spends one output of its key's funding tree: a mined
transaction of `tree_count` outputs, minted from the pool the first time,
and minted ahead, before the current tree runs out, so a send waits for a
block only for the first tree. A funding tree is not published to an
office: every carrier carries its own, with its proof.

**A payment inside an envelope** is built from the pool and never
broadcast by the sender: it is a transaction of one output to the key
BRC-29 derives for the recipient, with the sender's change, carried as
Atomic BEEF in the encrypted message. Its fee coin is spent, and its change
is held in the pool until the payment mines. The recipient internalizes it,
which broadcasts it, until an hour before the envelope expires. A sender
may spend the coin elsewhere only once `now` is more than an hour past
`expires` and the payment has not mined (spec section 10): `bbox reclaim`
does it (Reclaiming a payment, below).

On the plane an object is submitted once to the facade. The facade's
answer is not a host's: it says "nothing admitted" for a duplicate and for
a refusal alike, and the plane can lose an object on the way to any host.
So when `hosts` and `header_url` are set, each host named is then asked
for the object by lookup (for up to 3.5 s), and a host that lacks it is
offered it directly. An envelope or a receipt counts as published once
`quorum` hosts answer it, a sweep once every host does; until then it
stays in the outbox (exit 2) and the next command publishes it. A sender
that names no host has nothing to ask, says so once, and takes the
facade's word.

In mode `unicast` every object goes to each host, retried on its own, and
is published once `quorum` hosts take it. A host that answers that it
admitted nothing (a duplicate, or a refusal: they look the same) counts
only once a lookup at that host answers the object; for an envelope, a
receipt the host answers that names it counts too, since an acknowledged
envelope is no longer in any box. After each command a
line per host says what it took and missed:

```text
host https://host-a.example.com: took 1 object(s), missed 0
host https://host-b.example.com: took 0 object(s), missed 1: envelope 8b0e12fa0c1d
```

## Reading

```console
$ bbox list
2026-01-05T10:02:11Z  8b0e...12fa  from 02c6...9a1e  box inbox  1874B  [https://host-a.example.com, https://host-b.example.com]
1 envelope(s) in the inbox of support_qzxkvbmwtr, 2 of 2 host(s) answering
$ bbox read 8b0e...12fa
envelope 8b0e...12fa
office   support_qzxkvbmwtr
from     02c6...9a1e
box      inbox
created  2026-01-05T10:02:11Z
hosts    https://host-a.example.com, https://host-b.example.com
ref      https://files.example.com/inv-7.pdf 48211 bytes sha256 4f2a...9c1d

the invoice is attached
```

`list`, `read` and `internalize` take `-box BOX` or `-from KEY` (one
question names a box or a sender, never both) and `-office OFFICE`. They
read as every key of the home a message may be to: its identity, the
office's key when the office is one it made, and each key it keeps for a
recipient (a reply comes to that key), that key in the office asked and,
with no `-office`, in every office the home wrote in under it; `-to KEY`
reads as that one key.
`list -to` may name another key, to list its open envelopes, which are
public; `read` decrypts, so its `-to` names a key of the home. `ack`
acknowledges each envelope as the key it was read as. Every host in `hosts` is asked the same question, page after page
(64 envelopes a page, at most 64 pages). Every answered carrier is checked
before it is shown: the host's own admission rules, including the BRC-169
envelope's signature and the encrypted payload's header; SPV through its
funding tree against `header_url`; the office; and the recipient. A proof
of the funding tree that a host stored and that no longer verifies (a
reorganization mined the tree again elsewhere) is replaced by the tree's
current proof from `chain`, when one is configured (on main and test it
always is), and verified against `header_url` like any other; without one
such an answer is refused.
What one page and one walk hold is bounded whatever a host answers: at
most 128 outputs are taken from a page, an answer is at most 16 MiB, and a
host whose full page does not move past its cursor is asked no further. A
host that answers something that does not verify is named, what it answered is
not shown, and the exit is 3: what is shown comes from the hosts whose
answers verify, and one host at fault does not make a check fail. When
every envelope the hosts answered is refused, the command says so and names
the header source it was checked against, since a header source that does
not answer fails every answer the same way; an envelope named that every
host answered and none verified is not called absent. Hosts that answer different sets are
reported, host by host, with the envelopes each lacks, and the exit is 3:
the union is shown, never merged silently. An empty answer proves nothing.

```console
$ bbox list -fill
2026-01-05T10:02:11Z  8b0e...12fa  from 02c6...9a1e  box inbox  1874B  [https://host-a.example.com]
host https://host-b.example.com: DISAGREES: it does not answer 1 envelope(s) another host answered: 8b0e...12fa
1 envelope(s) in the inbox of support_qzxkvbmwtr, 2 of 2 host(s) answering
host https://host-b.example.com: filled 1 of 1 envelope(s) it lacked
```

`list -fill` repairs that: each envelope a host lacks is copied across to
it (spec section 9: a carrier verifies on its own, so anyone holding one
may submit it), the carrier as it verified here, submitted to that host
alone and counted once a lookup there answers it. The exit is 0 once every
copy is confirmed. A host that dropped the carrier (a superseded or
retracted one) does not take it back and stays reported, exit 3. On the
plane a host that was down receives what it missed from the plane's
repair; `-fill` is for a host off the plane, or one a unicast publisher
did not reach.

`read` then decrypts and applies the recipient's checks in the order of
spec section 4.7: a message the key cannot open is shown as
`UNDECRYPTABLE`, never as empty; a plaintext that breaks the rules is
refused; a payment is checked (its shape, `expires` at least two hours
after `created`, more than an hour before `expires` now, its Atomic BEEF,
each output paying the key the wallet derives, full SPV against the
headers) and shown as acceptable or refused with its label, and is taken
only by `internalize`. Everything someone else wrote (the body, the
references, the box, the office) is filtered before it reaches the terminal
(bcommon `termsafe`): control characters, escape sequences, and
bidirectional and zero-width characters are removed. A line wider than 512
columns is cut, and so is a message past 200 lines; each cut is marked
where it falls (`[line 2 cut at 512 columns; ...]`), never silent, since a
cut key or base64 blob read as whole is wrong data. `read -raw TXID > FILE`
writes the exact bytes of that message's body and nothing else; it refuses
to write to a terminal, since the bytes are not filtered. What is read is
recorded in the home.

```console
$ bbox ack 8b0e...12fa
acknowledged 1 envelope(s) in support_qzxkvbmwtr with receipt 1c7d...0b3e
$ bbox ack -all
```

`ack` acknowledges envelopes this home has read, one receipt per 64: a
receipt is a carrier on one of the home's funding outputs, so a recipient
that acknowledges needs a funded home. Every host that applies it stops
answering those envelopes to the free questions; it keeps them, for as long
as its policy says, for the priced history. An envelope whose payment is
not yet taken is left out, by txid as by `-all`: `internalize` takes the
payment and acknowledges it. `ack -force TXID` acknowledges it without.

```console
$ bbox internalize 3f9a...c410
internalized 5000 sat from 02c6...9a1e: payment 77d2...e1a0, pool 3 output(s), 105000 sat
acknowledged 3f9a...c410 with receipt 5a0c...9d12
```

`internalize` fetches the envelope again, checks it and its payment as
`read` does at this moment, and hands the payment to the wallet's
`internalizeAction` (BRC-100, protocol `wallet payment`, each listed
output with its remittance and the sender as its sender): the wallet checks
each output pays the key it derives, verifies the payment against the
headers, broadcasts it through `settle`, waits for its proof, and adds the
outputs to the pool with their derivation, so the pool can spend them. The
envelope is then acknowledged, unless `-no-ack`. A payment the network
refuses because the sender spent its inputs is reported as reclaimed or
double-spent, exit 1. Running it again after a timeout is safe. An
envelope whose payment passed `read`'s checks is kept in the home until its
payment is taken, so `internalize` works after the envelope is
acknowledged too, when no host answers it any more: the kept carrier is
checked again against the headers, as a host's answer is. `ack -all`
leaves such an envelope out, and names it.

A payment to one of the home's context keys (an office's, or a key kept
for a recipient) is taken the same way, as that key: its outputs join the
one pool locked to keys the context key derives, and the home spends them
like any other coin.

## Reclaiming a payment

```console
$ bbox reclaim
8b0e...12fa: not yet; its payment may be reclaimed after 2026-12-22T10:00:00Z
reclaimed the payment of 41c7...0e9d: 77aa...31b2 mined at height 1733, 4900 sat back in the pool, 95000 sat of held change released
```

A payment the recipient never took is spent back to the home's fund key,
once more than an hour has passed since its envelope expired, and only
while two independent chain views, mempool included, each show every coin
unspent and do not know the payment (spec section 10): `chain`, and
`reclaim_chain` (or `-reclaim-chain SPEC`), another node or WhatsOnChain.
With no second view the command refuses and says how to add one;
`-one-source` relies on `chain` alone and warns. The second view must reach
other backends than `chain` for spends and known transactions: the two are
compared by host and port, lowercased, with each host name resolved to its
addresses, so the same node spelled another way (a trailing slash,
`localhost` for `127.0.0.1`, a list that starts with `chain`'s backend) is
refused. A view that cannot say
whether it knows the payment refuses the reclaim. A missing receipt is
never the evidence. A coin spent by a third transaction means the payment
can never mine: nothing is reclaimed, and its held change is released once
both views say so (views that disagree release nothing).
A reclaim that mined is done once the chain answers whether its output is
spent: running it again then does nothing, and its output joins the pool
only while the chain shows it unspent. A chain view that cannot answer
leaves the reclaim open for the next run. The payment's change, held in the pool until the
payment mined, is released, and the reclaim's output joins the pool once
it mines. With txids, only those envelopes; with none, every payment the
home sent that may be reclaimed now. A payment the recipient took is
reported and left. The reclaim is recorded before it is sent, so running it
again after a stop sends the same transaction. An envelope sent before
0.11.0 does not record the coins its payment spends, and cannot be
reclaimed by this command.

## Retracting

```console
$ bbox drop 8b0e...12fa
retracted 1 funding output(s) of 6a41...e3b0: sweep 9e2c...5f18 mined at height 1710, published to support_qzxkvbmwtr
retraction reaches honest hosts only: it is not erasure, and a copy anyone kept stays a copy
```

`drop` sweeps the funding outputs of the named envelopes, one mined
transaction per funding tree (bcommon `carrier.Sweep`: output 0 a
funding-shaped tombstone, so hosts admit it), waits for it to mine, and
publishes it to each office it retracts in: on the plane to the facade, and
directly to each other host in `hosts` that does not answer it from the
plane; in mode unicast to every host. A
host that holds the sweep answers none of those envelopes again, read or
not. `drop -tree TXID -yes` sweeps every output of a funding tree, used or
not, which retracts every carrier on it, receipts included.

A sweep is persisted before it is settled. One the settlement leg did not
take (unreachable, busy, no verdict yet, or refused while every input is
still its own to spend) stays in flight, `doctor` says so, and the next
`drop` sends it again before anything else; it never sweeps an output
twice.

**A sweep is given up only on the node's word that another transaction
spends one of its inputs.** A leg's refusal alone decides nothing: arcade's
`REJECTED` or `DOUBLE_SPEND_ATTEMPTED`, and a node's RPC error -25 or -26,
are also how a second submission of a transaction the network already took
is answered, and a sweep marked failed on that would then mine and retract
what the home believes it did not. While the node shows every input
unspent, spent by this very sweep, or cannot say, the sweep stays in
flight. Once it names another spender the sweep is marked failed, and
`drop` builds another without that input, three tries in all; if none can
be built it exits 1 with the reason:

```text
bbox: sweep 9e2c...5f18 refused by the network: input 1 (41d0...77aa.1) is spent by 7c3e...90ab (arcade reports DOUBLE_SPEND_ATTEMPTED); it is marked failed and retracts nothing; its fee coin 41d0...77aa.1 is spent by 7c3e...90ab and was not given back; drop again to build a new sweep
```

The fee coin goes back to the pool only when the node shows it unspent.
The failed sweep retracts nothing, no longer blocks a drop, and `doctor`
lists it as `FAILED`.

Before a sweep is built the node is asked what spends each output it would
name. An output another transaction already spends is left out, and once
that transaction is mined it is recorded as the sweep it is and published
as one: another copy of this home swept it, or an earlier run gave up on a
sweep that mined all the same. An output whose spender has not mined yet
is left for the next `drop` (exit 2).

Work an earlier command left unfinished (an envelope a host has not taken)
does not stop a `drop`: it is reported and left for the next command.

## Your own BRC-100 wallet

A BRC-100 wallet on the same machine (a desktop wallet, or another program
that serves the wallet wire) can fund a home, take its coin back, and hold
its identity key. It is reached on a loopback URL only: `http://` for the
wallet wire, `json+http://` for a desktop wallet's JSON interface (BSV
Desktop listens on `json+http://127.0.0.1:3321`). Any other host is refused.

```console
$ bbox fund -pay 20000 -wallet json+http://127.0.0.1:3321
asking the wallet at json+http://127.0.0.1:3321 to pay 20000 satoshis to the fund address (it may ask you to approve)
paid by the wallet at json+http://127.0.0.1:3321 in 5c1e...9a04
imported 1 of 1 output(s) paying 1Kq3...Vb7, 20000 sat, not mined yet: held until it mines, when a later command collects its proof; pool 1 output(s), 20000 sat
$ bbox withdraw -wallet json+http://127.0.0.1:3321
would pay 19980 satoshis from 1 free coin(s) to the wallet at json+http://127.0.0.1:3321 (identity 03a1...c4d2) as a BRC-29 payment, fee about 20 satoshis
nothing was spent: run again with -yes
$ bbox withdraw -wallet json+http://127.0.0.1:3321 -yes
```

`-wallet` is the wallet for one command; config key `wallet_url` names it
for every command; a home on a wallet of its own (below) uses that wallet
when neither is set.

**`fund -pay SATS`** asks the wallet to pay SATS to the fund address
(`createAction`; the wallet chooses its coins and keeps its change) and
imports the transaction it answers, as `fund -beef` does: a payment not
mined yet is held until it mines, and the next command that spends,
`withdraw` included, collects its proof (`-mined-only` refuses it
instead); `fund -txid TXID` on a payment the pool holds takes it in once
it mines. A wallet that paid
and handed over no transaction is reported with the `fund -txid` to run
once it mines; a transaction that pays nothing to the fund address is
refused (exit 1). The wallet is asked to pay before the home is locked, so
other commands run while it waits for your approval; the lock is taken only
to import the payment. A run stopped after the wallet paid is finished
with `fund -txid TXID`. A payment of another amount than SATS is kept in
the pool, with a warning naming its txid, and the command exits 1.

Each of `fund -pay`, `withdraw` and a wallet-paid `history` asks the wallet
for its identity key and checks it against the home's pin (below): another
wallet is refused (exit 1), unless `-wallet-any` is given, which goes ahead
and prints a warning. A home with no pin (an embedded home) prints the
identity it uses.

**`withdraw`** pays the pool's free coin back to the wallet as a BRC-29
payment to the wallet's own identity key, which the wallet is asked for:
it takes no address and no key, so it pays no one else. Free coin is a
mined pool coin locked to the home's fund key. Funding trees, the payment
inside an envelope, a payment to one of the home's context keys, coin
another command has taken, and change not mined yet stay. With no
`-sats` every free coin is paid, less the fee; `-sats N` pays N and keeps
the change. Without `-yes` it prints what it would pay and spends nothing.
A coin the network refused to spend, or the chain shows spent elsewhere,
is kept out of the pool and listed by `doctor` as `KEPT OUT`.

A coin paid to a context key is never withdrawn with the fund key's
coins: one transaction spending both would tie that key to the home on the
chain, the link the keys exist to avoid. `withdraw -key KEY` (the key or
its label) pays that key's mined coins alone, every one less the fee, in a
transaction of its own sent as from that key (the wallet sees that key as
the BRC-29 sender); it has no change and takes no `-sats`. `-key all` (the identity key included) does
the same for each key holding coin, one transaction per key, so no
withdrawal joins two keys. `-key` also names the home's identity key, for
a payment to it an embedded home took into its pool. A plain `withdraw`
preview counts the keys' coins it leaves.

A withdrawal is recorded in the home's state (`withdrawals`) before its
coins leave the pool and before it is sent, and a copy is written to
`withdrawals/TXID.json` after the record; then it is handed to the wallet
(`internalizeAction`). So a run that stops loses nothing:

| Stopped or failed | What happens next |
| --- | --- |
| after the record, before the send | the next `withdraw -yes` (or `-redeliver TXID`) sends it first; `doctor` says `recorded and NOT SENT` |
| the network refuses it for good (a coin it spends is spent elsewhere) | it is marked refused, every coin the chain view shows unspent goes back to the pool, and it is never handed over (exit 1) |
| sent, and the wallet did not take it | the coin is paid on chain; `withdraw -redeliver TXID` hands it over again, to the wallet it pays only (exit 3 until then; `doctor` says `NOT TAKEN`). It first checks the transaction spends the recorded coins and pays the recorded amount and change |

### A home on a wallet of its own

```console
$ echo 'wallet = wire:json+http://127.0.0.1:3321' >> ~/.bbox/config
$ bbox init
the wallet at json+http://127.0.0.1:3321 answers identity key 03a1...c4d2
pin it as this home's identity? Check it against the wallet first; the home trusts it from now on [y/N] y
created /home/user/.bbox around the identity key of the wallet at json+http://127.0.0.1:3321
identity     03a1...c4d2
fund address 1Pz8...Qe4 (main)
```

With `wallet = wire:<URL>` the identity key stays in that wallet: `init`
writes no key, and pins the wallet's identity key in `keyholder.json`.
The pin is trust on first use: `init` prints the identity the wallet
answers and asks before it pins it, so check it against the wallet's own
display; `init -yes` pins without asking. It also writes an
`identity.json` stub with no key in it, so an older bbox refuses the home
rather than make a key of its own for it.
Every command asks the wallet to sign and decrypt, and refuses a wallet
that answers another identity key (exit 1). The coin pool stays in the
home, and is spent as on an embedded home: the wallet signs for the fund
key. A home is one kind or the other: an embedded home opened with
`wallet` set, or a wallet home opened without it, is refused.

| Command | On a home on a wallet of its own |
| --- | --- |
| `send`, `ack`, `drop`, `reclaim` | as on an embedded home: coins from the pool, signed by the wallet |
| office and relationship keys | as on an embedded home. bcommon `contextkey` derives each key with the wallet's `createHmac`; the key is held in memory for the command, and never written. The identity key never leaves the wallet |
| `history` | the wallet pays (bcommon `purse.External`): it makes the payment unsent, the home records it (`openPayments`), the host is handed it, then the wallet sends it. A payment the host accepted, or the chain knows, is only ever sent, never let go; one no host accepted and the chain does not know is let go (`abortAction`); one the chain cannot be asked about stays open. The next priced question settles what a stopped run left |
| `internalize` | a payment to the identity goes to the wallet (`internalizeAction`), not the pool. A payment to a context key goes to the pool, as that key, as on an embedded home: the wallet cannot take what its identity key does not derive |
| `payee settle` | refused: settle from a home with an embedded wallet |
| `fund -pay`, `withdraw` | use this wallet unless `-wallet` or `wallet_url` names another |

## The priced question

```console
$ bbox terms
service ls_bbox, terms 1
history        5 sat a question
history-after  5 sat a question
$ bbox history
paid 5 sat to 03d4f2a9c1b7 in 0e8f...4c21, broadcast by the host for its payee to settle
2026-01-05T10:02:11Z  8b0e...12fa  from 02c6...9a1e  box inbox  1874B
1 envelope(s) the host keeps that are no longer open
```

`history` asks `history_host` (or `-at URL`), the host's terms route, over
BRC-104 authentication with the home's identity key. The host answers 402
with its price and a derivation prefix (BRC-105); the command pays: one
output to the key BRC-29 derives for the host's identity key, the prefix
and a suffix of its own, from the pool, unbroadcast, as Atomic BEEF in the
`x-bsv-payment` header as output 0, and asks again. The host verifies the payment,
records it, broadcasts it, and answers once the network took it (or, for a
payment over its threshold, once it mines: until then it answers 202
`ERR_PAYMENT_HELD`); its payee settles it (below). A price over `-max-sats`
(default 1000) is not paid (exit 2). One payment buys one answer page;
`-after <created>:<txid>` asks for the next, and `-all` for every page
from there on.

**One question is paid for once.** The SDK answers every 402 with a new
payment; the command does not. A host that answers 402 again after a
payment was sent is refused (exit 1), and handed nothing more. The payment
is recorded in the home before it is sent, and from then on it is made:
the host holds a valid transaction that spends the coin. A host that takes
it and does not answer (a 500, a dropped connection, a 429 on the paid
request) is reported; the payment is kept, broadcast from here so that its
change does not wait on the host, and its coin is never given back to the
pool, where the next payment would spend it a second time. Only a payment
that was never made (the price was over the bound) leaves its coin in the
pool.

**A budget for the whole command.** `-max-sats` bounds one question,
`-budget` (default 16000) everything the command pays. With `-all` each
page is one paid question; when the budget cannot cover the next page the
command stops and names the cursor to go on from (exit 3). A page that
holds an envelope at or before the cursor it was asked after is refused.
A page is one host's paid answer, with no other host beside it: an
envelope in it that does not verify is refused (exit 1). The free classes are never asked
here: a client never pays for them, whatever a document or a 402 says.

## A host's payee

```console
$ bbox -home /srv/payee init
$ bbox -home /srv/payee payee key -out /etc/bbox/payee.env
wrote BBOX_PAYEE_KEY to /etc/bbox/payee.env for payee 03d4...a2b1
$ bbox -home /srv/payee payee settle /var/lib/bbox/payments.jsonl
settled 0e8f...4c21: 5 sat for history from 03a1b2c3d4e5
1 payment(s) settled, 5 sat; 0 settled before; 0 not settled; 0 refused (0 before); pool 1 output(s), 5 sat
```

A host records every payment its terms route accepts in `payments.jsonl`
and broadcasts it. **Until a payment mines, its payer can race a
conflicting spend**, so the payee settles on a schedule.
`payee settle` internalizes each payment the home has not settled, as
`internalize` does, and records it. One the network refuses for good (its
payer spent the inputs elsewhere, which the node's view of the inputs
shows even when the settlement leg accepted it) is reported as `REFUSED,
NEVER SETTLES`, recorded, and passed over by later runs; the exit is 1 on
the run that finds it. One that merely did not mine in time is `NOT
SETTLED`, tried again next run, exit 1. It checks every payment first, broadcasts
them all, and then waits for their proofs together, so a run takes about
one block however many it settles; `-in-flight N` (default 16, at most 64)
bounds how many are broadcast and not yet mined at once. It takes several
ledgers at once (one payee for several hosts), settling a payment found in
two only once. docs/host.md says
how a host is configured with the key.

## Doctor

```console
$ bbox doctor
home        /home/user/.bbox
network     test
office      support_qzxkvbmwtr
headers     woc:test tip 1761988
chain       woc:test
settle      arcade:test answering
fee         100/1000 satoshis/bytes, floor 100 sat (static)
wallet      embedded
identity    02c6...9a1e
pool        4 output(s), 96200 sat, 0 immature
tree        6a41...e3b0 27 of 32 left
sent        3 envelope(s), 1 receipt(s), 1 sweep(s)
mode        plane
facade      https://host-a.example.com
host        https://host-a.example.com answering
host        https://host-b.example.com answering
history     https://terms.host-a.example.com serves terms (2 priced class(es))
```

It reads only: it publishes nothing and spends nothing.
