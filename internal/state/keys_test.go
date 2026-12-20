package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	homeID = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyA   = "03bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	keyB   = "02cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// A key's state is saved with the home's, comes back under its key, and
// refuses a label that moved to another key.
func TestKeysRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := Load(dir, homeID)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Key("bbox/office/support_abcdefghij", keyA)
	if err != nil {
		t.Fatal(err)
	}
	a.Sent = append(a.Sent, Sent{Txid: "t1", Office: "support_abcdefghij"})
	saves := 0
	a.OnSave(func() { saves++ })
	if err := a.Save(); err != nil {
		t.Fatal(err)
	}
	if saves != 1 {
		t.Fatalf("the home's save hook ran %d times, want 1", saves)
	}
	if _, err := s.Key("bbox/office/support_abcdefghij", keyB); err == nil {
		t.Fatal("a label recorded for another key was taken")
	}
	if _, err := s.Key("bbox/from/x", keyA); err == nil {
		t.Fatal("a key recorded under another label was taken")
	}
	if _, err := s.Key("bbox/from/x", homeID); err == nil {
		t.Fatal("the home's identity was taken as a context key")
	}

	r, err := Load(dir, homeID)
	if err != nil {
		t.Fatal(err)
	}
	got := r.ByLabel("bbox/office/support_abcdefghij")
	if got == nil || got.Identity != keyA || got.SentByTxid("t1") == nil || got.Root() != r {
		t.Fatalf("key state not read back: %+v", got)
	}
	if r.ByIdentity(keyA) != got || r.ByIdentity(homeID) != r || r.ByIdentity(keyB) != nil {
		t.Fatal("ByIdentity")
	}
	if all := r.All(); len(all) != 2 || all[0] != r || all[1] != got {
		t.Fatalf("All: %d states", len(all))
	}
}

// A file whose key entry is not a context key's state is refused, and a
// version this bbox does not read is refused.
func TestKeysRefused(t *testing.T) {
	for name, body := range map[string]string{
		"identity mismatch": `{"version":2,"identity":"` + homeID + `","keys":{"` + keyA + `":{"version":2,"identity":"` + keyB + `","label":"bbox/from/x"}}}`,
		"no label":          `{"version":2,"identity":"` + homeID + `","keys":{"` + keyA + `":{"version":2,"identity":"` + keyA + `"}}}`,
		"nested keys":       `{"version":2,"identity":"` + homeID + `","keys":{"` + keyA + `":{"version":2,"identity":"` + keyA + `","label":"bbox/from/x","keys":{}}}}`,
		"home as key":       `{"version":2,"identity":"` + homeID + `","keys":{"` + homeID + `":{"version":2,"identity":"` + homeID + `","label":"bbox/from/x"}}}`,
		"version 4":         `{"version":4,"identity":"` + homeID + `"}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, File), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir, homeID); err == nil {
			t.Errorf("%s: loaded", name)
		} else if !strings.Contains(err.Error(), "state") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
