package main

import (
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
	if r := h.run("alice", "", "reclaim"); !strings.Contains(r.stdout, "not yet") {
		t.Fatalf("a reclaim within the hour:\n%s\n%s", r.stdout, r.stderr)
	}

	h.expireSent("alice", time.Now().Add(-2*time.Hour).Unix())
	r := h.must("alice", "", "reclaim")
	if !strings.Contains(r.stdout, "reclaimed the payment of "+tx) || !strings.Contains(r.stdout, "of held change released") {
		t.Fatalf("reclaim:\n%s\n%s", r.stdout, r.stderr)
	}
	if after := len(h.poolCoins("alice")); after != before {
		t.Fatalf("pool %d coin(s) after the reclaim, %d before: the held change goes and the reclaim's output comes", after, before)
	}
	if r := h.must("alice", "", "reclaim", tx); !strings.Contains(r.stdout, "reclaimed the payment of "+tx) {
		t.Fatalf("a second reclaim finishes the recorded one again:\n%s\n%s", r.stdout, r.stderr)
	}
	if r := h.run("bob", "", "internalize", tx); r.code == 0 {
		t.Fatalf("bob took a reclaimed payment:\n%s\n%s", r.stdout, r.stderr)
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
	if r := h.must("alice", "", "reclaim"); !strings.Contains(r.stdout, "the recipient took the payment") {
		t.Fatalf("reclaim of a taken payment:\n%s\n%s", r.stdout, r.stderr)
	}
}
