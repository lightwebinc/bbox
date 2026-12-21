package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chainview"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/publish"
	"github.com/lightwebinc/bcommon/walletfund"

	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/send"
)

const withdrawHelp = `usage: bbox withdraw [-wallet URL] [-sats N] [-yes]
       bbox withdraw -key KEY|LABEL|all [-wallet URL] [-yes]
       bbox withdraw -redeliver TXID [-wallet URL]

Pay this home's free coin back to its BRC-100 wallet: -wallet URL, config
key wallet_url, or the wallet a home on one holds its key in, on this
machine (loopback only). The payment is BRC-29 to that wallet's identity
key, which the wallet is asked for: withdraw takes no address and no key,
so it pays no one else.

Only free coin is paid: mined pool coins locked to this home's fund key.
Funding trees, the coins of a payment sealed in an envelope, a payment to
one of the home's context keys, coin another command has taken, and change
not mined yet stay. With no -sats every free coin is paid, less the fee;
-sats N pays N and keeps the change, which is spendable once it mines.

A coin paid to one of the home's context keys (an office's, or a key kept
for one recipient) is never withdrawn with the fund key's coins: spending
them in one transaction would tie that key to the home on the chain.
-key KEY (the key, or its label) withdraws that key's mined coins alone,
in a transaction of their own, signed and sent as from that key: the
wallet sees that key as the payment's sender. -key all does the same for
each key holding coin, the identity key included, one transaction per key, so no transaction joins
two keys. -key names the home's identity key too, for a payment to it the
home took into its pool. A -key withdrawal pays every coin of the key,
less the fee, and has no change: it takes no -sats.

Without -yes it prints what it would pay and spends nothing. With -yes the
withdrawal is recorded in the home's state before its coins leave the pool
and before it is sent (and a copy, withdrawals/TXID.json, is written after
the record); then it is handed to the wallet (internalizeAction). A
hand-over that fails loses nothing: the coin is paid on chain, and
withdraw -redeliver TXID hands it over again. A withdrawal a stopped run
recorded and did not send is sent by the next withdraw -yes or -redeliver;
one the network refuses gives its coins back to the pool.`

var txidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// noticePath is a withdrawal's notice: a copy of its record, for the
// person and for the wallet that takes it.
func noticePath(home, txid string) string {
	return filepath.Join(home, "withdrawals", txid+".json")
}

// writeNotice writes a withdrawal's notice, after its record.
func writeNotice(home string, n *state.Withdrawal) error {
	path := noticePath(home, n.Txid)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(n, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteAtomic(path, append(raw, '\n'), 0o600)
}

// readNotice reads a withdrawal's notice.
func readNotice(home, txid string) (*state.Withdrawal, error) {
	raw, err := os.ReadFile(noticePath(home, txid))
	if err != nil {
		return nil, err
	}
	var n state.Withdrawal
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, fmt.Errorf("%s: %w", noticePath(home, txid), err)
	}
	if n.Txid != txid {
		return nil, fmt.Errorf("%s: names withdrawal %s", noticePath(home, txid), n.Txid)
	}
	return &n, nil
}

// derivationToken is a BRC-29 derivation part: padded base64, as a wallet
// re-encodes it.
func derivationToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

// withdrawer is what a withdrawal runs against: the locked home, the chain
// view, the header source's tip and the settlement leg.
type withdrawer struct {
	g     *global
	h     *home
	chain nodeapi.Chain
	// headers hold a kept proof to the chain as it is now: a proof a
	// reorganization left stale is replaced by the chain view's current one.
	headers chaintracker.ChainTracker
	settler publish.Settler
	fees    mint.Fees
	tip     uint32
}

