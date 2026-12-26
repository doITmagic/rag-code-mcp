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
	"unicode"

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
	maxPending   = 3000    // unresolved relations looked at per symbol
	maxNamed     = 12000   // of those read to choose them from, code before tests
	maxOpenCode  = 100     // of those left open, how many an answer lists: an agent looks up what is left out
	maxOpen      = 20      // calls in tests are listed only within the first so many
	maxTypeSteps = 24      // declarations followed for one receiver
	maxHeld      = 1 << 20 // source bytes whose trees are kept: a tree takes about 100 times its source
)

// pending is a relation that names the asked symbol and links to nothing.
type pending struct {
	caller parser.Symbol
	rel    parser.Relation
	nth    int    // position among the caller's calls of this name on this line
	via    string // a call through this interface, as Usage.Via
	on     string // a call on this class, as Usage.On
	linked bool   // the index tied it to the asked symbol by its name alone
	at     int    // linked: index of rel in caller.Relations
	typ    string // the class of the receiver, "" when it is not known or the asked one
	above  bool   // typ is a class or interface above the asked one
	likely bool   // the receiver is named like the asked symbol's class: order.save()
}

// nths gives for each relation of s its place among the calls of name on its line.
func nths(s *parser.Symbol, name string) []int {
	bare := ""
	if s.Language == "go" { // never on a receiver, and the parser leaves out those of a builtin or a local
		bare = parser.Qualify(s.Module, "", name)
	}
	line, out := map[int]int{}, make([]int, len(s.Relations))
	for i, rel := range s.Relations {
		if rel.TargetName != name {
			continue
		}
		out[i] = line[rel.Line]
		if rel.Kind == parser.RelCall && !rel.Value && (bare == "" || rel.TargetQualifiedName != bare) {
			line[rel.Line]++
		}
	}
	return out
}

// nameLinks lists the calls the index tied to the method sym because no other
// symbol has its name: classify says which of them are on its type.
func nameLinks(sym *parser.Symbol, callers []parser.Symbol) (out []pending) {
	if sym.Owner == "" {
		return nil
	}
	for _, c := range callers {
		var nth []int
		for i, rel := range c.Relations {
			if rel.TargetID != sym.ID || rel.TargetName != sym.Name || rel.Kind != parser.RelCall || c.Language != sym.Language || exactRel(rel, sym.QualifiedName) {
				continue
			}
			if nth == nil {
				nth = nths(&c, sym.Name)
			}
			out = append(out, pending{caller: c, rel: rel, nth: nth[i], linked: true, at: i})
		}
	}
	return out
}

// linkKey is one relation of a symbol.
type linkKey struct {
	caller string
	at     int
}

// verdicts is what classify found for the calls of nameLinks: those on another
// type, and the others by their relation.
type verdicts struct {
	yes   map[linkKey]string // the via of a confirmed call, "" for a direct one
	wrong map[linkKey]bool
	typ   map[linkKey]string // pending.typ of the others
}

// check runs classify on the calls the index tied by name and on ps, and
// gives the callers of sym without those that only call another type's method.
func (r *receivers) check(sym *parser.Symbol, callers []parser.Symbol, ps []pending) (kept []parser.Symbol, v verdicts, yes, open []pending) {
	links := nameLinks(sym, callers)
	y, o := r.classify(sym, append(slices.Clone(ps), links...))
	v = verdicts{yes: map[linkKey]string{}, wrong: map[linkKey]bool{}, typ: map[linkKey]string{}}
	for _, p := range links {
		v.wrong[linkKey{p.caller.ID, p.at}] = true
	}
	for _, p := range y {
		if k := (linkKey{p.caller.ID, p.at}); p.linked {
			delete(v.wrong, k)
			v.yes[k], v.typ[k] = p.via, p.typ
		} else {
			yes = append(yes, p)
		}
	}
	for _, p := range o {
		if p.linked {
			k := linkKey{p.caller.ID, p.at}
			delete(v.wrong, k)
			v.typ[k] = p.typ
		} else {
			open = append(open, p)
		}
	}
	bound := targets(sym)
	for _, c := range callers {
		wrong, other := false, false
		for i, rel := range c.Relations {
			if v.wrong[linkKey{c.ID, i}] {
				wrong = true
			} else if bound(rel) {
				other = true
			}
		}
		if other || !wrong {
			kept = append(kept, c)
		}
	}
	return kept, v, yes, open
}

type kind byte

