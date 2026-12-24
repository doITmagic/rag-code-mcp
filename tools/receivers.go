package tools

import (
	"cmp"
	"context"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/odvcencio/gotreesitter"
)

// A parser sees one file, so a call on x stays unresolved when x gets its
// type elsewhere: from a function of another file, a field of another type, a
// package variable. This file works that type out when a question asks for the
// callers, from the source of the caller and the declarations in the index.
// Nothing is stored. What the code does not show stays unknown: a wrong
// caller is worse than an open one.

const (
	maxPending   = 3000 // unresolved relations looked at per symbol
	maxOpen      = 20   // of those left open, how many an answer lists
	maxTypeSteps = 24   // declarations followed for one receiver
)

// pending is a relation that names the asked symbol and links to nothing.
type pending struct {
	caller parser.Symbol
	rel    parser.Relation
	nth    int    // position among the caller's relations of this name on this line
	via    string // a call through this interface, as Usage.Via
}

type kind byte

const (
	tUnknown kind = iota
	tNil          // nil, null, None: says nothing about the type
	tObj          // a value of the type qn
	tClass        // the type itself: Foo.create(), Foo::make()
	tSuper        // super(), parent: the bases of qn
	tList         // slice, array, query set, Laravel collection: of[0] is the element
	tMap          // of[0] is the value
	tTuple        // several results
)

// typ is what is known about an expression.
type typ struct {
	kind kind
	qn   string          // classKey for a type of the workspace, else its qualified name
	cls  []parser.Symbol // its symbols, none for a type from outside the index
	lib  bool            // a Go library's: its types are static, so its fields and results are foreign too
	of   []typ
}

func (t typ) one() typ {
	if len(t.of) > 0 && (t.kind == tList || t.kind == tMap) {
		return t.of[0]
	}
	return typ{}
}

func listOf(t typ) typ { return typ{kind: tList, of: []typ{t}} }

func (t typ) same(o typ) bool {
	return t.kind == o.kind && t.qn == o.qn && slices.EqualFunc(t.of, o.of, typ.same)
}

// foreign: every part of t is known not to be a workspace type.
func (t typ) foreign() bool {
	return t.kind == tObj && len(t.cls) == 0 || t.kind == tNil || len(t.of) > 0 && !slices.ContainsFunc(t.of, func(o typ) bool { return !o.foreign() })
}

// join is the one type every branch or assignment agrees on.
func join(ts ...typ) (out typ) {
	for _, t := range ts {
		switch {
		case t.kind == tNil && len(ts) > 1:
		case t.kind == tUnknown || out.kind != tUnknown && !out.same(t):
			return typ{}
		default:
			out = t
		}
	}
	return out
}

// classKey names a class by its own name: a JavaScript default export is
// qualified "<module>.default", its methods may not be.
func classKey(s *parser.Symbol) string { return parser.Qualify(s.Module, s.Owner, s.Name) }