func cmdWithdraw(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("withdraw", withdrawHelp)
	walletURL := fs.String("wallet", "", "the wallet paid (default wallet_url, or the wallet holding the home's key); loopback only")
	sats := fs.Uint64("sats", 0, "pay this many satoshis and keep the change (default every free coin, less the fee)")
	yes := fs.Bool("yes", false, "pay; without it, print what would be paid and spend nothing")
	redeliver := fs.String("redeliver", "", "hand an earlier withdrawal to the wallet again, by its txid; spends nothing new")
	key := fs.String("key", "", "withdraw the coins paid to this context key (its key or label, or all: one transaction per key), never with another key's")
	fs.BoolVar(&g.walletAny, "wallet-any", false, "on a home pinned to a wallet, pay another wallet (warns)")
	if pos, err := parse(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return usage("withdraw takes flags only: it pays the home's own wallet, never an address or a key")
	}
	if *key != "" && *sats != 0 {
		return usage("-key pays every coin of the key, less the fee: it takes no -sats (change would need a key of its own)")
	}
	if *redeliver != "" {
		if *sats != 0 || *yes {
			return usage("-redeliver spends nothing new: it takes no -sats and no -yes")
		}
		if *key != "" {
			return usage("-redeliver takes no -key: the withdrawal names its key")
		}
		if !txidPattern.MatchString(*redeliver) {
			return usage("-redeliver takes a txid: 64 lowercase hex digits")
		}
	}
	url, w, err := g.payWallet(*walletURL, "withdraw")
	if err != nil {
		return err
	}
	recipient, err := walletfund.Identity(ctx, w, g.cfg.Originator)
	if err != nil {
		return fmt.Errorf("the wallet at %s: %w", url, err)
	}
	if err := g.holdToPin(recipient, url, "withdraw"); err != nil {
		return err
	}
	hc, err := g.headerClient()
	if err != nil {
		return err
	}
	chain, err := g.chain(hc)
	if err != nil {
		return err
	}
	wd := &withdrawer{g: g, chain: chain, headers: hc}
	if wd.settler, _, err = g.settler(chain); err != nil {
		return err
	}
	if wd.fees, err = g.paymentFees(ctx); err != nil {
		return err
	}
	if wd.tip, err = hc.CurrentHeight(ctx); err != nil {
		return fmt.Errorf("chain tip: %w", err)
	}
	h, err := g.openHome()
	if err != nil {
		return err
	}
	defer h.close()
	wd.h = h
	// The pool is recorded before a coin is taken from it, and a coin a
	// run that stopped took and never recorded goes back first.
	send.Journal(h.root, h.e.Pool, send.Reconcile(ctx, h.root, h.e.Pool, chain, g.say))
	if err := h.root.Save(); err != nil {
		return err
	}
	defer func() {
		send.Unjournal(h.root)
		_ = h.root.Save()
	}()
	if *redeliver != "" {
		return wd.redeliver(ctx, w, url, recipient, *redeliver)
	}
	// A payment held until it mines (fund -pay or fund -beef from a wallet
	// paying from coin with no block yet) becomes free coin only once its
	// proof is recorded: collected here, as a send or a read does, so a
	// home that only funds and withdraws does not keep it for good.
	n, _, err := g.collectHeld(ctx, h.e.Pool, chain, hc)
	if err != nil {
		return err
	}
	if n > 0 && h.root.KeepPayments(h.e.Pool.UnprovenTxids()) {
		if err := h.root.Save(); err != nil {
			return err
		}
	}
	if *yes {
		// A withdrawal a stopped run recorded and did not send is sent
		// first, or its coins given back.
		if err := wd.finish(ctx); err != nil {
			return err
		}
	}
	if *key == "" {
		src, err := wd.fundSource()
		if err != nil {
			return err
		}
		if err := wd.withdraw(ctx, w, url, recipient, *sats, *yes, src); err != nil {
			return err
		}
		if n := wd.keyCoins(); n > 0 && !*yes {
			_, _ = fmt.Fprintf(g.stdout, "%d mined coin(s) paid to the home's keys are not counted: withdraw -key KEY (or -key all) pays them, one key per transaction\n", n)
		}
		return nil
	}
	srcs, err := wd.keySources(ctx, *key)
	if err != nil {
		return err
	}
	for _, src := range srcs {
		if err := wd.withdraw(ctx, w, url, recipient, 0, *yes, src); err != nil {
			return err
		}
	}
	return nil
}