const (
	tUnknown kind = iota
	tNil          // nil, null, None: says nothing about the type
	tObj          // a value of the type qn
	tClass        // the type itself: Foo.create(), Foo::make()
	tSuper        // super(), parent: the bases of qn
	tList         // slice, array, query set, Laravel collection: of[0] is the element
	tMap          // of[0] is the value; for Go of[1] is the key, what a range with one variable gives
	tTuple        // several results
)

// typ is what is known about an expression.
type typ struct {
	kind kind
	qn   string          // classKey for a type of the workspace, else its qualified name
	cls  []parser.Symbol // its symbols, none for a type from outside the index
	lib  bool            // a Go library's: its types are static, so its fields and results are foreign too
	ptr  bool            // Go: written as a pointer, so it is no interface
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

	// Worked out once however many calls the symbol holds.
	memo  map[*node]typ
	sites map[string]map[int][]site // called name -> file line -> its calls
	tests map[string][]test         // expression -> the types the code asks it for
	decls map[*node][]*node         // block -> its statements that declare something
	binds map[binding]bound
	sets  []*node            // assignments, and loops over a variable declared before
	store map[string][]*node // the assignments to a member, by its text: box.item = x
}

type site struct{ recv, name *node } // recv is nil for a bare call

type binding struct {
	scope *node
	name  string
}

type bound struct {
	t  typ
	ok bool
}

// test is a check of an expression's type, by type names or by a function
// "(x): x is T".
type test struct {
	from  uint32
	types []string
	fn    string
}

// once works out a binding; one that depends on itself is unknown.
func (u *unit) once(scope *node, name string, fn func() (typ, bool)) (typ, bool) {
	k := binding{scope, name}
	v, ok := u.binds[k]
	if !ok {
		u.binds[k] = bound{ok: true}
		v.t, v.ok = fn()
		u.binds[k] = v
	}
	return v.t, v.ok
}

// static: a variable keeps the type it is declared with.
func (u *unit) static() bool {
	ext := strings.ToLower(filepath.Ext(u.sym.FilePath))
	return u.sym.Language == "go" || ext == ".ts" || ext == ".tsx"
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
	units   map[string]*unit
	held    int              // source bytes of units
	fields  map[string]bound // class, member and self -> declared
	scrolls map[string][]parser.Symbol
	names   map[string]string
	heads   map[string][]string // the import lines of a file
	busy    map[string]bool     // symbols whose type is being worked out: recursion ends as unknown
	steps   int
	over    map[string]string // class of a method overriding the asked one -> its shown name; filled by findUsages
	others  []string          // the methods of the name on the classes a call was left out for, for the text check
}

func newReceivers(ctx context.Context, w *engine.Workspace) *receivers {
	return &receivers{ctx: ctx, w: w, units: map[string]*unit{}, fields: map[string]bound{}, scrolls: map[string][]parser.Symbol{}, names: map[string]string{}, heads: map[string][]string{}, busy: map[string]bool{}, over: map[string]string{}}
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
			for _, h := range live(w, hits) {
				nth := nths(&h.Symbol, sym.Name)
				for i, rel := range h.Symbol.Relations {
					if rel.TargetName != sym.Name {
						continue
					}
					qn := rel.TargetQualifiedName
					// A name no symbol has is left without a resolution; only a method of a library has it.
					free := rel.Resolution == parser.ResolutionAmbiguous || rel.Resolution == "" && sym.Metadata[inheritedMark] != ""
					if !free || qn == sym.QualifiedName || lang == "html" && qn != "window."+sym.Name {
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
						out = append(out, pending{caller: h.Symbol, rel: rel, nth: nth[i]})
					}
				}
			}
			if len(hits) < store.MaxScroll {
				break
			}
			if len(out) >= maxNamed {
				cut = true
				break
			}
			f.AfterID = hits[len(hits)-1].Symbol.ID
		}
	}
	if len(out) > maxPending {
		slices.SortStableFunc(out, func(a, b pending) int { return testsLast(a.caller.FilePath, b.caller.FilePath) })
		out, cut = out[:maxPending], true
	}
	return out, cut, nil
}

// question is one asked symbol: which types a call of it can be made on.
type question struct {
	*receivers
	sym    *parser.Symbol
	owner  string          // classKey of its class, "" for a function
	up     map[string]bool // what the owner and the classes inheriting the member extend and implement
	above  map[string]bool // of these, what the owner does
	ifaces map[string]bool // classKeys of the interfaces it is called through (viaInterfaces)
	seen   map[string]string
	sets   *goSets
	heirs  []string // Go: the owner and the types embedding it
	plain  string   // plainName of the owner, "" when another class of that name has the method too
}

