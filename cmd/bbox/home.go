package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/feepolicy"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/headers"
	"github.com/lightwebinc/bcommon/homelock"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/publish"
	"github.com/lightwebinc/bcommon/termsafe"

	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/internal/config"
	"github.com/lightwebinc/bbox/internal/limits"
	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/reader"
	"github.com/lightwebinc/bbox/send"
	"github.com/lightwebinc/bcommon/unicast"
)

// httpClient is the client for everything but submissions, which
// bcommon's facade makes itself.
var httpClient *http.Client

// poll paces proof waits; tests shorten it.
var poll = 2 * time.Second

// lockHome takes the home's lock: one command that spends from the pool or
// writes the state at a time.
//
// The lease names the host that uses the home: another host is refused
// until -take-lease, since a lock does not reach across hosts on a shared
// or synchronized tree.
func (g *global) lockHome() (func(), error) {
	unlock, err := send.LockHomeOptions(context.Background(), g.cfg.Home, homelock.Options{TakeLease: g.takeLease, Override: "-take-lease", HostID: g.cfg.HostID})
	switch {
	case errors.Is(err, send.ErrLocked):
		return nil, usage("another bbox command is using the home %s (one at a time)", g.cfg.Home)
	case errors.Is(err, homelock.ErrLeased):
		return nil, usage("%v", err)
	case err != nil:
		return nil, fmt.Errorf("lock the home %s: %w", g.cfg.Home, err)
	}
	return unlock, nil
}

// home is an open, locked home: its wallet and its state. root is the
// home's own state, which holds every context key's; me is the key the
// command acts under (the identity unless it picked a context key) and st
// its state.
type home struct {
	e     *homeWallet
	root  *state.State
	st    *state.State
	me    *persona
	keys  map[string]*persona
	close func()
}

// lockedWallet takes the home's lock and only then opens its wallet. The
// order matters: the wallet's coin pool is read into memory when it is
// opened and written back whole when it changes, so a pool read before the
// lock is one another command may change in between, and saving it would
// put back coins that command spent.
func (g *global) lockedWallet() (*homeWallet, func(), error) {
	if !g.hasHome() {
		_, err := os.Stat(filepath.Join(g.cfg.Home, "identity.json"))
		return nil, nil, fmt.Errorf("open the home %s: %w (run `bbox init`)", g.cfg.Home, err)
	}
	unlock, err := g.lockHome()
	if err != nil {
		return nil, nil, err
	}
	e, err := g.openWallet()
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return e, unlock, nil
}

// openHome locks the home, opens its wallet and loads its state.
func (g *global) openHome() (*home, error) {
	e, unlock, err := g.lockedWallet()
	if err != nil {
		return nil, err
	}
	st, err := send.LoadState(g.cfg.Home, e.Signer().IdentityHex())
	if err != nil {
		unlock()
		return nil, err
	}
	h := &home{e: e, root: st, close: unlock}
	h.act(h.self())
	return h, nil
}

// node is the configured node, for what only a node does (coinbase on a
// regtest chain): its JSON-RPC and asset API.
func (g *global) node(needRPC bool) (*nodeapi.RPC, *nodeapi.Asset, error) {
	asset := g.cfg.AssetURL()
	if asset == "" || (needRPC && g.cfg.RPC == "") {
		if needRPC {
			return nil, nil, usage("rpc and a node must be configured (config keys rpc, and chain = asset:<URL>)")
		}
		return nil, nil, usage("a node must be configured (config key chain = asset:<URL>)")
	}
	var rpc *nodeapi.RPC
	if g.cfg.RPC != "" {
		rpc = &nodeapi.RPC{URL: g.cfg.RPC, User: g.cfg.RPCUser, Pass: g.cfg.RPCPass, ID: "bbox"}
	}
	return rpc, &nodeapi.Asset{Base: asset}, nil
}

// chain is the configured chain view, every proof it answers checked
// against hc: WhatsOnChain on main and test unless chain names another.
func (g *global) chain(hc chaintracker.ChainTracker) (*nodeapi.Sources, error) {
	spec := g.cfg.ChainSpec()
	if spec == "" {
		return nil, usage("no chain view: set chain (or -chain) to asset:<node URL>; a regtest chain has no public one")
	}
	c, err := nodeapi.ParseChain(spec, nodeapi.ChainOptions{WoCKey: g.cfg.WoCKey, WoCRate: g.cfg.WoCRate, Headers: hc, Client: httpClient})
	if err != nil {
		return nil, usage("chain %q: %v", spec, err)
	}
	return c, nil
}

// settler is the configured settlement leg, arcade's verdict held to the
// chain view's spends when spends is set.
func (g *global) settler(spends nodeapi.SpendSource) (publish.Settler, *publish.Arcade, error) {
	spec := g.cfg.SettleSpec()
	if spec == "" {
		return nil, nil, usage("no settlement leg: set settle (or -settle); a regtest chain has no public one (rpc:<url>, tcp:<host:port> or arcade:<url>)")
	}
	s, a, err := publish.ParseSettler(spec, publish.SettleOptions{Key: g.cfg.ArcadeKey, RPCUser: g.cfg.RPCUser,
		RPCPass: g.cfg.RPCPass, RPCID: "bbox", Spends: spends})
	if err != nil {
		return nil, nil, usage("settle %q: %v", spec, err)
	}
	return s, a, nil
}

// fees is the miner fee policy for this run: the fee_* keys over the
// network's rate. A live policy (fee_source arc) asks the configured
// policy URLs, else the arcade or ARC the leg settles through.
func (g *global) fees(ctx context.Context) (mint.Fees, error) {
	fc := g.cfg.Fee
	if (fc.Source == feepolicy.SourceARC || fc.Source == "arcade") && len(fc.PolicyURLs) == 0 {
		if _, a, err := g.settler(nil); err == nil && a != nil {
			fc.PolicyURLs = []string{a.Base}
		} else {
			return mint.Fees{}, usage("fee_source arc reads the broadcaster's policy: set fee_policy_urls, or settle through arcade or ARC")
		}
	}
	src, err := fc.Build(mint.DefaultFees)
	if err != nil {
		return mint.Fees{}, usage("fee: %v", err)
	}
	if a, ok := src.(*feepolicy.ARC); ok {
		a.Key, a.Note = g.cfg.ArcadeKey, g.say
	}
	f, err := src.Fees(ctx)
	if err != nil {
		return mint.Fees{}, usage("fee: %v", err)
	}
	return f, nil
}