// source is what one withdrawal pays from: the coins, and the key that
// signs for them and is the payment's sender. A fund source pays the fund
// key's coins and may keep change; a key source pays one key's derived
// coins, all of them, with no change.
type source struct {
	what   string
	signer *bwallet.Signer
	coins  []bwallet.Output
	fund   bool
}

// fundSource is the fund key's free coin.
func (wd *withdrawer) fundSource() (source, error) {
	free, err := wd.free()
	return source{what: "free coin", signer: wd.h.e.Signer(), coins: free, fund: true}, err
}

// keyOwned are the pool's mined, mature coins a payment to the key owner
// locked to a key it derives. Largest first.
func (wd *withdrawer) keyOwned(owner string) []bwallet.Output {
	var out []bwallet.Output
	for _, o := range wd.h.e.Pool.Outputs() {
		if !o.Unproven && o.Derivation != nil && o.Derivation.OwnerHex == owner && o.Spendable(wd.tip) {
			out = append(out, o)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Satoshis > out[j].Satoshis })
	return out
}

// keyCoins counts the mined coins of every context key of the home.
func (wd *withdrawer) keyCoins() int {
	n := 0
	for k := range wd.h.root.Keys {
		n += len(wd.keyOwned(k))
	}
	return n
}

// keySources are the sources -key names: one key (its hex, its label, or
// the home's identity), or with all, each context key holding coin, in the
// order of their keys.
func (wd *withdrawer) keySources(ctx context.Context, key string) ([]source, error) {
	var keys []string
	if key == "all" {
		// every context key, and the identity (a payment to it the home
		// took): each in a transaction of its own
		for k := range wd.h.root.Keys {
			if len(wd.keyOwned(k)) > 0 {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if id := wd.h.root.Identity; len(wd.keyOwned(id)) > 0 {
			keys = append([]string{id}, keys...)
		}
		if len(keys) == 0 {
			return nil, refused("no key of this home holds mined coin to withdraw")
		}
	} else {
		k := key
		if st := wd.h.root.ByLabel(key); st != nil && st != wd.h.root {
			k = st.Identity
		}
		keys = []string{k}
	}
	var out []source
	for _, k := range keys {
		p, err := wd.g.holding(ctx, wd.h, k)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return nil, usage("-key %s: no key of this home is that key or has that label", k)
		}
		what := "coin of key " + k
		if p.label != "" {
			what += " (" + p.label + ")"
		}
		out = append(out, source{what: what, signer: p.signer, coins: wd.keyOwned(k)})
	}
	return out, nil
}

// free are the pool's coins a withdrawal may pay: mined, mature, and
// locked to the home's fund key. Largest first. A coin a payment to a
// context key brought is locked to a key that key derives, and stays: the
// pool spends it like any other.
func (wd *withdrawer) free() ([]bwallet.Output, error) {
	fund, err := wd.h.e.Signer().FundScript()
	if err != nil {
		return nil, err
	}
	var out []bwallet.Output
	for _, o := range wd.h.e.Pool.Outputs() {
		if !o.Unproven && o.Derivation == nil && o.LockingScript == fund.String() && o.Spendable(wd.tip) {
			out = append(out, o)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Satoshis > out[j].Satoshis })
	return out, nil
}

// parent is a coin's transaction with its proof: from the pool's copy, or
// the chain view.
func (wd *withdrawer) parent(ctx context.Context, o bwallet.Output) (*transaction.Transaction, error) {
	var tx *transaction.Transaction
	if o.Raw != "" {
		b, err := hex.DecodeString(o.Raw)
		if err == nil {
			tx, err = guard.ParseTransaction(b, guard.DefaultBound)
		}
		if err != nil {
			return nil, fmt.Errorf("coin %s: %w", o.Outpoint(), err)
		}
	} else {
		raw, err := wd.chain.TxRaw(ctx, o.TxID)
		if err == nil {
			tx, err = guard.ParseTransaction(raw, guard.DefaultBound)
		}
		if err != nil {
			return nil, fmt.Errorf("coin %s: its transaction: %w", o.Outpoint(), err)
		}
	}
	if tx.TxID().String() != o.TxID {
		return nil, fmt.Errorf("coin %s: the transaction read is %s", o.Outpoint(), tx.TxID())
	}
	if o.Bump != "" {
		b, err := hex.DecodeString(o.Bump)
		if err == nil {
			tx.MerklePath, err = guard.ParseBUMP(b, guard.DefaultBound)
		}
		if err != nil {
			return nil, fmt.Errorf("coin %s: its proof: %w", o.Outpoint(), err)
		}
		if wd.headers == nil {
			return tx, nil
		}
		ok, verr := tx.MerklePath.Verify(ctx, tx.TxID(), wd.headers)
		if verr != nil {
			return nil, fmt.Errorf("coin %s: the header source cannot check its proof now (%w): nothing is spent", o.Outpoint(), verr)
		}
		if ok {
			return tx, nil
		}
		// The kept proof does not hold against the headers (a
		// reorganization): the chain view's current proof is used, once
		// it holds against them too.
	}
	mp, _, err := wd.chain.Proof(ctx, o.TxID)
	if err != nil {
		return nil, fmt.Errorf("coin %s: its proof: %w", o.Outpoint(), err)
	}
	if wd.headers != nil {
		ok, verr := mp.Verify(ctx, tx.TxID(), wd.headers)
		switch {
		case verr != nil:
			return nil, fmt.Errorf("coin %s: the header source cannot check its proof now (%w): nothing is spent", o.Outpoint(), verr)
		case !ok:
			return nil, fmt.Errorf("coin %s: the chain view's proof does not hold against the header source: nothing is spent", o.Outpoint())
		}
	}
	tx.MerklePath = mp
	return tx, nil
}

// withdrawalSize is a signed withdrawal's size, ahead of signing: n P2PKH
// inputs and one or two P2PKH outputs, with two bytes allowed each
// signature.
func withdrawalSize(n int, change bool) int {
	outs := 1
	if change {
		outs = 2
	}
	return 10 + n*(148+2) + outs*34
}

// covers reports whether total pays sats and fee, with no sum that can
// wrap: a -sats near the top of uint64 would wrap sats+fee to a small
// number and pass a check written as total >= sats+fee.
func covers(total, sats, fee uint64) bool {
	return sats <= total && fee <= total-sats
}

// withdraw builds, records, sends and hands over one withdrawal.
func (wd *withdrawer) withdraw(ctx context.Context, w wallet.Interface, url, recipient string, sats uint64, yes bool, src source) error {
	g, e := wd.g, wd.h.e
	free := src.coins
	var err error
	policy := wd.fees
	dust := policy.Dust
	if dust == 0 {
		dust = policy.Floor
	}
	if sats != 0 && sats < dust {
		return usage("-sats %d is under the dust threshold of %d satoshis: a payment that small is not relayed", sats, dust)
	}
	var coins []bwallet.Output
	var total, fee uint64
	for _, o := range free {
		coins, total = append(coins, o), total+o.Satoshis
		if fee, err = policy.For(withdrawalSize(len(coins), sats != 0)); err != nil {
			return err
		}
		if sats != 0 && covers(total, sats, fee) {
			break
		}
	}
	switch {
	case len(coins) == 0 && !src.fund:
		return refused("no mined %s to withdraw; pool %d output(s), %d sat", src.what, e.Pool.Count(), e.Pool.Balance())
	case len(coins) == 0:
		return refused("the pool holds no free coin to withdraw (funding trees, payments in envelopes, coin taken by a command, and coin waiting for a block stay); pool %d output(s), %d sat", e.Pool.Count(), e.Pool.Balance())
	case sats == 0 && total < fee+dust:
		return refused("the %s, %d satoshis, does not pay its own fee of %d satoshis", src.what, total, fee)
	case sats != 0 && !covers(total, sats, fee):
		return refused("the free coin, %d satoshis, cannot pay %d satoshis and the fee of %d", total, sats, fee)
	}
	pay := sats
	if pay == 0 {
		pay = total - fee
	}
	if !yes {
		_, _ = fmt.Fprintf(g.stdout, "would pay %d satoshis from %d %s(s) to the wallet at %s (identity %s) as a BRC-29 payment, fee about %d satoshis\n", pay, len(coins), src.what, url, recipient, fee)
		_, _ = fmt.Fprintln(g.stdout, "nothing was spent: run again with -yes")
		if n := len(e.Pool.UnprovenTxids()); n > 0 {
			_, _ = fmt.Fprintf(g.stdout, "coin from %d transaction(s) not mined yet is not counted\n", n)
		}
		return nil
	}
	n := state.Withdrawal{Wallet: url, Recipient: recipient, Sender: src.signer.IdentityHex(), At: time.Now().UTC().Format(time.RFC3339)}
	if n.Prefix, err = derivationToken(); err != nil {
		return err
	}
	if n.Suffix, err = derivationToken(); err != nil {
		return err
	}
	dest, err := src.signer.PaymentDestination(ctx, recipient, n.Prefix, n.Suffix)
	if err != nil {
		return err
	}
	tx := transaction.NewTransaction()
	for _, o := range coins {
		p, err := wd.parent(ctx, o)
		if err != nil {
			return err
		}
		u := src.signer.FundUnlocker()
		if o.Derivation != nil {
			if o.Derivation.OwnerHex != src.signer.IdentityHex() {
				return fmt.Errorf("coin %s belongs to key %s, not %s: nothing is spent", o.Outpoint(), o.Derivation.OwnerHex, src.signer.IdentityHex())
			}
			u = src.signer.DerivedUnlocker(o.Derivation)
		}
		tx.AddInput(&transaction.TransactionInput{SourceTXID: p.TxID(), SourceTxOutIndex: o.Vout, SourceTransaction: p,
			SequenceNumber: transaction.MaxTxInSequenceNum, UnlockingScriptTemplate: u})
	}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: pay, LockingScript: dest})
	change, err := e.Signer().FundScript()
	if err != nil {
		return err
	}
	if sats != 0 {
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: change})
	}
	// The fee is measured on the signed transaction.
	if err := tx.Sign(); err != nil {
		return err
	}
	if fee, err = policy.For(tx.Size() + 2*len(coins)); err != nil {
		return err
	}
	if sats == 0 {
		if total < fee+dust {
			return refused("the %s, %d satoshis, does not pay its own fee of %d satoshis", src.what, total, fee)
		}
		tx.Outputs[0].Satoshis = total - fee
	} else {
		if !covers(total, sats, fee) {
			return refused("the free coin, %d satoshis, cannot pay %d satoshis and the fee of %d", total, sats, fee)
		}
		if rest := total - sats - fee; rest >= dust && rest > 0 {
			tx.Outputs[1].Satoshis = rest
		} else {
			tx.Outputs = tx.Outputs[:1]
		}
	}
	if err := tx.Sign(); err != nil {
		return err
	}
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		return err
	}
	n.Txid, n.Satoshis, n.Beef, n.Coins = tx.TxID().String(), tx.Outputs[0].Satoshis, hex.EncodeToString(beef), coins
	if len(tx.Outputs) == 2 {
		n.Change = &bwallet.Output{TxID: n.Txid, Vout: 1, Satoshis: tx.Outputs[1].Satoshis, LockingScript: change.String(),
			Raw: tx.Hex(), Unproven: true}
	}
	// Recorded before its coins leave the pool and before it is sent: a
	// run stopped after this leaves a record the next withdraw -yes sends
	// (or, if a coin went elsewhere meanwhile, gives back), and Reconcile
	// counts its coins as spent by it.
	wd.h.root.Withdrawals = append(wd.h.root.Withdrawals, n)
	if err := wd.h.root.Save(); err != nil {
		return err
	}
	rec := wd.h.root.WithdrawalByTxid(n.Txid)
	if err := writeNotice(g.cfg.Home, rec); err != nil {
		g.say("withdrawal %s is recorded in the home's state; its notice %s could not be written: %v", n.Txid, noticePath(g.cfg.Home, n.Txid), err)
	}
	if testKill != nil {
		testKill("withdrawal recorded")
	}
	if err := wd.send(ctx, rec); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(g.stdout, "%s: %d satoshis paid to the wallet at %s from %d coin(s), fee %d\n  notice %s\n", rec.Txid, rec.Satoshis, url, len(coins), total-rec.Satoshis-changeOf(rec), noticePath(g.cfg.Home, rec.Txid))
	return wd.handOver(ctx, w, rec)
}