// classify splits the unresolved relations of sym: calls whose receiver has the
// asked type, and those whose receiver stays unknown. Calls on another type
// are in neither.
func (r *receivers) classify(sym *parser.Symbol, ps []pending) (yes, open []pending) {
	if len(ps) == 0 {
		return nil, nil
	}
	q := &question{receivers: r, sym: sym, up: map[string]bool{}, above: map[string]bool{}, ifaces: map[string]bool{}, seen: map[string]string{}}
	switch sym.Language {
	case "go", "python", "javascript", "php":
	default:
		return nil, ps
	}
	if sym.Owner != "" {
		q.owner = ownerKey(sym)
		q.supertypes()
		q.plain = plainName(shortName(sym.Owner))
		for _, m := range r.scroll("named "+sym.Language+" "+sym.Name, store.Filter{Language: sym.Language, Name: sym.Name}) {
			if m.Owner != "" && ownerKey(&m) != q.owner && plainName(shortName(m.Owner)) == q.plain {
				q.plain = ""
				break
			}
		}
	}
	slices.SortStableFunc(ps, func(a, b pending) int { // the methods of a class together: they ask for the same fields
		return cmp.Or(cmp.Compare(a.caller.FilePath, b.caller.FilePath), cmp.Compare(a.caller.StartLine, b.caller.StartLine), cmp.Compare(a.caller.ID, b.caller.ID))
	})
	for i, p := range ps {
		if r.ctx.Err() != nil {
			return nil, nil // the caller reports it
		}
		switch v := q.answer(&p); v {
		case "yes":
			yes = append(yes, p)
		case "open":
			open = append(open, p)
		}
		if id := p.caller.ID; i+1 == len(ps) || ps[i+1].caller.ID != id { // its tree is not needed any more
			if u := r.units[id]; u != nil {
				r.held -= len(u.src)
			}
			delete(r.units, id)
		}
	}
	return yes, open
}

// plainName is a name without case and underscores: Order, order and _order are one.
func plainName(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }

// nearest lists up to maxOpenCode of the calls left open, those in tests only
// within the first maxOpen: the likely ones, those in files that name the
// owner's type, then its package, each with tests last.
func (r *receivers) nearest(sym *parser.Symbol, open []pending) []OpenCall {
	owner, pkg := shortName(sym.Owner), shortName(sym.Module)
	rank := map[string]int{}
	for _, p := range open {
		f := p.caller.FilePath
		if _, ok := rank[f]; ok {
			continue
		}
		lines := readLines(r.w.Root, f)
		names := func(w string) bool {
			return w != "" && slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, w) })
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
		if a.likely != b.likely {
			if a.likely {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(rank[a.caller.FilePath], rank[b.caller.FilePath]), cmp.Compare(a.caller.FilePath, b.caller.FilePath), cmp.Compare(a.rel.Line, b.rel.Line))
	})
	var out []OpenCall
	for _, p := range open {
		if len(out) >= maxOpenCode {
			break
		}
		if len(out) >= maxOpen && isTestFile(p.caller.FilePath) {
			continue
		}
		out = append(out, OpenCall{p.caller.QualifiedName, p.caller.FilePath, p.rel.Line, lineText(readLines(r.w.Root, p.caller.FilePath), p.rel.Line), p.likely, plainRef(&p.caller), p.typ})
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
	q.climb(q.class(q.owner), q.above)
	q.climb(todo, q.up)
}