func shortName(qn string) string { return qn[strings.LastIndexAny(qn, `./\`)+1:] }

// ownerKey is the classKey of the class that declares member s.
func ownerKey(s *parser.Symbol) string { return parser.Qualify(s.Module, s.Owner, "") }

// node is a copied syntax node: the parser's own tree holds megabytes of
// arena however short its source, and a question keeps hundreds of them.
type node struct {
	kind, name string // name: the field of the parent it fills
	named      bool
	from, to   uint32
	row        int
	up, left   *node   // parent and previous sibling
	kids, sub  []*node // all children, the named ones
}

func copyNode(n *gotreesitter.Node, lang *gotreesitter.Language) *node {
	c := &node{kind: n.Type(lang), named: n.IsNamed(), from: n.StartByte(), to: n.EndByte(), row: int(n.StartPoint().Row)}
	for i, k := range n.Children() {
		d := copyNode(k, lang)
		if d.name, d.up = n.FieldNameForChild(i, lang), c; i > 0 {
			d.left = c.kids[i-1]
		}
		if c.kids = append(c.kids, d); d.named {
			c.sub = append(c.sub, d)
		}
	}
	return c
}

func (n *node) parent() *node {
	if n == nil {
		return nil
	}
	return n.up
}

func (n *node) prev() *node {
	if n == nil {
		return nil
	}
	return n.left
}

func named(n *node) []*node {
	if n == nil {
		return nil
	}
	return n.sub
}

func (n *node) child(i int) *node {
	if ch := named(n); i < len(ch) {
		return ch[i]
	}
	return nil
}

// walk visits the named nodes depth-first; fn returns false to skip the
// children.
func walk(n *node, fn func(n *node) bool) {
	if n != nil && fn(n) {
		for _, k := range n.sub {
			walk(k, fn)
		}
	}
}

// unit is the parsed text of one symbol.
type unit struct {
	sym   *parser.Symbol
	root  *node
	src   []byte
	shift int             // file line of the first row
	param map[string]bool // its type parameters
}

func (u *unit) text(n *node) string {
	if n == nil {
		return ""
	}
	return string(u.src[n.from:n.to])
}

func (u *unit) typ(n *node) string {
	if n == nil {
		return ""
	}
	return n.kind
}

func (u *unit) field(n *node, names ...string) *node {
	if n != nil {
		for _, f := range names {
			for _, k := range n.kids {
				if k.name == f {
					return k
				}
			}
		}
	}
	return nil
}

// receivers answers type questions about one workspace; every scroll, parse
// and import lookup is done once per tool call.
type receivers struct {
	ctx     context.Context
	w       *engine.Workspace
	lines   map[string][]string
	units   map[string]*unit
	scrolls map[string][]parser.Symbol
	names   map[string]string
	heads   map[string][]string // the import lines of a file
	memo    map[*node]typ
	busy    map[string]bool // symbols whose type is being worked out: recursion ends as unknown
	steps   int
}

func newReceivers(ctx context.Context, w *engine.Workspace) *receivers {
	return &receivers{ctx: ctx, w: w, lines: map[string][]string{}, units: map[string]*unit{}, scrolls: map[string][]parser.Symbol{}, names: map[string]string{}, heads: map[string][]string{}, memo: map[*node]typ{}, busy: map[string]bool{}}
}

func (r *receivers) file(p string) []string {
	l, ok := r.lines[p]
	if !ok {
		l = readLines(r.w.Root, p)
		r.lines[p] = l
	}
	return l
}

func (r *receivers) scroll(key string, f store.Filter) []parser.Symbol {
	v, ok := r.scrolls[key]
	if !ok {
		if hits, err := r.w.Scroll(r.ctx, f, candidateLimit); err == nil {
			for _, h := range live(r.w, hits) {
				v = append(v, h.Symbol)
			}
		}
		r.scrolls[key] = v
	}
	return v
}

// unresolved lists the relations of the symbol's language that name it but
// were left unresolved because several symbols share the name. For a
// JavaScript browser global also those of the html inline handlers calling
// it. Those naming its qualified name (its twins too) are already listed as
// usages; those naming another indexed symbol's qualified name are that
// symbol's. cut: there are more than maxPending.
func unresolved(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) (out []pending, cut bool, err error) {
	langs := []string{sym.Language}
	if sym.Language == "javascript" && sym.Metadata["global"] == "true" {
		langs = append(langs, "html") // onclick="f()" looks f up among the JavaScript browser globals
	}
	known := map[string]bool{} // qualified name -> some indexed symbol has it
	for _, lang := range langs {
		f := store.Filter{Language: lang, TargetNames: []string{sym.Name}}
		for {
			hits, err := w.Scroll(ctx, f, store.MaxScroll)
			if err != nil {
				return nil, false, err
			}
			for _, h := range hits {
				nth := map[int]int{}
				for _, rel := range h.Symbol.Relations {
					if rel.TargetName != sym.Name {
						continue
					}
					n := nth[rel.Line]
					if rel.Kind == parser.RelCall && !rel.Value {
						nth[rel.Line]++
					}
					qn := rel.TargetQualifiedName
					if rel.Resolution != parser.ResolutionAmbiguous || qn == sym.QualifiedName || lang == "html" && qn != "window."+sym.Name {
						continue
					}
					if _, ok := known[qn]; !ok && qn != "" && lang != "html" {
						some, err := w.Scroll(ctx, store.Filter{QualifiedName: qn}, 1)
						if err != nil {
							return nil, false, err
						}
						known[qn] = len(live(w, some)) > 0
					}
					if !known[qn] {
						out = append(out, pending{caller: h.Symbol, rel: rel, nth: n})
					}
				}
			}
			if len(hits) < store.MaxScroll {
				break
			}
			if len(out) >= maxPending {
				return out, true, nil
			}
			f.AfterID = hits[len(hits)-1].Symbol.ID
		}
	}
	return out, false, nil
}

// question is one asked symbol: which types a call of it can be made on.
type question struct {
	*receivers
	sym    *parser.Symbol
	owner  string          // classKey of its class, "" for a function
	up     map[string]bool // what the owner and the classes inheriting the member extend and implement
	ifaces map[string]bool // classKeys of the interfaces it is called through (viaInterfaces)
	seen   map[string]string
	sets   *goSets
	heirs  []string // Go: the owner and the types embedding it
}

// classify splits the unresolved relations of sym: calls whose receiver has the
// asked type, and those whose receiver stays unknown. Calls on another type
// are in neither.
func (r *receivers) classify(sym *parser.Symbol, ps []pending) (yes, open []pending) {
	if len(ps) == 0 {
		return nil, nil
	}
	q := &question{receivers: r, sym: sym, up: map[string]bool{}, ifaces: map[string]bool{}, seen: map[string]string{}}
	switch sym.Language {
	case "go", "python", "javascript", "php":
	default:
		return nil, ps
	}
	if sym.Owner != "" {
		q.owner = ownerKey(sym)
		q.supertypes()
	}
	for _, p := range ps {
		if r.ctx.Err() != nil {
			return nil, nil // the caller reports it
		}
		switch v := q.answer(&p); v {
		case "yes":
			yes = append(yes, p)
		case "open":
			open = append(open, p)
		}
	}
	return yes, open
}

// nearest lists up to maxOpen of the calls left open, those in files that name
// the owner's type first, then its package, tests last.
func (r *receivers) nearest(sym *parser.Symbol, open []pending) []OpenCall {
	owner, pkg := shortName(sym.Owner), shortName(sym.Module)
	rank := map[string]int{}
	for _, p := range open {
		f := p.caller.FilePath
		if _, ok := rank[f]; ok {
			continue
		}
		names := func(w string) bool {
			return w != "" && slices.ContainsFunc(r.file(f), func(l string) bool { return strings.Contains(l, w) })
		}
		switch {
		case f == sym.FilePath, names(owner):
			rank[f] = 0
		case names(pkg):
			rank[f] = 1
		default:
			rank[f] = 2
		}
		if isTestFile(f) {
			rank[f] += 3
		}
	}
	slices.SortStableFunc(open, func(a, b pending) int {
		return cmp.Or(cmp.Compare(rank[a.caller.FilePath], rank[b.caller.FilePath]), cmp.Compare(a.caller.FilePath, b.caller.FilePath), cmp.Compare(a.rel.Line, b.rel.Line))
	})
	var out []OpenCall
	for _, p := range open[:min(len(open), maxOpen)] {
		out = append(out, OpenCall{p.caller.QualifiedName, p.caller.FilePath, p.rel.Line, lineText(r.file(p.caller.FilePath), p.rel.Line)})
	}
	return out
}

func (q *question) supertypes() {
	var todo []parser.Symbol
	todo = append(todo, q.class(q.owner)...)
	for _, c := range inheritors(q.ctx, q.w, q.sym, candidateLimit) {
		todo = append(todo, c)
		q.heirs = append(q.heirs, c.QualifiedName)
	}
	q.heirs = append(q.heirs, ownerQN(q.sym))
	for _, m := range viaInterfaces(q.ctx, q.w, q.sym) {
		q.ifaces[ownerKey(&m)] = true
	}
	for len(todo) > 0 && len(q.up) < maxScrollUp {
		c := todo[0]
		todo = todo[1:]
		for _, b := range q.bases(&c) {
			if b.qn != "" && b.qn != q.owner && !q.up[b.qn] {
				q.up[b.qn] = true
				todo = append(todo, b.cls...)
			}
		}
	}
}

const maxScrollUp = 200

// answer is "yes" with p.via set for a call on the asked type, "no" for one
// on another, "open" when the code does not show it.
func (q *question) answer(p *pending) (v string) {
	defer func() { // the tree of broken code has any shape: it costs its own call, not the server
		if x := recover(); x != nil {
			slog.Error("tools: panic while reading a call", "file", p.caller.FilePath, "line", p.rel.Line, "panic", x, "stack", string(debug.Stack()))
			v = "open"
		}
	}()
	if q.owner != "" && p.rel.Kind != parser.RelCall {
		return "no" // a type of that name is no method
	}
	if p.rel.Kind != parser.RelCall {
		return "open"
	}
	if i := strings.LastIndex(p.rel.TargetQualifiedName, "."); i > 0 { // the parser knew the type, the index not its member
		if cls := q.find(p.caller.Language, p.rel.TargetQualifiedName[:i]); len(cls) > 0 && isType(&cls[0]) {
			return q.verdict(typ{kind: tObj, qn: classKey(&cls[0]), cls: cls}, p)
		}
		return "open"
	}
	u := q.unit(&p.caller)
	if u == nil {
		return "open"
	}
	var calls []*node // the receivers of the calls of that name on that line, nil for a bare call
	var names []*node
	walk(u.root, func(n *node) bool {
		if recv, name, ok := u.call(n); ok && u.text(name) == q.sym.Name && name.row+u.shift == p.rel.Line {
			calls, names = append(calls, recv), append(names, name)
		}
		return true
	})
	if len(calls) == 0 {
		return "open"
	}
	if p.nth >= len(calls) {
		p.nth = 0
		if len(calls) > 1 {
			return "open"
		}
	}
	recv := calls[p.nth]
	if recv == nil {
		if q.owner == "" {
			return "open"
		}
		if _, local := q.lookup(u, q.sym.Name, names[p.nth]); local && u.sym.Language != "go" {
			return "open" // const { set } = cursor; set()
		}
		return "no" // a method is not called without a receiver
	}
	q.steps = 0
	v = q.verdict(q.eval(u, recv), p)
	if v == "yes" {
		for _, t := range q.guards(u, recv) {
			if q.steps = 0; q.verdict(t, p) != "yes" {
				return "open" // checked to be some other type before the call
			}
		}
	}
	return v
}

var (
	reGuard     = regexp.MustCompile(`^\$?is[A-Z]`)
	rePredicate = regexp.MustCompile(`\bis\s+([\w$.]+)`)
)

// guards are the types the code above n asks n for: isinstance(n, T),
// n instanceof T, and a TypeScript function that returns "x is T".
func (r *receivers) guards(u *unit, n *node) (out []typ) {
	x := u.text(n)
	add := func(u *unit, t string) { out = append(out, r.written(u, t, typ{})) }
	walk(u.root, func(g *node) bool {
		if g.from >= n.from {
			return false
		}
		switch u.typ(g) {
		case "binary_expression":
			ch := named(g)
			if len(ch) == 2 && u.text(ch[0]) == x && strings.TrimSpace(string(u.src[ch[0].to:ch[1].from])) == "instanceof" {
				add(u, u.text(ch[1]))
			}
		case "call", "call_expression":
			_, name, ok := u.call(g)
			args := u.args(g)
			if !ok || len(args) == 0 || u.text(args[0]) != x {
				break
			}
			switch f := u.text(name); {
			case f == "isinstance" && len(args) == 2:
				if u.typ(args[1]) != "tuple" {
					add(u, u.text(args[1]))
					break
				}
				for _, t := range named(args[1]) {
					add(u, u.text(t))
				}
			case u.sym.Language == "javascript" && reGuard.MatchString(f):
				for _, s := range r.refers(u, u.text(u.field(g, "function")), true) {
					if m := rePredicate.FindStringSubmatch(s.Signature[strings.LastIndex(s.Signature, ")")+1:]); m != nil {
						if d := r.unit(&s); d != nil {
							add(d, m[1])
						}
					}
				}
			}
		}
		return true
	})
	return out
}

func (q *question) verdict(t typ, p *pending) string {
	switch t.kind {
	case tUnknown, tNil:
		return "open"
	case tList, tMap, tTuple:
		if n := shortName(q.owner); lists[n] || maps_[n] { // read by name: the workspace has a class called Collection
			return "open"
		}
		return "no"
	}
	if q.owner == "" {
		return "no" // a function is not called on a value
	}
	key := string(rune(t.kind)) + t.qn
	v, ok := q.seen[key]
	if !ok {
		v = q.compare(t)
		q.seen[key] = v
	}
	if via, ok := strings.CutPrefix(v, "via "); ok {
		p.via = via
		return "yes"
	}
	return v
}

// compare: is a call of the asked member on t a call of the asked symbol?
func (q *question) compare(t typ) string {
	lang := q.sym.Language
	if t.kind != tSuper {
		switch {
		case t.qn == q.owner:
			return "yes"
		case q.ifaces[t.qn] && lang != "go", q.up[t.qn] && len(t.cls) > 0 && t.cls[0].Kind == parser.KindInterface && lang != "go":
			return "via " + t.cls[0].QualifiedName
		case q.up[t.qn], len(t.cls) == 0 && loose[t.qn]:
			return "open" // a base class or io.Closer: the object may be the asked one
		}
	}
	if len(t.cls) == 0 {
		if lang != "go" && shortName(t.qn) == shortName(q.owner) {
			return "open" // maybe the same class, imported by a path the index does not follow (npm workspaces)
		}
		return "no"
	}
	if lang == "go" && t.cls[0].Kind == parser.KindInterface {
		if m := q.member(t, q.sym.Name); m != nil && ownerKey(m) == q.owner {
			return "yes" // an interface embedding the asked one
		}
		if q.sym.Metadata["interface"] == "true" {
			return "no"
		}
		if q.sets == nil {
			q.sets = newGoSets(q.ctx, q.w)
		}
		q.sets.outside = nil
		need := q.sets.need(t.cls[0].QualifiedName)
		switch {
		case !slices.ContainsFunc(q.heirs, func(h string) bool { return q.sets.covers(h, need) }):
			return "no"
		case len(q.sets.outside) > 0, len(need) < 2 && t.cls[0].Module != q.sym.Module:
			return "open" // methods from a library, or type closer interface{ Close() error }: many types fit by chance
		}
		return "via " + t.cls[0].QualifiedName
	}
	m, outside := q.memberUp(t, q.sym.Name)
	switch {
	case m != nil && ownerKey(m) == q.owner:
		return "yes"
	case m != nil && lang == "go" && m.Metadata["interface"] == "true": // a struct embedding an interface
		return q.compare(typ{kind: tObj, qn: ownerKey(m), cls: q.class(ownerKey(m))})
	case t.cls[0].Kind == parser.KindInterface && lang == "javascript", slices.Contains(outside, "typing.Protocol"):
		return "open" // structural: the owner may satisfy it without saying so
	case m != nil:
		return "no"
	case len(outside) == 0, t.cls[0].Kind == parser.KindType, slices.ContainsFunc(outside, func(b string) bool { return shortName(b) == shortName(q.owner) }), slices.Contains(outside, `Illuminate\Support\Facades.Facade`):
		return "open" // nothing shows where the member comes from
	}
	return "no"
}

// loose are the interfaces of the Go and Python standard libraries that may
// well hold a workspace type.
var loose = set("typing.IO typing.TextIO typing.BinaryIO " +
	"io.Closer io.Reader io.Writer io.ReadCloser io.WriteCloser io.ReadWriter io.ReadWriteCloser io.Seeker io.ReadSeeker io.ReadSeekCloser io.ReaderAt io.WriterTo io.ReaderFrom io.StringWriter " +
	"io/fs.FS io/fs.File io/fs.FileInfo io/fs.DirEntry io/fs.ReadDirFS io/fs.StatFS net.Conn net.Listener net.Addr net/http.Handler net/http.ResponseWriter net/http.RoundTripper net/http.Flusher net/http.FileSystem net/http.File " +
	"fmt.Stringer sort.Interface container/heap.Interface context.Context log/slog.Handler flag.Value hash.Hash sync.Locker error " +
	"encoding.TextMarshaler encoding.TextUnmarshaler encoding/json.Marshaler encoding/json.Unmarshaler database/sql.Scanner database/sql/driver.Valuer database/sql/driver.Conn database/sql/driver.Stmt database/sql/driver.Rows database/sql/driver.Tx database/sql/driver.Driver reflect.Type testing.TB")

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// ---- symbols ----

func isType(s *parser.Symbol) bool {
	return s.Kind == parser.KindClass || s.Kind == parser.KindInterface || s.Kind == parser.KindType
}

// class lists the types whose classKey is key.
func (r *receivers) class(key string) []parser.Symbol {
	var out []parser.Symbol
	i := strings.LastIndex(key, ".")
	f := store.Filter{Name: key[i+1:], Kinds: []parser.Kind{parser.KindClass, parser.KindInterface, parser.KindType}}
	for _, s := range r.scroll("c:"+key, f) {
		if classKey(&s) == key {
			out = append(out, s)
		}
	}
	if len(out) == 0 { // more than candidateLimit types share the short name
		out = slices.DeleteFunc(slices.Clone(r.scroll("q:"+key, store.Filter{QualifiedName: key})), func(s parser.Symbol) bool { return !isType(&s) })
	}
	return out
}

// find lists the symbols a qualified name written in code of lang leads to,
// as the index resolves it.
func (r *receivers) find(lang, qn string) []parser.Symbol {
	if qn == "" {
		return nil
	}
	keep := func(ss []parser.Symbol) (out []parser.Symbol) {
		for _, s := range ss {
			if s.Language == lang && s.Kind != parser.KindChunk && s.Kind != parser.KindTemplate && s.Kind != parser.KindRoute {
				out = append(out, s)
			}
		}
		return mergeTwins(out, func(s *parser.Symbol) *parser.Symbol { return s })
	}
	out := keep(r.scroll("q:"+qn, store.Filter{QualifiedName: qn}))
	i := strings.LastIndex(qn, ".")
	if len(out) > 0 || i < 0 {
		return out
	}
	switch lang {
	case "javascript": // a class both named and default-exported
		for _, s := range keep(r.scroll("mn:"+qn, store.Filter{Module: qn[:i], Name: qn[i+1:]})) {
			if s.Owner == "" {
				out = append(out, s)
			}
		}
	case "python": // written relative to a source root such as src/, never to a directory inside a package
		for _, s := range keep(r.scroll("s:"+qn, store.Filter{Language: lang, QualifiedSuffix: qn})) {
			cut := strings.TrimSuffix(strings.TrimSuffix(s.QualifiedName, qn), ".")
			if _, err := os.Stat(filepath.Join(r.w.Root, filepath.FromSlash(strings.ReplaceAll(cut, ".", "/")), "__init__.py")); err != nil {
				out = append(out, s)
			}
		}
	}
	return out
}

// bases lists what class c extends, uses as a trait and implements.
func (r *receivers) bases(c *parser.Symbol) (out []typ) {
	for _, k := range []parser.RelationKind{parser.RelUsesType, parser.RelExtends, parser.RelImplements} {
		if k == parser.RelUsesType && c.Language != "php" { // only "use Trait;" lines, and only PHP's
			continue
		}
		for _, rel := range c.Relations {
			if rel.Kind != k {
				continue
			}
			t := typ{kind: tObj, qn: rel.TargetQualifiedName}
			if t.qn == "" {
				t.qn = rel.TargetName
			}
			for _, s := range r.find(c.Language, rel.TargetQualifiedName) {
				if isType(&s) {
					t.qn = classKey(&s)
					t.cls = append(t.cls, s)
				}
			}
			out = append(out, t)
		}
	}
	return out
}

// memberUp finds the declaration of method name that a call on t reaches:
// t's own, else the nearest base's. outside are the bases the index does not
// hold, any of which may have it too.
func (r *receivers) memberUp(t typ, name string) (m *parser.Symbol, outside []string) {
	seen := map[string]bool{}
	for level := []typ{t}; len(level) > 0 && len(seen) < maxScrollUp; {
		var next []typ
		for i, t := range level {
			if t.kind != tSuper || len(seen) > 0 {
				if len(t.cls) == 0 {
					outside = append(outside, t.qn)
				}
				for _, c := range t.cls {
					for _, s := range r.scroll("q:"+c.QualifiedName+"."+name, store.Filter{QualifiedName: c.QualifiedName + "." + name}) {
						if s.Kind == parser.KindMethod {
							return &s, outside
						}
					}
				}
			}
			if seen[t.qn] {
				continue
			}
			seen[t.qn] = true
			for j := range t.cls {
				next = append(next, r.bases(&level[i].cls[j])...)
			}
		}
		level = next
	}
	return nil, outside
}

func (r *receivers) member(t typ, name string) *parser.Symbol {
	m, _ := r.memberUp(t, name)
	return m
}

// ---- source ----

var (
	reObjectPair = regexp.MustCompile(`^(async\s+)?[\w$'"\[\]-]+\s*:`)
	rePyIndent   = regexp.MustCompile(`(?m)^([ \t]*)(async def|def|class)\b`)
)

// unit parses the text of s alone, in the frame its language needs, so a
// caller in a file of 10,000 lines costs its own lines.
func (r *receivers) unit(s *parser.Symbol) *unit {
	if u, ok := r.units[s.ID]; ok {
		return u
	}
	r.units[s.ID] = nil
	grammar, before, after, shift := s.Language, "", "", s.StartLine
	c, ext := s.Content, strings.ToLower(filepath.Ext(s.FilePath))
	member := s.Kind == parser.KindMethod || s.Kind == parser.KindVariable && s.Owner != ""
	switch s.Language {
	case "go":
		before = "package p; "
		word := map[parser.Kind]string{parser.KindVariable: "var", parser.KindConstant: "const", parser.KindClass: "type", parser.KindInterface: "type", parser.KindType: "type"}[s.Kind]
		switch {
		case s.Metadata["interface"] == "true":
			before, after = before+"type i interface { ", " }"
		case word != "" && !strings.HasPrefix(c, word): // one of a group
			before += word + " "
		}
	case "php":
		if ext != ".php" || strings.HasSuffix(strings.ToLower(s.FilePath), ".blade.php") {
			return nil
		}
		if before = "<?php "; member {
			before, after = "<?php class C { ", " }"
		}
	case "python":
		// the decorator lost the indent that the def below it kept
		if m := rePyIndent.FindStringSubmatch(c); strings.HasPrefix(c, "@") && m != nil && m[1] != "" {
			before, shift = "if 1:\n"+m[1], shift-1
		}
	case "javascript":
		if s.Kind == parser.KindTemplate {
			return nil
		}
		switch ext {
		case ".ts", ".vue":
			grammar = "typescript"
		case ".tsx":
			grammar = "tsx"
		}
		if member && reObjectPair.MatchString(c) {
			before, after = "x = { ", " }"
		} else if member {
			before, after = "class C { ", " }"
		}
	default:
		return nil
	}
	u := &unit{sym: s, src: []byte(before + c + "\n" + after), shift: shift}
	tree, lang, err := parser.ParseTree(grammar, u.src)
	if err != nil {
		return nil
	}
	u.root = copyNode(tree.RootNode(), lang)
	tree.Release()
	r.units[s.ID] = u
	return u
}

var reImports = map[string]*regexp.Regexp{
	"go":         regexp.MustCompile(`(?m)^package .*|^import\s*\((?s:.*?)^\)|^import .*`),
	"python":     regexp.MustCompile(`(?m)^[ \t]*(?:from[ \t]+[\w.]+[ \t]+import[ \t]*(?:\([^)]*\)|(?:[^\n\\]|\\\r?\n)*)|import[ \t]+[\w.][^\n]*)`),
	"javascript": regexp.MustCompile(`(?m)^import\b[^;'"]*['"][^'"\n]+['"]|^(?:const|let|var)\s+[^=;()]+=\s*require\(['"][^'"\n]+['"]\)`),
	"php":        regexp.MustCompile(`(?m)^[ \t]*(?:<\?php\s+)?(?:namespace|use)\s+[\w\\][^;{(]*(?:\{[^}]*\})?[^;{(]*;`),
}

// resolve gives the qualified name that name, as written in u, has through
// the imports of its file, "" when they do not explain it. The language's own
// analyzer does it: it reads the import lines and one use of the name.
func (r *receivers) resolve(u *unit, name string, call bool) string {
	s := u.sym
	lang := s.Language
	key := s.FilePath + "\x00" + s.Module + "\x00" + name
	var local []string
	if lang == "python" && strings.Contains(s.Content, "import ") { // imports inside the function
		for _, l := range reImports[lang].FindAllString(s.Content, -1) {
			local = append(local, strings.TrimSpace(l))
		}
		key += "\x00" + s.ID
	}
	if call {
		key += "()"
	}
	if qn, ok := r.names[key]; ok {
		return qn
	}
	head, ok := r.heads[s.FilePath]
	if !ok {
		text := strings.Join(r.file(s.FilePath), "\n")
		if i := strings.Index(text, "<?php"); lang == "php" && i >= 0 {
			text = text[i+5:]
		}
		head = reImports[lang].FindAllString(text, -1)
		r.heads[s.FilePath] = head
	}
	var b strings.Builder
	if lang == "php" {
		b.WriteString("<?php\n")
	}
	root := strings.TrimLeft(name, `\`)
	if i := strings.IndexAny(root, `.\`); i > 0 {
		root = root[:i]
	}
	explained := lang == "go" || lang == "php" // the package or namespace alone names it
	for _, l := range slices.Concat(head, local) {
		t := strings.TrimSpace(l)
		if lang == "php" && strings.HasPrefix(t, "use ") && strings.HasPrefix(l, " ") { // an indented use is a trait
			continue
		}
		if lang == "go" || strings.HasPrefix(t, "namespace") || strings.Contains(t, root) || lang == "python" && strings.Contains(t, "*") { // a short probe parses fast
			b.WriteString(t + "\n")
			explained = true
		}
	}
	if !explained {
		r.names[key] = ""
		return ""
	}
	const probe = "ragcodeProbe"
	switch {
	case lang == "go":
		b.WriteString("func " + probe + "() { var _ " + name + " }\n")
	case lang == "python":
		b.WriteString("def " + probe + "():\n    " + name + "()\n")
	case lang == "javascript":
		b.WriteString("function " + probe + "() { new " + name + "() }\n")
	case call:
		b.WriteString("function " + probe + "() { " + name + "(); }\n")
	default:
		b.WriteString("function " + probe + "(" + name + " $x) {}\n")
	}
	qn := ""
	syms, err := parser.Analyze(parser.File{Path: r.probePath(s), Root: r.w.Root, Source: []byte(b.String())})
	if err == nil {
		for _, p := range syms {
			if p.Name == probe && len(p.Relations) > 0 {
				qn = p.Relations[len(p.Relations)-1].TargetQualifiedName
			}
		}
	}
	r.names[key] = qn
	return qn
}

// refers lists the symbols name stands for in u: through its imports, else
// those of its own module.
func (r *receivers) refers(u *unit, name string, call bool) []parser.Symbol {
	ss := r.find(u.sym.Language, r.resolve(u, name, call))
	if len(ss) == 0 && u.sym.Language != "go" {
		ss = r.find(u.sym.Language, parser.Qualify(u.sym.Module, "", name))
	}
	return ss
}

// probePath is the path the probe is analyzed as: a .vue file has its script
// in a block, so the probe takes the module's name with a plain extension.
func (r *receivers) probePath(s *parser.Symbol) string {
	if s.Language == "javascript" {
		return strings.TrimSuffix(s.FilePath, filepath.Ext(s.FilePath)) + ".ts"
	}
	return s.FilePath
}

// ---- types ----

var (
	// any value at all, or a type the text alone does not name
	anyType = set("any unknown object mixed Any never callable Callable iterable void interface{} comparable " +
		"ReturnType InstanceType Parameters ConstructorParameters Pick Omit Extract Exclude Literal")
	scalars = set("string number boolean bool int float str bytes bytearray complex symbol bigint array " +
		"byte rune error int8 int16 int32 int64 uint uint8 uint16 uint32 uint64 uintptr float32 float64 complex64 complex128")
	// Wrapper<T> read as T: a call on it is a call on T
	through = set("Promise PromiseLike Awaitable Coroutine Optional Annotated Final ClassVar Readonly Required Partial NonNullable NotRequired Unpack Awaited")
	lists   = set("Array ReadonlyArray Set ReadonlySet Iterable Iterator IterableIterator AsyncIterable AsyncIterator Generator AsyncGenerator list List set frozenset FrozenSet Sequence MutableSequence Collection QuerySet deque Deque LazyCollection LengthAwarePaginator")
	maps_   = set("Map ReadonlyMap WeakMap Record dict Dict Mapping MutableMapping DefaultDict defaultdict OrderedDict")

	reTypeParam = regexp.MustCompile(`^(T[A-Z]?\w*|[A-Z][0-9]?)$`)
	reWord      = regexp.MustCompile(`^[A-Za-z_$\\][\w$.\\]*$`)
	reIndexed   = regexp.MustCompile(`^([\w$.]+)\[['"](\w+)['"]\]$`)
	reGoArray   = regexp.MustCompile(`^\[[^\]]*\]`)
)

// split cuts s at every sep outside brackets.
func split(s string, sep byte) (out []string) {
	depth, from := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '(' || c == '[' || c == '{' || c == '<':
			depth++
		case c == ')' || c == ']' || c == '}' || c == '>' && (i == 0 || s[i-1] != '=' && s[i-1] != '-'):
			depth--
		case c == sep && depth == 0:
			out = append(out, strings.TrimSpace(s[from:i]))
			from = i + 1
		}
	}
	return append(out, strings.TrimSpace(s[from:]))
}

// written reads a type as the code of u writes it; self is what self, static
// and this stand for. A union of several types is unknown.
func (r *receivers) written(u *unit, s string, self typ) typ {
	lang := u.sym.Language
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), ":"))
	s = strings.TrimSpace(strings.TrimPrefix(s, "readonly "))
	if lang == "python" {
		s = strings.Trim(s, `"'`)
	}
	s = strings.TrimLeft(s, "*&?")
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && !strings.Contains(s, "=>") {
		s = s[1 : len(s)-1]
	}
	if s == "" || anyType[s] || r.steps > maxTypeSteps {
		return typ{}
	}
	if lang == "go" {
		switch rest, isMap := strings.CutPrefix(s, "map["); {
		case isMap:
			depth, i := 1, 0
			for ; i < len(rest) && depth > 0; i++ {
				depth += strings.Count(rest[i:i+1], "[") - strings.Count(rest[i:i+1], "]")
			}
			return typ{kind: tMap, of: []typ{r.written(u, rest[i:], self)}}
		case s[0] == '[':
			return listOf(r.written(u, reGoArray.ReplaceAllString(s, ""), self))
		case strings.HasPrefix(s, "<-chan "), strings.HasPrefix(s, "chan "), strings.HasPrefix(s, "chan<- "):
			return listOf(r.written(u, s[strings.IndexByte(s, ' '):], self))
		}
	} else if parts := split(s, '|'); len(parts) > 1 {
		var ts []typ
		for _, p := range parts {
			switch p {
			case "null", "None", "undefined", "false", "":
			default:
				ts = append(ts, r.written(u, p, self))
			}
		}
		return join(ts...)
	}
	if t, ok := strings.CutSuffix(s, "[]"); ok && lang != "go" {
		return listOf(r.written(u, t, self))
	}
	if m := reIndexed.FindStringSubmatch(s); m != nil && lang == "javascript" { // App["cursor"]
		return r.memberType(r.written(u, m[1], self), m[2])
	}
	if i := strings.IndexAny(s, "<["); i > 0 && (s[len(s)-1] == '>' || s[len(s)-1] == ']') {
		base, args := s[:i], split(s[i+1:len(s)-1], ',')
		short := shortName(base)
		first, last := args[0], args[len(args)-1]
		switch {
		case lang == "go": // Stack[T] has Stack's methods; Pointer[T] from outside may give a T back
			t := r.written(u, base, self)
			if t.kind == tObj && len(t.cls) == 0 && slices.ContainsFunc(args, func(a string) bool { return !r.written(u, a, self).foreign() }) {
				return typ{}
			}
			return t
		case through[short]:
			if short == "Coroutine" {
				first = last
			}
			return r.written(u, first, self)
		case lists[short] && lang == "php", short == "array" && lang == "php", short == "iterable":
			return listOf(r.written(u, last, self))
		case lists[short]:
			return listOf(r.written(u, first, self))
		case maps_[short]:
			return typ{kind: tMap, of: []typ{r.written(u, last, self)}}
		case short == "type" || short == "Type" || short == "class-string":
			t := r.written(u, first, self)
			if t.kind != tObj {
				return typ{}
			}
			t.kind = tClass
			return t
		case short == "Union":
			return r.written(u, strings.Join(args, "|"), self)
		case (short == "tuple" || short == "Tuple") && last == "...":
			return listOf(r.written(u, first, self))
		case short == "tuple" || short == "Tuple":
			t := typ{kind: tTuple}
			for _, a := range args {
				t.of = append(t.of, r.written(u, a, self))
			}
			return t
		}
		s = base
	}
	switch s {
	case "Self", "static", "this", "$this":
		return self
	case "self":
		if lang == "php" {
			return r.selfOf(u, nil)
		}
	case "nil", "null", "None", "undefined":
		return typ{kind: tNil}
	}
	if !reWord.MatchString(s) || anyType[s] {
		return typ{}
	}
	return r.named(u, s)
}

// named is a value of the type called name in u.
func (r *receivers) named(u *unit, name string) typ {
	lang := u.sym.Language
	if scalars[name] {
		return typ{kind: tObj, qn: name}
	}
	if r.typeParam(u, name) {
		return typ{}
	}
	qn := r.resolve(u, name, false)
	ss := r.find(lang, qn)
	if qn == "" || len(ss) == 0 && lang == "python" && !strings.Contains(qn, ".") {
		if ss = r.find(lang, parser.Qualify(u.sym.Module, "", name)); len(ss) == 0 { // not of this file, not imported: a global
			if strings.Contains(name, ".") || reTypeParam.MatchString(name) || r.starImport(u) || len(r.scroll("n:"+lang+name, store.Filter{Language: lang, Name: name})) > 0 {
				return typ{}
			}
			return typ{kind: tObj, qn: name}
		}
	}
	if len(ss) == 0 {
		i := strings.LastIndex(qn, ".")
		if i > 0 && len(r.scroll("m:"+qn[:i], store.Filter{Language: lang, Module: qn[:i]})) == 0 && !strings.HasPrefix(qn, ".") && !r.inside(lang, qn[:i]) {
			return typ{kind: tObj, qn: qn, lib: lang == "go"}
		}
		return typ{} // of a workspace module that does not show it
	}
	var out typ
	for i := range ss {
		if !isType(&ss[i]) || out.qn != "" && classKey(&ss[i]) != out.qn {
			return typ{}
		}
		out.kind, out.qn, out.cls = tObj, classKey(&ss[i]), append(out.cls, ss[i])
	}
	if s := &ss[0]; s.Kind == parser.KindType { // type A = B
		if v, ok := r.alias(s); ok {
			return v
		}
	}
	return out
}

// inside reports a module that is a directory or file of the workspace the
// index has no symbols of.
func (r *receivers) inside(lang, module string) bool {
	if lang == "python" {
		module = strings.ReplaceAll(module, ".", "/")
	}
	if lang != "python" && lang != "javascript" || !strings.Contains(module, "/") && lang == "javascript" {
		return false
	}
	for _, p := range []string{module, path.Join("src", module)} {
		for _, ext := range []string{"", ".py", ".ts", ".tsx", ".js"} {
			if _, err := os.Stat(filepath.Join(r.w.Root, filepath.FromSlash(p)+ext)); err == nil {
				return true
			}
		}
	}
	return false
}

func (r *receivers) starImport(u *unit) bool {
	return u.sym.Language == "python" && slices.ContainsFunc(r.file(u.sym.FilePath), func(l string) bool {
		return strings.HasSuffix(strings.TrimSpace(l), "import *")
	})
}

// typeParam: name is a type parameter of u or of the class around it.
func (r *receivers) typeParam(u *unit, name string) bool {
	if u.param == nil {
		u.param = map[string]bool{}
		walk(u.root, func(n *node) bool {
			if t := u.typ(n); t == "type_parameter_declaration" || t == "type_parameter" && u.sym.Language == "javascript" {
				for _, c := range named(n) {
					u.param[u.text(c)] = true
				}
			}
			return true
		})
		if u.sym.Owner != "" && u.sym.Language == "javascript" {
			for _, c := range r.class(ownerKey(u.sym)) { // class Store<T extends Model = Model> extends Base<X>
				_, tail, _ := strings.Cut(c.Signature, c.Name)
				if strings.HasPrefix(tail, "<") {
					for _, p := range split(strings.Trim(tail, "<> "), ',') {
						if f := strings.Fields(p); len(f) > 0 {
							u.param[strings.Trim(f[0], "<>")] = true
						}
					}
				}
			}
		}
	}
	return u.param[name]
}

// alias follows type A = B to B; ok is false for a type of its own.
func (r *receivers) alias(s *parser.Symbol) (typ, bool) {
	u := r.unit(s)
	if u == nil || !r.enter(s) {
		return typ{}, true
	}
	defer r.leave(s)
	var value *node
	walk(u.root, func(n *node) bool {
		switch u.typ(n) {
		case "type_alias":
			value = u.field(n, "type")
		case "type_alias_declaration":
			value = u.field(n, "value")
		}
		return value == nil
	})
	switch u.typ(value) {
	case "", "object_type", "intersection_type": // its fields are read from the declaration
		return typ{}, false
	}
	return r.written(u, u.text(value), typ{}), true
}

func (r *receivers) enter(s *parser.Symbol) bool {
	if r.busy[s.ID] || r.steps > maxTypeSteps {
		return false
	}
	r.steps++
	r.busy[s.ID] = true
	return true
}

func (r *receivers) leave(s *parser.Symbol) { delete(r.busy, s.ID) }

// selfOf is the class around node n of u, the class u's symbol belongs to
// when n is nil or no class stands between them.
func (r *receivers) selfOf(u *unit, n *node) typ {
	key := ownerKey(u.sym)
	if isType(u.sym) {
		key = classKey(u.sym)
	} else if u.sym.Owner == "" {
		key = ""
	}
	depth := 0
	for ; n != nil; n = n.parent() {
		switch u.typ(n) {
		case "anonymous_class", "object":
			return typ{}
		case "class_definition", "class_declaration", "abstract_class_declaration", "class", "trait_declaration", "enum_declaration":
			depth++
		}
	}
	framed := u.sym.Owner != "" && !isType(u.sym) && u.sym.Language != "python" // class C { method }
	if framed || isType(u.sym) {
		depth--
	}
	if key == "" || depth > 0 { // a class inside a function is no symbol
		return typ{}
	}
	cls := r.class(key)
	if len(cls) == 0 {
		return typ{}
	}
	return typ{kind: tObj, qn: key, cls: cls}
}

// ---- declarations of members ----

// memberType is the type of t.name: a field, property or getter.
func (r *receivers) memberType(t typ, name string) typ {
	if t.kind == tSuper || len(t.cls) == 0 {
		if t.lib {
			return typ{kind: tObj, qn: t.qn + "." + name, lib: true}
		}
		return typ{}
	}
	seen := map[string]bool{}
	for level := []typ{t}; len(level) > 0 && len(seen) < maxScrollUp; {
		var next []typ
		for _, b := range level {
			if seen[b.qn] {
				continue
			}
			seen[b.qn] = true
			for i := range b.cls {
				if v, ok := r.declared(&b.cls[i], name, t); ok {
					return v
				}
				next = append(next, r.bases(&b.cls[i])...)
			}
		}
		level = next
	}
	if t.kind == tClass && t.cls[0].Language == "python" && name == "objects" { // the manager every Django model has
		return listOf(typ{kind: tObj, qn: t.qn, cls: t.cls})
	}
	return typ{}
}

// declared reads the type of member name from the body of class c; ok says
// that c declares it. self is the type the member is read on.
func (r *receivers) declared(c *parser.Symbol, name string, self typ) (out typ, ok bool) {
	u := r.unit(c)
	if u == nil || !strings.Contains(c.Content, name) && !strings.Contains(c.Doc, name) || !r.enter(c) {
		return typ{}, false
	}
	defer r.leave(c)
	var set []typ // the assignments in its methods, when nothing declares it
	depth := 0
	var visit func(n *node)
	visit = func(n *node) {
		if ok {
			return
		}
		is := func(f ...string) bool { return strings.TrimPrefix(u.text(u.field(n, f...)), "$") == name }
		value := func() typ {
			if v := u.field(n, "value"); v != nil {
				return r.eval(u, v)
			}
			return typ{}
		}
		typed := func(f string) bool {
			if t := u.field(n, f); t != nil {
				out, ok = r.written(u, u.text(t), self), true
			}
			return ok
		}
		switch u.typ(n) {
		case "field_declaration": // Go
			if n.parent() == nil || depth > 1 {
				return
			}
			for _, k := range n.kids {
				if k.name == "name" && u.text(k) == name {
					typed("type")
				}
			}
			if t := u.text(u.field(n, "type")); u.field(n, "name") == nil && strings.TrimLeft(t[strings.LastIndex(t, ".")+1:], "*") == name {
				typed("type")
			}
			return
		case "struct_type", "class_body", "declaration_list":
			depth++
			defer func() { depth-- }()
			if depth > 1 {
				return
			}
		case "public_field_definition", "field_definition", "property_signature":
			if is("name", "property") {
				if !typed("type") {
					out, ok = value(), true
				}
				return
			}
		case "required_parameter", "optional_parameter": // constructor(private app: App)
			if ch := named(n); len(ch) > 0 && is("pattern") && (u.typ(ch[0]) == "accessibility_modifier" || strings.HasPrefix(u.text(n), "readonly ")) {
				typed("type")
			}
			return
		case "property_declaration": // PHP
			for _, el := range named(n) {
				if u.typ(el) != "property_element" || strings.TrimPrefix(u.text(u.field(el, "name")), "$") != name {
					continue
				}
				if doc := r.docType(u, n.prev(), "var", "", self); doc.kind != tUnknown {
					out, ok = doc, true
				} else {
					ok = typed("type")
				}
			}
			return
		case "property_promotion_parameter":
			if is("name") {
				ok = typed("type")
			}
			return
		case "assignment": // Python: a class attribute, or self.x = ... in a method
			left := u.field(n, "left")
			if t := u.text(left); t == name && depth == 0 && u.typ(n.parent()) == "block" && u.typ(n.parent().parent()) == "class_definition" || t == "self."+name || t == "cls."+name {
				if !typed("type") {
					set = append(set, r.eval(u, u.field(n, "right")))
				}
			} else if u.typ(left) == "pattern_list" && slices.Contains(split(t, ','), "self."+name) { // self.a, self.b = ...
				set = append(set, typ{})
			}
		case "assignment_expression":
			if l := u.field(n, "left"); u.text(l) == "this."+name || u.text(l) == "$this->"+name {
				set = append(set, r.eval(u, u.field(n, "right")))
			}
		case "method_definition", "function_definition", "method_declaration":
			if is("name") && (strings.HasPrefix(strings.TrimPrefix(u.text(n), "static "), "get ") || u.typ(n.parent()) == "decorated_definition" && strings.Contains(u.text(n.parent().child(0)), "property")) {
				out, ok = r.returned(u, n, self), true
				return
			}
		case "class_definition", "class_declaration":
			if depth > 0 {
				return
			}
		}
		for _, ch := range named(n) {
			visit(ch)
		}
	}
	visit(u.root)
	if !ok && len(set) > 0 {
		out, ok = join(set...), true
	}
	if !ok && c.Language == "php" {
		if m := regexp.MustCompile(`@property(?:-read)?\s+(\S+)\s+\$` + regexp.QuoteMeta(name) + `\b`).FindStringSubmatch(c.Doc); m != nil {
			out, ok = r.written(u, m[1], self), true
		}
	}
	return out, ok
}

// docType reads "@tag T $name" of a PHP comment node.
func (r *receivers) docType(u *unit, n *node, tag, name string, self typ) typ {
	for ; n != nil && !n.named; n = n.prev() {
	}
	if u.typ(n) != "comment" {
		return typ{}
	}
	return r.docText(u, u.text(n), tag, name, self)
}

var reDocType = `\s+((?:[^\s<{]|<[^>]*(?:<[^>]*>)?[^>]*>)+)`

func (r *receivers) docText(u *unit, doc, tag, name string, self typ) typ {
	re := `@(?:phpstan-|psalm-)?` + tag + reDocType
	if name != "" {
		re += `\s+` + regexp.QuoteMeta(name) + `\b`
	}
	if m := regexp.MustCompile(re).FindStringSubmatch(doc); m != nil {
		return r.written(u, m[1], self)
	}
	return typ{}
}

// returned is what the function node fn of u gives back: its declared type,
// else the type every return statement agrees on.
func (r *receivers) returned(u *unit, fn *node, self typ) typ {
	if t := u.field(fn, "result", "return_type"); t != nil {
		if u.typ(t) == "parameter_list" { // (fsys *System, err error)
			out := typ{kind: tTuple}
			for _, p := range named(t) {
				names := 0
				for _, k := range p.kids {
					if k.name == "name" {
						names++
					}
				}
				for range max(1, names) {
					out.of = append(out.of, r.written(u, u.text(u.field(p, "type")), self))
				}
			}
			if len(out.of) == 1 {
				return out.of[0]
			}
			return out
		}
		v := r.written(u, u.text(t), self)
		if u.sym.Language == "php" && len(v.cls) == 0 { // : Collection, with @return Collection<int, Book>
			if d := r.docText(u, u.sym.Doc, "return", "", self); d.kind != tUnknown {
				return d
			}
		}
		return v
	}
	if u.sym.Language == "go" {
		return typ{}
	}
	if d := r.docText(u, u.sym.Doc, "return", "", self); u.sym.Language == "php" && d.kind != tUnknown {
		return d
	}
	body := u.field(fn, "body")
	if u.typ(fn) == "arrow_function" && u.typ(body) != "statement_block" {
		return r.eval(u, body)
	}
	var ts []typ
	walk(body, func(n *node) bool {
		switch u.typ(n) {
		case "function_definition", "function_declaration", "function_expression", "arrow_function", "anonymous_function", "lambda", "class_definition", "class_declaration", "anonymous_class", "method_definition":
			return false
		case "yield", "yield_expression":
			ts = append(ts, typ{})
		case "return_statement":
			if ch := named(n); len(ch) == 1 {
				if t := r.eval(u, ch[0]); t.kind == tObj && (u.text(ch[0]) == "self" || u.text(ch[0]) == "this" || u.text(ch[0]) == "$this") {
					ts = append(ts, self)
				} else {
					ts = append(ts, t)
				}
			}
		}
		return true
	})
	return join(ts...)
}

// result is what calling the function or method s gives.
func (r *receivers) result(s *parser.Symbol, self typ) (out typ) {
	u := r.unit(s)
	if u == nil || !r.enter(s) {
		return typ{}
	}
	defer r.leave(s)
	if self.kind == tClass || self.kind == tSuper {
		self.kind = tObj
	}
	var fn *node
	walk(u.root, func(n *node) bool {
		switch u.typ(n) {
		case "function_declaration", "method_declaration", "method_elem", "function_definition", "method_definition", "abstract_method_signature", "function_signature", "arrow_function", "function_expression", "generator_function_declaration":
			if fn == nil {
				fn = n
			}
		}
		return fn == nil
	})
	if fn == nil {
		return typ{}
	}
	return r.returned(u, fn, self)
}
