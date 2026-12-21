package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/wirewallet"

	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/internal/testchain"
	"github.com/lightwebinc/bbox/send"
)

// deskWallet is a BRC-100 wallet with actions, as BSV Desktop is: keys,
// signatures and HMACs are a keyholder home's embedded wallet's.
// createAction pays one output from coinbase coins of a key of its own:
// signed and sent at once (fund -pay), or held for signAction, sent by
// sendWith and let go by abortAction (a priced question).
// internalizeAction takes a BRC-29 payment to its identity key, checked
// through the keyholder's wallet. refuse makes the next call that pays or
// takes fail; astray pays its own key instead of the output asked for.
type deskWallet struct {
	wallet.Interface
	chain *testchain.Chain
	key   *ec.PrivateKey

	mu       sync.Mutex
	coins    []string
	held     map[string]*transaction.Transaction
	sent     []string
	aborted  int
	took     []uint64
	refuse   error
	astray   bool
	failSend bool
}

// deskWallet makes the keyholder home and serves its wallet on loopback;
// it returns the wallet and its URL.
func (h *harness) deskWallet(keyholder string) (*deskWallet, string) {
	h.t.Helper()
	h.must(keyholder, "", "init")
	e, err := bwallet.Open(filepath.Join(h.dir, keyholder), send.Profile)
	if err != nil {
		h.t.Fatal(err)
	}
	k, err := ec.NewPrivateKey()
	if err != nil {
		h.t.Fatal(err)
	}
	a, err := script.NewAddressFromPublicKey(k.PubKey(), false)
	if err != nil {
		h.t.Fatal(err)
	}
	before := map[string]bool{}
	for _, t := range h.chain.Txids() {
		before[t] = true
	}
	if _, err := h.chain.Generate(10, a.AddressString); err != nil {
		h.t.Fatal(err)
	}
	d := &deskWallet{Interface: e, chain: h.chain, key: k, held: map[string]*transaction.Transaction{}}
	for _, t := range h.chain.Txids() {
		if !before[t] {
			d.coins = append(d.coins, t)
		}
	}
	if _, err := h.chain.Generate(testchain.Maturity, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		h.t.Fatal(err)
	}
	s := httptest.NewServer(wirewallet.Serve(d))
	h.t.Cleanup(s.Close)
	return d, s.URL
}

func (d *deskWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if args.Options != nil && len(args.Options.SendWith) > 0 {
		if d.failSend {
			d.failSend = false
			return nil, errors.New("desk: broadcast failed")
		}
		res := &wallet.CreateActionResult{}
		for _, id := range args.Options.SendWith {
			res.SendWithResults = append(res.SendWithResults, wallet.SendWithResult{Txid: id, Status: wallet.ActionResultStatusUnproven})
			for ref, tx := range d.held {
				if *tx.TxID() == id {
					if err := d.chain.Send(tx); err != nil {
						return nil, err
					}
					delete(d.held, ref)
					d.sent = append(d.sent, id.String())
				}
			}
		}
		return res, nil
	}
	if d.refuse != nil {
		err := d.refuse
		d.refuse = nil
		return nil, err
	}
	if len(args.Outputs) != 1 || len(d.coins) == 0 {
		return nil, errors.New("desk: one output, while coin lasts")
	}
	src := d.chain.Tx(d.coins[0])
	d.coins = d.coins[1:]
	mp, _, ok := d.chain.Proof(src.TxID().String())
	if !ok {
		return nil, errors.New("desk: no proof for its coin")
	}
	src.MerklePath = mp
	unlock, err := p2pkh.Unlock(d.key, nil)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(src, 0, unlock)
	o := args.Outputs[0]
	a, _ := script.NewAddressFromPublicKey(d.key.PubKey(), false)
	back, _ := p2pkh.Lock(a)
	to := script.NewFromBytes(o.LockingScript)
	if d.astray {
		to = back
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: o.Satoshis, LockingScript: to})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: src.Outputs[0].Satoshis - o.Satoshis - 200, LockingScript: back})
	if args.Options != nil && args.Options.SignAndProcess != nil && !*args.Options.SignAndProcess {
		ref := fmt.Sprintf("ref-%d", len(d.sent)+len(d.held)+d.aborted)
		d.held[ref] = tx
		return &wallet.CreateActionResult{SignableTransaction: &wallet.SignableTransaction{Reference: []byte(ref)}}, nil
	}
	if err := tx.Sign(); err != nil {
		return nil, err
	}
	if err := d.chain.Send(tx); err != nil {
		return nil, err
	}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		return nil, err
	}
	id, _ := chainhash.NewHashFromHex(tx.TxID().String())
	return &wallet.CreateActionResult{Txid: *id, Tx: beef}, nil
}