// testKill, when a test sets it, is called at the named points of a
// withdrawal, to stop the run there.
var testKill func(at string)

// changeOf is what a withdrawal pays back to the home.
func changeOf(n *state.Withdrawal) uint64 {
	if n.Change == nil {
		return 0
	}
	return n.Change.Satoshis
}

// save writes the home's state, then the withdrawal's notice.
func (wd *withdrawer) save(n *state.Withdrawal) error {
	if err := wd.h.root.Save(); err != nil {
		return err
	}
	if err := writeNotice(wd.g.cfg.Home, n); err != nil {
		wd.g.say("withdrawal %s: its notice could not be written: %v", n.Txid, err)
	}
	return nil
}

// send takes a recorded withdrawal's coins out of the pool and sends it.
// The network refusing it for good (the chain view names another spender
// of one of its coins) marks it refused and gives back every coin the
// chain view shows unspent. Any other failure leaves it recorded and
// unsent, its coins out of the pool, for the next withdraw -yes.
func (wd *withdrawer) send(ctx context.Context, n *state.Withdrawal) error {
	pool := wd.h.e.Pool
	for _, o := range n.Coins {
		if _, err := pool.Remove(o); err != nil {
			return fmt.Errorf("withdrawal %s: take its coin %s out of the pool: %w", n.Txid, o.Outpoint(), err)
		}
	}
	tx, err := withdrawalTx(n)
	if err != nil {
		return err
	}
	serr := wd.settler.Submit(ctx, tx)
	if why := wd.refusal(ctx, tx, serr); why != "" {
		return wd.refuse(ctx, n, why)
	}
	if serr != nil && !wd.known(ctx, tx, serr) {
		return incomplete("withdrawal %s is recorded and was not sent (%v): the next bbox withdraw -yes, or withdraw -redeliver %s, sends it", n.Txid, serr, n.Txid)
	}
	// The change is the pool's from here, spendable once it mines; it is
	// added before the record says sent, and adding it twice adds it once.
	if n.Change != nil {
		if _, err := pool.Add(*n.Change); err != nil {
			return fmt.Errorf("withdrawal %s is sent and its change was not added to the pool: %w", n.Txid, err)
		}
	}
	n.Sent = true
	if err := wd.save(n); err != nil {
		return fmt.Errorf("withdrawal %s is sent and its record could not say so (the next withdraw -yes sends it again, which is harmless): %w", n.Txid, err)
	}
	return nil
}

