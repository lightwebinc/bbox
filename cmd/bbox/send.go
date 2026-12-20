package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/bcommon/guard"
	"github.com/lightwebinc/bcommon/termsafe"

	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/internal/config"
	"github.com/lightwebinc/bbox/internal/limits"
	"github.com/lightwebinc/bbox/internal/state"
	"github.com/lightwebinc/bbox/send"
)

// refFlags collects -ref values.
type refFlags []string

func (r *refFlags) String() string     { return strings.Join(*r, " ") }
func (r *refFlags) Set(v string) error { *r = append(*r, v); return nil }

const sendHelp = `usage: bbox send <recipient> [box] [-m TEXT | -file PATH] [-pay SATS]
                 [-ref URL,SHA256,LENGTH[,KEY]]... [-expires DUR] [-office OFFICE]
                 [-identity]

Seal a message to the recipient's key (66 hex characters) in box (default
the configured box, else inbox), in the office the recipient reads, and
publish it: once to the facade on the plane, or to every host in mode
unicast. The message is TEXT, the file PATH, or standard input. The
recipient may be given as OFFICE/KEY, the form an office's owner publishes
(bbox office new, a bfinger link): the office is then that one.

The envelope is from a key this home keeps for this recipient alone
(bbox/from/<recipient>, made by the wallet): not the identity key, and not
derivable from it, and the recipient replies to that key. Its funding trees
are paid from the home's one pool, whose fund key every carrier's tree
shows, so two recipients who compare can still tell they hear from one
sender (docs/limits.md).
-identity (or send_from = identity) sends from the home's identity key
instead, as bbox 0.10 did.

The body is encrypted to the recipient (BRC-78); who wrote to whom, when,
in which box and office, is public. -pay puts a BRC-29 payment of SATS
inside the encrypted message: it is never broadcast by the sender; the
recipient internalizes it, which broadcasts it, until an hour before the
envelope expires (default 24h with a payment). -ref names content too
large for an envelope (at most 32): an https:// or uhrp:// locator, the
SHA-256 of the bytes as fetched, their length, and, when they are
encrypted, their AES-256 key.

The carrier is persisted in the home before it is published; a send that
stops part way is finished by the next send, ack or drop.`