// payFloor and payDust are the fee floor and the dust threshold of a plain
// payment (a withdrawal), as ruled for payments (O26): floor 1 satoshi,
// change of 15 or more kept. The default policy's floor and dust are 100,
// padding for a token's transaction, whose fee coin is sized ahead of
// signing; a payment's fee is measured on the signed transaction, so that
// padding is only cost (a one-coin withdrawal paid 100 where the rate asks
// about 20).
const (
	payFloor = 1
	payDust  = 15
)

// paymentFees is the fee policy for a transaction that only moves coin:
// the policy in force with its floor and dust lowered to payFloor and
// payDust where the configuration does not set them. A floor or dust the
// operator set stands.
func (g *global) paymentFees(ctx context.Context) (mint.Fees, error) {
	f, err := g.fees(ctx)
	if err != nil {
		return f, err
	}
	if g.cfg.Fee.Floor == nil && f.Floor > payFloor {
		f.Floor = payFloor
	}
	if g.cfg.Fee.Dust == nil {
		if d := f.Dust; d == 0 || d > payDust {
			f.Dust = payDust
		}
	}
	return f, nil
}

// collectHeld records the proof of each payment the pool holds with no
// block yet (all of them, or only the txids named), once the chain view
// has one that holds against the header source. It returns the outputs
// made spendable and the txids whose proof the chain view gave and the
// header source did not confirm. A payment with no block yet, or one whose
// proof does not check, stays held and is asked about again by a later
// command. A proof that checks and cannot be recorded stops the run: the
// pool in memory may then differ from the pool on disk, so nothing may be
// spent from it.
func (g *global) collectHeld(ctx context.Context, pool *bwallet.Pool, chain nodeapi.ProofSource, hc chaintracker.ChainTracker, only ...string) (n int, unchecked []string, err error) {
	for _, txid := range pool.UnprovenTxids() {
		if len(only) > 0 && !slices.Contains(only, txid) {
			continue
		}
		mp, height, perr := chain.Proof(ctx, txid)
		if errors.Is(perr, nodeapi.ErrProofRefused) {
			// The chain view checks the proof it serves against the
			// header source itself, and refused this one.
			g.say("payment %s: the chain view's proof does not check against the header source; it stays held", txid)
			unchecked = append(unchecked, txid)
			continue
		}
		if perr != nil || mp == nil {
			continue
		}
		id, herr := chainhash.NewHashFromHex(txid)
		if herr != nil {
			continue
		}
		// Checked again here: a chain view that does not check what it
		// serves must not make a coin spendable either.
		if ok, verr := mp.Verify(ctx, id, hc); verr != nil || !ok {
			g.say("payment %s: the chain view's proof does not check against the header source; it stays held", txid)
			unchecked = append(unchecked, txid)
			continue
		}
		k, perr := pool.Prove(txid, mp.Hex(), height)
		if perr != nil {
			return n, unchecked, fmt.Errorf("payment %s mined, and its proof could not be recorded (nothing is spent; run again): %w", txid, perr)
		}
		if k > 0 {
			g.say("payment %s mined at height %d: %d coin(s) ready", txid, height, k)
		}
		n += k
	}
	return n, unchecked, nil
}

// proofSource is a chain view as the reader's source of a current proof.
type proofSource struct{ nodeapi.ProofSource }

func (p proofSource) MerkleProof(ctx context.Context, txid string) (*transaction.MerklePath, error) {
	mp, _, err := p.Proof(ctx, txid)
	return mp, err
}

// reader is a reader over the configured hosts and header source.
func (g *global) reader() (*reader.Client, error) {
	hc, err := g.headerClient()
	if err != nil {
		return nil, err
	}
	if len(g.cfg.Hosts) == 0 {
		return nil, usage("no overlay host configured (config key hosts, or -hosts)")
	}
	rd := &reader.Client{Hosts: g.cfg.Hosts, Headers: hc, Timeout: g.cfg.Timeout, HTTP: httpClient}
	g.currentProofs(rd)
	return rd, nil
}

// currentProofs gives rd the chain view, when one is configured, as the
// source of a current proof: a proof a host stored that a reorganization
// left stale is replaced by the chain's current one (spec section 8.2).
func (g *global) currentProofs(rd *reader.Client) {
	if g.cfg.ChainSpec() == "" {
		return
	}
	if c, err := g.chain(rd.Headers); err == nil {
		rd.Source = proofSource{c}
	}
}

// office is the office a command uses: its -office flag, else the
// configured one.
func (g *global) office(flagValue string) (string, error) {
	o := flagValue
	if o == "" {
		o = g.cfg.Office
	}
	if o == "" {
		return "", usage("no office: set office (or -office) to the office identifier <name>_<suffix> the recipient uses")
	}
	if boxrec.CheckOffice(o) != nil {
		return "", usage("office %q is not an office identifier <name>_<suffix>", termsafe.Abbrev(o))
	}
	return o, nil
}

