package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/termsafe"

	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/send"
)

const reclaimHelp = `usage: bbox reclaim [txid...] [-reclaim-chain SPEC | -one-source]

Take back the coins of a payment sent inside an envelope that the recipient
did not take (spec section 10). The payment was never broadcast by this
home; its coins are spent back to the home's fund key once more than an
hour has passed since the envelope expired, and only while the chain view,
mempool included, shows every coin unspent and does not know the payment.
A missing receipt is never the evidence: the chain is, and two
independent chain views must agree (chain, and reclaim_chain or
-reclaim-chain: another node, or WhatsOnChain); -one-source relies on
chain alone, with a warning. The payment's
change, held in the pool until the payment mined, is released, and the
reclaim's output joins the pool once it mines. With no txid every payment
this home sent that may be reclaimed now is; one that may not yet is
listed with the time it may.`

func cmdReclaim(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("reclaim", reclaimHelp)
	second := fs.String("reclaim-chain", g.cfg.ReclaimChain, "a second chain view, independent of chain, that must agree")
	oneSource := fs.Bool("one-source", false, "rely on the one chain view")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	var views []nodeapi.Chain
	if *second != "" {
		hc, err := g.headerClient()
		if err != nil {
			return err
		}
		opt := nodeapi.ChainOptions{WoCKey: g.cfg.WoCKey, WoCRate: g.cfg.WoCRate, Headers: hc, Client: httpClient}
		v, err := nodeapi.ParseChain(*second, opt)
		if err != nil {
			return usage("reclaim_chain %q: %v", *second, err)
		}
		first, err := nodeapi.ParseChain(g.cfg.ChainSpec(), opt)
		if err != nil {
			return usage("chain %q: %v", g.cfg.ChainSpec(), err)
		}
		if err := independent(ctx, first, v, lookupHost); err != nil {
			return usage("reclaim_chain %q: %v", *second, err)
		}
		views = append(views, v)
	} else if *oneSource {
		g.say("WARNING: -one-source: a reclaim rests on the one chain view %s; a view that is wrong or behind can make it spend coins the recipient took", g.cfg.ChainSpec())
	}
	h, err := g.openHome()
	if err != nil {
		return err
	}
	defer h.close()
	type job struct {
		st  *state.State
		txs []string
	}
	var jobs []*job
	add := func(st *state.State, txid string) {
		for _, j := range jobs {
			if j.st == st {
				j.txs = append(j.txs, txid)
				return
			}
		}
		jobs = append(jobs, &job{st: st, txs: []string{txid}})
	}
	if len(pos) == 0 {
		for _, st := range h.root.All() {
			for _, s := range st.Sent {
				if s.PaymentTxid != "" && s.PaymentRaw != "" && !s.ReclaimDone {
					add(st, s.Txid)
				}
			}
		}
		if len(jobs) == 0 {
			_, _ = fmt.Fprintln(g.stdout, "no payment this home sent is recorded for a reclaim")
			return nil
		}
	}
	for _, id := range pos {
		found := false
		for _, st := range h.root.All() {
			if s := st.SentByTxid(id); s != nil {
				if s.PaymentTxid == "" {
					return usage("%s carries no payment", termsafe.Abbrev(id))
				}
				add(st, id)
				found = true
				break
			}
		}
		if !found {
			return usage("%s is not an envelope this home sent", termsafe.Abbrev(id))
		}
	}
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, j := range jobs {
		p, err := g.holding(ctx, h, j.st.Identity)
		if err != nil {
			return err
		}
		if p == nil {
			return fmt.Errorf("no key of this home is %s", j.st.Identity)
		}
		h.act(p)
		eng, err := g.engineFor(ctx, h, g.cfg.TreeCount, true)
		if err != nil {
			return err
		}
		for _, id := range j.txs {
			s := h.st.SentByTxid(id)
			r, err := eng.Reclaim(ctx, s, views, *oneSource)
			var early *send.EarlyError
			switch {
			case err == nil:
				_, _ = fmt.Fprintf(g.stdout, "reclaimed the payment of %s: %s mined at height %d, %d sat back in the pool, %d sat of held change released\n",
					id, r.Txid, r.Height, r.Sats, r.Released)
			case errors.As(err, &early):
				_, _ = fmt.Fprintf(g.stdout, "%s: not yet; its payment may be reclaimed after %s\n", id, time.Unix(int64(early.At), 0).UTC().Format(time.RFC3339)) //nolint:gosec // a time after 1970
				if len(pos) > 0 {
					keep(refused("%s: %v", id, err))
				}
			case errors.Is(err, send.ErrPaymentTaken):
				_, _ = fmt.Fprintf(g.stdout, "%s: the recipient took the payment %s; nothing to reclaim\n", id, s.PaymentTxid)
			case errors.Is(err, send.ErrReclaimed):
				_, _ = fmt.Fprintf(g.stdout, "%s: the payment is reclaimed already, by %s\n", id, s.Reclaimed)
			case errors.Is(err, send.ErrOneSource):
				g.say("%s: %v", id, err)
				keep(usage("%v", err))
			case errors.Is(err, send.ErrNoPaymentRecord):
				g.say("%s: %v", id, err)
				keep(refused("%s: %v", id, err))
			default:
				g.say("%s: %v", id, err)
				keep(incomplete("%s: %v", id, err))
			}
		}
		g.tallies(eng)
		_ = eng.Close(context.WithoutCancel(ctx))
	}
	return firstErr
}