func (d *deskWallet) SignAction(_ context.Context, args wallet.SignActionArgs, _ string) (*wallet.SignActionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	tx := d.held[string(args.Reference)]
	if tx == nil {
		return nil, errors.New("desk: no such action")
	}
	if err := tx.Sign(); err != nil {
		return nil, err
	}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		return nil, err
	}
	id, _ := chainhash.NewHashFromHex(tx.TxID().String())
	return &wallet.SignActionResult{Txid: *id, Tx: beef}, nil
}

func (d *deskWallet) AbortAction(_ context.Context, args wallet.AbortActionArgs, _ string) (*wallet.AbortActionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held[string(args.Reference)] == nil {
		return nil, errors.New("desk: action not found")
	}
	delete(d.held, string(args.Reference))
	d.aborted++
	return &wallet.AbortActionResult{Aborted: true}, nil
}

func (d *deskWallet) InternalizeAction(ctx context.Context, args wallet.InternalizeActionArgs, _ string) (*wallet.InternalizeActionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refuse != nil {
		err := d.refuse
		d.refuse = nil
		return nil, err
	}
	_, tx, _, err := guard.ParseBEEF(args.Tx, guard.DefaultBound)
	if err != nil || tx == nil || len(args.Outputs) != 1 || args.Outputs[0].PaymentRemittance == nil {
		return nil, errors.New("desk: one BRC-29 output in an Atomic BEEF")
	}
	o, r := args.Outputs[0], args.Outputs[0].PaymentRemittance
	forSelf := true
	keyID := bwallet.PaymentKeyID(base64.StdEncoding.EncodeToString(r.DerivationPrefix), base64.StdEncoding.EncodeToString(r.DerivationSuffix))
	pub, err := d.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: bwallet.PaymentProtocol, KeyID: keyID,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: r.SenderIdentityKey}}, ForSelf: &forSelf}, "")
	if err != nil {
		return nil, err
	}
	a, _ := script.NewAddressFromPublicKey(pub.PublicKey, false)
	want, _ := p2pkh.Lock(a)
	if int(o.OutputIndex) >= len(tx.Outputs) || !tx.Outputs[o.OutputIndex].LockingScript.Equals(want) {
		return nil, errors.New("desk: the output does not pay this wallet's key")
	}
	d.took = append(d.took, tx.Outputs[o.OutputIndex].Satoshis)
	return &wallet.InternalizeActionResult{Accepted: true}, nil
}

func (d *deskWallet) counts() (sent, held, aborted int, took []uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sent), len(d.held), d.aborted, append([]uint64(nil), d.took...)
}

// leftOpen makes a payment the wallet holds unsent, as a run that stopped
// before any host answered would leave one, and returns its reference and
// txid.
func (d *deskWallet) leftOpen(t *testing.T) ([]byte, string) {
	t.Helper()
	ctx := context.Background()
	a, _ := script.NewAddressFromPublicKey(d.key.PubKey(), false)
	lock, _ := p2pkh.Lock(a)
	no := false
	res, err := d.CreateAction(ctx, wallet.CreateActionArgs{Outputs: []wallet.CreateActionOutput{{Satoshis: 5, LockingScript: lock.Bytes()}},
		Options: &wallet.CreateActionOptions{SignAndProcess: &no}}, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := res.SignableTransaction.Reference
	signed, err := d.SignAction(ctx, wallet.SignActionArgs{Reference: ref}, "")
	if err != nil {
		t.Fatal(err)
	}
	return ref, signed.Txid.String()
}

// onWire makes the home name one whose key the wallet at url holds.
func (h *harness) onWire(name, url string) {
	if h.homeEnv[name] == nil {
		h.homeEnv[name] = map[string]string{}
	}
	h.homeEnv[name]["BBOX_WALLET"] = "wire:" + url
}

// state reads a home's state file.
func (h *harness) state(name string) *state.State {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, name, state.File))
	if err != nil {
		h.t.Fatal(err)
	}
	var st state.State
	if err := json.Unmarshal(raw, &st); err != nil {
		h.t.Fatal(err)
	}
	return &st
}

var poolLine = regexp.MustCompile(`(?m)^pool +(\d+) output\(s\), (\d+) sat`)