// legs are the endpoints a publisher publishes and settles through. None
// has a default.
func (g *global) legs() (send.Legs, error) {
	var l send.Legs
	hc, err := g.headerClient()
	if err != nil {
		return l, err
	}
	l.Headers = hc
	chain, err := g.chain(hc)
	if err != nil {
		return l, err
	}
	l.Chain = chain
	if l.Settler, l.Arcade, err = g.settler(chain); err != nil {
		return l, err
	}
	// A unicast publisher confirms by lookup a host that admitted nothing
	// (spec section 9), so it needs the hosts; on the plane the reader
	// confirms that the hosts named hold what the facade took, when hosts
	// are configured.
	if rd, err := g.reader(); err == nil {
		l.Reader = rd
	} else if g.cfg.Mode == config.ModeUnicast {
		return l, err
	}
	switch g.cfg.Mode {
	case config.ModeUnicast:
		if g.cfg.Facade != "" {
			return l, usage("facade is for mode plane; mode unicast submits to every host in hosts, so leave facade unset")
		}
		need, err := config.Need(g.cfg.Quorum, len(g.cfg.Hosts))
		if err != nil {
			return l, usage("%v (config key quorum)", err)
		}
		l.Hosts = &unicast.Set{Hosts: g.cfg.Hosts, Need: need, Retries: send.Retries, HTTP: httpClient, Note: g.say, Verbose: g.verbose}
	default:
		if g.cfg.Facade == "" {
			return l, usage("facade must be configured (config key facade): the overlay host a publisher submits to on the plane (or set mode = unicast to submit to every host in hosts)")
		}
		l.Facade = &publish.Facade{Base: g.cfg.Facade, HTTP: httpClient}
		var direct []string
		for _, h := range g.cfg.Hosts {
			if strings.TrimRight(h, "/") != strings.TrimRight(g.cfg.Facade, "/") {
				direct = append(direct, h)
			}
		}
		if len(direct) > 0 {
			l.Direct = &unicast.Set{Hosts: direct, Need: len(direct), Retries: send.Retries, HTTP: httpClient, Note: g.say, Verbose: g.verbose}
		}
	}
	return l, nil
}

// engine opens a publisher over an open home, and finishes whatever a
// previous run left.
func (g *global) engine(ctx context.Context, h *home, treeCount int) (*send.Engine, error) {
	return g.engineFor(ctx, h, treeCount, false)
}

// engineFor is engine; with lenient set, work a previous run left that
// cannot be finished now is reported and left for the next command, and
// the publisher is returned all the same. drop runs so: an envelope that
// cannot reach a host must not keep a retraction from the chain.
func (g *global) engineFor(ctx context.Context, h *home, treeCount int, lenient bool) (*send.Engine, error) {
	g.finishOthers(ctx, h)
	g.indexKeys(ctx, h.e.Wallet(), h.root, true)
	return g.openEngine(ctx, h, h.me, treeCount, lenient)
}

// finishOthers finishes what a previous run left under the home's other
// keys (an object not confirmed published, a sweep in flight, a tree
// signed and not adopted) before the command's own key runs: each is
// published by its own key's publisher. What cannot be finished now is
// noted and left for the next command.
func (g *global) finishOthers(ctx context.Context, h *home) {
	for _, st := range h.root.All() {
		if st == h.st || (len(st.Outbox) == 0 && st.InFlight() == nil && len(st.PendingTrees) == 0) {
			continue
		}
		p := h.self()
		if st != h.root {
			var err error
			if p, err = g.derive(ctx, h, st.Label); err != nil {
				g.say("work left under %s is not finished: %v", st.Label, err)
				continue
			}
		}
		eng, err := g.openEngine(ctx, h, p, g.cfg.TreeCount, true)
		if err != nil {
			g.say("work left under %s is not finished: %v", p.what(), err)
			continue
		}
		_ = eng.Close(context.WithoutCancel(ctx))
	}
}

// openEngine opens a publisher under p.
func (g *global) openEngine(ctx context.Context, h *home, p *persona, treeCount int, lenient bool) (*send.Engine, error) {
	legs, err := g.legs()
	if err != nil {
		return nil, err
	}
	need, err := config.Need(g.cfg.Quorum, len(g.cfg.Hosts))
	if err != nil {
		if g.cfg.Mode == config.ModeUnicast || len(g.cfg.Hosts) > 0 {
			return nil, usage("%v (config key quorum)", err)
		}
		need = 0
	}
	fees, err := g.fees(ctx)
	if err != nil {
		return nil, err
	}
	o := send.Options{TreeCount: treeCount, TreeSats: limits.DefaultTreeSats, Ahead: limits.DefaultAhead,
		Fees: fees, ObjectBound: g.cfg.ObjectBound, Poll: poll, Wait: 10 * time.Minute, PlaneNeed: need}
	if uint32(treeCount) <= o.Ahead { //nolint:gosec // bounded by the limits
		o.Ahead = uint32(treeCount / 2) //nolint:gosec // bounded by the limits
	}
	o.Funder, o.KeyFor = h.e.Signer(), g.keyFor(ctx, h)
	eng, err := send.New(p.st, p.signer, h.e.Pool, legs, o)
	if err != nil {
		return nil, err
	}
	eng.Note, eng.Verbose = g.say, g.verbose
	if err := eng.Start(ctx); err != nil {
		if !lenient || ctx.Err() != nil {
			_ = eng.Close(context.WithoutCancel(ctx))
			return nil, err
		}
		g.say("work an earlier command left is not finished, and is left for the next command: %v", err)
	}
	return eng, nil
}

// tallies prints, in mode unicast, each host's count of what it took and
// what it missed.
func (g *global) tallies(eng *send.Engine) {
	if eng.Legs.Hosts == nil {
		return
	}
	for _, t := range eng.Legs.Hosts.Tallies() {
		line := fmt.Sprintf("host %s: took %d object(s), missed %d", t.Host, t.Took, t.Missed)
		if t.Missed > 0 {
			line += ": " + strings.Join(t.MissedWhat, ", ")
		}
		_, _ = fmt.Fprintln(g.stdout, line)
	}
}

const initHelp = `usage: bbox init

Create the home (mode 0700): an identity key and an empty coin pool. Print
the identity key, which is the address senders seal envelopes to, and the
fund address for the configured network. A home that exists is left alone
and printed.

With wallet = wire:<URL> no key is written: the BRC-100 wallet at that
loopback URL holds the identity key, and the home pins it (keyholder.json)
and keeps the coin pool. A home opened later with another wallet, or with
none, is refused. The pin is trust on first use: init prints the identity
key the wallet answers and pins it only once you confirm (-yes confirms);
check it against the wallet before you do. An identity.json stub names
keyholder.json, so that an older bbox refuses the home rather than make a
key in it.`