// climb adds to up what the classes todo extend and implement, directly and through others.
func (q *question) climb(todo []parser.Symbol, up map[string]bool) {
	for len(todo) > 0 && len(up) < maxScrollUp {
		c := todo[0]
		todo = todo[1:]
		for _, b := range q.bases(&c) {
			if b.qn != "" && b.qn != q.owner && !up[b.qn] {
				up[b.qn] = true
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
			return q.careful(typ{kind: tObj, qn: classKey(&cls[0]), cls: cls}, p)
		}
		return "open"
	}
	u := q.unit(&p.caller)
	if u == nil {
		return "open"
	}
	calls := u.calls(q.sym.Name)[p.rel.Line]
	if len(calls) == 0 {
		return "open"
	}
	if p.nth >= len(calls) {
		p.nth = 0
		if len(calls) > 1 {
			return "open"
		}
	}
	recv := calls[p.nth].recv
	if recv == nil {
		if q.owner == "" {
			return "open"
		}
		if _, local := q.lookup(u, q.sym.Name, calls[p.nth].name); local || q.unpacked(u, q.sym.Name) {
			return "open" // const { set } = cursor; set()
		}
		return "no" // a method is not called without a receiver
	}
	name := strings.TrimRight(u.text(recv), "()")
	name = name[strings.LastIndexFunc(name, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) })+1:]
	p.likely = q.plain != "" && plainName(name) == q.plain
	q.steps = 0
	t := q.eval(u, recv)
	if t.qn != "" && t.qn != q.owner && (t.kind == tObj || t.kind == tClass) {
		p.typ, p.above = classRef(t.qn), q.up[t.qn]
	}
	v = q.careful(t, p)
	if v == "yes" {
		on := p.on
		for _, t := range q.guards(u, recv) {
			if q.steps = 0; q.verdict(t, p) != "yes" || p.on != on {
				return "open" // checked to be some other type before the call
			}
		}
	}
	return v
}

// careful is verdict, but a call the index tied to the asked method, the only
// one of that name in the project, stays open on a library's type or on one
// with a library's above it: that may be an interface the asked type implements.
func (q *question) careful(t typ, p *pending) string {
	v := q.verdict(t, p)
	if v != "no" || !p.linked || t.ptr || t.kind != tObj && t.kind != tClass && t.kind != tSuper {
		return v
	}
	if m, outside := q.memberUp(t, q.sym.Name); m == nil && len(outside) > 0 {
		return "open"
	}
	return v
}

// calls are the calls of name in u by file line, for Go those on a receiver.
func (u *unit) calls(name string) map[int][]site {
	if u.sites[name] == nil {
		at := map[int][]site{}
		walk(u.root, func(n *node) bool {
			if recv, id, ok := u.call(n); ok && u.text(id) == name && (recv != nil || u.sym.Language != "go") {
				at[id.row+u.shift] = append(at[id.row+u.shift], site{recv, id})
			}
			return true
		})
		u.sites[name] = at
	}
	return u.sites[name]
}

// unpacked: the JavaScript file takes name out of an object outside of u, as
// in const { set } = cursor. The index has no symbol for such a name.
func (r *receivers) unpacked(u *unit, name string) bool {
	if u.sym.Language != "javascript" {
		return false
	}
	key := "{}\x00" + u.sym.FilePath + "\x00" + name
	if _, ok := r.names[key]; !ok {
		re := regexp.MustCompile(`\b(?:const|let|var)\s*\{[^}]*\b` + regexp.QuoteMeta(name) + `\b`)
		r.names[key] = re.FindString(strings.Join(readLines(r.w.Root, u.sym.FilePath), "\n"))
	}
	return r.names[key] != ""
}

var (
	reGuard     = regexp.MustCompile(`^\$?is[A-Z]`)
	rePredicate = regexp.MustCompile(`\bis\s+([\w$.]+)`)
	comprehend  = set("list_comprehension generator_expression set_comprehension dictionary_comprehension")
)

// guards are the types the code above n asks n for: isinstance(n, T),
// type(n) is T, case T(), n instanceof T, n.constructor === T, and a
// TypeScript function that returns "x is T".
func (r *receivers) guards(u *unit, n *node) (out []typ) {
	end := n.from
	for p := n.parent(); p != nil; p = p.parent() {
		if comprehend[p.kind] { // its condition follows the value
			end = p.to
		}
	}
	if u.tests == nil {
		u.findTests()
	}
	seen := map[string]bool{}
	for _, g := range u.tests[u.text(n)] {
		if g.from >= end {
			break
		}
		for _, t := range g.types {
			if !seen[t] {
				seen[t] = true
				out = append(out, r.written(u, t, typ{}))
			}
		}
		if g.fn != "" && !seen[g.fn+"()"] {
			seen[g.fn+"()"] = true
			out = append(out, r.asserts(u, g.fn)...)
		}
	}
	return out
}