// checkNotice holds a notice read from a file to its own payment: its
// coins are exactly the payment's inputs, its change (if any) is an output
// of the payment that is not output 0, and its amount is output 0's. A
// notice is a file anyone could edit: what it says beside the BEEF is taken
// only when the BEEF bears it out.
func checkNotice(n *state.Withdrawal) error {
	tx, err := withdrawalTx(n)
	if err != nil {
		return err
	}
	if len(tx.Inputs) != len(n.Coins) {
		return refused("withdrawal %s: its notice names %d coin(s), and its payment spends %d", n.Txid, len(n.Coins), len(tx.Inputs))
	}
	for i, in := range tx.Inputs {
		c := n.Coins[i]
		if in.SourceTXID == nil || in.SourceTXID.String() != c.TxID || in.SourceTxOutIndex != c.Vout {
			return refused("withdrawal %s: its notice's coin %s is not its payment's input %d", n.Txid, c.Outpoint(), i)
		}
	}
	if len(tx.Outputs) == 0 || tx.Outputs[0].Satoshis != n.Satoshis {
		return refused("withdrawal %s: its notice says %d satoshis, and its payment's output 0 does not", n.Txid, n.Satoshis)
	}
	if n.Change != nil {
		v := n.Change.Vout
		if n.Change.TxID != n.Txid || v == 0 || int(v) >= len(tx.Outputs) || tx.Outputs[v].Satoshis != n.Change.Satoshis ||
			tx.Outputs[v].LockingScript.String() != n.Change.LockingScript {
			return refused("withdrawal %s: its notice's change is not an output of its payment", n.Txid)
		}
	}
	return nil
}