func cmdInit(_ context.Context, g *global, args []string) error {
	fs := g.flagSet("init", initHelp)
	yes := fs.Bool("yes", false, "with wallet = wire:<URL>: pin the wallet's identity key without asking")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usage("init takes no arguments")
	}
	// The lock is taken before the wallet is made or opened: a home that
	// exists may be in use.
	if err := os.MkdirAll(g.cfg.Home, 0o700); err != nil {
		return err
	}
	unlock, err := g.lockHome()
	if err != nil {
		return err
	}
	defer unlock()
	var e *homeWallet
	if g.cfg.WireURL() != "" {
		if e, err = g.initWire(*yes); err != nil {
			return err
		}
	} else {
		if _, err := os.Stat(filepath.Join(g.cfg.Home, keyholderFile)); err == nil {
			return usage("the home %s keeps its key in a wallet of its own (%s): set wallet to that wallet", g.cfg.Home, keyholderFile)
		}
		_, err := bwallet.Create(g.cfg.Home, send.Profile)
		switch {
		case errors.Is(err, bwallet.ErrIdentityExists):
			g.say("the home %s exists; left as it is", g.cfg.Home)
		case err != nil:
			return err
		default:
			_, _ = fmt.Fprintln(g.stdout, "created", g.cfg.Home)
		}
		if e, err = g.openWallet(); err != nil {
			return err
		}
	}
	if err := os.Chmod(g.cfg.Home, 0o700); err != nil {
		return err
	}
	addr, err := e.FundAddress(e.Mainnet)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(g.stdout, "identity     %s\nfund address %s (%s)\n", e.Signer().IdentityHex(), addr, g.cfg.Network)
	return nil
}

const fundHelp = `usage: bbox fund -pay SATS [-wallet URL] [-mined-only]
       bbox fund -txid TXID
       bbox fund -beef FILE|- [-mined-only]
       bbox fund [-blocks N] [-batch N] [-rescan]   (coinbase: regtest only)

With -pay, a BRC-100 wallet on this machine (-wallet URL, config key
wallet_url, or the wallet a home on one holds its key in; loopback only,
http for the wallet wire, json+http for a desktop wallet) pays SATS to the
fund address and hands the payment back, and it is taken as -beef takes
it. The wallet asks its user first, picks its own coins and keeps its
change. A payment not mined yet is held until its proof arrives, which the
next command that spends collects.

Otherwise, fund the home's pool from a payment you sent from your own
wallet to the fund address init printed. This is how a home on a real network (main or
test) is funded, and it needs no node of your own.

With -txid, import a mined payment: read the transaction TXID and its
proof from the chain view (chain; WhatsOnChain by default), check the
proof against the header source, and add every output it pays to the fund
address to the pool. A payment not mined yet is refused: wait for its
block, or import its BEEF.

With -beef, import the payment as the BEEF your wallet hands over (a file,
or - for standard input; binary or hex), with no lookup at all. A mined
payment's proof is checked against the header source. One not mined yet
is taken when every transaction it spends carries a proof and its scripts
verify against them; its outputs are held until it mines, and a later
command collects its proof. -mined-only (config key fund_mined_only)
refuses an unmined one instead.

Coinbase: only on a regtest chain you run (development and tests). Without
-txid or -beef, mine coinbase to the fund address through the node's
generatetoaddress, which only a chain you run answers. Coinbase can be
spent 100 blocks after it is mined, so the first fund mines 101 or more.
-rescan re-reads recent blocks for coinbase the pool lacks.

The address prefix follows the network (main: mainnet; test and regtest:
testnet), and an address for another network than the configured one,
above all a mainnet address on a test network, is refused before anything
is mined.`

// addressNetwork is the network a base58 P2PKH address is for.
func addressNetwork(addr string) (string, error) {
	b, err := base58.Decode(addr)
	if err != nil || len(b) != 25 {
		return "", fmt.Errorf("fund address %q does not decode", addr)
	}
	switch b[0] {
	case 0x00:
		return "main", nil
	case 0x6f:
		return "test", nil
	}
	return "", fmt.Errorf("fund address %q has version byte 0x%02x", addr, b[0])
}

// checkFundAddress refuses an address for another network than the
// configured one: above all a mainnet address on a test network, which a
// chain run for testing must never be asked to pay.
func checkFundAddress(addr, network string) error {
	n, err := addressNetwork(addr)
	if err != nil {
		return err
	}
	if (n == "main") != (network == "main") {
		return usage("the fund address %s is a %s address and network is %s; refusing to mine to it", addr, n, network)
	}
	return nil
}