func cmdSend(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("send", sendHelp)
	text := fs.String("m", "", "the message text")
	file := fs.String("file", "", "read the message from this file")
	pay := fs.Uint64("pay", 0, "satoshis of a payment inside the envelope")
	expires := fs.Duration("expires", 0, "how long the envelope stays open (0: no expiry of its own; 24h with -pay)")
	office := fs.String("office", "", "the office (default the configured office)")
	asIdentity := fs.Bool("identity", false, "send from the home's identity key, not the key kept for this recipient")
	treeCount := fs.Int("tree-count", g.cfg.TreeCount, "outputs of a new funding tree")
	rate := fs.Float64("rate", limits.DefaultRate, "envelopes a second at most")
	var refs refFlags
	fs.Var(&refs, "ref", "a reference URL,SHA256,LENGTH[,KEY]; repeatable, at most 32")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return usage("send <recipient> [box]")
	}
	recipient := pos[0]
	if o, k, ok := strings.Cut(recipient, "/"); ok {
		if *office != "" && *office != o {
			return usage("the recipient names office %s and -office names %s", termsafe.Abbrev(o), termsafe.Abbrev(*office))
		}
		*office, recipient = o, k
	}
	to, err := guard.ParsePubKeyHex(recipient)
	if err != nil || hex.EncodeToString(to.Compressed()) != recipient {
		return usage("recipient %q is not a key (66 lowercase hex characters) or OFFICE/KEY", termsafe.Abbrev(pos[0]))
	}
	box := g.cfg.Box
	if len(pos) == 2 {
		box = pos[1]
	}
	if box == "" {
		box = "inbox"
	}
	if boxrec.CheckBox(box) != nil {
		return usage("box %q breaks the box name grammar (1 to 50 lowercase letters, digits and single underscores, starting with a letter)", termsafe.Abbrev(box))
	}
	off, err := g.office(*office)
	if err != nil {
		return err
	}
	if *rate <= 0 || *rate > limits.MaxRate {
		return usage("-rate %v is outside 0 (exclusive) to %v: every host on the office receives every envelope (docs/limits.md)", *rate, limits.MaxRate)
	}
	body, err := readBody(g, *text, *file)
	if err != nil {
		return err
	}
	parsed, err := parseRefs(refs)
	if err != nil {
		return err
	}
	if body == "" && *pay == 0 && len(parsed) == 0 {
		return usage("nothing to send: give a message (-m, -file or standard input), a payment (-pay) or a reference (-ref)")
	}
	life := *expires
	if *pay > 0 && life == 0 {
		life = limits.PaymentExpires
	}
	if *pay > 0 && life < 2*time.Hour {
		return usage("-expires %s: an envelope that carries a payment stays open at least 2h, so the recipient has time to internalize it (spec section 10)", life)
	}
	check := limits.Send{Plane: g.cfg.Mode == config.ModePlane, Hosts: len(g.cfg.Hosts), TreeCount: *treeCount,
		ObjectBound: g.cfg.ObjectBound, Refs: len(parsed), Expires: life}
	if g.cfg.Mode == config.ModeUnicast {
		check.Need, _ = config.Need(g.cfg.Quorum, len(g.cfg.Hosts))
	}
	// A reference's locator is printed by whoever reads the message: one
	// line of plain text, or it is not sent.
	for _, r := range refs {
		if loc, _, _ := strings.Cut(r, ","); field(loc) != loc {
			return usage("-ref: the locator holds a line break or a character a terminal would act on")
		}
	}
	warnings, err := check.Check()
	if err != nil {
		return usage("%v", err)
	}
	for _, w := range warnings {
		g.say("warning: %s", w)
	}

	h, err := g.openHome()
	if err != nil {
		return err
	}
	defer h.close()
	if !*asIdentity && g.cfg.SendFrom != config.SendFromIdentity {
		label, err := fromLabel(to.Compressed())
		if err != nil {
			return err
		}
		p, err := g.derive(ctx, h, label)
		if err != nil {
			return err
		}
		h.act(p)
	}
	eng, err := g.engine(ctx, h, *treeCount)
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(context.WithoutCancel(ctx)) }()
	// The rate is the home's, whichever key sends: every host on the
	// office receives every envelope.
	var last int64
	for _, st := range h.root.All() {
		last = max(last, st.LastSentMs)
	}
	if wait := time.Until(time.UnixMilli(last).Add(limits.Gap(*rate))); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	now := uint64(time.Now().Unix()) //nolint:gosec // a clock after 1970
	letter := send.Letter{Office: off, To: to.Compressed(), Box: box, Created: now}
	if life > 0 {
		letter.Expires = now + uint64(life/time.Second)
	}
	doc := &boxrec.Object{}
	if body != "" {
		doc.Set(boxrec.PlainBody, body)
	}
	if *pay > 0 {
		p, err := eng.Payment(ctx, recipient, *pay)
		if err != nil {
			return err
		}
		doc.Set(boxrec.PlainPayment, p.Member)
		letter.Pay = p
	}
	if len(parsed) > 0 {
		doc.Set(boxrec.PlainRefs, parsed)
	}
	plain, err := boxrec.Canonical(doc)
	if err == nil {
		// The recipient's checks, before anything is sealed: a message the
		// recipient would refuse is not sent.
		if _, perr := boxrec.ParsePlaintext(plain); perr != nil {
			err = usage("the message breaks the recipient's rules (%s): %v", boxrec.Reason(perr), perr)
		}
	}
	if err != nil {
		letter.Pay.Abort()
		return err
	}
	letter.Plaintext = plain
	if g.cfg.Mode == config.ModePlane && len(plain) > limits.PlaneContentWarn/2 {
		g.say("warning: the message is %d bytes before sealing; on the plane a carrier over about %d bytes of content is more than 8 packets (docs/limits.md)", len(plain), limits.PlaneContentWarn)
	}
	sent, err := eng.Envelope(ctx, letter)
	if err != nil {
		if sent != nil {
			g.tallies(eng)
		}
		return err
	}
	_, _ = fmt.Fprintf(g.stdout, "sent    %s\noffice  %s\nto      %s\nfrom    %s\nbox     %s\n", sent.Txid, off, sent.To, h.me.signer.IdentityHex(), box)
	if sent.Expires > 0 {
		_, _ = fmt.Fprintf(g.stdout, "expires %s\n", boxrec.RFC3339(sent.Expires))
	}
	if sent.Paid > 0 {
		_, _ = fmt.Fprintf(g.stdout, "payment %d sat in %s, not broadcast: the recipient internalizes it\n", sent.Paid, sent.PaymentTxid)
	}
	g.tallies(eng)
	return nil
}

