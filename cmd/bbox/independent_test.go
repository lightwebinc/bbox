package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/lightwebinc/bcommon/nodeapi"
)

// noHeaders stands in for the header source ParseChain requires; the
// check reads no proof.
type noHeaders struct{}

func (noHeaders) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, errors.New("no headers")
}
func (noHeaders) CurrentHeight(context.Context) (uint32, error) { return 0, errors.New("no headers") }

// A second chain view that is the first one spelled another way is
// refused; another node is taken.
func TestIndependentViews(t *testing.T) {
	resolve := func(_ context.Context, host string) ([]string, error) {
		switch host {
		case "localhost":
			return []string{"127.0.0.1", "::1"}, nil
		case "n", "alias":
			return []string{"192.0.2.5"}, nil
		case "m":
			return []string{"192.0.2.6"}, nil
		}
		return nil, errors.New("no such host")
	}
	opt := nodeapi.ChainOptions{Headers: noHeaders{}}
	for _, c := range []struct {
		name, a, b string
		same       bool
	}{
		{"trailing slash", "asset:http://n:8080", "asset:http://n:8080/", true},
		{"loopback name", "asset:http://127.0.0.1:8080", "asset:http://localhost:8080", true},
		{"leading space", "asset:http://n:8080", " asset:http://n:8080", true},
		{"a list led by the first", "woc:main", "woc:main,asset:http://m:8080", true},
		{"case", "asset:http://n:8080", "asset:http://N:8080", true},
		{"another name for the host", "asset:http://n:8080", "asset:http://alias:8080/api", true},
		{"spend from the first", "asset:http://n:8080", "asset:http://m:8080,spend=asset:http://n:8080", true},
		{"another node", "asset:http://n:8080", "asset:http://m:8080", false},
		{"another port", "asset:http://127.0.0.1:8080", "asset:http://127.0.0.1:8081", false},
		{"WhatsOnChain and a node", "asset:http://n:8080", "woc:main", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, err := nodeapi.ParseChain(c.a, opt)
			if err != nil {
				t.Fatal(err)
			}
			b, err := nodeapi.ParseChain(c.b, opt)
			if err != nil {
				t.Fatal(err)
			}
			err = independent(context.Background(), a, b, resolve)
			if c.same && (err == nil || !strings.Contains(err.Error(), "must be another source")) {
				t.Fatalf("%q and %q taken as two sources: %v", c.a, c.b, err)
			}
			if !c.same && err != nil {
				t.Fatalf("%q and %q refused: %v", c.a, c.b, err)
			}
		})
	}
	// A host that does not resolve is no second view.
	a, _ := nodeapi.ParseChain("woc:main", opt)
	b, _ := nodeapi.ParseChain("asset:http://nowhere:8080", opt)
	if err := independent(context.Background(), a, b, resolve); err == nil {
		t.Fatal("an unresolved host was taken")
	}
}