// cmdFund imports a payment (-txid, -beef), or mines or rescans coinbase.
// Coinbase: only on a regtest chain you run (development and tests).
func cmdFund(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("fund", fundHelp)
	blocks := fs.Int("blocks", 101, "coinbase: only on a regtest chain you run (development and tests); blocks to mine to the fund address")
	batch := fs.Int("batch", bwallet.DefaultFundBatch, "coinbase: only on a regtest chain you run (development and tests); blocks per generatetoaddress call")
	rescan := fs.Bool("rescan", false, "coinbase: only on a regtest chain you run (development and tests); re-read the last -blocks blocks for coinbase the pool lacks instead of mining")
	txid := fs.String("txid", "", "import this mined payment, sent from your own wallet to the fund address (main, test)")
	beef := fs.String("beef", "", "import this payment as the BEEF your wallet handed over: a file, or - for standard input (main, test)")
	minedOnly := fs.Bool("mined-only", g.cfg.FundMinedOnly, "with -beef or -pay, refuse a payment that has not mined yet (config key fund_mined_only)")
	paySats := fs.Uint64("pay", 0, "have a BRC-100 wallet pay this many satoshis to the fund address, and take the payment")
	walletURL := fs.String("wallet", "", "with -pay: the wallet that pays (default wallet_url, or the wallet holding the home's key); loopback only")
	fs.BoolVar(&g.walletAny, "wallet-any", false, "with -pay, on a home pinned to a wallet: pay from another wallet (warns)")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usage("fund takes no arguments")
	}
	if *walletURL != "" && *paySats == 0 {
		return usage("-wallet goes with -pay")
	}
	if *paySats != 0 {
		if *txid != "" || *beef != "" || *rescan {
			return usage("-pay, -txid, -beef and -rescan are exclusive")
		}
		return g.fundFromWallet(ctx, *walletURL, *paySats, *minedOnly)
	}
	if *txid != "" || *beef != "" {
		if *rescan {
			return usage("-txid and -beef do not take -rescan")
		}
		if *txid != "" && *beef != "" {
			return usage("-txid and -beef are exclusive")
		}
		if *beef != "" {
			return g.importBEEF(ctx, *beef, *minedOnly)
		}
		return g.importPayment(ctx, *txid)
	}
	if *blocks < 1 {
		return usage("-blocks must be at least 1")
	}
	if g.cfg.Network == "main" {
		return usage("fund without -txid or -beef mines coinbase (coinbase: only on a regtest chain you run, for development and tests); on network main, import a payment you sent from your own wallet to the fund address with fund -txid or fund -beef")
	}
	e, unlock, err := g.lockedWallet()
	if err != nil {
		return err
	}
	defer unlock()
	addr, err := e.FundAddress(e.Mainnet)
	if err != nil {
		return err
	}
	if err := checkFundAddress(addr, g.cfg.Network); err != nil {
		return err
	}
	rpc, asset, err := g.node(true)
	if err != nil {
		return err
	}
	hc, err := g.headerClient()
	if err != nil {
		return err
	}
	tip, err := hc.CurrentHeight(ctx)
	if err != nil {
		return fmt.Errorf("chain tip: %w", err)
	}
	_, _ = fmt.Fprintf(g.stdout, "pool before: %d output(s), %d sat; chain tip %d; fund address %s\n", e.Pool.Count(), e.Pool.Balance(), tip, addr)
	var added int
	if *rescan {
		from := uint32(0)
		if uint32(*blocks) < tip { //nolint:gosec // a flag value
			from = tip - uint32(*blocks) //nolint:gosec // a flag value
		}
		added, err = bwallet.Rescan(ctx, e.Signer(), e.Pool, asset, from, tip)
	} else {
		added, _, err = bwallet.FundFromCoinbase(ctx, e.Signer(), e.Pool, rpc, asset, *blocks, *batch)
	}
	if err != nil {
		return err
	}
	h := tip
	if t2, err := hc.CurrentHeight(ctx); err == nil {
		h = t2
	}
	_, _ = fmt.Fprintf(g.stdout, "pool after:  %d output(s), %d sat (+%d); immature %d; chain tip %d\n",
		e.Pool.Count(), e.Pool.Balance(), added, len(e.Pool.Immature(h)), h)
	return nil
}

// importPayment adds the outputs a mined payment pays to the fund address
// to the pool, read from the chain view once its proof holds against the
// header source.
func (g *global) importPayment(ctx context.Context, txid string) error {
	if h, err := chainhash.NewHashFromHex(txid); err != nil || h.String() != txid {
		return usage("-txid %q is not a transaction id (64 lowercase hex characters)", termsafe.Abbrev(txid))
	}
	e, unlock, err := g.lockedWallet()
	if err != nil {
		return err
	}
	defer unlock()
	hc, err := g.headerClient()
	if err != nil {
		return err
	}
	chain, err := g.chain(hc)
	if err != nil {
		return err
	}
	fund, err := e.Signer().FundScript()
	if err != nil {
		return err
	}
	// A payment the pool already holds, waiting for its block, is taken
	// in by recording its proof: importing it again would add nothing.
	if slices.Contains(e.Pool.UnprovenTxids(), txid) {
		n, unchecked, err := g.collectHeld(ctx, e.Pool, chain, hc, txid)
		switch {
		case err != nil:
			return err
		case n > 0:
			addr, _ := e.FundAddress(e.Mainnet)
			_, _ = fmt.Fprintf(g.stdout, "payment %s to %s mined: %d output(s) ready; pool %d output(s), %d sat\n", txid, addr, n, e.Pool.Count(), e.Pool.Balance())
			return nil
		case len(unchecked) > 0:
			return incomplete("payment %s is held in the pool, and the chain view's proof of it does not check against the header source: it stays held; run bbox fund -txid %s again later", txid, txid)
		}
		return incomplete("payment %s is held in the pool and has no block yet: run bbox fund -txid %s again once it mines", txid, txid)
	}
	im, err := bwallet.ImportTxid(ctx, txid, fund, chain, hc)
	if err != nil {
		return g.importError(e, txid, err)
	}
	g.dropSpent(ctx, chain, im)
	return g.pool(e, im)
}

// maxBEEFFile bounds what fund -beef reads: a BEEF at the import bound,
// written as hex, and a line end.
const maxBEEFFile = 2*guard.DefaultBound + 2

// importBEEF adds the outputs a payment handed over as BEEF pays to the
// fund address to the pool, checked against the header source with no
// lookup.
func (g *global) importBEEF(ctx context.Context, path string, minedOnly bool) error {
	r := g.stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return usage("-beef: %v", err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, maxBEEFFile+1))
	if err != nil {
		return fmt.Errorf("-beef: %w", err)
	}
	if len(b) > maxBEEFFile {
		return usage("-beef: more than %d bytes; a funding payment is far smaller", maxBEEFFile)
	}
	if t := bytes.TrimSpace(b); len(t) > 0 && len(t)%2 == 0 {
		if raw, err := hex.DecodeString(string(t)); err == nil {
			b = raw
		}
	}
	e, unlock, err := g.lockedWallet()
	if err != nil {
		return err
	}
	defer unlock()
	hc, err := g.headerClient()
	if err != nil {
		return err
	}
	fund, err := e.Signer().FundScript()
	if err != nil {
		return err
	}
	im, err := bwallet.ImportBEEF(ctx, b, fund, hc, bwallet.ImportOptions{RefuseUnmined: minedOnly})
	if err != nil {
		return g.importError(e, "in the BEEF", err)
	}
	// fund -beef looks nothing up to take the payment; with a chain view
	// configured, it still leaves out an output already spent.
	if g.cfg.ChainSpec() != "" {
		if chain, err := g.chain(hc); err == nil {
			g.dropSpent(ctx, chain, im)
		}
	}
	return g.pool(e, im)
}