// readBody is the message: -m, -file, or standard input.
func readBody(g *global, text, file string) (string, error) {
	switch {
	case text != "" && file != "":
		return "", usage("-m and -file are exclusive")
	case text != "":
		return text, nil
	case file != "":
		b, err := os.ReadFile(file) //nolint:gosec // the user's own file
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	b, err := io.ReadAll(io.LimitReader(g.stdin, boxrec.MaxContent+1))
	if err != nil {
		return "", err
	}
	if len(b) > boxrec.MaxContent {
		return "", usage("the message is over %d bytes, more than an envelope holds: reference it with -ref (docs/limits.md)", boxrec.MaxContent)
	}
	return string(b), nil
}

// parseRefs parses -ref values into plaintext references.
func parseRefs(refs []string) ([]any, error) {
	if len(refs) > limits.MaxRefs {
		return nil, usage("%d -ref values, over the limit of %d (docs/limits.md)", len(refs), limits.MaxRefs)
	}
	var out []any
	for _, r := range refs {
		parts := strings.Split(r, ",")
		if len(parts) < 3 || len(parts) > 4 {
			return nil, usage("-ref %q is not URL,SHA256,LENGTH[,KEY]", termsafe.Abbrev(r))
		}
		n, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || n < 0 || n > boxrec.MaxSafe {
			return nil, usage("-ref %q: the length is not a non-negative integer", termsafe.Abbrev(r))
		}
		o := &boxrec.Object{}
		o.Set("url", parts[0])
		o.Set("sha256", parts[1])
		o.Set("length", boxrec.Int(n))
		if len(parts) == 4 {
			o.Set("key", parts[3])
		}
		out = append(out, o)
	}
	return out, nil
}

const ackHelp = `usage: bbox ack <txid>... [-all] [-office OFFICE] [-force]

Acknowledge envelopes this identity has read (bbox read), with one receipt
per 64 envelopes: every host that applies the receipt stops answering them
to the free questions and keeps them, for as long as its policy says, for
the priced history. -all acknowledges every envelope read and not yet
acknowledged. An envelope whose payment is not yet taken is left out, by
txid as by -all, unless -force: internalize takes it and acknowledges it.
A receipt is itself a carrier on one of this identity's funding outputs.`

func cmdAck(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("ack", ackHelp)
	all := fs.Bool("all", false, "every envelope read and not yet acknowledged")
	office := fs.String("office", "", "with -all: only this office")
	force := fs.Bool("force", false, "acknowledge an envelope whose payment is not taken")
	treeCount := fs.Int("tree-count", g.cfg.TreeCount, "outputs of a new funding tree")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if (len(pos) == 0) == !*all {
		return usage("ack <txid>... | ack -all")
	}
	h, err := g.openHome()
	if err != nil {
		return err
	}
	defer h.close()
	// Envelopes are acknowledged by the key they were read as: a receipt
	// is by the envelope's recipient. One group per key, then per office.
	type group struct {
		st       *state.State
		byOffice map[string][]string
		order    []string
	}
	var groups []*group
	add := func(st *state.State, r *state.Received) {
		var gr *group
		for _, x := range groups {
			if x.st == st {
				gr = x
			}
		}
		if gr == nil {
			gr = &group{st: st, byOffice: map[string][]string{}}
			groups = append(groups, gr)
		}
		if _, ok := gr.byOffice[r.Office]; !ok {
			gr.order = append(gr.order, r.Office)
		}
		if !slices.Contains(gr.byOffice[r.Office], r.Txid) {
			gr.byOffice[r.Office] = append(gr.byOffice[r.Office], r.Txid)
		}
	}
	if *all {
		for _, st := range h.root.All() {
			for i := range st.Received {
				r := &st.Received[i]
				if r.Acked != "" || (*office != "" && r.Office != *office) {
					continue
				}
				if r.Paid > 0 && r.Internalized == "" {
					// A recipient that internalizes acknowledges; -all leaves the
					// envelope to internalize, which works after an ack too.
					g.say("%s carries a payment of %d sat not yet taken: bbox internalize %s (it acknowledges), or ack -force it by txid", r.Txid, r.Paid, r.Txid)
					continue
				}
				add(st, r)
			}
		}
		if len(groups) == 0 {
			_, _ = fmt.Fprintln(g.stdout, "nothing to acknowledge: every envelope read is acknowledged")
			return nil
		}
	}
	for _, id := range pos {
		var found bool
		for _, st := range h.root.All() {
			if r := st.ReceivedByTxid(id); r != nil {
				if r.Paid > 0 && r.Internalized == "" && r.Accepted == "" && !*force {
					return usage("%s carries a payment of %d sat not yet taken: bbox internalize %s takes it and acknowledges it; ack -force acknowledges it without", termsafe.Abbrev(id), r.Paid, termsafe.Abbrev(id))
				}
				add(st, r)
				found = true
				break
			}
		}
		if !found {
			return usage("%s is not an envelope this home has read: bbox read it first (a recipient acknowledges what it has read)", termsafe.Abbrev(id))
		}
	}
	for _, gr := range groups {
		p, err := g.holding(ctx, h, gr.st.Identity)
		if err != nil {
			return err
		}
		h.act(p)
		eng, err := g.engine(ctx, h, *treeCount)
		if err != nil {
			return err
		}
		for _, off := range gr.order {
			ids := gr.byOffice[off]
			for len(ids) > 0 {
				n := min(len(ids), boxrec.MaxAcks)
				rc, err := eng.Receipt(ctx, off, ids[:n])
				if err != nil {
					g.tallies(eng)
					_ = eng.Close(context.WithoutCancel(ctx))
					return err
				}
				_, _ = fmt.Fprintf(g.stdout, "acknowledged %d envelope(s) in %s with receipt %s\n", n, off, rc.Txid)
				ids = ids[n:]
			}
		}
		g.tallies(eng)
		if err := eng.Close(context.WithoutCancel(ctx)); err != nil {
			return err
		}
	}
	return nil
}

const dropHelp = `usage: bbox drop <txid>...
       bbox drop -tree TXID -yes

Retract envelopes this identity sent, by sweeping the funding outputs their
carriers spent: one mined transaction per funding tree. Once it mines it is
published to every office it retracts in (on the plane to the facade, and
directly to each other host named that does not answer it from the plane;
in mode unicast to every host), and
every conforming host stops answering those envelopes, read or not. -tree
sweeps every output of a funding tree, used or not, which retracts every
carrier on it, receipts included, and takes its unused value into the
tombstone. Retraction reaches honest hosts only: it is not erasure, and a
copy anyone kept stays a copy.

Work an earlier command left unfinished (an envelope a host has not taken)
does not stop a drop: it is reported and left for the next command. An
output the chain already shows spent is left out of the sweep, and the
transaction that spends it, once mined, is taken as its sweep and published
as one: another copy of this home swept it.`

func cmdDrop(ctx context.Context, g *global, args []string) error {
	fs := g.flagSet("drop", dropHelp)
	tree := fs.String("tree", "", "sweep every output of this funding tree")
	yes := fs.Bool("yes", false, "with -tree: sweep it")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if (len(pos) == 0) == (*tree == "") {
		return usage("drop <txid>... | drop -tree TXID -yes")
	}
	h, err := g.openHome()
	if err != nil {
		return err
	}
	defer h.close()
	// A sweep spends one key's funding tree, so it is built by that key:
	// each plan is a tree and the state of the key that owns it.
	type plan struct {
		st      *state.State
		tree    string
		vouts   []uint32
		offices []string
	}
	var plans []*plan
	find := func(st *state.State, t string) *plan {
		for _, p := range plans {
			if p.st == st && p.tree == t {
				return p
			}
		}
		p := &plan{st: st, tree: t}
		plans = append(plans, p)
		return p
	}
	if *tree != "" {
		var owner *state.State
		for _, st := range h.root.All() {
			if holdsTree(st, *tree) {
				owner = st
				break
			}
		}
		if owner == nil {
			return usage("tree %s is not a funding tree this home recorded", termsafe.Abbrev(*tree))
		}
		p := find(owner, *tree)
		for _, s := range owner.Sent {
			if s.Tree == *tree && !slices.Contains(p.offices, s.Office) {
				p.offices = append(p.offices, s.Office)
			}
		}
		for _, r := range owner.Receipts {
			if r.Tree == *tree && !slices.Contains(p.offices, r.Office) {
				p.offices = append(p.offices, r.Office)
			}
		}
		if len(p.offices) == 0 && g.cfg.Office != "" {
			p.offices = []string{g.cfg.Office}
		}
	}
	for _, id := range pos {
		var s *state.Sent
		var owner *state.State
		for _, st := range h.root.All() {
			if s = st.SentByTxid(id); s != nil {
				owner = st
				break
			}
		}
		if s == nil {
			return usage("%s is not an envelope this home sent", termsafe.Abbrev(id))
		}
		if s.Swept != "" {
			g.say("%s is retracted already, by sweep %s", id, s.Swept)
			continue
		}
		p := find(owner, s.Tree)
		if !slices.Contains(p.vouts, s.Vout) {
			p.vouts = append(p.vouts, s.Vout)
		}
		if !slices.Contains(p.offices, s.Office) {
			p.offices = append(p.offices, s.Office)
		}
	}
	for _, p := range plans {
		if err := g.dropPlan(ctx, h, p.st, p.tree, p.vouts, p.offices, *tree != "", *yes); err != nil {
			return err
		}
	}
	if len(plans) > 0 && (*tree == "" || *yes) {
		g.say("retraction reaches honest hosts only: it is not erasure, and a copy anyone kept stays a copy")
	}
	return nil
}

// holdsTree reports whether st records the funding tree txid.
func holdsTree(st *state.State, txid string) bool {
	if st.Tree != nil && st.Tree.Txid == txid {
		return true
	}
	for _, t := range append(slices.Clone(st.Trees), st.Ahead...) {
		if t.Txid == txid {
			return true
		}
	}
	return false
}

// dropPlan sweeps vouts of tree, the funding tree of the key whose state
// is st, and publishes the sweep to offices. whole is -tree: every output
// of the tree, swept only with yes.
func (g *global) dropPlan(ctx context.Context, h *home, st *state.State, tree string, vouts []uint32, offices []string, whole, yes bool) error {
	p, err := g.holding(ctx, h, st.Identity)
	if err != nil {
		return err
	}
	if p == nil {
		return fmt.Errorf("no key of this home is %s", st.Identity)
	}
	h.act(p)
	// Work an earlier command left unfinished (an envelope a host has not
	// taken) does not stop a retraction: it is reported and left.
	eng, err := g.engineFor(ctx, h, g.cfg.TreeCount, true)
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(context.WithoutCancel(ctx)) }()
	if whole {
		t, ok := eng.TreeOf(tree)
		if !ok {
			return usage("tree %s is not a funding tree this home recorded", termsafe.Abbrev(tree))
		}
		for v := uint32(0); v < t.Count; v++ {
			vouts = append(vouts, v)
		}
		if !yes {
			_, _ = fmt.Fprintf(g.stdout, "would sweep %d output(s) of %s, retracting every carrier on them in %s; add -yes\n", len(vouts), tree, strings.Join(offices, ", "))
			return nil
		}
	}
	if len(vouts) == 0 {
		return nil
	}
	if len(offices) == 0 {
		return usage("no office to publish the sweep of %s to: set office (or -office)", tree)
	}
	// A sweep refused because another transaction spends one of its
	// inputs (its fee coin, or an output swept since the node was
	// asked) is built again without that input.
	sw, err := eng.Retract(ctx, tree, vouts, offices)
	for try := 0; try < 2; try++ {
		var again *send.SweepRefusedError
		if !errors.As(err, &again) {
			break
		}
		g.say("%v", err)
		sw, err = eng.Retract(ctx, tree, vouts, offices)
	}
	if err != nil {
		g.tallies(eng)
		var re *send.SweepRefusedError
		if errors.As(err, &re) {
			return refused("%v", re)
		}
		return err
	}
	_, _ = fmt.Fprintf(g.stdout, "retracted %d funding output(s) of %s: sweep %s mined at height %d, published to %s\n",
		len(sw.Vouts), tree, sw.Txid, sw.Height, strings.Join(sw.Offices, ", "))
	g.tallies(eng)
	return nil
}
