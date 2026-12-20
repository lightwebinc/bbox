package state

import (
	"testing"
)

// Open payments and withdrawals are kept across a save: an open payment
// is marked accepted once, and closed; a withdrawal is found by its txid.
func TestOpenPaymentsAndWithdrawals(t *testing.T) {
	dir := t.TempDir()
	s, err := Load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if !s.OpenPayment("72656631", "aa", true) || s.OpenPayment("72656631", "aa", true) {
		t.Fatal("open twice")
	}
	if !s.AcceptOpenPayment("aa") || s.AcceptOpenPayment("aa") || s.AcceptOpenPayment("bb") {
		t.Fatal("accept")
	}
	s.Withdrawals = append(s.Withdrawals, Withdrawal{Txid: "cc", Satoshis: 5000})
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.OpenPayments) != 1 || !r.OpenPayments[0].Accepted || r.WithdrawalByTxid("cc") == nil || r.WithdrawalByTxid("dd") != nil || r.Version != Version {
		t.Fatalf("after a save: %+v", r)
	}
	if !r.OpenPayment("72656631", "", false) || len(r.OpenPayments) != 0 {
		t.Fatal("close")
	}
}
