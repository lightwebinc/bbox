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
// TestContextKeyPayment: a payment to an office's key is internalized
// into the home's pool, locked to a key the office key derives, and the
// home spends that coin later like any other.
func TestContextKeyPayment(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	alice := h.identity("alice")
	h.identity("bob")
	r := h.must("bob", "", "office", "new", "post")
	office := officeLine.FindStringSubmatch(r.stdout)[1]
	okey := keyLine.FindStringSubmatch(r.stdout)[1]
	h.a.Carry(office)
	h.b.Carry(office)
	h.env["BBOX_OFFICE"] = office

	tx := h.send("alice", office+"/"+okey, "a coffee", "-pay", "5000")
	h.must("bob", "", "read", tx)
	if r := h.must("bob", "", "internalize", tx, "-no-ack"); !strings.Contains(r.stdout, "internalized 5000 sat from") {
		t.Fatalf("internalize to the office key:\n%s\n%s", r.stdout, r.stderr)
	}

	// Leave only the coin the payment brought, so the next spend must
	// sign with the office key's derivation.
	g, _, _ := h.global("bob")
	e, err := g.openWallet()
	if err != nil {
		t.Fatal(err)
	}
	var paid int
	var coin string
	for _, o := range e.Pool.Outputs() {
		if o.Derivation != nil && o.Derivation.OwnerHex == okey {
			paid++
			coin = o.Outpoint()
			continue
		}
		if _, err := e.Pool.Remove(o); err != nil {
			t.Fatal(err)
		}
	}
	if paid != 1 {
		t.Fatalf("%d coin(s) owned by the office key in the pool, want 1: %+v", paid, e.Pool.Outputs())
	}
	h.send("bob", alice, "thanks", "-identity")
	if h.poolCoins("bob")[coin] {
		t.Fatalf("the coin %s the payment brought is still in the pool after a send it had to fund", coin)
	}
}

func TestContextKeyPaymentAndIdentity(t *testing.T) {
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
	tx2 := h.send("alice", bob, "to the identity", "-pay", "5000", "-identity")
	h.must("bob", "", "read", tx2)
	if r := h.must("bob", "", "internalize", tx2); !strings.Contains(r.stdout, "internalized 5000 sat from") {
		t.Fatalf("internalize to the identity:\n%s\n%s", r.stdout, r.stderr)
	}
}

// TestIndexRetried: a context key the principal's queue lost is flagged by
// doctor and queued again by the next command that spends.
func TestIndexRetried(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	h.identity("alice")
	bob := h.identity("bob")
	h.env["BBOX_OFFICE"] = h.newOffice("alice")
	h.send("alice", bob, "hello")
	if r := h.must("alice", "", "doctor"); !strings.Contains(r.stdout, "QUEUED for the principal's index") {
		t.Fatalf("doctor after a send:\n%s", r.stdout)
	}
	queue, err := filepath.Glob(filepath.Join(h.dir, "alice", "borg-queue-*.json"))
	if err != nil || len(queue) != 1 {
		t.Fatalf("queue files %v, %v", queue, err)
	}
	if err := os.Remove(queue[0]); err != nil {
		t.Fatal(err)
	}
	if r := h.run("alice", "", "doctor"); !strings.Contains(r.stdout, "NOT IN the principal's index") {
		t.Fatalf("doctor with the queue lost:\n%s", r.stdout)
	}
	h.send("alice", bob, "again")
	if r := h.must("alice", "", "doctor"); !strings.Contains(r.stdout, "QUEUED for the principal's index") {
		t.Fatalf("doctor after the next send:\n%s", r.stdout)
	}
}

// TestReplyInAnotherOffice: a reply to the key a home keeps for one
// recipient is read in the office the home wrote to, not only in the
// configured one.
func TestReplyInAnotherOffice(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	delete(h.env, "BBOX_SEND_FROM")
	h.identity("alice")
	h.identity("bob")
	r := h.must("bob", "", "office", "new", "post")
	post := officeLine.FindStringSubmatch(r.stdout)[1]
	okey := keyLine.FindStringSubmatch(r.stdout)[1]
	h.a.Carry(post)
	h.b.Carry(post)
	home := h.newOffice("alice")

	h.send("alice", post+"/"+okey, "hello")
	r = h.must("bob", "", "list", "-office", post)
	from := regexp.MustCompile(`from ([0-9a-f]{66})`).FindStringSubmatch(r.stdout)
	if from == nil {
		t.Fatalf("bob's list:\n%s\n%s", r.stdout, r.stderr)
	}
	reply := h.send("bob", from[1], "hello back", "-office", post)
	r = h.must("alice", "", "list")
	if !strings.Contains(r.stdout, reply) {
		t.Fatalf("alice's list in %s does not find the reply in %s:\n%s\n%s", home, post, r.stdout, r.stderr)
	}
	if r := h.must("alice", "", "read", reply); !strings.Contains(r.stdout, "hello back") {
		t.Fatalf("alice's read:\n%s\n%s", r.stdout, r.stderr)
	}
	if r := h.run("alice", "", "list", "-office", home); strings.Contains(r.stdout, reply) {
		t.Fatalf("-office names one office:\n%s", r.stdout)
	}
}

// TestLongLine: a line wider than the terminal bound is cut visibly in the
// default view, and read -raw writes the body whole.
func TestLongLine(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.identity("alice")
	bob := h.identity("bob")
	h.newOffice("alice")
	long := strings.Repeat("QUJD", 300) // 1200 columns of base64
	body := "first\n" + long + "\nlast"
	tx := h.send("alice", bob, body)
	r := h.must("bob", "", "read", tx)
	if strings.Contains(r.stdout, long) || !strings.Contains(r.stdout, "[line 2 cut at 512 columns; bbox read -raw "+tx) || !strings.Contains(r.stdout, "last") {
		t.Fatalf("read:\n%s", r.stdout)
	}
	r = h.must("bob", "", "read", "-raw", tx)
	if r.stdout != body {
		t.Fatalf("read -raw wrote %d bytes, want the %d of the body", len(r.stdout), len(body))
	}
	h.want(h.run("bob", "", "read", "-raw"), exitUsage, "exactly one txid")
}
