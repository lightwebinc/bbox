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
// keys. Its signer signs records, trees and sweeps; st is its state.
type persona struct {
	label  string // "" for the identity
	signer *bwallet.Signer
	st     *state.State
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
	return &persona{signer: h.e.Signer(), st: h.root}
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
	k, err := contextkey.Derive(ctx, h.e, g.cfg.Originator, label)
	if err != nil {
		return nil, err
	}
	st, err := h.root.Key(label, k.Hex())
	if err != nil {
		return nil, err
	}
	s := &bwallet.Signer{Interface: k.Wallet, Identity: k.Public, Originator: g.cfg.Originator,
		Mainnet: h.e.Mainnet, Profile: send.Profile}
	p := &persona{label: label, signer: s, st: st}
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

// index queues a unit for the principal's sealed index (bcommon principal,
// borg's organization of one): bbox records the unit and its key in the
// home, and borg's index verbs (-app-home) commit the queue. A failure is
// a note: the unit is made whether or not the index has it.
func (g *global) index(ctx context.Context, h *home, unit string, p *persona) {
	err := func() error {
		pr, err := principal.Ensure(ctx, principal.Options{Wallet: h.e, Originator: g.cfg.Originator, Home: g.cfg.Home})
		if err != nil {
			return err
		}
		return pr.Record(principal.Entry{App: LabelApp, Unit: unit, Key: p.signer.Identity.Compressed(), Label: p.label})
	}()
	if err != nil {
		g.say("note: %s is not queued for the principal's index: %v", unit, err)
	}
}

// labelKind is a recorded label's kind and unit, for listing.
func labelKind(label string) (kind, unit string) {
	parts := strings.SplitN(label, "/", 3)
	if len(parts) != 3 {
		return "", label
	}
	return parts[1], parts[2]
}

// readKeys are the keys a reading command reads as, compressed hex, from
// the home's state: the one -to names, else the home's identity, the
// office's key when the office is one this home made, and every key the
// home keeps for one recipient (a reply comes to the key it was written
// to, in whichever office its sender reads).
func readKeys(root *state.State, office, to string) []string {
	if to != "" {
		return []string{to}
	}
	out := []string{root.Identity}
	if label, err := officeLabel(office); err == nil {
		if k := root.ByLabel(label); k != nil {
			out = append(out, k.Identity)
		}
	}
	for _, k := range root.All()[1:] {
		if kind, _ := labelKind(k.Label); kind == KindFrom {
			out = append(out, k.Identity)
		}
	}
	return out
}