// importError words an import's refusal.
func (g *global) importError(e *homeWallet, what string, err error) error {
	addr, _ := e.FundAddress(e.Mainnet)
	switch {
	case errors.Is(err, bwallet.ErrPaysNothing):
		return usage("payment %s pays nothing to the fund address %s", what, addr)
	case errors.Is(err, bwallet.ErrUnmined):
		return usage("payment %s has not mined yet: import it once it has a block, or import the BEEF your wallet hands over (fund -beef)", what)
	case errors.Is(err, nodeapi.ErrProofRefused):
		return refused("payment %s: its proof does not hold against the header source %s", what, g.cfg.Headers())
	case errors.Is(err, bwallet.ErrUnprovenParent):
		return refused("payment %s is not mined and spends a transaction with no proof: wait for its block and import it again", what)
	}
	return fmt.Errorf("payment %s: %w", what, err)
}

// dropSpent leaves out of an import every output the chain view shows
// spent: a payment imported again after its coin was spent, or one a
// wallet spent before handing it over, would put a coin in the pool that
// every later spend of it fails on. An output the view cannot answer for
// is kept.
func (g *global) dropSpent(ctx context.Context, chain nodeapi.Chain, im *bwallet.Import) {
	kept := im.Outputs[:0]
	for _, o := range im.Outputs {
		by, err := chain.Spender(ctx, o.TxID, o.Vout)
		if err == nil && by != "" {
			g.say("output %s is spent by %s already: not added to the pool", o.Outpoint(), by)
			im.Sats -= o.Satoshis
			continue
		}
		kept = append(kept, o)
	}
	im.Outputs = kept
}

// pool adds an imported payment's outputs to the pool.
func (g *global) pool(e *homeWallet, im *bwallet.Import) error {
	addr, _ := e.FundAddress(e.Mainnet)
	added, err := e.Pool.Add(im.Outputs...)
	if err != nil {
		return err
	}
	if im.Mined {
		_, _ = fmt.Fprintf(g.stdout, "imported %d of %d output(s) paying %s, %d sat, mined at height %d; pool %d output(s), %d sat\n",
			added, len(im.Outputs), addr, im.Sats, im.Height, e.Pool.Count(), e.Pool.Balance())
	} else {
		_, _ = fmt.Fprintf(g.stdout, "imported %d of %d output(s) paying %s, %d sat, not mined yet: held until it mines, when a later command collects its proof; pool %d output(s), %d sat\n",
			added, len(im.Outputs), addr, im.Sats, e.Pool.Count(), e.Pool.Balance())
	}
	if added < len(im.Outputs) {
		g.say("note: %d output(s) were in the pool already", len(im.Outputs)-added)
	}
	return nil
}

const officeHelp = `usage: bbox office new <name>
       bbox office list

new draws the office's 10-letter suffix uniformly at random and prints the
office identifier <name>_<suffix>, its topic, and the line a host's
BBOX_OFFICES takes to carry it. <name> is 1 to 31 lowercase letters and
single underscores, starting and ending with a letter. The suffix is not a
secret and not an access control: it keeps unrelated offices off each
other's topic.

When a home exists, the office is recorded in it with a key of its own,
made by the wallet (bbox/office/<office>): the key others write to at this
office, and the key this home reads and acknowledges as there. new prints
the key, the OFFICE/KEY a sender gives bbox send, and the bfinger link line
that shows the office under a bfinger name. list prints each office
recorded and its key.`

func cmdOffice(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("office", officeHelp)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	switch {
	case len(pos) == 2 && pos[0] == "new":
		if boxrec.CheckOfficeName(pos[1]) != nil {
			return usage("office name %q: 1 to %d lowercase letters and single underscores, starting and ending with a letter", termsafe.Abbrev(pos[1]), boxrec.MaxOfficeName)
		}
		office, err := boxrec.NewOffice(pos[1], rand.Reader)
		if err != nil {
			return err
		}
		topic, _ := boxrec.Topic(office)
		var key string
		if _, serr := os.Stat(filepath.Join(g.cfg.Home, "identity.json")); serr == nil {
			h, err := g.openHome()
			if err != nil {
				return err
			}
			defer h.close()
			label, err := officeLabel(office)
			if err != nil {
				return err
			}
			p, err := g.derive(ctx, h, label)
			if err != nil {
				return err
			}
			h.root.AddOffice(office)
			if err := h.root.Save(); err != nil {
				return err
			}
			key = p.signer.IdentityHex()
			g.indexKeys(ctx, h.e.Wallet(), h.root, true)
		}
		_, _ = fmt.Fprintf(g.stdout, "office %s\ntopic  %s\nhost   BBOX_OFFICES=%s\n", office, topic, office)
		if key != "" {
			_, _ = fmt.Fprintf(g.stdout, "key    %s\nsend   %s/%s\nlink   bfinger link add contact bbox:%s/%s\n", key, office, key, office, key)
		}
		return nil
	case len(pos) == 1 && pos[0] == "list":
		e, err := g.openWallet()
		if err != nil {
			return err
		}
		st, err := send.LoadState(g.cfg.Home, e.Signer().IdentityHex())
		if err != nil {
			return err
		}
		for _, o := range st.Offices {
			line := o
			if label, err := officeLabel(o); err == nil {
				if k := st.ByLabel(label); k != nil {
					line += "  " + k.Identity
				}
			}
			_, _ = fmt.Fprintln(g.stdout, line)
		}
		return nil
	}
	return usage("office new <name> | office list")
}

const keysHelp = `usage: bbox keys

Print the keys this home acts under: its identity, each office's key and
each key it keeps for one recipient, with the label the wallet makes each
from. Only the labels and the public keys are in the home; the wallet
makes each key again from its label.`

