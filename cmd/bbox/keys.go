package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/contextkey"
	"github.com/lightwebinc/bcommon/principal"

	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/send"
)

// The context labels bbox makes keys from (docs/spec.md section 6.5).
// Frozen: a change makes different keys, and every office and relationship
// already used under the old ones is stranded.
const (
	// LabelApp and the two kinds below are the segments of every label.
	LabelApp = "bbox"
	// KindOffice is an office's key: the key its owner receives and
	// acknowledges under, "bbox/office/<office>".
	KindOffice = "office"
	// KindFrom is a relationship's key: the key a home sends to one
	// recipient under, "bbox/from/<recipient identity, compressed, hex>".
	KindFrom = "from"
)

// officeLabel is the label of an office's key.
func officeLabel(office string) (string, error) {
	return contextkey.Label(LabelApp, KindOffice, office)
}

// fromLabel is the label of the key this home sends to recipient under.
func fromLabel(recipient []byte) (string, error) {
	return contextkey.Label(LabelApp, KindFrom, hex.EncodeToString(recipient))
}

// persona is a key a home acts under: its identity, or one of its context
// keys. Its signer signs records, trees and sweeps; st is its state; e is
// its wallet over the home's one pool, which takes a payment to it: nil for
// the identity of a home on a wallet of its own, whose payments go to that
// wallet.
type persona struct {
	label  string // "" for the identity
	signer *bwallet.Signer
	st     *state.State
	e      *bwallet.Embedded
}

// what names a persona in a line of output.
func (p *persona) what() string {
	if p.label == "" {
		return "identity " + p.signer.IdentityHex()
	}
	return p.label + " " + p.signer.IdentityHex()
}

// self is the home's identity as a persona.
func (h *home) self() *persona {
	return &persona{signer: h.e.Signer(), st: h.root, e: h.e.Embedded}
}

// act makes p the persona the home's commands run under.
func (h *home) act(p *persona) {
	h.me, h.st = p, p.st
}

// derive makes the context key of label from the home's wallet and returns
// it as a persona, its state made the first time. The key is held for this
// run only: the wallet makes it again from the label, and only the label
// and the public key are written to the home.
func (g *global) derive(ctx context.Context, h *home, label string) (*persona, error) {
	if p, ok := h.keys[label]; ok {
		return p, nil
	}
	if label == "all" {
		// withdraw -key all names every key: no key may be labelled so
		return nil, usage("no key may be labelled %q", label)
	}
	k, err := contextkey.Derive(ctx, h.e.Wallet(), g.cfg.Originator, label)
	if err != nil {
		return nil, err
	}
	st, err := h.root.Key(label, k.Hex())
	if err != nil {
		return nil, err
	}
	// The key's own wallet shares the home's pool: a payment to the key
	// is taken into it, locked to a key the context key derives.
	e, err := bwallet.FromKey(k.Private, h.e.Pool, send.Profile)
	if err != nil {
		return nil, err
	}
	e.Originator, e.Mainnet = g.cfg.Originator, h.e.Mainnet
	s := &bwallet.Signer{Interface: e, Identity: k.Public, Originator: g.cfg.Originator,
		Mainnet: h.e.Mainnet, Profile: send.Profile}
	p := &persona{label: label, signer: s, st: st, e: e}
	if h.keys == nil {
		h.keys = map[string]*persona{}
	}
	h.keys[label] = p
	return p, nil
}

// holding is the persona whose identity is keyHex, when the home holds it:
// its identity, or a context key it recorded. Nil otherwise.
func (g *global) holding(ctx context.Context, h *home, keyHex string) (*persona, error) {
	if keyHex == h.root.Identity {
		return h.self(), nil
	}
	st := h.root.Keys[keyHex]
	if st == nil {
		return nil, nil
	}
	return g.derive(ctx, h, st.Label)
}