// known reports whether a submission the leg refused with err was of a
// transaction the network already holds: the chain view decides when it
// can say; otherwise only a leg's answer that names it known ("already in
// mempool", "already known", "txn-already"), never any "already".
func (wd *withdrawer) known(ctx context.Context, tx *transaction.Transaction, err error) bool {
	if ks, ok := wd.chain.(nodeapi.KnownSource); ok {
		if known, kerr := ks.Known(ctx, tx.TxID().String()); kerr == nil {
			return known
		}
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "already in mempool") || strings.Contains(m, "already known") || strings.Contains(m, "txn-already")
}

// withdrawalTx is a recorded withdrawal's transaction.
func withdrawalTx(n *state.Withdrawal) (*transaction.Transaction, error) {
	b, err := hex.DecodeString(n.Beef)
	if err != nil {
		return nil, fmt.Errorf("withdrawal %s: its record: %w", n.Txid, err)
	}
	_, tx, _, err := guard.ParseBEEF(b, guard.DefaultBound)
	if err != nil || tx == nil {
		return nil, fmt.Errorf("withdrawal %s: its record does not hold the payment: %v", n.Txid, err)
	}
	if tx.TxID().String() != n.Txid {
		return nil, fmt.Errorf("withdrawal %s: its record holds transaction %s", n.Txid, tx.TxID())
	}
	return tx, nil
}

