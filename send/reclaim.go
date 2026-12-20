package send

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"

	"github.com/lightwebinc/bbox/internal/state"
)

// ReclaimAfter is how long after an envelope expires its sender may spend
// the coins of the payment inside it elsewhere, in seconds (spec section
// 10): the recipient internalizes only until an hour before expires, and
// the two hours between absorb clock skew and propagation.
const ReclaimAfter = 3600

// ErrPaymentTaken is a reclaim of a payment the recipient took: the chain
// shows its coins spent by the payment, or knows the payment.
var ErrPaymentTaken = errors.New("the recipient took the payment")

// ErrReclaimed is a reclaim of a payment reclaimed already.
var ErrReclaimed = errors.New("the payment is reclaimed already")

// ErrOneSource is a reclaim with one chain view: a reclaim is recorded
// only when two independent views agree (the plurality-of-sources rule).
var ErrOneSource = errors.New("a reclaim needs a second, independent chain view to agree that the payment's coins are unspent and the payment unknown: set reclaim_chain (or -reclaim-chain) to another node or WhatsOnChain, or pass -one-source to rely on one view")

// ErrNoPaymentRecord is a reclaim of a payment sent before this version
// recorded the coins it spends.
var ErrNoPaymentRecord = errors.New("the payment was sent before bbox 0.11.0 recorded the coins it spends, so this command cannot reclaim it")

// EarlyError is a reclaim asked for before it is allowed.
type EarlyError struct {
	// At is the first second, Unix, a reclaim is allowed after.
	At uint64
}

func (e *EarlyError) Error() string {
	return fmt.Sprintf("a payment is reclaimed only more than an hour after its envelope expires (spec section 10): after %d", e.At)
}

// Reclaimed is a reclaim that mined: the transaction, what it paid back to
// the pool, and the payment's held change it released.
type Reclaimed struct {
	Txid     string
	Sats     uint64
	Released uint64
	Height   uint32
}

// Reclaim spends the coins of the payment inside envelope s back to the
// home's fund key, once the envelope expired more than an hour ago and
// the chain view, mempool included, shows every coin unspent and does not
// know the payment (spec section 10). The reclaim is recorded before it
// is sent, and a recorded one is sent again. Once it mines, the payment's
// change, held in the pool until the payment mined, leaves the pool, and
// the reclaim's own output joins it.
//
// views are the chain views that must each agree before a reclaim is
// recorded: the engine's own, and every one given. With none given the
// reclaim is refused (ErrOneSource) unless oneSource is set.
func (e *Engine) Reclaim(ctx context.Context, s *state.Sent, views []nodeapi.Chain, oneSource bool) (*Reclaimed, error) {
	if s.PaymentTxid == "" {
		return nil, fmt.Errorf("envelope %s carries no payment", s.Txid)
	}
	if s.ReclaimDone {
		return nil, ErrReclaimed
	}
	payer := e.NewPayer()
	if s.Reclaimed == "" {
		if s.PaymentRaw == "" || len(s.PaymentCoins) == 0 {
			return nil, ErrNoPaymentRecord
		}
		if s.Expires == 0 {
			return nil, fmt.Errorf("envelope %s has no expiry, so its payment is never reclaimed", s.Txid)
		}
		at := s.Expires + ReclaimAfter
		if uint64(e.Now().Unix()) <= at { //nolint:gosec // a clock after 1970
			return nil, &EarlyError{At: at}
		}
		if len(views) == 0 && !oneSource {
			return nil, ErrOneSource
		}
		// Every view must say the coins are unspent. The payment's held
		// change is released only when every view names another spender:
		// one view alone is not evidence enough to give up on it.
		var elsewhere []string
		all := append([]nodeapi.Chain{e.Legs.Chain}, views...)
		for _, v := range all {
			by, err := e.unspent(ctx, s, v)
			if err != nil {
				return nil, err
			}
			if by != "" {
				elsewhere = append(elsewhere, by)
			}
		}
		switch {
		case len(elsewhere) == len(all):
			released := e.releaseChange(s)
			return nil, fmt.Errorf("%s: nothing to reclaim; the payment's held change (%d sat) is released", elsewhere[0], released)
		case len(elsewhere) > 0:
			return nil, fmt.Errorf("the chain views disagree (%s, and another view shows it unspent): nothing is reclaimed and the held change stays", elsewhere[0])
		}
		tx, err := e.reclaimTx(ctx, payer, s)
		if err != nil {
			return nil, err
		}
		s.Reclaimed, s.ReclaimRaw = tx.TxID().String(), tx.Hex()
		if err := e.St.Save(); err != nil {
			return nil, err
		}
	}
	raw, err := hex.DecodeString(s.ReclaimRaw)
	if err != nil {
		return nil, err
	}
	tx, err := guard.ParseTransaction(raw, guard.DefaultBound)
	if err != nil {
		return nil, err
	}
	mp, height, err := e.Legs.Chain.Proof(ctx, s.Reclaimed)
	if err != nil {
		if err := e.Legs.Settler.Submit(ctx, tx); err != nil && !e.knownAfter(ctx, tx, err) {
			return nil, e.reclaimRefused(ctx, s, err)
		}
		if mp, height, err = payer.Await(ctx, "reclaim", tx); err != nil {
			return nil, e.reclaimRefused(ctx, s, err)
		}
	}
	released := e.releaseChange(s)
	// The reclaim's output joins the pool once, and only while the chain
	// shows it unspent: a run that stopped after the pool took it, and
	// before ReclaimDone was saved, must not put back a coin spent since.
	// Only a definite answer finishes the reclaim: one the chain cannot
	// give leaves it open, for the next reclaim to ask again.
	by, err := e.Legs.Chain.Spender(ctx, s.Reclaimed, 0)
	switch {
	case err != nil:
		return nil, fmt.Errorf("reclaim %s mined, and the chain view cannot say whether its output is spent (%w): it stays open, and the next bbox reclaim finishes it", short(s.Reclaimed), err)
	case by == "":
		payer.Change(tx, height, mp)
	default:
		e.note("reclaim %s: its output is spent by %s, so it is not added to the pool again", short(s.Reclaimed), short(by))
	}
	s.ReclaimDone = true
	if err := e.St.Save(); err != nil {
		return nil, err
	}
	var sats uint64
	for _, o := range tx.Outputs {
		sats += o.Satoshis
	}
	return &Reclaimed{Txid: s.Reclaimed, Sats: sats, Released: released, Height: height}, nil
}