// A home on a wallet of its own (wallet = wire:<URL>): no key is written,
// the wallet's identity is pinned, coinbase and sends sign through the
// wallet, context keys work (derived through the wallet's HMAC), and a
// home of either kind opened as the other, or on another wallet, is
// refused.
func TestWireHome(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	_, url := h.deskWallet("keyholder")
	h.onWire("desk", url)
	// Trust on first use: nothing is pinned without a yes.
	h.want(h.run("desk", "", "init"), exitUsage, "not pinned")
	h.want(h.run("desk", "n\n", "init"), exitUsage, "not pinned")
	if _, err := os.Stat(filepath.Join(h.dir, "desk", keyholderFile)); err == nil {
		t.Fatal("a refused pin wrote keyholder.json")
	}
	r := h.must("desk", "y\n", "init")
	if !strings.Contains(r.stdout, "answers identity key") {
		t.Fatalf("init does not print the key it pins:\n%s", r.stdout)
	}
	desk := identityLine.FindStringSubmatch(r.stdout)
	if desk == nil || !strings.Contains(r.stdout, "around the identity key of the wallet at "+url) {
		t.Fatalf("init:\n%s", r.stdout)
	}
	kh := h.must("keyholder", "", "doctor").stdout
	if !strings.Contains(kh, "identity    "+desk[1]) {
		t.Fatalf("the wire home's identity %s is not the keyholder's:\n%s", desk[1], kh)
	}
	if embeddedKey(filepath.Join(h.dir, "desk")) {
		t.Fatal("a wire home wrote a key")
	}
	// The stub keeps an older bbox from opening the home or making a key
	// in it.
	if _, err := bwallet.Open(filepath.Join(h.dir, "desk"), send.Profile); err == nil {
		t.Fatal("an embedded open of a wire home succeeded")
	}
	if _, err := bwallet.Create(filepath.Join(h.dir, "desk"), send.Profile); err == nil {
		t.Fatal("a key was made in a wire home")
	}
	var pin walletPin
	if b, err := os.ReadFile(filepath.Join(h.dir, "desk", keyholderFile)); err != nil || json.Unmarshal(b, &pin) != nil || pin.Identity != desk[1] {
		t.Fatalf("the pin: %+v %v", pin, err)
	}
	h.must("desk", "", "fund", "-blocks", "102")
	if d := h.must("desk", "", "doctor").stdout; !strings.Contains(d, "wallet      wire:"+url) || !strings.Contains(d, "pays from   "+url) {
		t.Fatalf("doctor:\n%s", d)
	}

	// Context keys on a wire home: a conversation both ways, each side
	// sending from a key kept for the other.
	bob := h.identity("bob")
	h.newOffice("bob")
	tx := h.send("desk", bob, "from a wire home")
	if r := h.must("bob", "", "read", tx); !strings.Contains(r.stdout, "from a wire home") {
		t.Fatalf("read:\n%s\n%s", r.stdout, r.stderr)
	}
	if r := h.must("desk", "", "keys"); !strings.Contains(r.stdout, bob) {
		t.Fatalf("keys:\n%s", r.stdout)
	}

	// The wrong kind, and another wallet, are refused.
	delete(h.homeEnv["desk"], "BBOX_WALLET")
	h.want(h.run("desk", "", "keys"), exitUsage, "keeps its key in a wallet of its own")
	h.onWire("bob", url)
	h.want(h.run("bob", "", "keys"), exitUsage, "holds an embedded key")
	h.want(h.run("bob", "", "init"), exitUsage, "holds an embedded key")
	delete(h.homeEnv["bob"], "BBOX_WALLET")
	_, other := h.deskWallet("other")
	h.onWire("desk", other)
	h.want(h.run("desk", "", "keys"), exitRefused, "it is not this home's wallet")
	h.homeEnv["desk"]["BBOX_WALLET"] = "wire:http://192.0.2.1:3321"
	h.want(h.run("desk", "", "doctor"), exitUsage, "loopback")
}

// fund -pay: the wallet pays the fund address and the payment is taken,
// held until it mines and then proven by the next command that spends; the
// flag rules hold; a payment that pays someone else is refused; one the
// wallet refuses spends nothing.
func TestFundPayFromWallet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	alice := h.identity("alice")
	h.must("bob", "", "init")

	h.want(h.run("bob", "", "fund", "-wallet", url), exitUsage, "-wallet goes with -pay")
	h.want(h.run("bob", "", "fund", "-pay", "5000", "-blocks", "1"), exitUsage, "")
	h.want(h.run("bob", "", "fund", "-pay", "5000"), exitUsage, "needs a wallet")
	h.want(h.run("bob", "", "fund", "-pay", "5000", "-wallet", "http://192.0.2.1:3321"), exitUsage, "loopback")

	h.chain.SetHold(true)
	r := h.must("bob", "", "fund", "-pay", "200000", "-wallet", url)
	if !strings.Contains(r.stdout, "imported 1 of 1 output(s)") || !strings.Contains(r.stdout, "not mined yet") {
		t.Fatalf("fund -pay:\n%s\n%s", r.stdout, r.stderr)
	}
	if out := h.must("bob", "", "doctor").stdout; !strings.Contains(out, "1 output(s), 200000 sat") || !strings.Contains(out, "held until mined") {
		t.Fatalf("doctor after fund -pay:\n%s", out)
	}
	h.chain.SetHold(false)
	h.chain.Mine()
	h.env["BBOX_WALLET_URL"] = url
	h.must("bob", "", "fund", "-pay", "300000")
	h.newOffice("bob")
	h.send("bob", alice, "funded by the wallet")
	if out := h.must("bob", "", "doctor").stdout; strings.Contains(out, "held until mined") {
		t.Fatalf("doctor after the payment mined:\n%s", out)
	}

	d.mu.Lock()
	d.refuse = errors.New("the user said no") // the wire carries a status, not the text
	d.mu.Unlock()
	h.want(h.run("bob", "", "fund", "-pay", "100000"), exitUsage, "did not answer with a payment")
	d.mu.Lock()
	d.astray = true
	d.mu.Unlock()
	h.want(h.run("bob", "", "fund", "-pay", "100000"), exitRefused, "pays nothing to the fund address")
}

