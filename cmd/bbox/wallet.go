package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/jsonwallet"
	"github.com/lightwebinc/bcommon/termsafe"
	"github.com/lightwebinc/bcommon/wirewallet"

	"github.com/lightwebinc/bbox/internal/config"
	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/send"
)

// homeWallet is a home's identity and coin: the identity key's wallet as a
// Signer, and the home's pool. The wallet is the home's embedded one, or a
// BRC-100 wallet of its own (config key wallet = wire:<URL>) that holds the
// key; the pool is in the home either way.
type homeWallet struct {
	signer *bwallet.Signer
	Pool   *bwallet.Pool
	// Embedded is the home's embedded wallet; nil when the key is held by
	// a wallet of its own.
	Embedded *bwallet.Embedded
	// Wire is the URL of the wallet that holds the key; empty for an
	// embedded home.
	Wire string
	// Mainnet is whether addresses are rendered for mainnet.
	Mainnet bool
}

// Signer is the identity key's wallet.
func (w *homeWallet) Signer() *bwallet.Signer { return w.signer }

// Wallet is the BRC-100 wallet that holds the identity key: what context
// keys and the principal are derived from.
func (w *homeWallet) Wallet() wallet.Interface { return w.signer.Interface }

// FundAddress is the home's fund address.
func (w *homeWallet) FundAddress(mainnet bool) (string, error) { return w.signer.FundAddress(mainnet) }

// keyholderFile is where a home whose key is held by a wallet of its own
// names that wallet and pins its identity key.
const keyholderFile = "keyholder.json"

// walletPin is keyholderFile.
type walletPin struct {
	Wallet   string `json:"wallet"`
	Identity string `json:"identity"`
}

// wireStub is the identity.json a home on a wallet of its own holds: no
// key, a pointer to keyholderFile. bwallet.Open refuses it (no WIF), and
// bwallet.Create refuses to write a key over it, so a bbox older than
// 0.12, which knows only identity.json, refuses the home rather than make
// a second key in it.
const wireStub = `{"wif":"","keyholder":"keyholder.json","note":"this home's identity key is held by the wallet keyholder.json names; bbox 0.12 or later opens it"}` + "\n"

// embeddedKey reports whether the home holds an embedded key: an
// identity.json that is not the stub of a home on a wallet of its own.
func embeddedKey(home string) bool {
	b, err := os.ReadFile(filepath.Join(home, "identity.json"))
	if err != nil {
		return false
	}
	var id struct {
		Keyholder string `json:"keyholder"`
	}
	return json.Unmarshal(b, &id) != nil || id.Keyholder == ""
}

// hasHome reports whether the home exists: an embedded identity, or a
// wallet of its own named.
func (g *global) hasHome() bool {
	for _, f := range []string{"identity.json", keyholderFile} {
		if _, err := os.Stat(filepath.Join(g.cfg.Home, f)); err == nil {
			return true
		}
	}
	return false
}

// openWire opens the wallet that holds a home's key, loopback only. Tests
// replace it.
var openWire = func(originator, url string, timeout time.Duration) (wallet.Interface, error) {
	return jsonwallet.Open(originator, url, timeout)
}

// dialWallet reaches the wallet config key wallet names, and asks it for
// its identity key.
func (g *global) dialWallet(ctx context.Context) (wallet.Interface, *ec.PublicKey, error) {
	url := g.cfg.WireURL()
	if url == "" {
		return nil, nil, usage("wallet %q is neither embedded nor wire:<URL>", termsafe.Abbrev(g.cfg.Wallet))
	}
	w, err := openWire(g.cfg.Originator, url, g.cfg.Timeout)
	if err != nil {
		return nil, nil, usage("wallet %s: %v", url, err)
	}
	id, err := wirewallet.IdentityKeyOf(ctx, w, g.cfg.Originator)
	if err != nil {
		return nil, nil, fmt.Errorf("the wallet at %s: %w", url, err)
	}
	return w, id, nil
}

