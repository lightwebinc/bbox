# Changelog

All notable changes. Versions follow [semantic versioning](https://semver.org);
until 1.0, a minor release may change the configuration.

## 0.11.0 - 2026-12-20

### Upgrading

- The home's state file is version 2 (it gains `keys`). bbox 0.11 reads a
  version 1 file and writes version 2; bbox 0.10 refuses a version 2 file
  rather than drop the keys it does not know, so do not go back to 0.10
  with a home 0.11 has used.
- `send` writes from a key kept for each recipient by default. A sender
  whose recipients pinned its identity key sets `send_from = identity`
  (or `send -identity`) to keep writing from it.

### Added

- Context keys, made by the home's wallet with bcommon `contextkey`, none
  of them written to the home (spec section 6.5):
  - an office's key (`bbox/office/<office>`): `office new` makes it and
    prints it with the `OFFICE/KEY` a sender gives `send` and the
    `bfinger link add contact bbox:OFFICE/KEY` line; the home reads and
    acknowledges as it in that office. `office list` prints each office's
    key.
  - a key per recipient (`bbox/from/<recipient>`): every envelope to one
    recipient is from it, not from the identity key, and replies come to
    it. Every key's funding trees are paid by the home's one fund key, so
    two recipients who compare can still tell they hear from one sender
    (docs/limits.md).
  Each key spends funding trees of its own and pays their fees from the
  home's one pool, with change back to it.
- `send` takes its recipient as `OFFICE/KEY` too.
- `keys` prints every key the home acts under and its label.
- `read -raw TXID` writes the exact bytes of one message's body, to a file,
  a pipe or the null device (it refuses a terminal).
- `list` and `read` read as every key the home holds that a message may be
  to (its identity, the office's key, each recipient's key); `-to KEY` reads
  as one. `ack` acknowledges as the key an envelope was read as, and `drop`
  sweeps with the key whose tree it is. A command finishes work an earlier
  one left under any key first.
- Each office and each recipient key is queued for the principal's sealed
  index (bcommon `principal`; borg's `index` verbs commit it). Every
  command that spends queues a key that is missing, and `doctor` flags a
  key that is only queued or not queued.
- A payment to a context key is internalized as that key, into the one
  pool (bcommon `bwallet.FromKey`).
- `reclaim`: a payment the recipient did not take is spent back to the
  home an hour after its envelope expired, when the chain view shows its
  coins unspent and does not know it, and its held change is released
  (spec section 10). Two independent chain views must agree (`chain` and
  the new `reclaim_chain`, or `-reclaim-chain`, on another host and port
  than `chain`); `-one-source` relies on one, with a warning. The envelope's record keeps the payment and its
  coins for this.
- Configuration key `send_from` (`relationship` or `identity`).

### Changed

- A submission the leg refuses counts as already known only when the chain
  view says it knows the transaction, or the leg says "already in
  mempool", "already known" or "txn-already"; any other "already" was
  taken for known before.
- `read` marks every cut it makes: a line wider than 512 columns, or a
  message past 200 lines, ends with a marker naming `read -raw`. It cut
  such a line silently before, so a long base64 line read as whole was
  wrong data.
- `ack TXID` refuses an envelope whose payment is not taken, as `ack -all`
  leaves it out; `ack -force` acknowledges it.
- `list` and `read` with no `-office` read each key kept for a recipient
  in every office the home wrote in under it, where a reply to it comes.
- `fund -txid`, and `fund -beef` when `chain` is set, leave out an output
  the chain view shows spent, which every later spend of it would fail on.
- bcommon v0.59.0 (was v0.51.0), Go and the TypeScript host module alike.
  No change to what bbox accepts, sends or stores on a host.

## 0.10.1 - 2026-12-16

### Fixed

- The arm64 image carried amd64 binaries. The builder stage set
  defaults on `TARGETOS` and `TARGETARCH`, which replace the platform
  BuildKit passes, so every platform was built for amd64. The arguments
  are now declared without a value, and the build fails if a binary's
  architecture is not its platform's.

## 0.10.0 - 2026-12-15

### Upgrading

- A home used from a container needs `BBOX_HOST_ID` (a value that stays
  the same across restarts) before the upgrade, then one command with
  `-take-lease`: a container made again has a new host name and no machine
  identity, so the lease refuses it otherwise.

### Added

- A home is used from one host at a time. Besides the lock, which excludes
  other commands on the same host, every command that writes a home checks
  a lease naming the host that uses it, and a command on another host is
  refused until it is run once with `-take-lease`. A container sets
  `host_id` (`-host-id`, `BBOX_HOST_ID`), a value that stays the same
  across restarts, from the environment or a flag: a `host_id` read from a
  config file inside the home is refused, since that file moves with the
  home. The quickstart and the image smoke test name one. The Go package `send` gains `LockHomeOptions`, which
  takes bcommon `homelock`'s options; `LockHome` now writes the lease too,
  and `ErrLocked` is `homelock.ErrInUse`.

### Changed

- bcommon v0.51.0 (was v0.50.0), for its `homelock` package. Its
  `resolve.IsPublic` also counts more reserved IPv6 prefixes as not public.

## 0.9.1 - 2026-12-09

### Changed

- bcommon v0.50.0 (was v0.44.0). No change to what bbox accepts, sends or
  stores: the packages bbox uses carry the same vectors and wire forms.
- Documentation: what each party learns.

## 0.9.0 - 2026-12-08

### Changed

- A header source may be a BRC-100 wallet: `wallet:URL` asks the wallet's HTTP
  interface for the headers the wallet itself follows, each held to its proof of
  work (bcommon v0.44.0, was v0.43.0).
- The module reads its header source by bcommon's `headers.ModuleSource`
  (bcommon v0.43.0, was v0.42.0), the rule every module has: `BBOX_HEADERS_URL`,
  else the host's `OVERLAY_CHAIN_TRACKER_URL` when that is a native source.
  A `BBOX_HEADERS_URL` that is not an http or https URL is now refused at
  start, and a host setting that is not one is not taken. A host that
  prices nothing still needs no source.

## 0.8.0 - 2026-12-08

### Changed

- A refusal is bcommon's `module.Refused` (bcommon v0.42.0, was v0.40.0). overlay-engine
  answers a final one `400`, and catch-up does not ask for it again; `unmined` and `not-bbox` are
  "not yet", which an engine that reads deferrals answers `503` and asks for
  again. Before, every refusal was answered `500`.
- Documentation: an envelope costs its sender about 6 satoshis (was stated
  as about 9), and a 32-output funding tree about 170 satoshis.
- Documentation: the host pages lead with the Go module on overlay-engine,
  mounted when `OVERLAY_MODULES` names `bbox`.

## 0.7.3 - 2026-12-06

### Changed

- go-sdk v1.7.11 (was v1.7.8).

## 0.7.2 - 2026-11-25

### Changed

- The images are rebuilt on newer base images. No change to the command,
  the records or the host module.

## 0.7.1 - 2026-11-24

### Changed

- go-sdk v1.7.8 (was v1.7.5), bcommon v0.40.0 (was v0.37.0), bcommon's
  devkit v0.2.3.

## 0.7.0 - 2026-11-22

### Changed

- The TypeScript host module and codec package move to `@bsv/sdk` 4.1.2
  (was 2.7.1) and `@bsv/overlay` 2.8.0 (was 2.3.1).
- bcommon v0.37.0 (was v0.35.3), in the Go module and as the vendored
  TypeScript package.

## 0.6.11 - 2026-11-22

### Fixed

- A payment's BEEF inside an envelope is read first as bcommon's guard
  reads a BEEF, by the Go and the TypeScript check alike: a count or script
  length written wider than its shortest form, or a data format, has-BUMP
  byte or BUMP index the specifications do not define, is refused
  ([docs/spec.md](docs/spec.md) section 4.7). The payment vectors pin each
  case.

### Changed

- bcommon v0.35.3 (was v0.35.1), bcommon's devkit v0.2.2.

Older versions: [Releases](https://github.com/lightwebinc/bbox/releases).