// withdraw: a preview spends nothing; -sats pays that much to the wallet's
// BRC-29 key and keeps the change; a hand-over the wallet refuses is
// redelivered from the record, and only to that wallet; everything free
// goes with no -sats; coin waiting for a block and immature coinbase stay.
func TestWithdrawToTheWallet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	h.identity("alice")
	pool := func() (string, string) {
		m := poolLine.FindStringSubmatch(h.must("alice", "", "doctor").stdout)
		if m == nil {
			t.Fatal("doctor printed no pool")
		}
		return m[1], m[2]
	}
	took := func() []uint64 { _, _, _, t := d.counts(); return t }
	n0, s0 := pool()

	h.want(h.run("alice", "", "withdraw", "-wallet", url, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"), exitUsage, "flags only")
	h.want(h.run("alice", "", "withdraw", "-yes"), exitUsage, "needs a wallet")
	h.want(h.run("alice", "", "withdraw", "-wallet", "http://192.0.2.1:3321", "-yes"), exitUsage, "loopback")
	h.want(h.run("alice", "", "withdraw", "-wallet", url, "-redeliver", strings.Repeat("ab", 32), "-yes"), exitUsage, "spends nothing new")
	h.want(h.run("alice", "", "withdraw", "-wallet", url, "-sats", "1", "-yes"), exitUsage, "dust")
	r := h.must("alice", "", "withdraw", "-wallet", url, "-sats", "5000")
	if n, s := pool(); !strings.Contains(r.stdout, "would pay 5000 satoshis") || !strings.Contains(r.stdout, "nothing was spent") || n != n0 || s != s0 || len(took()) != 0 {
		t.Fatalf("a preview:\n%s", r.stdout)
	}

	// Paid on chain, and the wallet refuses the hand-over: nothing is lost.
	d.mu.Lock()
	d.refuse = errors.New("desk: busy")
	d.mu.Unlock()
	r = h.run("alice", "", "withdraw", "-wallet", url, "-sats", "5000", "-yes")
	m := regexp.MustCompile(`withdraw -redeliver ([0-9a-f]{64})`).FindStringSubmatch(r.stderr)
	if r.code != exitIncomplete || m == nil {
		t.Fatalf("a hand-over the wallet refused: exit %d\n%s%s", r.code, r.stdout, r.stderr)
	}
	txid := m[1]
	if h.chain.Tx(txid) == nil {
		t.Fatalf("withdrawal %s was not sent", txid)
	}
	if out := h.must("alice", "", "doctor").stdout; !strings.Contains(out, txid+" paid on chain and NOT TAKEN") {
		t.Fatalf("doctor:\n%s", out)
	}
	if _, err := os.Stat(noticePath(filepath.Join(h.dir, "alice"), txid)); err != nil {
		t.Fatalf("notice: %v", err)
	}
	_, other := h.deskWallet("other")
	h.want(h.run("alice", "", "withdraw", "-wallet", other, "-redeliver", txid), exitUsage, "hand it to that wallet")
	if r := h.must("alice", "", "withdraw", "-wallet", url, "-redeliver", txid); !strings.Contains(r.stdout, "the wallet took withdrawal "+txid) || len(took()) != 1 || took()[0] != 5000 {
		t.Fatalf("redeliver:\n%s (took %v)", r.stdout, took())
	}
	h.want(h.run("alice", "", "withdraw", "-wallet", url, "-redeliver", strings.Repeat("cd", 32)), exitUsage, "recorded no withdrawal")

	// The change waits for its block; then everything free goes.
	h.chain.Mine()
	h.newOffice("alice")
	h.send("alice", h.identity("bob"), "collects the change's proof")
	r = h.must("alice", "", "withdraw", "-wallet", url, "-yes")
	if !strings.Contains(r.stdout, "the wallet took withdrawal") || len(took()) != 2 || took()[1] < 1000000000 {
		t.Fatalf("withdraw everything:\n%s\n%s (took %v)", r.stdout, r.stderr, took())
	}
	if st := h.state("alice"); len(st.Withdrawals) != 2 || !st.Withdrawals[1].Delivered {
		t.Fatalf("records: %+v", st.Withdrawals)
	}

	// A home with only coinbase not yet mature has nothing free.
	h.must("carol", "", "init")
	h.want(h.run("carol", "", "withdraw", "-wallet", url, "-yes"), exitRefused, "no free coin")
	h.must("carol", "", "fund", "-blocks", "1")
	h.want(h.run("carol", "", "withdraw", "-wallet", url, "-yes"), exitRefused, "no free coin")
}

// A withdrawal a run recorded and stopped before sending is sent by the
// next withdraw -yes; one whose coin went elsewhere meanwhile is refused,
// its coins given back, and nothing is paid.
func TestWithdrawAStoppedRun(t *testing.T) {
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	h.identity("alice")
	stop := func(args ...string) {
		t.Helper()
		testKill = func(string) { panic("stopped") }
		defer func() {
			testKill = nil
			if recover() == nil {
				t.Fatal("the run was not stopped")
			}
		}()
		h.run("alice", "", args...)
	}
	recorded := func() state.Withdrawal {
		t.Helper()
		st := h.state("alice")
		if len(st.Withdrawals) == 0 {
			t.Fatal("no withdrawal recorded")
		}
		return st.Withdrawals[len(st.Withdrawals)-1]
	}

	stop("withdraw", "-wallet", url, "-sats", "7000", "-yes")
	n := recorded()
	if n.Sent || h.chain.Tx(n.Txid) != nil {
		t.Fatalf("stopped before sending, and sent: %+v", n)
	}
	if out := h.must("alice", "", "doctor").stdout; !strings.Contains(out, "recorded and NOT SENT") {
		t.Fatalf("doctor:\n%s", out)
	}
	r := h.must("alice", "", "withdraw", "-wallet", url, "-sats", "6000", "-yes")
	if !strings.Contains(r.stderr, "withdrawal "+n.Txid+" was recorded and not sent: sending it") || h.chain.Tx(n.Txid) == nil {
		t.Fatalf("the next run:\n%s\n%s", r.stdout, r.stderr)
	}
	h.must("alice", "", "withdraw", "-wallet", url, "-redeliver", n.Txid)
	if _, _, _, took := d.counts(); len(took) != 2 {
		t.Fatalf("took %v", took)
	}

	// Recorded, stopped, and its coin spent by another transaction.
	_, s0 := poolOf(h, "alice")
	stop("withdraw", "-wallet", url, "-sats", "8000", "-yes")
	n = recorded()
	for _, c := range n.Coins {
		h.chain.SpendElsewhere(c.TxID, c.Vout, strings.Repeat("ef", 32))
	}
	h.want(h.run("alice", "", "withdraw", "-wallet", url, "-redeliver", n.Txid), exitRefused, "refused by the network")
	if n2 := recorded(); n2.Refused == "" || n2.Sent {
		t.Fatalf("record after the refusal: %+v", n2)
	}
	h.want(h.run("alice", "", "withdraw", "-wallet", url, "-redeliver", n.Txid), exitRefused, "never mines")
	if _, s1 := poolOf(h, "alice"); s1 >= s0 {
		t.Fatalf("pool %d after its coin was spent elsewhere, %d before", s1, s0)
	}
}

func poolOf(h *harness, name string) (int, int) {
	h.t.Helper()
	m := poolLine.FindStringSubmatch(h.must(name, "", "doctor").stdout)
	if m == nil {
		h.t.Fatal("doctor printed no pool")
	}
	var n, s int
	_, _ = fmt.Sscan(m[1], &n)
	_, _ = fmt.Sscan(m[2], &s)
	return n, s
}

// A wire home asks a priced question and its wallet pays it: made unsent,
// handed to the host, then sent by the wallet. One the wallet failed to
// send stays open, accepted, and the next priced question sends it; one
// no host accepted that the chain does not know is let go. A payment to
// the wire home's identity goes to the wallet (internalizeAction), not the
// pool; payee settle is refused on a wire home.
func TestWireHomePaysAndTakes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	h.onWire("desk", url)
	h.identity("alice")
	desk := h.identity("desk")
	h.identity("payee")
	h.newOffice("desk")
	h.startPaid(t, "payee", 7)
	tx := h.send("alice", desk, "read me later")
	h.must("desk", "", "read", tx)
	h.must("desk", "", "ack", tx)

	r := h.must("desk", "", "history")
	if sent, held, _, _ := d.counts(); !strings.Contains(r.stdout, "paid 7 sat") || !strings.Contains(r.stdout, tx) || sent != 1 || held != 0 {
		t.Fatalf("history through the wallet (sent %d, held %d):\n%s\n%s", sent, held, r.stdout, r.stderr)
	}
	if st := h.state("desk"); len(st.OpenPayments) != 0 {
		t.Fatalf("after a sent payment: %d open", len(st.OpenPayments))
	}
	d.mu.Lock()
	d.failSend = true
	d.mu.Unlock()
	h.must("desk", "", "history")
	st := h.state("desk")
	if len(st.OpenPayments) != 1 || !st.OpenPayments[0].Accepted {
		t.Fatalf("a payment the wallet did not send: %+v", st.OpenPayments)
	}
	if out := h.must("desk", "", "doctor").stdout; !strings.Contains(out, "held unsent by the wallet (accepted true)") {
		t.Fatalf("doctor:\n%s", out)
	}
	r = h.must("desk", "", "history")
	if st := h.state("desk"); len(st.OpenPayments) != 0 || !strings.Contains(r.stderr, "the host accepted it, and the wallet sent it") {
		t.Fatalf("an accepted payment sent again: %d open\n%s", len(st.OpenPayments), r.stderr)
	}

	// A payment no host accepted (a run stopped before any answer) that
	// the chain does not know is let go: its coins are the wallet's again.
	ref, txid := d.leftOpen(t)
	h.editState("desk", func(st map[string]any) {
		st["openPayments"] = []any{map[string]any{"reference": hex.EncodeToString(ref), "txid": txid}}
	})
	r = h.must("desk", "", "history")
	if _, _, aborted, _ := d.counts(); aborted != 1 || !strings.Contains(r.stderr, "never accepted by a host and unknown to the chain, is let go") || len(h.state("desk").OpenPayments) != 0 {
		t.Fatalf("a payment never accepted (aborted %d):\n%s", aborted, r.stderr)
	}

	// A payment to the identity goes to the wallet.
	payTx := h.send("alice", desk, "a coffee", "-pay", "5000")
	r = h.must("desk", "", "internalize", payTx)
	if _, _, _, took := d.counts(); !strings.Contains(r.stdout, "taken by the wallet at "+url) || len(took) != 1 || took[0] != 5000 {
		t.Fatalf("internalize on a wire home (took %v):\n%s\n%s", took, r.stdout, r.stderr)
	}

	// payee settle takes payments into an embedded wallet only.
	ledger := filepath.Join(h.dir, "payments.jsonl")
	if err := os.WriteFile(ledger, h.paid.Ledger(), 0o600); err != nil {
		t.Fatal(err)
	}
	h.want(h.run("desk", "", "payee", "settle", ledger), exitUsage, "embedded wallet")
}