// lookupHost resolves a host name to its addresses. Tests replace it.
var lookupHost = func(ctx context.Context, host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupHost(ctx, host)
}

// independent holds the second chain view a reclaim asks to being another
// source than the first: the backends that answer Spender and Known in
// each, named by where they are reached (lowercase, the path dropped, the
// host resolved to its addresses), must not overlap. A spelling of the
// same node (a trailing slash, localhost for 127.0.0.1, a list that starts
// with the first view) is the same view asked twice, which proves nothing.
func independent(ctx context.Context, a, b *nodeapi.Sources, resolve func(context.Context, string) ([]string, error)) error {
	ka, err := answerers(ctx, a, resolve)
	if err != nil {
		return fmt.Errorf("the chain view: %w", err)
	}
	kb, err := answerers(ctx, b, resolve)
	if err != nil {
		return err
	}
	for k := range kb {
		if ka[k] {
			return fmt.Errorf("it asks %s, as the chain view does: a second view must be another source", k)
		}
	}
	return nil
}

// answerers names where the backends that answer Spender and Known in s
// are reached.
func answerers(ctx context.Context, s *nodeapi.Sources, resolve func(context.Context, string) ([]string, error)) (map[string]bool, error) {
	out := map[string]bool{}
	for _, b := range []any{s.Spends, s.Knows} {
		var base string
		switch v := b.(type) {
		case *nodeapi.WoC:
			if v.Base == "" {
				out["woc:"+strings.ToLower(v.Network)] = true
				continue
			}
			base = v.Base
		case *nodeapi.Asset:
			base = v.Base
		case nil:
			continue
		default:
			return nil, fmt.Errorf("cannot tell where a %T backend is reached", b)
		}
		keys, err := reachedAt(ctx, base, resolve)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			out[k] = true
		}
	}
	return out, nil
}

// reachedAt names a backend URL by host and port: the host lowercased and
// each address it resolves to.
func reachedAt(ctx context.Context, raw string, resolve func(context.Context, string) ([]string, error)) ([]string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("backend %q: not a URL", raw)
	}
	host, port := strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	keys := []string{net.JoinHostPort(host, port)}
	addrs := []string{host}
	if net.ParseIP(host) == nil {
		if addrs, err = resolve(ctx, host); err != nil {
			return nil, fmt.Errorf("backend %s: resolve %s: %w", raw, host, err)
		}
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				ip = ip4
			}
			// Every loopback address is this machine.
			if ip.IsLoopback() {
				a = "loopback"
			} else {
				a = ip.String()
			}
		}
		keys = append(keys, net.JoinHostPort(a, port))
	}
	return keys, nil
}