func cmdKeys(_ context.Context, g *global, args []string) error {
	fs := g.flagSet("keys", keysHelp)
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usage("keys takes no arguments")
	}
	e, err := g.openWallet()
	if err != nil {
		return err
	}
	st, err := send.LoadState(g.cfg.Home, e.Signer().IdentityHex())
	if err != nil {
		return err
	}
	for _, k := range st.All() {
		if k.Label == "" {
			_, _ = fmt.Fprintf(g.stdout, "identity  %s\n", k.Identity)
			continue
		}
		kind, unit := labelKind(k.Label)
		_, _ = fmt.Fprintf(g.stdout, "%-9s %s  %s\n", kind, k.Identity, unit)
	}
	return nil
}

const doctorHelp = `usage: bbox doctor

Report the home (identity, pool, funding tree, what is persisted and not
yet published) and whether the configured node, header source, hosts and
priced host answer. Reads only: it publishes nothing and spends nothing.`

func cmdDoctor(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("doctor", doctorHelp)
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usage("doctor takes no arguments")
	}
	out := g.stdout
	_, _ = fmt.Fprintf(out, "home        %s\n", g.cfg.Home)
	_, _ = fmt.Fprintf(out, "network     %s\n", g.cfg.Network)
	if g.cfg.Office != "" {
		_, _ = fmt.Fprintf(out, "office      %s\n", termsafe.Text(g.cfg.Office))
	} else {
		_, _ = fmt.Fprintln(out, "office      not configured")
	}
	var tip uint32
	var hc *headers.Client
	if spec := g.cfg.Headers(); spec == "" {
		_, _ = fmt.Fprintln(out, "headers     NOT CONFIGURED (nothing can be verified)")
	} else if hc, _ = g.headerClient(); hc != nil {
		if n, err := hc.CurrentHeight(ctx); err != nil {
			_, _ = fmt.Fprintf(out, "headers     %s: %v\n", spec, err)
		} else {
			tip = n
			_, _ = fmt.Fprintf(out, "headers     %s tip %d\n", spec, n)
		}
	}
	if spec := g.cfg.ChainSpec(); spec == "" {
		_, _ = fmt.Fprintln(out, "chain       not configured (chain)")
	} else {
		_, _ = fmt.Fprintf(out, "chain       %s\n", spec)
	}
	if spec := g.cfg.SettleSpec(); spec == "" {
		_, _ = fmt.Fprintln(out, "settle      not configured")
	} else if _, a, err := g.settler(nil); err != nil {
		_, _ = fmt.Fprintf(out, "settle      %s: %v\n", spec, err)
	} else if a != nil {
		if err := a.Ping(ctx); err != nil {
			_, _ = fmt.Fprintf(out, "settle      %s: NOT ANSWERING: %s\n", spec, firstLine(err.Error()))
		} else {
			_, _ = fmt.Fprintf(out, "settle      %s answering\n", spec)
		}
	} else {
		_, _ = fmt.Fprintf(out, "settle      %s\n", spec)
	}
	if f, err := g.fees(ctx); err != nil {
		_, _ = fmt.Fprintf(out, "fee         %v\n", err)
	} else {
		_, _ = fmt.Fprintf(out, "fee         %s satoshis/bytes, floor %d sat (%s)\n", rateOf(f), f.Floor, feeSource(g.cfg.Fee.Source))
	}
	if e, err := g.openWallet(); err != nil {
		_, _ = fmt.Fprintf(out, "identity    absent (%v)\n", err)
	} else {
		_, _ = fmt.Fprintln(out, g.walletLine(e))
		_, _ = fmt.Fprintf(out, "identity    %s\n", e.Signer().IdentityHex())
		if u := g.cfg.PayURL(); u != "" {
			_, _ = fmt.Fprintf(out, "pays from   %s (fund -pay, withdraw, history)\n", u)
		}
		_, _ = fmt.Fprintf(out, "pool        %d output(s), %d sat", e.Pool.Count(), e.Pool.Balance())
		if tip > 0 {
			_, _ = fmt.Fprintf(out, ", %d immature", len(e.Pool.Immature(tip)))
		}
		if n := len(e.Pool.UnprovenTxids()); n > 0 {
			_, _ = fmt.Fprintf(out, ", change from %d transaction(s) held until mined", n)
		}
		_, _ = fmt.Fprintln(out)
		if st, err := state.Load(g.cfg.Home, e.Signer().IdentityHex()); err != nil {
			_, _ = fmt.Fprintf(out, "state       UNREADABLE: %v\n", err)
		} else {
			if st.Tree != nil {
				_, _ = fmt.Fprintf(out, "tree        %s %d of %d left\n", st.Tree.Txid, st.Tree.Remaining(), st.Tree.Count)
			} else {
				_, _ = fmt.Fprintln(out, "tree        none yet (the first send mints one)")
			}
			for _, p := range st.UnsettledTrees() {
				_, _ = fmt.Fprintf(out, "tree        %s signed for coin %s and not recorded as minted; the next send, ack or drop asks the node what became of it\n", p.Tree.Txid, p.Coin.Outpoint())
			}
			_, _ = fmt.Fprintf(out, "sent        %d envelope(s), %d receipt(s), %d sweep(s)\n", len(st.Sent), len(st.Receipts), len(st.Sweeps))
			for _, p := range st.Outbox {
				_, _ = fmt.Fprintf(out, "outbox      %s %s persisted and not confirmed published; the next send, ack or drop publishes it\n", p.Kind, p.Txid)
			}
			if sw := st.InFlight(); sw != nil {
				_, _ = fmt.Fprintf(out, "sweep       %s in flight; the next drop finishes it\n", sw.Txid)
			}
			for _, w := range st.Withdrawals {
				for _, o := range w.KeptOut {
					_, _ = fmt.Fprintf(out, "withdraw    coin %s (%d sat) KEPT OUT of the pool by refused withdrawal %s: the chain view could not say it is unspent; the next withdraw -yes asks again\n", o.Outpoint(), o.Satoshis, w.Txid)
				}
				switch {
				case w.Refused != "":
				case !w.Sent:
					_, _ = fmt.Fprintf(out, "withdraw    %s recorded and NOT SENT; the next withdraw -yes sends it\n", w.Txid)
				case !w.Delivered:
					_, _ = fmt.Fprintf(out, "withdraw    %s paid on chain and NOT TAKEN by the wallet; withdraw -redeliver %s hands it over\n", w.Txid, w.Txid)
				}
			}
			for _, p := range st.OpenPayments {
				_, _ = fmt.Fprintf(out, "payment     %s held unsent by the wallet (accepted %t); the next history settles it\n", p.Txid, p.Accepted)
			}
			for _, sw := range st.Sweeps {
				if sw.Failed != "" {
					_, _ = fmt.Fprintf(out, "sweep       %s FAILED: %s; it retracts nothing (drop again to sweep its outputs)\n", sw.Txid, termsafe.Text(sw.Failed))
				}
			}
			index := map[string]string{}
			if len(st.Keys) > 0 {
				index = g.indexKeys(ctx, e.Wallet(), st, false)
			}
			for _, k := range st.All()[1:] {
				line := fmt.Sprintf("key         %s %s: %d envelope(s), %d receipt(s), %d sweep(s)", k.Label, k.Identity, len(k.Sent), len(k.Receipts), len(k.Sweeps))
				switch ix := index[k.Identity]; ix {
				case indexCommitted:
				case indexQueued:
					line += "; QUEUED for the principal's index, not committed: a lost home loses this key until borg's index verbs commit it"
				default:
					line += "; NOT IN the principal's index (" + ix + "): the next command that makes a key queues it"
				}
				if n := len(k.Outbox) + len(k.UnsettledTrees()); n > 0 {
					line += fmt.Sprintf("; %d object(s) or tree(s) not finished, which the next send, ack or drop finishes", n)
				}
				if k.InFlight() != nil {
					line += "; a sweep in flight"
				}
				_, _ = fmt.Fprintln(out, line)
			}
		}
	}
	switch {
	case g.cfg.Mode == config.ModeUnicast:
		need, err := config.Need(g.cfg.Quorum, len(g.cfg.Hosts))
		if err != nil {
			_, _ = fmt.Fprintf(out, "mode        unicast: %v\n", err)
		} else {
			_, _ = fmt.Fprintf(out, "mode        unicast: every object to each of %d host(s), published once %d take it (quorum %s)\n", len(g.cfg.Hosts), need, g.cfg.Quorum)
		}
	case g.cfg.Facade != "":
		_, _ = fmt.Fprintf(out, "mode        plane\nfacade      %s\n", g.cfg.Facade)
	default:
		_, _ = fmt.Fprintln(out, "mode        plane\nfacade      not configured")
	}
	for _, h := range g.cfg.Hosts {
		_, _ = fmt.Fprintf(out, "host        %s %s\n", h, ping(ctx, h, g.cfg.Timeout))
	}
	if g.cfg.HistoryHost != "" {
		t, err := reader.FetchTerms(ctx, termsClient(g.cfg.Timeout), g.cfg.HistoryHost)
		switch {
		case errors.Is(err, reader.ErrNoTerms):
			_, _ = fmt.Fprintf(out, "history     %s prices nothing\n", g.cfg.HistoryHost)
		case err != nil:
			_, _ = fmt.Fprintf(out, "history     %s: %v\n", g.cfg.HistoryHost, firstLine(err.Error()))
		default:
			_, _ = fmt.Fprintf(out, "history     %s serves terms (%d priced class(es))\n", g.cfg.HistoryHost, len(t.Classes))
		}
	}
	return nil
}