// A wire home pays and withdraws only through the wallet it is pinned to:
// another wallet is refused, and -wallet-any goes ahead with a warning.
func TestWalletPinHeld(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, url := h.deskWallet("keyholder")
	_, other := h.deskWallet("stranger")
	h.onWire("desk", url)
	h.identity("desk")
	h.want(h.run("desk", "", "fund", "-pay", "5000", "-wallet", other), exitRefused, "pass -wallet-any")
	h.want(h.run("desk", "", "withdraw", "-wallet", other), exitRefused, "pass -wallet-any")
	r := h.run("desk", "", "withdraw", "-wallet", other, "-wallet-any")
	if !strings.Contains(r.stdout+r.stderr, "WARNING: -wallet-any") {
		t.Fatalf("-wallet-any did not warn:\n%s%s", r.stdout, r.stderr)
	}
}

// R202, R205: a payment held until it mines becomes free coin for withdraw
// with no send or read between, and fund -txid on the held payment takes it
// in once it mines; fund -pay names its txid; a one-coin withdrawal pays the
// rate, not the old 100 satoshi floor.
func TestHeldPaymentWithdrawn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	took := func() []uint64 { _, _, _, t := d.counts(); return t }
	payTxid := regexp.MustCompile(`paid by the wallet at \S+ in ([0-9a-f]{64})`)

	h.must("bob", "", "init")
	h.chain.SetHold(true)
	r := h.must("bob", "", "fund", "-pay", "200000", "-wallet", url)
	if !strings.Contains(r.stdout, "not mined yet") || payTxid.FindStringSubmatch(r.stdout+r.stderr) == nil {
		t.Fatalf("fund -pay:\n%s\n%s", r.stdout, r.stderr)
	}
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-yes"), exitRefused, "no free coin")
	h.chain.SetHold(false)
	h.chain.Mine()
	r = h.must("bob", "", "withdraw", "-wallet", url, "-yes")
	if !strings.Contains(r.stdout, "the wallet took withdrawal") || !strings.Contains(r.stderr, "coin(s) ready") || len(took()) != 1 {
		t.Fatalf("withdraw after the payment mined:\n%s\n%s (took %v)", r.stdout, r.stderr, took())
	}
	// One input, one output, about 191 bytes at 100 satoshis per 1000:
	// the rate rounds up to 20.
	if fee := 200000 - took()[0]; fee != 20 {
		t.Fatalf("a one-coin withdrawal paid a fee of %d, want 20", fee)
	}

	// fund -txid on a payment the pool holds takes it in once it mines.
	h.must("carol", "", "init")
	h.chain.SetHold(true)
	r = h.must("carol", "", "fund", "-pay", "50000", "-wallet", url)
	m := payTxid.FindStringSubmatch(r.stdout + r.stderr)
	if m == nil {
		t.Fatalf("fund -pay printed no txid:\n%s\n%s", r.stdout, r.stderr)
	}
	h.want(h.run("carol", "", "fund", "-txid", m[1]), exitIncomplete, "no block yet")
	h.chain.SetHold(false)
	h.chain.Mine()
	if r := h.must("carol", "", "fund", "-txid", m[1]); !strings.Contains(r.stdout, "mined: 1 output(s) ready") {
		t.Fatalf("fund -txid on the held payment:\n%s\n%s", r.stdout, r.stderr)
	}
	if out := h.must("carol", "", "doctor").stdout; strings.Contains(out, "held until mined") {
		t.Fatalf("doctor after fund -txid:\n%s", out)
	}
}