func (u *unit) findTests() {
	u.tests = map[string][]test{}
	add := func(g *node, x string, types ...*node) {
		t := test{from: g.from}
		for _, n := range types {
			if u.typ(n) == "tuple" {
				for _, k := range named(n) {
					t.types = append(t.types, u.text(k))
				}
			} else {
				t.types = append(t.types, strings.TrimSuffix(u.text(n), "::class"))
			}
		}
		u.tests[x] = append(u.tests[x], t)
	}
	walk(u.root, func(g *node) bool {
		switch g.kind {
		case "binary_expression", "comparison_operator":
			ch := named(g)
			if len(ch) != 2 {
				break
			}
			x := u.text(ch[0])
			if strings.TrimSpace(string(u.src[ch[0].to:ch[1].from])) == "instanceof" {
				add(g, x, ch[1])
			}
			for _, suffix := range []string{".constructor", ".__class__", "::class"} {
				if x, ok := strings.CutSuffix(x, suffix); ok {
					add(g, x, ch[1])
				}
			}
			if _, name, ok := u.call(ch[0]); ok && len(u.args(ch[0])) == 1 && (u.text(name) == "type" || u.text(name) == "get_class") {
				add(g, u.text(u.args(ch[0])[0]), ch[1])
			}
		case "match_statement":
			walk(u.field(g, "body"), func(c *node) bool {
				if c.kind == "class_pattern" {
					add(c, u.text(u.field(g, "subject")), c.child(0))
				}
				return c.kind != "match_statement"
			})
		case "call", "call_expression", "function_call_expression":
			_, name, ok := u.call(g)
			args := u.args(g)
			if !ok || len(args) == 0 {
				break
			}
			switch f := u.text(name); {
			case len(args) > 1 && (f == "isinstance" || f == "is_a" || f == "is_subclass_of"):
				add(g, u.text(args[0]), args[1])
			case u.sym.Language == "javascript" && reGuard.MatchString(f):
				x := u.text(args[0])
				u.tests[x] = append(u.tests[x], test{from: g.from, fn: u.text(u.field(g, "function"))})
			}
		}
		return true
	})
}

// asserts lists the types T of a TypeScript function "(x): x is T".
func (r *receivers) asserts(u *unit, fn string) (out []typ) {
	for _, s := range r.refers(u, fn, true) {
		if m := rePredicate.FindStringSubmatch(s.Signature[strings.LastIndex(s.Signature, ")")+1:]); m != nil {
			if d := r.unit(&s); d != nil {
				out = append(out, r.written(d, m[1], typ{}))
			}
		}
	}
	return out
}

// narrows: list.filter(fn) keeps the elements of some type only.
func (r *receivers) narrows(u *unit, fn *node) (yes bool) {
	if u.typ(fn) == "identifier" || u.typ(fn) == "member_expression" {
		return len(r.asserts(u, u.text(fn))) > 0
	}
	walk(fn, func(n *node) bool {
		switch n.kind {
		case "type_predicate_annotation":
			yes = true
		case "call_expression":
			f := u.text(u.field(n, "function"))
			yes = yes || reGuard.MatchString(shortName(f)) && len(r.asserts(u, f)) > 0
		}
		return !yes
	})
	return yes || strings.Contains(u.text(fn), "instanceof") || strings.Contains(u.text(fn), ".constructor")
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
		if v == "no" && t.qn != "" {
			q.others = append(q.others, shortName(classRef(t.qn))+"."+q.sym.Name)
		}
	}
	if via, ok := strings.CutPrefix(v, "via "); ok {
		p.via = via
		return "yes"
	}
	if on, ok := strings.CutPrefix(v, "on "); ok {
		p.on = on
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
		case lang != "go" && len(t.cls) > 0 && t.cls[0].Kind == parser.KindClass && slices.Contains(q.heirs, t.cls[0].QualifiedName):
			return "yes" // has the member unchanged, also when it has subclasses itself and so is in up
		case q.ifaces[t.qn] && lang != "go", q.up[t.qn] && len(t.cls) > 0 && t.cls[0].Kind == parser.KindInterface && lang != "go":
			return "via " + t.cls[0].QualifiedName
		case q.up[t.qn] && lang != "go" && len(t.cls) > 0:
			switch m, outside := q.memberUp(t, q.sym.Name); {
			case m == nil && len(outside) == 0: // a hook: no class from t up declares it, the call runs a subclass's
				return "via " + t.cls[0].QualifiedName
			case m != nil && q.above[t.qn]:
				return "via " + ownerQN(m)
			}
			return "open"
		case q.up[t.qn], len(t.cls) == 0 && loose[t.qn]:
			return "open" // a base class or io.Closer: the object may be the asked one
		}
	}
	if len(t.cls) == 0 {
		if lang != "go" && shortName(t.qn) == shortName(q.owner) {
			return "open" // maybe the same class, imported by a path the index does not follow (a package outside of the workspace globs)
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
	case m != nil && q.over[ownerKey(m)] != "":
		return "on " + q.over[ownerKey(m)]
	case m != nil && lang == "go" && m.Metadata["interface"] == "true": // a struct embedding an interface
		return q.compare(typ{kind: tObj, qn: ownerKey(m), cls: q.class(ownerKey(m))})
	case t.cls[0].Kind == parser.KindInterface && lang == "javascript", slices.ContainsFunc(outside, protocol), m != nil && lang == "python" && q.structural(ownerKey(m)):
		return "open" // structural: the owner may satisfy it without saying so
	case m != nil:
		return "no"
	case len(outside) == 0, t.cls[0].Kind == parser.KindType, slices.ContainsFunc(outside, func(b string) bool { return shortName(b) == shortName(q.owner) }), slices.Contains(outside, `Illuminate\Support\Facades.Facade`):
		return "open" // nothing shows where the member comes from
	}
	return "no"
}

