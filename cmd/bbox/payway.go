package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/jsonwallet"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/purse"
	"github.com/lightwebinc/bcommon/termsafe"
	"github.com/lightwebinc/bcommon/walletfund"

	"github.com/lightwebinc/bbox/send"
)

// payWay is how a priced question pays: the wallet the SDK pays through,
// what makes the payment it answered this home's, what hands it to the
// network, the chain view a held payment is watched on, and what is undone
// when the question is over.
type payWay struct {
	w     purse.Wallet
	keep  func(res *wallet.CreateActionResult) (*transaction.Transaction, error)
	send  func(ctx context.Context, tx *transaction.Transaction) error
	chain nodeapi.Chain
	poll  time.Duration
	done  func()
}

// payWay is the embedded purse for a home with an embedded wallet, and an
// External over the home's own wallet otherwise.
func (g *global) payWay(ctx context.Context, h *home, hc chaintracker.ChainTracker, maxSats uint64) (*payWay, error) {
	if h.e.Embedded == nil {
		return g.externalWay(ctx, h, maxSats)
	}
	p, err := g.purse(ctx, h, h.e.Embedded, hc, maxSats)
	if err != nil {
		return nil, err
	}
	// The pool is recorded before a coin is taken from it, and a coin a
	// run that stopped took and never recorded goes back (send.Journal).
	send.Journal(h.st, h.e.Pool, send.Reconcile(ctx, h.st, h.e.Pool, p.Chain, g.say))
	if err := h.st.Save(); err != nil {
		return nil, err
	}
	return &payWay{
		w: p,
		// The SDK sends a payment as soon as the wallet returns it: the
		// purse keeps it, and the home records it, before it is returned.
		keep: func(*wallet.CreateActionResult) (*transaction.Transaction, error) {
			tx := p.Settle()
			if tx == nil {
				return nil, errors.New("the wallet made no payment")
			}
			if err := recordPayment(h, tx); err != nil {
				return nil, fmt.Errorf("the payment %s could not be recorded in the home, and is not sent: %w", tx.TxID(), err)
			}
			return tx, nil
		},
		send: func(ctx context.Context, tx *transaction.Transaction) error {
			if p.Settler == nil {
				return nil
			}
			if err := p.Settler.Submit(ctx, tx); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already") {
				return err
			}
			return nil
		},
		chain: p.Chain, poll: p.Poll,
		done: func() {
			send.Unjournal(h.st)
			_ = h.st.Save()
		},
	}, nil
}

// hostAccepted records that the host answered for a payment a wallet of
// the home's own still holds unsent, before the wallet is asked to send
// it: from here the payment is the host's to broadcast, whatever the chain
// shows, and a later run must never let it go.
func (g *global) hostAccepted(h *home, tx *transaction.Transaction) {
	if h.root.AcceptOpenPayment(tx.TxID().String()) {
		if err := h.root.Save(); err != nil {
			g.say("payment %s: the home could not record that the host accepted it: %v", tx.TxID(), err)
		}
	}
}

// recoverOpen settles each payment a run that stopped left open in the
// wallet (the rule the wallet plan settled for every app):
//
//   - A payment the host accepted (it answered for it), or one the chain
//     knows (in a mempool or mined), left this process: its coins are the
//     host's to spend, now or when its payee settles. The wallet is asked
//     to send it (sendWith). Its record is closed once the wallet has sent
//     it, or answers that it cannot while the chain has it, and kept open
//     for the next run otherwise.
//   - Only a payment the host never accepted and the chain does not know
//     is let go (abort), so its coins are the wallet's again.
//   - One never accepted that the chain cannot be asked about stays open:
//     letting it go could hand the wallet coins a broadcast spends.
func (g *global) recoverOpen(ctx context.Context, h *home, w wallet.Interface, ext *purse.External, chain nodeapi.Chain) {
	for _, o := range slices.Clone(h.root.OpenPayments) {
		ref, err := hex.DecodeString(o.Reference)
		id, herr := chainhash.NewHashFromHex(o.Txid)
		if err != nil || herr != nil || o.Txid == "" {
			g.say("payment %s, left open in the wallet by a run that stopped, has a broken record and is kept: let it go in the wallet by hand (label %q)", termsafe.Abbrev(o.Txid), purse.Label)
			continue
		}
		known, asked := false, false
		var kerr error
		if chain != nil {
			known, kerr = knownOnChain(ctx, chain, o.Txid)
			asked = kerr == nil
		}
		switch {
		case o.Accepted || (asked && known):
			why := "the host accepted it"
			if asked && known {
				why = "it is on chain: the host broadcast it"
			}
			_, serr := purse.Send(ctx, w, g.cfg.Originator, *id)
			gone := false
			switch {
			case serr == nil:
			case walletForgot(serr):
				gone = true
			case errors.Is(serr, purse.ErrSendFailed) && asked && known:
				gone = true
			case errors.Is(serr, purse.ErrSendFailed):
				g.say("payment %s, left open by a run that stopped: %s, and the wallet answers that it cannot send it. It is kept open and asked again at the next priced question; its record closes once the chain knows it", o.Txid, why)
				continue
			default:
				g.say("payment %s, left open by a run that stopped: %s, and the wallet did not send it (%s); it is kept open and sent again at the next priced question", o.Txid, why, firstLine(serr.Error()))
				continue
			}
			if h.root.OpenPayment(o.Reference, "", false) {
				if err := h.root.Save(); err != nil {
					g.say("payment %s: its record could not be closed: %v", o.Txid, err)
				}
			}
			if gone {
				g.say("payment %s, left open by a run that stopped: %s, and the wallet holds it unsent no longer", o.Txid, why)
				continue
			}
			g.say("payment %s, left open by a run that stopped: %s, and the wallet sent it", o.Txid, why)
		case chain == nil:
			g.say("payment %s, left open in the wallet by a run that stopped, is kept open: with no chain view there is no telling whether a host broadcast it", o.Txid)
		case kerr != nil:
			g.say("payment %s, left open in the wallet by a run that stopped, is kept open: the chain view did not say whether it knows it (%s)", o.Txid, firstLine(kerr.Error()))
		default:
			if err := ext.Abort(ctx, ref); err != nil {
				g.say("payment %s, left open in the wallet by a run that stopped, is not let go (%s): asked again at the next priced question", o.Txid, firstLine(err.Error()))
				continue
			}
			g.say("payment %s, left open in the wallet by a run that stopped, never accepted by a host and unknown to the chain, is let go: the coins it held are the wallet's again", o.Txid)
		}
	}
}