// openWallet opens the home's wallet: the embedded one, or the wallet config
// key wallet names, held to the identity key the home pinned when it was
// made. A home of either kind opened as the other is refused: a home's key
// is in one place.
func (g *global) openWallet() (*homeWallet, error) {
	mainnet := g.cfg.Network == "main"
	if g.cfg.WireURL() == "" {
		if _, err := os.Stat(filepath.Join(g.cfg.Home, keyholderFile)); err == nil {
			return nil, usage("the home %s keeps its key in a wallet of its own (%s): set wallet to that wallet", g.cfg.Home, keyholderFile)
		}
		e, err := bwallet.Open(g.cfg.Home, send.Profile)
		if err != nil {
			return nil, fmt.Errorf("open the home %s: %w (run `bbox init`)", g.cfg.Home, err)
		}
		e.Originator = g.cfg.Originator
		e.Mainnet = mainnet
		return &homeWallet{signer: e.Signer(), Pool: e.Pool, Embedded: e, Mainnet: mainnet}, nil
	}
	if embeddedKey(g.cfg.Home) {
		return nil, usage("the home %s holds an embedded key (identity.json), and wallet names %s: a home's key is in one place; unset wallet", g.cfg.Home, g.cfg.WireURL())
	}
	b, err := os.ReadFile(filepath.Join(g.cfg.Home, keyholderFile))
	if err != nil {
		return nil, fmt.Errorf("open the home %s: %w (run `bbox init` with wallet set)", g.cfg.Home, err)
	}
	var pin walletPin
	if err := json.Unmarshal(b, &pin); err != nil {
		return nil, fmt.Errorf("%s: %w", keyholderFile, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.Timeout)
	defer cancel()
	w, id, err := g.dialWallet(ctx)
	if err != nil {
		return nil, err
	}
	if got := hex.EncodeToString(id.Compressed()); got != pin.Identity {
		return nil, refused("the wallet at %s answers identity key %s, and this home was made around %s: it is not this home's wallet", g.cfg.WireURL(), got, pin.Identity)
	}
	pool, err := bwallet.OpenPool(g.cfg.Home, send.Profile)
	if err != nil {
		return nil, fmt.Errorf("open the home %s: %w", g.cfg.Home, err)
	}
	s := &bwallet.Signer{Interface: w, Identity: id, Originator: g.cfg.Originator, Mainnet: mainnet, Profile: send.Profile}
	return &homeWallet{signer: s, Pool: pool, Wire: g.cfg.WireURL(), Mainnet: mainnet}, nil
}

// initWire makes a home whose key is held by the wallet config key wallet
// names: no key is written, the wallet's identity key is pinned, and the
// pool is the home's own. It is called with the home's lock held.
//
// The pin is trust on first use: the identity key the wallet answers now is
// the one the home trusts from then on. It is printed, and pinned only
// when the person confirms, or yes is set.
func (g *global) initWire(yes bool) (*homeWallet, error) {
	if embeddedKey(g.cfg.Home) {
		return nil, usage("the home %s holds an embedded key (identity.json): a home's key is in one place", g.cfg.Home)
	}
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.Timeout)
	defer cancel()
	_, id, err := g.dialWallet(ctx)
	if err != nil {
		return nil, err
	}
	pin := walletPin{Wallet: g.cfg.Wallet, Identity: hex.EncodeToString(id.Compressed())}
	path := filepath.Join(g.cfg.Home, keyholderFile)
	if b, err := os.ReadFile(path); err == nil {
		var was walletPin
		if json.Unmarshal(b, &was) == nil && was.Identity != pin.Identity {
			return nil, refused("the wallet answers identity key %s, and this home was made around %s", pin.Identity, was.Identity)
		}
		g.say("the home %s exists; left as it is", g.cfg.Home)
	} else {
		_, _ = fmt.Fprintf(g.stdout, "the wallet at %s answers identity key %s\n", g.cfg.WireURL(), pin.Identity)
		if !yes {
			_, _ = fmt.Fprint(g.stdout, "pin it as this home's identity? Check it against the wallet first; the home trusts it from now on [y/N] ")
			if !confirmed(g.stdin) {
				return nil, usage("not pinned: nothing is written (bbox init -yes pins without asking)")
			}
		}
		b, _ := json.MarshalIndent(pin, "", "  ")
		if err := state.WriteAtomic(path, append(b, '\n'), 0o600); err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintln(g.stdout, "created", g.cfg.Home, "around the identity key of the wallet at", g.cfg.WireURL())
	}
	stub := filepath.Join(g.cfg.Home, "identity.json")
	if _, err := os.Stat(stub); errors.Is(err, os.ErrNotExist) {
		if err := state.WriteAtomic(stub, []byte(wireStub), 0o600); err != nil {
			return nil, err
		}
	}
	w, err := g.openWallet()
	if err != nil {
		return nil, err
	}
	return w, w.Pool.Save()
}

// confirmed reads one line from r and reports whether it is yes.
func confirmed(r io.Reader) bool {
	if r == nil {
		return false
	}
	line, _ := bufio.NewReader(r).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// walletLine is doctor's line for where the identity key is held.
func (g *global) walletLine(e *homeWallet) string {
	if e.Wire != "" {
		return fmt.Sprintf("wallet      wire:%s (holds the identity key; the pool is in the home)", e.Wire)
	}
	return "wallet      " + config.WalletEmbedded
}
