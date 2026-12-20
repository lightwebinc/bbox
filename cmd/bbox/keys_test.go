package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	keyLine  = regexp.MustCompile(`(?m)^key    ([0-9a-f]{66})$`)
	fromLine = regexp.MustCompile(`(?m)^from    ([0-9a-f]{66})$`)
)

// A conversation under context keys: bob's office has a key of its own,
// alice writes to it from a key she keeps for bob alone, bob reads and
// acknowledges as the office's key and replies to alice's key, alice reads
// the reply as that key and retracts her first envelope with that key's
// tree. Neither identity key is on anything published.
func TestContextKeysConversation(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	alice := h.identity("alice")
	bob := h.identity("bob")
	carol := h.identity("carol")

	r := h.must("bob", "", "office", "new", "post")
	office := officeLine.FindStringSubmatch(r.stdout)
	okey := keyLine.FindStringSubmatch(r.stdout)
	if office == nil || okey == nil || okey[1] == bob {
		t.Fatalf("office new printed no office key of its own:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "send   "+office[1]+"/"+okey[1]) ||
		!strings.Contains(r.stdout, "link   bfinger link add contact bbox:"+office[1]+"/"+okey[1]) {
		t.Fatalf("office new: no send or link line:\n%s", r.stdout)
	}
	h.a.Carry(office[1])
	h.b.Carry(office[1])
	if r := h.must("bob", "", "office", "list"); !strings.Contains(r.stdout, office[1]+"  "+okey[1]) {
		t.Fatalf("office list:\n%s", r.stdout)
	}

	// alice writes to OFFICE/KEY, from a key kept for that recipient.
	r = h.must("alice", "", "send", office[1]+"/"+okey[1], "-m", "hello office", "-rate", "20", "-tree-count", "4")
	tx1 := sentLine.FindStringSubmatch(r.stdout)[1]
	from := fromLine.FindStringSubmatch(r.stdout)
	if from == nil || from[1] == alice {
		t.Fatalf("send is from the identity:\n%s", r.stdout)
	}
	r = h.must("alice", "", "send", office[1]+"/"+okey[1], "-m", "again", "-rate", "20", "-tree-count", "4")
	if f := fromLine.FindStringSubmatch(r.stdout); f == nil || f[1] != from[1] {
		t.Fatalf("a second send to the same recipient is from another key:\n%s", r.stdout)
	}
	r = h.must("alice", "", "-office", office[1], "send", carol, "-m", "hi carol", "-rate", "20", "-tree-count", "4")
	if f := fromLine.FindStringSubmatch(r.stdout); f == nil || f[1] == from[1] || f[1] == alice {
		t.Fatalf("a send to another recipient is not from a key of its own:\n%s", r.stdout)
	}
	// bob reads as the office's key, under the default flags.
	r = h.must("bob", "", "-office", office[1], "read", tx1)
	if !strings.Contains(r.stdout, "hello office") || !strings.Contains(r.stdout, from[1]) {
		t.Fatalf("read:\n%s\n%s", r.stdout, r.stderr)
	}
	r = h.must("bob", "", "-office", office[1], "ack", tx1)
	if !strings.Contains(r.stdout, "acknowledged 1 envelope(s) in "+office[1]) {
		t.Fatalf("ack:\n%s\n%s", r.stdout, r.stderr)
	}
	// The hosts took the receipt as the office key's: the envelope is no
	// longer open, and the other one to the office still is.
	r = h.must("bob", "", "-office", office[1], "list", "-to", okey[1])
	if strings.Contains(r.stdout, tx1) || !strings.Contains(r.stdout, "from "+from[1]) {
		t.Fatalf("list after ack:\n%s\n%s", r.stdout, r.stderr)
	}
	if r := h.must("bob", "", "doctor"); !strings.Contains(r.stdout, "key         bbox/office/"+office[1]+" "+okey[1]+": 0 envelope(s), 1 receipt(s)") {
		t.Fatalf("doctor:\n%s", r.stdout)
	}

	// bob replies to alice's key, in his office; alice reads it as that key.
	r = h.must("bob", "", "-office", office[1], "send", from[1], "-m", "hello back", "-rate", "20", "-tree-count", "4")
	reply := sentLine.FindStringSubmatch(r.stdout)[1]
	if f := fromLine.FindStringSubmatch(r.stdout); f == nil || f[1] == bob || f[1] == okey[1] {
		t.Fatalf("the reply is not from a key bob keeps for alice's key:\n%s", r.stdout)
	}
	r = h.must("alice", "", "-office", office[1], "read", reply)
	if !strings.Contains(r.stdout, "hello back") {
		t.Fatalf("alice read the reply:\n%s\n%s", r.stdout, r.stderr)
	}

	// alice retracts her first envelope: a sweep of the key's own tree.
	r = h.must("alice", "", "-office", office[1], "drop", tx1)
	if !strings.Contains(r.stdout, "retracted 1 funding output(s)") {
		t.Fatalf("drop:\n%s\n%s", r.stdout, r.stderr)
	}

	// keys lists the identity, and one key per recipient.
	r = h.must("alice", "", "keys")
	if !strings.Contains(r.stdout, "identity  "+alice) || !strings.Contains(r.stdout, "from      "+from[1]+"  "+okey[1]) ||
		!strings.Contains(r.stdout, "  "+carol) {
		t.Fatalf("keys:\n%s", r.stdout)
	}
	r = h.must("bob", "", "keys")
	if !strings.Contains(r.stdout, "office    "+okey[1]+"  "+office[1]) || !strings.Contains(r.stdout, "  "+from[1]) {
		t.Fatalf("bob keys:\n%s", r.stdout)
	}

	// The home holds labels and public keys only, and each unit is queued
	// for the principal's sealed index.
	raw, err := os.ReadFile(filepath.Join(h.dir, "alice", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Version int `json:"version"`
		Keys    map[string]struct {
			Label    string `json:"label"`
			Identity string `json:"identity"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Version != 2 || st.Keys[from[1]].Label != "bbox/from/"+okey[1] || len(st.Keys) != 2 {
		t.Fatalf("state keys: %+v", st)
	}
	q, err := os.ReadFile(filepath.Join(h.dir, "bob", "borg-queue-default.json"))
	if err != nil || !strings.Contains(string(q), `"unit":"`+office[1]+`"`) || !strings.Contains(string(q), `"label":"bbox/office/`+office[1]+`"`) {
		t.Fatalf("bob's index queue: %v\n%s", err, q)
	}
}

// A payment to a context key is read and shown, and not taken into the
// pool: that waits on bcommon (the purse holds the home's identity only).
// A payment to the identity is still taken. -identity sends as before.
func TestContextKeyPaymentWaits(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	h.identity("alice")
	bob := h.identity("bob")
	r := h.must("bob", "", "office", "new", "post")
	office := officeLine.FindStringSubmatch(r.stdout)[1]
	okey := keyLine.FindStringSubmatch(r.stdout)[1]
	h.a.Carry(office)
	h.b.Carry(office)
	h.env["BBOX_OFFICE"] = office

	tx := h.send("alice", office+"/"+okey, "a coffee", "-pay", "5000")
	if r := h.must("bob", "", "read", tx); !strings.Contains(r.stdout, "payment  5000 sat in ") {
		t.Fatalf("read:\n%s\n%s", r.stdout, r.stderr)
	}
	h.want(h.run("bob", "", "internalize", tx), exitUsage, "a payment to a context key cannot be taken into the pool yet")

	tx2 := h.send("alice", bob, "to the identity", "-pay", "5000", "-identity")
	h.must("bob", "", "read", tx2)
	if r := h.must("bob", "", "internalize", tx2); !strings.Contains(r.stdout, "internalized 5000 sat from") {
		t.Fatalf("internalize to the identity:\n%s\n%s", r.stdout, r.stderr)
	}
}