// rateOf is a fee policy's rate, as SATS/BYTES.
func rateOf(f mint.Fees) string {
	r := f.Rate
	if r.IsZero() {
		r = mint.Rate{Sats: f.SatPerByte, Bytes: 1}
	}
	return r.String()
}

// feeSource names a fee policy's source.
func feeSource(s string) string {
	if s == "" || s == feepolicy.SourceStatic {
		return "static"
	}
	return "the broadcaster's published policy"
}

// pingQuery is a question no class answers, which a live ls_bbox refuses
// with an error.
var pingQuery = reader.Query{}

// ping asks a host a question it must refuse: the host is up and runs the
// service.
func ping(ctx context.Context, base string, timeout time.Duration) string {
	c := &reader.Client{Timeout: timeout, HTTP: httpClient}
	_, err := c.Ask(ctx, base, pingQuery)
	switch {
	case err == nil || errors.Is(err, reader.ErrHost):
		return "answering"
	case strings.Contains(err.Error(), "status 5"):
		return "answering with an ERROR (" + firstLine(err.Error()) + ")"
	}
	return "NOT ANSWERING: " + firstLine(err.Error())
}

func termsClient(timeout time.Duration) *http.Client {
	if httpClient != nil {
		return httpClient
	}
	return &http.Client{Timeout: timeout}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

// field is someone else's text that fills one field of a line this command
// prints (a reference's locator, a class name, a refusal's words): filtered
// for the terminal, and held to that line. Such text is any UTF-8, and one
// with a line break in it would otherwise write lines of its own in a
// report, in this command's voice.
func field(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t', '\v', '\f', 0x85, 0x2028, 0x2029:
			return ' '
		}
		return r
	}, s)
	return termsafe.Text(s)
}

// plain is a note or an error filtered for the terminal, whole. termsafe
// bounds a line at 512 columns, and a line that quotes a refusal with two
// transaction ids and a host's words is longer: it would lose its end,
// which is where it says what to do. So each line is filtered in pieces of
// 256 runes: a piece holds nothing a terminal acts on once filtered, and
// joining pieces adds nothing, so the whole is as safe as its parts. At
// most 200 lines are printed.
func plain(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > termsafe.MaxLines {
		lines = append(lines[:termsafe.MaxLines], "[truncated]")
	}
	for i, l := range lines {
		r := []rune(l)
		var b strings.Builder
		for len(r) > 0 {
			n := min(len(r), 256)
			b.WriteString(termsafe.Text(string(r[:n])))
			r = r[n:]
		}
		lines[i] = b.String()
	}
	return strings.Join(lines, "\n")
}