// unspent holds a reclaim to the chain: every coin of the payment unspent,
// and the payment unknown, mempool included. Only those answers are
// evidence; a view that cannot say leaves the payment alone.
//
// A coin spent by another transaction is answered as elsewhere: the
// payment can never mine on this view, which the caller weighs against the
// other views before it releases the payment's held change.
func (e *Engine) unspent(ctx context.Context, s *state.Sent, view nodeapi.Chain) (elsewhere string, err error) {
	for _, c := range s.PaymentCoins {
		by, err := view.Spender(ctx, c.TxID, c.Vout)
		switch {
		case err != nil:
			return "", fmt.Errorf("the chain view cannot say whether coin %s is spent (%w): nothing is reclaimed", c.Outpoint(), err)
		case by == s.PaymentTxid:
			return "", ErrPaymentTaken
		case by != "":
			return fmt.Sprintf("coin %s is spent by %s, not by the payment", c.Outpoint(), short(by)), nil
		}
	}
	ks, ok := view.(nodeapi.KnownSource)
	if !ok {
		return "", errors.New("the chain view cannot say whether it knows a transaction: nothing is reclaimed")
	}
	known, err := ks.Known(ctx, s.PaymentTxid)
	switch {
	case err != nil:
		return "", fmt.Errorf("the chain view cannot say whether it knows payment %s (%w): nothing is reclaimed", short(s.PaymentTxid), err)
	case known:
		return "", ErrPaymentTaken
	}
	return "", nil
}

// releaseChange takes the payment's held change out of the pool and
// answers its value.
func (e *Engine) releaseChange(s *state.Sent) uint64 {
	var released uint64
	for _, o := range e.Pool.Outputs() {
		if o.TxID == s.PaymentTxid {
			if ok, err := e.Pool.Remove(o); err == nil && ok {
				released += o.Satoshis
			}
		}
	}
	return released
}

// reclaimTx spends the payment's coins to the home's fund key, paying its
// own fee.
func (e *Engine) reclaimTx(ctx context.Context, payer interface {
	Parent(context.Context, bwallet.Output) (*transaction.Transaction, error)
}, s *state.Sent) (*transaction.Transaction, error) {
	ins := make([]mint.Input, 0, len(s.PaymentCoins))
	for _, c := range s.PaymentCoins {
		u, err := e.unlocker(c)
		if err != nil {
			return nil, err
		}
		parent, err := payer.Parent(ctx, c)
		if err != nil {
			return nil, err
		}
		ins = append(ins, mint.Input{Tx: parent, Vout: c.Vout, Unlocker: u})
	}
	change, err := e.funder().FundScript()
	if err != nil {
		return nil, err
	}
	return mint.Spend(ins, nil, nil, change, e.Opts.Fees)
}

// unlocker signs for a coin of the pool: the fund key's, or one a payment
// to a key of the home locked to a key it derives.
func (e *Engine) unlocker(c bwallet.Output) (transaction.UnlockingScriptTemplate, error) {
	keys := []*bwallet.Signer{e.funder(), e.Signer}
	if c.Derivation != nil {
		for _, k := range keys {
			if k.IdentityHex() == c.Derivation.OwnerHex {
				return k.DerivedUnlocker(c.Derivation), nil
			}
		}
		if e.Opts.KeyFor == nil {
			return nil, fmt.Errorf("no key of this home spends coin %s", c.Outpoint())
		}
		k, err := e.Opts.KeyFor(c.Derivation.OwnerHex)
		if err != nil {
			return nil, err
		}
		return k.DerivedUnlocker(c.Derivation), nil
	}
	for _, k := range keys {
		fs, err := k.FundScript()
		if err != nil {
			return nil, err
		}
		if fs.String() == c.LockingScript {
			return k.FundUnlocker(), nil
		}
	}
	return nil, fmt.Errorf("no key of this home spends coin %s", c.Outpoint())
}

// reclaimRefused settles a reclaim the network refused. When the payment
// spent the coins, the recipient took it: the reclaim's record is dropped,
// and the payment's change stays held until it mines. Otherwise the
// record stays, and the next reclaim sends it again.
func (e *Engine) reclaimRefused(ctx context.Context, s *state.Sent, cause error) error {
	for _, c := range s.PaymentCoins {
		if by, err := e.Legs.Chain.Spender(ctx, c.TxID, c.Vout); err == nil && by == s.PaymentTxid {
			s.Reclaimed, s.ReclaimRaw = "", ""
			if err := e.St.Save(); err != nil {
				return err
			}
			return fmt.Errorf("%w: reclaim %v", ErrPaymentTaken, cause)
		}
	}
	return fmt.Errorf("reclaim %s: %w (kept; the next bbox reclaim sends it again)", short(s.Reclaimed), cause)
}