// refusal is why the network will never mine tx, or "" while it still
// might: only the chain view naming another transaction as the spender of
// one of its inputs, as for a sweep.
func (wd *withdrawer) refusal(ctx context.Context, tx *transaction.Transaction, err error) string {
	if _, _, perr := wd.chain.Proof(ctx, tx.TxID().String()); perr == nil {
		return ""
	}
	spent := chainview.SpentElsewhereIn(ctx, wd.chain, tx)
	if spent == "" {
		return ""
	}
	if why, ok := chainview.RefusedAnswer(err); ok {
		return spent + " (" + why + ")"
	}
	return spent
}

// refuse marks a withdrawal refused, gives back to the pool each of its
// coins the chain view shows unspent, and takes its change out.
func (wd *withdrawer) refuse(ctx context.Context, n *state.Withdrawal, why string) error {
	pool := wd.h.e.Pool
	var back []string
	for _, o := range n.Coins {
		by, err := wd.chain.Spender(ctx, o.TxID, o.Vout)
		switch {
		case err != nil:
			n.KeptOut = append(n.KeptOut, o)
			back = append(back, fmt.Sprintf("%s kept out: the chain view could not say whether it is spent (%v); the next withdraw -yes asks again, and doctor lists it", o.Outpoint(), err))
		case by != "":
			back = append(back, fmt.Sprintf("%s is spent by %s", o.Outpoint(), by))
		default:
			if err := pool.Return(o); err != nil {
				back = append(back, fmt.Sprintf("%s could not be given back: %v", o.Outpoint(), err))
			} else {
				back = append(back, fmt.Sprintf("%s (%d sat) is back in the pool", o.Outpoint(), o.Satoshis))
			}
		}
	}
	if n.Change != nil {
		if _, err := pool.Remove(*n.Change); err != nil {
			return err
		}
	}
	n.Refused = why
	if err := wd.save(n); err != nil {
		return err
	}
	return refused("withdrawal %s was refused by the network: %s; nothing was paid; %s", n.Txid, why, strings.Join(back, "; "))
}

// finish sends every withdrawal a stopped run recorded and did not send.
func (wd *withdrawer) finish(ctx context.Context) error {
	for i := range wd.h.root.Withdrawals {
		n := &wd.h.root.Withdrawals[i]
		if len(n.KeptOut) > 0 {
			if err := wd.giveBack(ctx, n); err != nil {
				return err
			}
		}
		if n.Sent || n.Refused != "" {
			continue
		}
		wd.g.say("withdrawal %s was recorded and not sent: sending it", n.Txid)
		if err := wd.send(ctx, n); err != nil {
			return err
		}
		wd.g.say("withdrawal %s sent; hand it to the wallet with bbox withdraw -redeliver %s", n.Txid, n.Txid)
	}
	return nil
}