// walletForgot reports a wallet's error that it holds no unsent action for
// a payment: it sent it already, or took it from the chain.
func walletForgot(err error) bool {
	s := strings.ToLower(err.Error())
	for _, w := range []string{"not found", "unknown reference", "no such action", "already sent", "already broadcast"} {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// knownOnChain reports whether the chain view holds txid, in a mempool or
// mined.
func knownOnChain(ctx context.Context, c nodeapi.Chain, txid string) (bool, error) {
	if k, ok := c.(nodeapi.KnownSource); ok {
		if known, err := k.Known(ctx, txid); err == nil {
			return known, nil
		}
	}
	_, err := c.TxRaw(ctx, txid)
	switch {
	case err == nil:
		return true, nil
	case nodeapi.IsNotFound(err):
		return false, nil
	}
	return false, err
}

// payTimeout bounds a call to a wallet for a payment: a desktop wallet waits
// on its user to approve the spend.
const payTimeout = 5 * time.Minute

// openPayWallet reaches a wallet for a payment, loopback only. Tests
// replace it.
var openPayWallet = func(originator, url string) (wallet.Interface, error) {
	return jsonwallet.Open(originator, url, payTimeout)
}

// externalWay pays through the home's own wallet (config key wallet): the
// wallet picks the coins, pays the fee and keeps the change, and
// purse.External holds it to the purse's rules (one P2PKH output of at most
// maxSats, a bounded fee). The wallet holds the payment unsent until the
// host has had it, then sends it; the home records it as open in between,
// and a payment a run that stopped left open is settled here first.
//
// Why: the wallet a home trusts with its key can pay, and its coins are
// where a person keeps them; the home's pool pays its own trees.
func (g *global) externalWay(ctx context.Context, h *home, maxSats uint64) (*payWay, error) {
	if h.e.Wire == "" {
		return nil, usage("a priced question pays through the home's embedded wallet or a wallet of its own (config key wallet), and this home has neither")
	}
	w, err := openPayWallet(g.cfg.Originator, h.e.Wire)
	if err != nil {
		return nil, usage("wallet %s: %v", h.e.Wire, err)
	}
	id, err := walletfund.Identity(ctx, w, g.cfg.Originator)
	if err != nil {
		return nil, fmt.Errorf("the wallet at %s: %w", h.e.Wire, err)
	}
	if err := g.holdToPin(id, h.e.Wire, "history"); err != nil {
		return nil, err
	}
	ext := &purse.External{Interface: w, Originator: g.cfg.Originator, MaxPay: maxSats,
		Record: func(ref []byte, txid string, open bool) error {
			if h.root.OpenPayment(hex.EncodeToString(ref), txid, open) {
				return h.root.Save()
			}
			return nil
		}}
	var chain nodeapi.Chain
	if hc, err := g.headerClient(); err == nil {
		if c, err := g.chain(hc); err == nil {
			chain = c
		}
	}
	g.recoverOpen(ctx, h, w, ext, chain)
	return &payWay{
		w: ext,
		keep: func(res *wallet.CreateActionResult) (*transaction.Transaction, error) {
			var kerr error
			var tx *transaction.Transaction
			if res == nil || len(res.Tx) == 0 {
				kerr = purse.ErrNoTransaction
			} else if _, tx, _, kerr = guard.ParseBEEF(res.Tx, guard.DefaultBound); kerr != nil || tx == nil {
				kerr = fmt.Errorf("the wallet's payment is not a BEEF with its subject: %v", kerr)
			}
			if kerr == nil {
				return tx, nil
			}
			// It is not returned to the SDK, so no host has it: let it go
			// now rather than leave its coins reserved.
			if rerr := ext.RefundContext(ctx); rerr != nil {
				g.say("the wallet's payment was not used, and it was not let go (%s): it is let go at the next priced question", firstLine(rerr.Error()))
			}
			return nil, kerr
		},
		// The wallet sends it (sendWith) and tracks it and its change.
		send: func(ctx context.Context, _ *transaction.Transaction) error {
			_, err := ext.SettleContext(ctx)
			return err
		},
		chain: chain, poll: poll,
		done: func() {},
	}, nil
}