// A held payment whose chain-view proof does not check against the header
// source stays held: withdraw finds no free coin, and fund -txid says the
// proof does not check, not that there is no block. Once the chain view
// answers a proof that checks, the coin is free.
func TestHeldPaymentBadProof(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, url := h.deskWallet("keyholder")
	payTxid := regexp.MustCompile(`paid by the wallet at \S+ in ([0-9a-f]{64})`)
	h.must("bob", "", "init")
	h.chain.SetHold(true)
	r := h.must("bob", "", "fund", "-pay", "200000", "-wallet", url)
	m := payTxid.FindStringSubmatch(r.stdout + r.stderr)
	if m == nil {
		t.Fatalf("fund -pay:\n%s\n%s", r.stdout, r.stderr)
	}
	h.mu.Lock()
	h.badProof = map[string]bool{m[1]: true}
	h.mu.Unlock()
	h.chain.SetHold(false)
	h.chain.Mine()
	r = h.run("bob", "", "withdraw", "-wallet", url, "-yes")
	h.want(r, exitRefused, "no free coin")
	if !strings.Contains(r.stderr, "does not check against the header source") {
		t.Fatalf("withdraw on a bad proof:\n%s", r.stderr)
	}
	h.want(h.run("bob", "", "fund", "-txid", m[1]), exitIncomplete, "does not check against the header source")
	if out := h.must("bob", "", "doctor").stdout; !strings.Contains(out, "held until mined") {
		t.Fatalf("doctor with a bad proof:\n%s", out)
	}
	h.mu.Lock()
	h.badProof = nil
	h.mu.Unlock()
	if r := h.must("bob", "", "withdraw", "-wallet", url, "-yes"); !strings.Contains(r.stdout, "the wallet took withdrawal") {
		t.Fatalf("withdraw once the proof checks:\n%s\n%s", r.stdout, r.stderr)
	}
}