func protocol(qn string) bool { return qn == "typing.Protocol" || qn == "typing_extensions.Protocol" }

// structural: the Python class key is a Protocol itself.
func (r *receivers) structural(key string) bool {
	return slices.ContainsFunc(r.class(key), func(c parser.Symbol) bool {
		return slices.ContainsFunc(r.bases(&c), func(b typ) bool { return protocol(b.qn) })
	})
}

// loose are the interfaces of the Go and Python standard libraries that may
// well hold a workspace type.
var loose = set("typing.IO typing.TextIO typing.BinaryIO " +
	"io.Closer io.Reader io.Writer io.ReadCloser io.WriteCloser io.ReadWriter io.ReadWriteCloser io.Seeker io.ReadSeeker io.ReadSeekCloser io.ReaderAt io.WriterTo io.ReaderFrom io.StringWriter " +
	"io/fs.FS io/fs.File io/fs.FileInfo io/fs.DirEntry io/fs.ReadDirFS io/fs.StatFS net.Conn net.PacketConn net.Listener net.Addr net/http.Handler net/http.ResponseWriter net/http.RoundTripper net/http.Flusher net/http.FileSystem net/http.File " +
	"fmt.Stringer sort.Interface container/heap.Interface context.Context log/slog.Handler flag.Value hash.Hash sync.Locker error " +
	"encoding.TextMarshaler encoding.TextUnmarshaler encoding/json.Marshaler encoding/json.Unmarshaler encoding/json/v2.Marshaler encoding/json/v2.Unmarshaler database/sql.Scanner database/sql/driver.Valuer database/sql/driver.Conn database/sql/driver.Stmt database/sql/driver.Rows database/sql/driver.Tx database/sql/driver.Driver reflect.Type testing.TB")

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
	if qn == "" || qn == twice {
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
					if c.Language == "go" {
						if _, ok := r.declared(&c, name, t); ok { // a field hides the methods of what the struct embeds
							return nil, nil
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
	u := &unit{sym: s, src: []byte(before + c + "\n" + after), shift: shift, memo: map[*node]typ{}, sites: map[string]map[int][]site{}, decls: map[*node][]*node{}, binds: map[binding]bound{}}
	if grammar == "go" {
		u.root = goNodes(u.src)
	} else if tree, lang, err := parser.ParseTree(grammar, u.src); err == nil {
		u.root = copyNode(tree.RootNode(), lang)
		parser.ReleaseTree(tree)
	}
	if u.root == nil {
		return nil
	}
	if r.held += len(u.src); r.held > maxHeld { // parsing again is cheaper than hundreds of megabytes
		clear(r.units)
		r.held = len(u.src)
	}
	r.units[s.ID] = u
	return u
}

var reImports = map[string]*regexp.Regexp{
	"go":         regexp.MustCompile(`(?m)^package .*|^import\s*\((?s:.*?)^\)|^import .*`),
	"python":     regexp.MustCompile(`(?m)^[ \t]*(?:from[ \t]+[\w.]+[ \t]+import[ \t]*(?:\([^)]*\)|(?:[^\n\\]|\\\r?\n)*)|import[ \t]+[\w.][^\n]*)`),
	"javascript": regexp.MustCompile(`(?m)^import\b[^;'"]*['"][^'"\n]+['"]|^(?:const|let|var)\s+[^=;()]+=\s*require\(['"][^'"\n]+['"]\)`),
	"php":        regexp.MustCompile(`(?m)^[ \t]*(?:<\?php\s+)?(?:namespace|use)\s+[\w\\][^;{(]*(?:\{[^}]*\})?[^;{(]*;`),
}

// twice is what resolve gives for a name that different imports bind.
const twice = "?"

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
		text := strings.Join(readLines(r.w.Root, s.FilePath), "\n")
		if i := strings.Index(text, "<?php"); lang == "php" && i >= 0 {
			text = text[i+5:]
		}
		for _, at := range reImports[lang].FindAllStringIndex(text, -1) {
			if lang != "python" || !insideDef(text[:at[0]], text[at[0]:at[1]]) {
				head = append(head, text[at[0]:at[1]])
			}
		}
		r.heads[s.FilePath] = head
	}
	root := strings.TrimLeft(name, `\`)
	if i := strings.IndexAny(root, `.\`); i > 0 {
		root = root[:i]
	}
	explained := lang == "go" || lang == "php" // the package or namespace alone names it
	var lines, binders []string
	for _, l := range slices.Concat(head, local) {
		t := strings.TrimSpace(l)
		if lang == "php" && strings.HasPrefix(t, "use ") && strings.HasPrefix(l, " ") { // an indented use is a trait
			continue
		}
		if lang == "go" || strings.HasPrefix(t, "namespace") || strings.Contains(t, root) || lang == "python" && strings.Contains(t, "*") { // a short probe parses fast
			explained = true
			if lines = append(lines, t); lang == "python" && strings.Contains(t, root) && !slices.Contains(binders, t) {
				binders = append(binders, t)
			}
		}
	}
	qn := ""
	if explained {
		qn = r.probe(s, lines, name, call)
	}
	if lang == "python" && qn != "" {
		// Both branches of a try, an import inside this function, a class of
		// the file with an imported name: which one counts is not known.
		for i := 0; i < len(binders) && len(binders) > 1 && qn != twice; i++ {
			if q := r.probe(s, binders[i:i+1], name, call); q != "" && q != qn {
				qn = twice
			}
		}
		own := parser.Qualify(s.Module, "", name)
		if own != qn && len(r.scroll("q:"+own, store.Filter{QualifiedName: own})) > 0 {
			qn = twice
		}
	}
	r.names[key] = qn
	return qn
}

// insideDef: line, which follows the Python text above, is in the body of a
// function or class.
func insideDef(above, line string) bool {
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }
	for depth := indent(line); depth > 0 && above != ""; {
		i := strings.LastIndexByte(strings.TrimSuffix(above, "\n"), '\n') + 1
		l := above[i:]
		above = above[:i]
		if t := strings.TrimSpace(l); t == "" || t[0] == '#' || t[0] == ')' || indent(l) >= depth { // ")" ends a parameter list
			continue
		} else if depth = indent(l); strings.HasPrefix(t, "def ") || strings.HasPrefix(t, "async def ") || strings.HasPrefix(t, "class ") {
			return true
		}
	}
	return false
}

// probe asks the analyzer of s's language what name stands for after the
// import lines.
func (r *receivers) probe(s *parser.Symbol, lines []string, name string, call bool) string {
	const fn = "ragcodeProbe"
	src := strings.Join(lines, "\n") + "\n"
	switch {
	case s.Language == "go":
		src += "func " + fn + "() { var _ " + name + " }\n"
	case s.Language == "python":
		src += "def " + fn + "():\n    " + name + "()\n"
	case s.Language == "javascript":
		src += "function " + fn + "() { new " + name + "() }\n"
	case call:
		src = "<?php\n" + src + "function " + fn + "() { " + name + "(); }\n"
	default:
		src = "<?php\n" + src + "function " + fn + "(" + name + " $x) {}\n"
	}
	syms, err := parser.Analyze(parser.File{Path: r.probePath(s), Root: r.w.Root, Source: []byte(src)})
	if err != nil {
		return ""
	}
	qn := ""
	for _, p := range syms {
		if p.Name == fn && len(p.Relations) > 0 {
			qn = p.Relations[len(p.Relations)-1].TargetQualifiedName
		}
	}
	return qn
}

// refers lists the symbols name stands for in u: through its imports, else
// those of its own module.
func (r *receivers) refers(u *unit, name string, call bool) []parser.Symbol {
	qn := r.resolve(u, name, call)
	ss := r.find(u.sym.Language, qn)
	if len(ss) == 0 && qn != twice && u.sym.Language != "go" {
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
	if lang == "go" && s != "" && s[0] == '*' {
		t := r.written(u, strings.TrimLeft(s, "*"), self)
		t.ptr = true
		return t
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
			return typ{kind: tMap, of: []typ{r.written(u, rest[i:], self), r.written(u, rest[:i-1], self)}}
		case s[0] == '[':
			return listOf(r.written(u, reGoArray.ReplaceAllString(s, ""), self))
		case strings.HasPrefix(s, "<-chan "), strings.HasPrefix(s, "chan "), strings.HasPrefix(s, "chan<- "):
			t := r.written(u, s[strings.IndexByte(s, ' '):], self)
			return typ{kind: tMap, of: []typ{t, t}} // a range gives the element first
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
		if lang != "go" && (lists[short] || maps_[short] || through[short]) {
			if t := r.named(u, base); len(t.cls) > 0 { // the workspace's own Collection<T>
				return t
			}
		}
		switch {
		case lang == "go" && strings.HasPrefix(r.resolve(u, base, false), "iter.Seq"):
			return typ{kind: tMap, of: []typ{r.written(u, last, self), r.written(u, first, self)}}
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
	if qn == twice {
		return typ{}
	}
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
	return u.sym.Language == "python" && slices.ContainsFunc(r.heads[u.sym.FilePath], func(l string) bool { // resolve filled it
		return strings.HasSuffix(strings.TrimSpace(l), "import *")
	})
}

// typeParam: name is a type parameter of u or of the class around it.
func (r *receivers) typeParam(u *unit, name string) bool {
	if u.param == nil {
		u.param = map[string]bool{}
		walk(u.root, func(n *node) bool {
			if _, l, ok := strings.Cut(u.text(u.field(n, "receiver")), "["); ok { // func (s *Stack[T]) Pop()
				for _, p := range strings.FieldsFunc(l, func(c rune) bool { return strings.ContainsRune(",]) \t\n", c) }) {
					u.param[p] = true
				}
			}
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
			var vs []typ // one for each variant of the type, as Go's build tags give
			for i := range b.cls {
				if v, ok := r.declared(&b.cls[i], name, t); ok {
					vs = append(vs, v)
				}
				next = append(next, r.bases(&b.cls[i])...)
			}
			if len(vs) > 0 {
				return join(vs...)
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
	if !strings.Contains(c.Content, name) && !strings.Contains(c.Doc, name) {
		return typ{}, false
	}
	key := strings.Join([]string{c.ID, name, string(rune(self.kind)), self.qn}, "\x00")
	if v, ok := r.fields[key]; ok {
		return v.t, v.ok
	}
	u := r.unit(c)
	if u == nil || !r.enter(c) {
		return typ{}, false
	}
	defer func() {
		if r.leave(c); r.steps <= maxTypeSteps { // else it gave up, another call may get further
			r.fields[key] = bound{out, ok}
		}
	}()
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
					if v := value(); u.static() {
						out, ok = v, true
					} else if u.field(n, "value") != nil {
						set = append(set, v)
					}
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

// variants are the definitions of the name of s in its file, one in each
// branch of an if; for Go those in every file of the package, one for each
// build tag. Of overloads only the implementation counts: its result
// covers theirs.
func (r *receivers) variants(s *parser.Symbol) []parser.Symbol {
	var all, bodies []parser.Symbol
	for _, v := range r.scroll("q:"+s.QualifiedName, store.Filter{QualifiedName: s.QualifiedName}) {
		if v.FilePath != s.FilePath && s.Language != "go" || v.Kind != s.Kind {
			continue
		}
		all = append(all, v)
		first, _, _ := strings.Cut(v.Content, "\n")
		if !(strings.HasPrefix(first, "@") && strings.HasSuffix(strings.TrimSpace(first), "overload")) && !(v.Kind == parser.KindFunction && strings.HasSuffix(v.Content, ";")) {
			bodies = append(bodies, v)
		}
	}
	if len(bodies) > 0 {
		return bodies
	}
	return all
}

// result is what calling the function or method s gives.
func (r *receivers) result(s *parser.Symbol, self typ) typ {
	var ts []typ
	for _, v := range r.variants(s) {
		ts = append(ts, r.gives(&v, self))
	}
	return join(ts...)
}

func (r *receivers) gives(s *parser.Symbol, self typ) typ {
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