// giveBack asks again about each coin a refused withdrawal kept out: one
// the chain view shows unspent goes back to the pool, one it shows spent is
// dropped, and one it still cannot answer for stays kept out.
func (wd *withdrawer) giveBack(ctx context.Context, n *state.Withdrawal) error {
	var still []bwallet.Output
	for _, o := range n.KeptOut {
		by, err := wd.chain.Spender(ctx, o.TxID, o.Vout)
		switch {
		case err != nil:
			still = append(still, o)
		case by != "":
			wd.g.say("coin %s kept out by withdrawal %s is spent by %s", o.Outpoint(), n.Txid, by)
		default:
			if err := wd.h.e.Pool.Return(o); err != nil {
				still = append(still, o)
				continue
			}
			wd.g.say("coin %s (%d sat) kept out by withdrawal %s is back in the pool", o.Outpoint(), o.Satoshis, n.Txid)
		}
	}
	n.KeptOut = still
	return wd.save(n)
}

// handOver gives the wallet the payment (internalizeAction) and records
// that it took it.
func (wd *withdrawer) handOver(ctx context.Context, w wallet.Interface, n *state.Withdrawal) error {
	beef, err := hex.DecodeString(n.Beef)
	if err != nil {
		return fmt.Errorf("withdrawal %s: its record: %w", n.Txid, err)
	}
	if err := walletfund.Remit(ctx, w, wd.g.cfg.Originator, beef, 0, n.Prefix, n.Suffix, n.Sender, "Withdrawal from a bbox home"); err != nil {
		return incomplete("withdrawal %s is paid on chain and the wallet did not take it (%v): nothing is lost; hand it over again with bbox withdraw -redeliver %s", n.Txid, err, n.Txid)
	}
	n.Delivered = true
	if err := wd.save(n); err != nil {
		wd.g.say("withdrawal %s: the wallet took it, and its record could not say so: %v", n.Txid, err)
	}
	_, _ = fmt.Fprintf(wd.g.stdout, "the wallet took withdrawal %s\n", n.Txid)
	return nil
}

// redeliver hands a withdrawal to the wallet again: one the home recorded,
// or, with no record, one whose notice names a transaction the chain view
// shows. Only the wallet it pays, and never one the network refused. One
// recorded and not sent is sent first.
func (wd *withdrawer) redeliver(ctx context.Context, w wallet.Interface, url, recipient, txid string) error {
	n := wd.h.root.WithdrawalByTxid(txid)
	if n == nil {
		notice, err := readNotice(wd.g.cfg.Home, txid)
		if errors.Is(err, os.ErrNotExist) {
			return usage("this home recorded no withdrawal %s", txid)
		}
		if err != nil {
			return err
		}
		if notice.Txid != txid {
			return refused("the notice for withdrawal %s names %s: nothing is handed over", txid, notice.Txid)
		}
		if _, err := wd.chain.TxRaw(ctx, txid); err != nil {
			return refused("withdrawal %s is not in the home's record, and the chain view does not show its notice's transaction (%v): nothing is handed over", txid, err)
		}
		if err := checkNotice(notice); err != nil {
			return err
		}
		notice.Sent = true
		wd.h.root.Withdrawals = append(wd.h.root.Withdrawals, *notice)
		n = wd.h.root.WithdrawalByTxid(txid)
	} else if err := checkNotice(n); err != nil {
		// The home's own record is held to the payment it carries too.
		return err
	}
	if n.Refused != "" {
		return refused("withdrawal %s was refused by the network (%s): it never mines, and it is not handed over", txid, n.Refused)
	}
	if n.Recipient != recipient {
		return usage("withdrawal %s pays the wallet whose identity key is %s, and the wallet at %s answers %s: hand it to that wallet", txid, n.Recipient, url, recipient)
	}
	if !n.Sent {
		if err := wd.send(ctx, n); err != nil {
			return err
		}
	}
	if n.Delivered {
		wd.g.say("withdrawal %s was taken by the wallet before: handing it over again", txid)
	}
	return wd.handOver(ctx, w, n)
}