// An operator's fee_floor stands for a withdrawal; a -sats near the top of
// uint64 is refused, not wrapped into a small sum that passes.
func TestWithdrawFloorAndHugeSats(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	d, url := h.deskWallet("keyholder")
	took := func() []uint64 { _, _, _, t := d.counts(); return t }
	h.must("bob", "", "init")
	h.must("bob", "", "fund", "-pay", "200000", "-wallet", url)
	h.chain.Mine()
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-sats", "18446744073709551600", "-yes"), exitRefused, "cannot pay")
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-sats", "18446744073709551600"), exitRefused, "cannot pay")
	if len(took()) != 0 {
		t.Fatalf("a refused withdrawal paid: %v", took())
	}
	h.homeEnv["bob"] = map[string]string{"BBOX_FEE_FLOOR": "100"}
	if r := h.must("bob", "", "withdraw", "-wallet", url, "-yes"); !strings.Contains(r.stdout, "the wallet took withdrawal") || len(took()) != 1 {
		t.Fatalf("withdraw:\n%s\n%s", r.stdout, r.stderr)
	}
	if fee := 200000 - took()[0]; fee < 100 {
		t.Fatalf("fee_floor 100 and a withdrawal paid a fee of %d", fee)
	}
}

// R192: a coin paid to a context key is not withdrawn with the fund key's
// coins; withdraw -key pays it to the wallet in a transaction of its own,
// sent as from that key, and -key all makes one transaction per key.
func TestWithdrawContextKey(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	d, url := h.deskWallet("keyholder")
	took := func() []uint64 { _, _, _, t := d.counts(); return t }
	h.identity("alice")
	h.identity("bob")
	var offices, okeys []string
	for _, name := range []string{"post", "shop"} {
		r := h.must("bob", "", "office", "new", name)
		offices = append(offices, officeLine.FindStringSubmatch(r.stdout)[1])
		okeys = append(okeys, keyLine.FindStringSubmatch(r.stdout)[1])
		h.a.Carry(offices[len(offices)-1])
		h.b.Carry(offices[len(offices)-1])
	}
	for i := range offices {
		for j := 0; j < 2; j++ {
			tx := h.send("alice", offices[i]+"/"+okeys[i], "a coffee", "-pay", "5000")
			h.must("bob", "", "-office", offices[i], "read", tx)
			h.must("bob", "", "-office", offices[i], "internalize", tx, "-no-ack")
		}
	}
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-key", okeys[0], "-sats", "3000"), exitUsage, "no -sats")
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-key", strings.Repeat("02", 33)), exitUsage, "no key of this home")
	h.chain.Mine()

	keyed := func(k string) int {
		g, _, _ := h.global("bob")
		e, err := g.openWallet()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, o := range e.Pool.Outputs() {
			if o.Derivation != nil && o.Derivation.OwnerHex == k {
				n++
			}
		}
		return n
	}
	if keyed(okeys[0]) != 2 || keyed(okeys[1]) != 2 {
		t.Fatalf("keyed coins %d %d, want 2 2", keyed(okeys[0]), keyed(okeys[1]))
	}
	if r := h.must("bob", "", "withdraw", "-wallet", url); !strings.Contains(r.stdout, "4 mined coin(s) paid to the home's keys are not counted") {
		t.Fatalf("a plain preview does not name the keys' coins:\n%s", r.stdout)
	}
	r := h.must("bob", "", "withdraw", "-wallet", url, "-key", okeys[0])
	if !strings.Contains(r.stdout, "from 2 coin of key "+okeys[0]) || len(took()) != 0 {
		t.Fatalf("a -key preview:\n%s", r.stdout)
	}
	// by its label, with two keys holding coin: only that key's coins
	label, err := officeLabel(offices[0])
	if err != nil {
		t.Fatal(err)
	}
	r = h.must("bob", "", "withdraw", "-wallet", url, "-key", label, "-yes")
	if !strings.Contains(r.stdout, "the wallet took withdrawal") || len(took()) != 1 || took()[0] >= 10000 || took()[0] < 9900 {
		t.Fatalf("withdraw -key:\n%s\n%s (took %v)", r.stdout, r.stderr, took())
	}
	st := h.state("bob")
	n := st.Withdrawals[len(st.Withdrawals)-1]
	if n.Sender != okeys[0] || n.Change != nil || len(n.Coins) != 2 {
		t.Fatalf("withdrawal record: sender %s change %v coins %d", n.Sender, n.Change, len(n.Coins))
	}
	if keyed(okeys[0]) != 0 || keyed(okeys[1]) != 2 {
		t.Fatal("withdraw -key took another key's coin, or left its own")
	}
	h.must("bob", "", "withdraw", "-wallet", url, "-redeliver", n.Txid)

	// -key all: one transaction per key, never two keys in one.
	r = h.must("bob", "", "withdraw", "-wallet", url, "-key", "all", "-yes")
	if len(took()) != 3 || keyed(okeys[1]) != 0 {
		t.Fatalf("withdraw -key all:\n%s\n%s (took %v)", r.stdout, r.stderr, took())
	}
	for _, w := range h.state("bob").Withdrawals {
		tx := h.chain.Tx(w.Txid)
		if tx == nil {
			t.Fatalf("withdrawal %s not on chain", w.Txid)
		}
		owners := map[string]bool{}
		for _, c := range w.Coins {
			if c.Derivation != nil {
				owners[c.Derivation.OwnerHex] = true
			}
		}
		if len(owners) > 1 {
			t.Fatalf("withdrawal %s joins keys %v", w.Txid, owners)
		}
	}
	h.want(h.run("bob", "", "withdraw", "-wallet", url, "-key", "all", "-yes"), exitRefused, "no key of this home")
}