// keyFor is the engine's lookup of a pool coin's owner: a payment a
// context key received is locked to a key derived from it.
func (g *global) keyFor(ctx context.Context, h *home) func(string) (*bwallet.Signer, error) {
	return func(id string) (*bwallet.Signer, error) {
		p, err := g.holding(ctx, h, id)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return nil, fmt.Errorf("no key of this home is %s", id)
		}
		return p.signer, nil
	}
}

// Index states of a context key in the principal's sealed index.
const (
	indexCommitted = "committed"
	indexQueued    = "queued"
)

// indexKeys queues for the principal's sealed index (bcommon principal,
// borg's organization of one) every context key of the home that is in
// neither its queue nor its committed copy: bbox records the unit and its
// key in the home, and borg's index verbs (-app-home) commit the queue.
// Every command that spends runs it (with record set), so an entry a
// failure left out is queued by the next one; doctor runs it without. It answers each key's state, by key: queued,
// committed, or why it is not queued. A failure is a note: the unit is
// made whether or not the index has it, and only the index makes its key
// again after the home is lost.
func (g *global) indexKeys(ctx context.Context, w contextkey.Wallet, root *state.State, record bool) map[string]string {
	keys := root.All()[1:]
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out
	}
	fail := func(err error) map[string]string {
		for _, k := range keys {
			out[k.Identity] = err.Error()
		}
		return out
	}
	pr, err := principal.Ensure(ctx, principal.Options{Wallet: w, Originator: g.cfg.Originator, Home: g.cfg.Home})
	if err != nil {
		return fail(err)
	}
	committed, err := pr.Committed()
	if err != nil {
		return fail(err)
	}
	queued, err := pr.Queued()
	if err != nil {
		return fail(err)
	}
	has := func(es []principal.Entry, key string) bool {
		for _, e := range es {
			if hex.EncodeToString(e.Key) == key {
				return true
			}
		}
		return false
	}
	for _, k := range keys {
		switch {
		case has(committed, k.Identity):
			out[k.Identity] = indexCommitted
		case has(queued, k.Identity):
			out[k.Identity] = indexQueued
		case !record:
			out[k.Identity] = "not queued"
		default:
			key, err := hex.DecodeString(k.Identity)
			if err == nil {
				_, unit := labelKind(k.Label)
				err = pr.Record(principal.Entry{App: LabelApp, Unit: unit, Key: key, Label: k.Label})
			}
			if err != nil {
				out[k.Identity] = err.Error()
				g.say("note: %s is not queued for the principal's index: %v", k.Label, err)
				continue
			}
			out[k.Identity] = indexQueued
		}
	}
	return out
}

// labelKind is a recorded label's kind and unit, for listing.
func labelKind(label string) (kind, unit string) {
	parts := strings.SplitN(label, "/", 3)
	if len(parts) != 3 {
		return "", label
	}
	return parts[1], parts[2]
}

// readAs is a key a reading command reads as, compressed hex, and the
// office it reads in.
type readAs struct {
	key, office string
}

// readKeys are the keys a reading command reads as, from the home's state,
// each with the office it is read in: the key -to names, else the home's
// identity and the office's key, when the office is one this home made, in
// office; and every key the home keeps for one recipient, in office and,
// with across set (no -office given), in every other office it wrote in
// under that key: a reply comes to the key it was written to, in
// whichever office its sender reads.
func readKeys(root *state.State, office, to string, across bool) []readAs {
	if to != "" {
		return []readAs{{to, office}}
	}
	out := []readAs{{root.Identity, office}}
	if label, err := officeLabel(office); err == nil {
		if k := root.ByLabel(label); k != nil {
			out = append(out, readAs{k.Identity, office})
		}
	}
	for _, k := range root.All()[1:] {
		if kind, _ := labelKind(k.Label); kind != KindFrom {
			continue
		}
		out = append(out, readAs{k.Identity, office})
		if !across {
			continue
		}
		seen := map[string]bool{office: true}
		for _, s := range k.Sent {
			if !seen[s.Office] {
				seen[s.Office] = true
				out = append(out, readAs{k.Identity, s.Office})
			}
		}
	}
	return out
}
