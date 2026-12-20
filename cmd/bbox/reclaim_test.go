package main

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// expireSent moves the expiry of every envelope a home sent, under any of
// its keys, to at.
func (h *harness) expireSent(name string, at int64) {
	h.t.Helper()
	h.editState(name, func(st map[string]any) {
		states := []map[string]any{st}
		if keys, ok := st["keys"].(map[string]any); ok {
			for _, k := range keys {
				states = append(states, k.(map[string]any))
			}
		}
		for _, s := range states {
			sent, _ := s["sent"].([]any)
			for _, e := range sent {
				e.(map[string]any)["expires"] = at
			}
		}
	})
}

// TestReclaim: a payment the recipient did not take is reclaimed only an
// hour after its envelope expired, from a relationship key; the coin comes
// back to the pool and the held change is released; a second reclaim has
// nothing to do, and the recipient can no longer take the payment.
func TestReclaim(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	h.identity("alice")
	bob := h.identity("bob")
	h.env["BBOX_OFFICE"] = h.newOffice("alice")

	tx := h.send("alice", bob, "a coffee", "-pay", "5000", "-expires", "2h")
	before := len(h.poolCoins("alice"))
	h.want(h.run("alice", "", "reclaim", tx), exitRefused, "more than an hour after its envelope expires")
	// Expired, but not an hour ago.
	h.expireSent("alice", time.Now().Add(-30*time.Minute).Unix())
	if r := h.run("alice", "", "reclaim", "-one-source"); !strings.Contains(r.stdout, "not yet") {
		t.Fatalf("a reclaim within the hour:\n%s\n%s", r.stdout, r.stderr)
	}

	h.expireSent("alice", time.Now().Add(-2*time.Hour).Unix())
	// One chain view is refused: two must agree, or -one-source.
	h.want(h.run("alice", "", "reclaim"), exitUsage, "needs a second, independent chain view")
	h.want(h.run("alice", "", "reclaim", "-reclaim-chain", "asset:"+h.chainS.URL), exitUsage, "must be another source")
	second := httptest.NewServer(h.chain)
	t.Cleanup(second.Close)
	r := h.must("alice", "", "reclaim", "-reclaim-chain", "asset:"+second.URL)
	if !strings.Contains(r.stdout, "reclaimed the payment of "+tx) || !strings.Contains(r.stdout, "of held change released") {
		t.Fatalf("reclaim:\n%s\n%s", r.stdout, r.stderr)
	}
	if after := len(h.poolCoins("alice")); after != before {
		t.Fatalf("pool %d coin(s) after the reclaim, %d before: the held change goes and the reclaim's output comes", after, before)
	}
	if r := h.must("alice", "", "reclaim", tx, "-one-source"); !strings.Contains(r.stdout, "reclaimed already") {
		t.Fatalf("a second reclaim:\n%s\n%s", r.stdout, r.stderr)
	}
	if r := h.run("bob", "", "internalize", tx); r.code == 0 {
		t.Fatalf("bob took a reclaimed payment:\n%s\n%s", r.stdout, r.stderr)
	}

	// The reclaim's coin is spent by a send; a reclaim run again, even one
	// that lost its done marker, does not put it back.
	var reclaim string
	h.editState("alice", func(st map[string]any) {
		for _, k := range st["keys"].(map[string]any) {
			sent, _ := k.(map[string]any)["sent"].([]any)
			for _, e := range sent {
				if id, ok := e.(map[string]any)["reclaimed"].(string); ok {
					reclaim = id
				}
			}
		}
	})
	coin := reclaim + ".0"
	if !h.poolCoins("alice")[coin] {
		t.Fatalf("the reclaim's coin %s is not in the pool", coin)
	}
	g, _, _ := h.global("alice")
	e, err := g.openWallet()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range e.Pool.Outputs() {
		if o.Outpoint() != coin {
			if _, err := e.Pool.Remove(o); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.send("alice", bob, "spends the reclaimed coin", "-identity")
	if h.poolCoins("alice")[coin] {
		t.Fatalf("the send did not spend %s", coin)
	}
	h.editState("alice", func(st map[string]any) {
		for _, k := range st["keys"].(map[string]any) {
			sent, _ := k.(map[string]any)["sent"].([]any)
			for _, e := range sent {
				delete(e.(map[string]any), "reclaimDone")
			}
		}
	})
	h.must("alice", "", "reclaim", tx, "-one-source")
	if h.poolCoins("alice")[coin] {
		t.Fatalf("a reclaim run again put the spent coin %s back in the pool", coin)
	}
}

// TestReclaimTaken: a payment the recipient took is not reclaimed.
func TestReclaimTaken(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.identity("alice")
	bob := h.identity("bob")
	h.env["BBOX_OFFICE"] = h.newOffice("alice")

	tx := h.send("alice", bob, "a coffee", "-pay", "5000", "-expires", "2h")
	h.must("bob", "", "read", tx)
	h.must("bob", "", "internalize", tx)
	h.expireSent("alice", time.Now().Add(-2*time.Hour).Unix())
	if r := h.must("alice", "", "reclaim", "-one-source"); !strings.Contains(r.stdout, "the recipient took the payment") {
		t.Fatalf("reclaim of a taken payment:\n%s\n%s", r.stdout, r.stderr)
	}
}

// TestIsTerminalNullDevice: -raw may write to the null device.
func TestIsTerminalNullDevice(t *testing.T) {
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = f.Close() }()
	if isTerminal(f) {
		t.Fatal("the null device is taken for a terminal")
	}
}

// TestReclaimSpentElsewhere: a payment whose coin another transaction
// spent is not reclaimed, and its held change is released only when both
// chain views say so.
func TestReclaimSpentElsewhere(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	h.identity("alice")
	bob := h.identity("bob")
	h.env["BBOX_OFFICE"] = h.newOffice("alice")

	tx := h.send("alice", bob, "a coffee", "-pay", "5000", "-expires", "2h")
	h.expireSent("alice", time.Now().Add(-2*time.Hour).Unix())
	var coins []map[string]any
	h.editState("alice", func(st map[string]any) {
		for _, k := range st["keys"].(map[string]any) {
			sent, _ := k.(map[string]any)["sent"].([]any)
			for _, e := range sent {
				pc, _ := e.(map[string]any)["paymentCoins"].([]any)
				for _, c := range pc {
					coins = append(coins, c.(map[string]any))
				}
			}
		}
	})
	if len(coins) == 0 {
		t.Fatal("no payment coins recorded")
	}
	h.chain.SpendElsewhere(coins[0]["txid"].(string), uint32(coins[0]["vout"].(float64)), strings.Repeat("ef", 32))
	second := httptest.NewServer(h.chain)
	t.Cleanup(second.Close)
	r := h.run("alice", "", "reclaim", tx, "-reclaim-chain", "asset:"+second.URL)
	if !strings.Contains(r.stdout+r.stderr, "not by the payment") || !strings.Contains(r.stdout+r.stderr, "is released") {
		t.Fatalf("reclaim of a payment spent elsewhere:\n%s\n%s", r.stdout, r.stderr)
	}
}