// A -key withdrawal a run recorded and stopped before sending is sent by
// the next -key withdrawal, first.
func TestWithdrawKeyStoppedRun(t *testing.T) {
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	d, url := h.deskWallet("keyholder")
	h.identity("alice")
	h.identity("bob")
	r := h.must("bob", "", "office", "new", "post")
	office := officeLine.FindStringSubmatch(r.stdout)[1]
	okey := keyLine.FindStringSubmatch(r.stdout)[1]
	h.a.Carry(office)
	h.b.Carry(office)
	for i := 0; i < 2; i++ {
		tx := h.send("alice", office+"/"+okey, "a coffee", "-pay", "5000")
		h.must("bob", "", "-office", office, "read", tx)
		h.must("bob", "", "-office", office, "internalize", tx, "-no-ack")
	}
	func() {
		testKill = func(string) { panic("stopped") }
		defer func() {
			testKill = nil
			if recover() == nil {
				t.Fatal("the run was not stopped")
			}
		}()
		h.run("bob", "", "withdraw", "-wallet", url, "-key", okey, "-yes")
	}()
	st := h.state("bob")
	n := st.Withdrawals[len(st.Withdrawals)-1]
	if n.Sent || n.Sender != okey || h.chain.Tx(n.Txid) != nil {
		t.Fatalf("stopped before sending: %+v", n)
	}
	r = h.run("bob", "", "withdraw", "-wallet", url, "-key", okey, "-yes")
	if !strings.Contains(r.stderr, "withdrawal "+n.Txid+" was recorded and not sent: sending it") || h.chain.Tx(n.Txid) == nil {
		t.Fatalf("the next run:\n%s\n%s", r.stdout, r.stderr)
	}
	h.must("bob", "", "withdraw", "-wallet", url, "-redeliver", n.Txid)
	if _, _, _, took := d.counts(); len(took) != 1 {
		t.Fatalf("took %v", took)
	}
}
