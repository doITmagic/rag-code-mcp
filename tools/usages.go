package tools

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	candidateLimit = 50
	maxNodes       = 100
	maxDepth       = 4
	callLineCap    = 200 // bytes
)

// Candidate is one symbol matching a name, used in ambiguous answers.
type Candidate struct {
	ID            string `json:"id,omitempty"` // not in the nodes of rag_call_hierarchy
	QualifiedName string `json:"qualified_name"`
	Name          string `json:"name,omitempty"` // shownName
	Kind          string `json:"kind"`
	FilePath      string `json:"file_path"`
	StartLine     int    `json:"start_line"`
}

func toCandidate(s parser.Symbol) Candidate {
	return Candidate{ID: s.ID, QualifiedName: s.QualifiedName, Name: shownName(s), Kind: string(s.Kind), FilePath: s.FilePath, StartLine: s.StartLine}
}

// resolveSymbol finds the one symbol named by query. The result is nil with
// a non-nil answer when there is none or several (ambiguous). The string is a
// note for the message: which default-exported class has a member of this name too.
func resolveSymbol(ctx context.Context, w *engine.Workspace, query, filePath string, g *grepRun) (*parser.Symbol, string, *mcp.CallToolResult) {
	var in store.Filter // the file narrows the lookup itself: a common name has more symbols than candidateLimit
	if filePath != "" {
		p, err := insideRoot(w.Root, filePath)
		if err != nil {
			res, _, _ := fail(err.Error())
			return nil, "", res
		}
		in.FilePath = p
	}
	hits, err := byName(ctx, w, in, query, candidateLimit)
	if err == nil && len(live(w, hits)) == 0 && isID(query) { // a candidate's id from an ambiguous answer
		hits, err = w.Scroll(ctx, store.Filter{IDs: []string{query}}, 1)
		if l := live(w, hits); err == nil && len(l) == 1 && twinOf(&l[0].Symbol).file != "" {
			// its twins (getter and setter) join it, as they do when the name selects it
			k := twinOf(&l[0].Symbol)
			var twins []store.Hit
			if twins, err = byName(ctx, w, store.Filter{FilePath: k.file}, k.qn, candidateLimit); err == nil {
				hits = slices.DeleteFunc(twins, func(h store.Hit) bool { return twinOf(&h.Symbol) != k })
			}
		}
	}
	if err == nil && len(live(w, hits)) == 0 && filePath != "" {
		hits, err = byName(ctx, w, store.Filter{}, query, candidateLimit) // for the "elsewhere" answer below
	}
	if err != nil {
		res, _, _ := lookupErr(ctx, w, err)
		return nil, "", res
	}
	if hits = live(w, hits); len(hits) == 0 {
		if sym, note, res := inheritedMethod(ctx, w, query, in); sym != nil || res != nil {
			return sym, note, res
		}
		data := map[string]any{}
		msg := g.add(fmt.Sprintf("no indexed symbol named %q; try rag_search", query), data)
		if len(data) == 0 {
			res, _, _ := reply("ok", msg, nil, w)
			return nil, "", res
		}
		res, _, _ := reply("ok", msg, data, w)
		return nil, "", res
	}
	if p := in.FilePath; p != "" {
		var same []store.Hit
		for _, h := range hits {
			if h.Symbol.FilePath == p {
				same = append(same, h)
			}
		}
		if len(same) == 0 {
			res, _, _ := reply("ok", fmt.Sprintf("no indexed symbol named %q in %s (%d elsewhere); fix file_path or drop it", query, p, len(hits)), nil, w)
			return nil, "", res
		}
		hits = same
	}
	if len(hits) > 1 { // a Godot scene node shares the qualified name of its script's class: the class wins
		code := map[string]bool{}
		for _, h := range hits {
			if h.Symbol.Kind != parser.KindScene {
				code[h.Symbol.QualifiedName] = true
			}
		}
		kept := hits[:0:0]
		for _, h := range hits {
			if h.Symbol.Kind != parser.KindScene || !code[h.Symbol.QualifiedName] {
				kept = append(kept, h)
			}
		}
		hits = kept
	}
	if len(hits) > 1 { // a doc heading named like a code symbol (README "### CleanupTask"): the code symbol wins
		var code []store.Hit
		for _, h := range hits {
			if h.Symbol.Kind != parser.KindChunk {
				code = append(code, h)
			}
		}
		if len(code) > 0 {
			hits = code
		}
	}
	hits = mergeTwins(hits, func(h *store.Hit) *parser.Symbol { return &h.Symbol })
	if len(hits) > 1 { // a property and a method of one name: the method, reads of a property are not tracked
		fn := map[twinKey]bool{}
		for _, h := range hits {
			if k := twinOf(&h.Symbol); k.fn {
				fn[twinKey{k.qn, k.file, false}] = true
			}
		}
		hits = slices.DeleteFunc(hits, func(h store.Hit) bool { return fn[twinOf(&h.Symbol)] })
	}
	if len(hits) > 1 { // the one whose qualified name is the query beats those that only end with it
		q := parser.Normalize(query)
		var equal []store.Hit
		for _, h := range hits {
			if parser.Normalize(h.Symbol.QualifiedName) == q {
				equal = append(equal, h)
			}
		}
		if len(equal) == 1 {
			hits = equal
		}
	}
	note := ""
	if strings.Contains(parser.Normalize(query), ".") && len(hits) > 1 { // a symbol really named so beats the member of a default-exported class, which the answer mentions
		var real, other []store.Hit
		for _, h := range hits {
			if parser.MatchQualified(h.Symbol.QualifiedName, query) {
				real = append(real, h)
			} else {
				other = append(other, h)
			}
		}
		if len(real) == 1 {
			hits = real
			note = fmt.Sprintf("%s in %s (a default export) has this name too: pass its file_path to select it", shownName(other[0].Symbol), other[0].Symbol.FilePath)
			if n := len(other) - 1; n > 0 {
				note = fmt.Sprintf("%s, and %d more", note, n)
			}
		}
	}
	if len(hits) > 1 {
		cands := make([]Candidate, len(hits))
		for i, h := range hits {
			cands[i] = toCandidate(h.Symbol)
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].QualifiedName < cands[j].QualifiedName })
		msg := fmt.Sprintf("%d symbols match %q: pass the full qualified name or file_path, or a candidate's id as symbol", len(hits), query)
		if c := cands[0]; c.QualifiedName == cands[len(cands)-1].QualifiedName && !slices.ContainsFunc(cands, func(o Candidate) bool { return o.FilePath != c.FilePath }) {
			// neither a longer name nor file_path tells them apart (routes of one path, doc sections with one heading)
			msg = fmt.Sprintf("%d symbols in %s share the qualified name %q: data.candidates lists each with its line; pass a candidate's id as symbol", len(hits), c.FilePath, c.QualifiedName)
		}
		res, _, _ := reply("ambiguous", msg, map[string]any{"candidates": cands}, w)
		return nil, "", res
	}
	s := hits[0].Symbol
	return &s, note, nil
}

// inheritedMethod answers a query "Class.method" for a method the class does
// not declare. One that a class of the project above it declares is that
// symbol. One that can only come from a library's class (Order.save of a
// Django model) is no symbol: it is made up here, for the class, and its calls
// are found by the type of their receiver. nil when there is no such class, no
// library above it, or no call of that name.
// shortcut: Python, JavaScript and PHP, the languages with declared bases.
func inheritedMethod(ctx context.Context, w *engine.Workspace, query string, in store.Filter) (*parser.Symbol, string, *mcp.CallToolResult) {
	q := parser.Normalize(query)
	dot := strings.LastIndex(q, ".")
	if dot < 1 || dot == len(q)-1 || strings.Contains(q, "/") {
		return nil, "", nil
	}
	name := query[strings.LastIndex(query, q[dot+1:]):]
	in.Kinds = []parser.Kind{parser.KindClass}
	classes, err := byName(ctx, w, in, q[:dot], candidateLimit)
	if err != nil {
		return nil, "", nil // the caller's own lookup reports a failing store
	}
	r := newReceivers(ctx, w)
	var found []parser.Symbol
	note := ""
	for _, h := range mergeTwins(live(w, classes), func(h *store.Hit) *parser.Symbol { return &h.Symbol }) {
		c := h.Symbol
		if !slices.Contains([]string{"python", "javascript", "php"}, c.Language) {
			continue
		}
		m, outside := r.memberUp(typ{kind: tObj, qn: classKey(&c), cls: []parser.Symbol{c}}, name)
		if m != nil {
			found = append(found, *m)
			note = fmt.Sprintf("%s inherits %s from %s: these are the calls of that one, also on other classes that inherit it", c.Name, name, ownerQN(m))
			continue
		}
		if len(outside) == 0 || len(r.scroll("calls "+c.Language+" "+name, store.Filter{Language: c.Language, TargetNames: []string{name}})) == 0 {
			continue
		}
		slices.Sort(outside)
		outside = slices.Compact(outside)
		found = append(found, parser.Symbol{ID: "inherited " + c.ID + " " + name, Name: name, QualifiedName: c.QualifiedName + "." + name, Kind: parser.KindMethod, Module: c.Module,
			Owner: strings.TrimPrefix(c.Owner+"."+c.Name, "."), Language: c.Language, FilePath: c.FilePath, StartLine: c.StartLine, EndLine: c.StartLine, Metadata: map[string]string{inheritedMark: "true"}})
		note = fmt.Sprintf("%s declares no %s of its own: it gets it from %s, outside the project, or does not have it; the calls are found by the receiver's type", c.Name, name, strings.Join(outside, ", "))
	}
	found = mergeTwins(found, func(s *parser.Symbol) *parser.Symbol { return s })
	switch len(found) {
	case 0:
		return nil, "", nil
	case 1:
		return &found[0], note, nil
	}
	cands := make([]Candidate, len(found))
	for i, s := range found {
		cands[i] = toCandidate(s)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].QualifiedName < cands[j].QualifiedName })
	res, _, _ := reply("ambiguous", fmt.Sprintf("%d classes named so inherit %s: pass one of the qualified names, or the class's file_path", len(cands), name), map[string]any{"candidates": cands}, w)
	return nil, "", res
}

// inheritedMark is the metadata key of a symbol made by inheritedMethod.
const inheritedMark = "inherited"

// twinKey groups twins: overload signatures, a get/set pair or a merged
// declaration share a qualified name and a file. Doc chunks (two sections
// with one heading) and routes (GET and DELETE of one path) are never twins,
// nor a function or method and another kind of one name (a PHP property and
// its accessor method), as the index resolves.
type twinKey struct {
	qn, file string
	fn       bool
}

func twinOf(s *parser.Symbol) twinKey {
	if s.Kind == parser.KindChunk || s.Kind == parser.KindRoute {
		return twinKey{qn: s.ID}
	}
	return twinKey{s.QualifiedName, s.FilePath, s.Kind == parser.KindFunction || s.Kind == parser.KindMethod}
}

// mergeTwins keeps one item per twin group, in first-seen order: the widest
// (the implementation, with the body), then the first line, then the lowest
// id, as the index picks a call's target. It carries the relations of every
// twin (outgoing calls of a getter and a setter).
func mergeTwins[T any](items []T, sym func(*T) *parser.Symbol) []T {
	at := map[twinKey]int{} // index in kept
	kept := items[:0:0]
	for _, it := range items {
		s := sym(&it)
		i, ok := at[twinOf(s)]
		if !ok {
			at[twinOf(s)] = len(kept)
			kept = append(kept, it)
			continue
		}
		r := sym(&kept[i])
		rels := append(r.Relations[:len(r.Relations):len(r.Relations)], s.Relations...)
		if w, rw := s.EndLine-s.StartLine, r.EndLine-r.StartLine; w > rw || w == rw && (s.StartLine < r.StartLine || s.StartLine == r.StartLine && s.ID < r.ID) {
			kept[i] = it
			r = sym(&kept[i])
		}
		r.Relations = rels
	}
	return kept
}

// declaredName is the qualified name s would have under its own name: a JS
// default export is qualified "<module>.default", its members
// "<module>.default.<member>", whatever the class is called.
func declaredName(s parser.Symbol) string {
	if s.QualifiedName == parser.Qualify(s.Module, "", "default") && s.Owner == "" ||
		s.QualifiedName == parser.Qualify(s.Module, "default", s.Name) && s.Owner != "" {
		return parser.Qualify(s.Module, s.Owner, s.Name)
	}
	return s.QualifiedName
}

// shownName is the name an answer adds to a qualified name that does not tell
// it: "Store", or "Store.delete" for a member; "" when it does.
func shownName(s parser.Symbol) string {
	switch {
	case declaredName(s) != s.QualifiedName:
		return parser.Qualify("", s.Owner, s.Name)
	case !strings.HasSuffix(s.QualifiedName, s.Name):
		return s.Name
	}
	return ""
}

// byName lists the symbols whose qualified name ends with query and, for a
// plain name, those named query: a JS default export is named after its
// declaration but qualified as "<module>.default". For a qualified query those
// whose declaredName ends with it follow (Store.delete).
func byName(ctx context.Context, w *engine.Workspace, f store.Filter, query string, limit int) ([]store.Hit, error) {
	q := parser.Normalize(query)
	f.QualifiedSuffix = q
	hits, err := w.Scroll(ctx, f, limit)
	if err != nil {
		return nil, err
	}
	if i := strings.LastIndex(q, "."); i >= 0 {
		member, class := f, f
		member.QualifiedSuffix = "default." + q[i+1:]
		class.QualifiedSuffix, class.Name = "default", q[i+1:]
		limit += len(hits)
		for _, f := range []store.Filter{member, class} {
			for { // a member name (render) may be common: every page is looked at
				page, err := w.Scroll(ctx, f, store.MaxScroll)
				if err != nil {
					return nil, err
				}
				for _, h := range page {
					if len(hits) < limit && declaredName(h.Symbol) != h.Symbol.QualifiedName && parser.MatchQualified(declaredName(h.Symbol), q) {
						hits = append(hits, h)
					}
				}
				if len(page) < store.MaxScroll || len(hits) >= limit {
					break
				}
				f.AfterID = page[len(page)-1].Symbol.ID
			}
		}
		return hits, nil
	}
	f.QualifiedSuffix, f.Name = "", q
	named, err := w.Scroll(ctx, f, limit)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(hits))
	for _, h := range hits {
		seen[h.Symbol.ID] = true
	}
	for _, h := range named {
		if !seen[h.Symbol.ID] {
			hits = append(hits, h)
		}
	}
	return hits, nil
}

// ---- rag_find_usages ----

// UsagesInput is the input of rag_find_usages.
type UsagesInput struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Required: absolute path of the repository root (the directory with .git; without git, the one with go.mod, package.json, ...), never a subdirectory."`
	Symbol        string `json:"symbol" jsonschema:"Name, qualified name (User.find, App\\Models\\User::find) or a candidate id from an ambiguous answer."`
	FilePath      string `json:"file_path,omitempty" jsonschema:"File that defines the symbol, when several share the name."`
	Limit         int    `json:"limit,omitempty" jsonschema:"Maximum referencing symbols, default 100."`
}

// Usage is one reference to the symbol.
type Usage struct {
	Caller     string `json:"caller"`                // qualified name of the referencing symbol
	CallerName string `json:"caller_name,omitempty"` // its shownName
	Kind       string `json:"kind"`                  // relation kind: call, extends, implements, uses_type, imports; overrides: the caller is a method that overrides or implements the symbol
	Line       int    `json:"line"`
	Text       string `json:"text,omitempty"`
	CallerDef  int    `json:"caller_start_line"`
	ByName     bool   `json:"by_name,omitempty"` // matched by name only: the receiver's type is unknown, check it
	Via        string `json:"via,omitempty"`     // a call of this interface's method (qualified name), which the symbol implements
	On         string `json:"on,omitempty"`      // a call made on this class, whose own method overrides the symbol
	// the receiver's type was found in the source for this answer (receivers.go); "inferred" was read as a guess by small models
	TypeChecked bool   `json:"type_checked,omitempty"`
	ref         string // plainRef of the caller
	typ         string // pending.typ
}

// OpenCall is a call of the symbol's name whose receiver stays unknown.
type OpenCall struct {
	Caller   string `json:"caller"`
	FilePath string `json:"file_path"`
	Line     int    `json:"line"`
	Text     string `json:"text,omitempty"`
	Likely   bool   `json:"likely,omitempty"` // the receiver is named like the symbol's class
	ref      string // plainRef of the caller
	typ      string // pending.typ
}

// FileUsages groups the usages of one file.
type FileUsages struct {
	FilePath string  `json:"file_path"`
	Usages   []Usage `json:"usages"`
}

func (t *tools) findUsages(ctx context.Context, req *mcp.CallToolRequest, in UsagesInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Symbol) == "" {
		return fail("symbol is empty: pass the name or qualified name of the symbol")
	}
	if in.Limit <= 0 {
		in.Limit = 100
	}
	w, res := t.openLookup(ctx, req, in.WorkspaceRoot)
	if res != nil {
		return res, nil, nil
	}
	g := t.startGrep(ctx, w.Root, "", in.Symbol, checkHits)
	defer g.stop()
	sym, note, res := resolveSymbol(ctx, w, in.Symbol, in.FilePath, g)
	if res != nil {
		return res, nil, nil
	}
	sym = vueDefault(ctx, w, sym)
	callers, cut, err := referrers(ctx, w, sym, in.Limit)
	if err != nil {
		return lookupErr(ctx, w, err)
	}
	ps, many, err := unresolved(ctx, w, sym)
	if err != nil {
		return lookupErr(ctx, w, err)
	}
	r := newReceivers(ctx, w)
	over, manyOver := overriders(ctx, w, r, sym)
	for _, m := range over {
		r.over[ownerKey(&m)] = m.Owner
	}
	all := len(callers)
	callers, links, inferred, open := r.check(sym, callers, ps)
	if err := ctx.Err(); err != nil {
		return lookupErr(ctx, w, err)
	}
	wrong := all - len(callers) // callers left out: they count for the limit
	byFile := map[string]*FileUsages{}
	lines := map[string][]string{}
	total, guessed, viaCount, found, onCount := 0, 0, 0, 0, 0
	usage := func(c parser.Symbol, u Usage) {
		u.ref = plainRef(&c)
		g := byFile[c.FilePath]
		if g == nil {
			g = &FileUsages{FilePath: c.FilePath}
			byFile[c.FilePath] = g
			lines[c.FilePath] = readLines(w.Root, c.FilePath)
		}
		u.Text = lineText(lines[c.FilePath], u.Line)
		g.Usages = append(g.Usages, u)
		total++
		switch {
		case u.On != "":
			onCount++
		case u.Via != "":
			viaCount++
		case !u.ByName && u.Kind != relOverrides && u.Kind != string(parser.RelImplements):
			found++
		}
		if u.ByName {
			guessed++
		}
	}
	add := func(callers []parser.Symbol, sym *parser.Symbol, via, on string, match func(*parser.Symbol, parser.Relation) bool) {
		for _, c := range callers {
			for i, r := range c.Relations {
				k := linkKey{c.ID, i}
				if !match(&c, r) || links.wrong[k] {
					continue
				}
				u := Usage{Caller: c.QualifiedName, CallerName: shownName(c), Kind: string(r.Kind), Line: r.Line, CallerDef: c.StartLine, ByName: !exactRel(r, sym.QualifiedName), Via: via, On: on, typ: links.typ[k]}
				if v, ok := links.yes[k]; ok {
					u.ByName, u.TypeChecked, u.Via = false, true, v
				}
				usage(c, u)
			}
		}
	}
	seen := map[string]bool{} // distinct referencing symbols, implementing, direct, by tag and via, within one limit
	impls, outside := goImplementers(ctx, w, sym, in.Limit)
	impls, dropped := keepWithin(impls, seen, in.Limit)
	cut = cut || dropped
	for _, c := range impls {
		usage(c, Usage{Caller: c.QualifiedName, CallerName: shownName(c), Kind: string(parser.RelImplements), Line: c.StartLine, CallerDef: c.StartLine})
	}
	callers, dropped = keepWithin(callers, seen, in.Limit)
	cut = cut || dropped
	add(callers, sym, "", "", (&viaMethod{Symbol: *sym}).match(w.Root))
	tags, isTag, err := vueTags(ctx, w, sym, in.Limit)
	if err != nil {
		return lookupErr(ctx, w, err)
	}
	tags, dropped = keepWithin(tags, seen, in.Limit)
	cut = cut || dropped
	add(tags, sym, "", "", func(_ *parser.Symbol, r parser.Relation) bool { return isTag(r) })
	for _, m := range viaMethods(ctx, w, sym) {
		// at most len(seen) of them were counted already: in.Limit rows hold every new one that fits
		vc, vcut, err := m.callers(ctx, w, in.Limit)
		if err != nil {
			return lookupErr(ctx, w, err)
		}
		vc, dropped := keepWithin(vc, seen, in.Limit)
		cut = cut || vcut || dropped
		add(vc, &m.Symbol, ownerQN(&m.Symbol), "", m.match(w.Root))
	}
	over, dropped = keepWithin(over, seen, in.Limit)
	cut = cut || dropped
	for _, m := range over {
		usage(m, Usage{Caller: m.QualifiedName, CallerName: shownName(m), Kind: relOverrides, Line: m.StartLine, CallerDef: m.StartLine})
	}
	for _, m := range over {
		oc, ocut, err := referrers(ctx, w, &m, in.Limit)
		if err != nil {
			return lookupErr(ctx, w, err)
		}
		oc, dropped := keepWithin(oc, seen, in.Limit)
		cut = cut || ocut || dropped
		add(oc, &m, "", m.Owner, (&viaMethod{Symbol: m}).match(w.Root))
	}
	for _, p := range inferred {
		if _, dropped := keepWithin([]parser.Symbol{p.caller}, seen, in.Limit); dropped {
			cut = true
			continue
		}
		usage(p.caller, Usage{Caller: p.caller.QualifiedName, CallerName: shownName(p.caller), Kind: string(p.rel.Kind), Line: p.rel.Line, CallerDef: p.caller.StartLine, Via: p.via, On: p.on, TypeChecked: true, typ: p.typ})
	}
	n := min(len(seen)+wrong, max(len(seen), in.Limit))
	files := make([]FileUsages, 0, len(byFile))
	for _, g := range byFile {
		sort.Slice(g.Usages, func(i, j int) bool { return g.Usages[i].Line < g.Usages[j].Line })
		files = append(files, *g)
	}
	slices.SortFunc(files, func(a, b FileUsages) int {
		return cmp.Or(testsLast(a.FilePath, b.FilePath), cmp.Compare(a.FilePath, b.FilePath))
	})
	ambiguous, openShown := len(open), 0
	data := map[string]any{"symbol": toCandidate(*sym), "files": usageRows(w.Root, files), "total": total, "ambiguous_by_name": ambiguous, "by_name": guessed, "truncated": cut}
	if ambiguous > 0 {
		near := r.nearest(sym, open)
		openShown = len(near)
		data["unresolved"] = openRows(w.Root, near)
	}
	if !fullRows { // the message has them
		for _, k := range []string{"total", "ambiguous_by_name", "by_name", "truncated"} {
			delete(data, k)
		}
		data["symbol"] = shortCandidate(w.Root, sym)
	}
	msg := fmt.Sprintf("%d usages in %d files", total, len(files))
	if note != "" {
		msg += "; " + note
	}
	switch {
	case cut && n == in.Limit && in.Limit < store.MaxScroll-1:
		msg += fmt.Sprintf("; only the first %d referencing symbols: raise limit for the rest", in.Limit)
	case cut && n >= store.MaxScroll-1: // more when a method is also called through an interface
		msg += fmt.Sprintf("; only the first %d referencing symbols, the most one answer holds: grep the name for the rest", n)
	case cut: // fewer than limit: rows of files deleted from disk filled the store's scroll
		msg += fmt.Sprintf("; the store scroll (%d rows) filled up with callers in files deleted from disk or on other classes, more may follow: grep the name for the rest", store.MaxScroll)
	}
	if len(impls) > 0 {
		msg += fmt.Sprintf("; %d are the types that implement it, kind implements (worked out from their methods, not declared)", len(impls))
		if len(outside) > 0 {
			msg += "; the methods of " + strings.Join(outside, ", ") + ", which it embeds, were not checked"
		}
	}
	if len(over) > 0 {
		msg += fmt.Sprintf("; %d are the methods that override or implement it, kind overrides", len(over))
		if manyOver {
			msg += " (more exist, the first are listed)"
		}
	}
	if onCount > 0 {
		msg += fmt.Sprintf("; %d are calls on the classes of those methods, marked on: they run the override, not this method", onCount)
	}
	if viaCount > 0 {
		msg += fmt.Sprintf("; %d are calls of the method it implements or overrides, marked via (the object may be of another class)", viaCount)
	}
	if guessed > 0 {
		msg += fmt.Sprintf("; %d matched by name only (no import, qualified name or known type links them; it may be another symbol of that name), marked by name", guessed)
	}
	if found > 0 {
		if sym.Owner != "" && slices.Contains([]string{"method", "function"}, string(sym.Kind)) {
			msg += fmt.Sprintf("; %d confirmed by the type of the receiver: %s or a class that inherits this method", found, classRef(ownerQN(sym)))
		} else {
			msg += fmt.Sprintf("; %d confirmed by an import or a qualified name", found)
		}
	}
	if n := len(links.wrong); n > 0 {
		msg += fmt.Sprintf("; %d more calls of that name are left out: in the source the receiver has another type", n)
	}
	if ambiguous > 0 {
		msg += fmt.Sprintf("; not in this list: %s, see data.unresolved", openCalls(sym, ambiguous))
		if ambiguous > openShown {
			msg += fmt.Sprintf(" (the first %d, code before tests)", openShown)
		}
		n := 0
		for _, p := range open {
			if p.likely {
				n++
			}
		}
		if n > 0 {
			msg += fmt.Sprintf("; %d of them are on a variable named like the class (marked likely, listed first)", n)
		}
	}
	if many {
		msg += fmt.Sprintf("; more than %d relations of that name are unresolved, the rest, tests first, was not looked at: grep the name", maxPending)
	}
	if total > 0 && (sym.Kind == parser.KindFunction || sym.Kind == parser.KindMethod) {
		msg += "; direct callers only: rag_call_hierarchy follows the chain above them"
		if !cut && !many {
			var listed, unknown []spot
			for _, f := range files {
				for _, u := range f.Usages {
					if u.Kind != relOverrides {
						listed = append(listed, spot{f.FilePath, u.Line})
					}
				}
			}
			for _, p := range open {
				unknown = append(unknown, spot{p.caller.FilePath, p.rel.Line})
			}
			msg += textCheck(ctx, w, g, sym, listed, unknown, r, data)
		}
	}
	if total == 0 { // nothing in the index: show where the text has the name
		msg = g.add(msg, data)
	}
	if used := usedMembers(ctx, w, sym, total); len(used) > 0 {
		msg += fmt.Sprintf("; %s itself is not called, but its members are: %s (rag_find_usages on a member lists the calls)", sym.Name, strings.Join(used, ", "))
	} else if total == 0 && (sym.Kind == parser.KindConstant || sym.Kind == parser.KindVariable) {
		msg += "; reads of constants and variables are not tracked, only calls, type uses and inheritance (an import is not a usage): try rag_search"
	}
	return reply("ok", msg, data, w)
}

// openCalls names the n references that no symbol could be found for.
func openCalls(sym *parser.Symbol, n int) string {
	if sym.Owner == "" {
		return fmt.Sprintf("%d other references named %q that could not be tied to one symbol", n, sym.Name)
	}
	return fmt.Sprintf("%d other calls named %q whose receiver type is unknown or only a base class", n, sym.Name)
}

// targets matches the relations linked to sym by id or qualified name.
func targets(sym *parser.Symbol) func(parser.Relation) bool {
	return func(r parser.Relation) bool {
		return r.TargetID == sym.ID || (r.TargetQualifiedName != "" && r.TargetQualifiedName == sym.QualifiedName)
	}
}

// vueDefault is the default symbol of sym's .vue file when sym is that
// file's template symbol, sym otherwise: a Vue component is used through its
// default symbol (import Card from './Card.vue', <Card />); the template
// symbol only carries its name.
func vueDefault(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) *parser.Symbol {
	if sym.Kind == parser.KindTemplate && strings.HasSuffix(sym.FilePath, ".vue") {
		if d, err := byName(ctx, w, store.Filter{FilePath: sym.FilePath}, sym.Module+".default", 1); err == nil && len(live(w, d)) == 1 {
			return &d[0].Symbol
		}
	}
	return sym
}

// vueTags lists up to limit+1 symbols of .vue files with a tag of the
// component sym is the default symbol of that no import names (Nuxt
// auto-import, global registration): it stays an unresolved bare name, a
// usage by name. isTag matches those tags among their relations. limit is
// the whole limit, not what is left: some hits may be callers already
// counted, and keepWithin needs one hit past the limit to report a cut.
func vueTags(ctx context.Context, w *engine.Workspace, sym *parser.Symbol, limit int) (tags []parser.Symbol, isTag func(parser.Relation) bool, err error) {
	comp := vueComponent(ctx, w, sym)
	isTag = func(r parser.Relation) bool {
		return r.Kind == parser.RelUsesType && r.TargetName == comp && r.TargetID == "" && r.TargetQualifiedName == ""
	}
	if comp == "" {
		return nil, isTag, nil
	}
	hits, err := w.Scroll(ctx, store.Filter{Language: "javascript", TargetNames: []string{comp}}, min(limit, store.MaxScroll-1)+1)
	if err != nil {
		return nil, nil, err
	}
	for _, h := range live(w, hits) {
		if strings.HasSuffix(h.Symbol.FilePath, ".vue") {
			tags = append(tags, h.Symbol)
		}
	}
	return tags, isTag, nil
}

// vueComponent is the component name of the template of sym's .vue file
// when sym is that file's default symbol, "" otherwise.
func vueComponent(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) string {
	if sym.Name != "default" || sym.Owner != "" || !strings.HasSuffix(sym.FilePath, ".vue") {
		return ""
	}
	hits, err := w.Scroll(ctx, store.Filter{FilePath: sym.FilePath, Kinds: []parser.Kind{parser.KindTemplate}}, 1)
	if hits = live(w, hits); err != nil || len(hits) == 0 {
		return ""
	}
	return hits[0].Symbol.Name
}

// keepWithin keeps the callers already in seen and the new ones while seen
// holds fewer than limit, adding them to seen; dropped says a new one did not fit.
// One symbol calling sym directly and through an interface counts once.
func keepWithin(callers []parser.Symbol, seen map[string]bool, limit int) (kept []parser.Symbol, dropped bool) {
	for _, c := range callers {
		switch {
		case seen[c.ID]:
		case len(seen) >= limit:
			dropped = true
			continue
		default:
			seen[c.ID] = true
		}
		kept = append(kept, c)
	}
	return kept, dropped
}

// isID is true for a symbol id: 32 lowercase hex digits.
func isID(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// ownerQN is the qualified name of the class that declares member s.
func ownerQN(s *parser.Symbol) string { return strings.TrimSuffix(s.QualifiedName, "."+s.Name) }

// viaInterfaces lists the methods named like sym of the workspace interfaces
// its class implements, as phpVia and goVia find them. A call through an
// interface-typed variable targets the interface's method only, so its
// callers are sym's too. An interface's own method gets none.
// shortcut: PHP and Go only; extend when another language asks for it.
func viaInterfaces(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) []parser.Symbol {
	if sym.Kind != parser.KindMethod || sym.Owner == "" || sym.Metadata["interface"] == "true" {
		return nil
	}
	switch sym.Language {
	case "php":
		return phpVia(ctx, w, sym)
	case "go":
		return goVia(ctx, w, sym)
	}
	return nil
}

// viaMethod is a method whose calls may run the asked one. from holds the
// classes on which such a call counts, nil for all.
type viaMethod struct {
	parser.Symbol
	from map[string]bool
}

func viaMethods(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) (out []viaMethod) {
	for _, m := range viaInterfaces(ctx, w, sym) {
		out = append(out, viaMethod{Symbol: m})
	}
	return append(out, viaBases(ctx, w, sym)...)
}

// viaBases lists the methods sym overrides in the classes above its own:
// this.m() in a base class runs the override. The index binds a call inherited
// by a sibling class to the same base method, but keeps the class it was
// written on, so from leaves those out; a super call is bound to nothing.
// shortcut: JavaScript, PHP and Python only, the languages it was measured on.
func viaBases(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) (out []viaMethod) {
	if sym.Kind != parser.KindMethod || sym.Owner == "" || !overridable(sym) || !slices.Contains([]string{"javascript", "php", "python"}, sym.Language) {
		return nil
	}
	r := newReceivers(ctx, w)
	from, seen := map[string]bool{}, map[string]bool{ownerQN(sym): true}
	for todo := r.class(ownerKey(sym)); len(todo) > 0 && len(seen) < candidateLimit; todo = todo[1:] {
		for _, b := range r.bases(&todo[0]) {
			for _, c := range b.cls {
				if c.Kind != parser.KindClass || seen[c.QualifiedName] {
					continue
				}
				seen[c.QualifiedName], from[c.QualifiedName], from[classKey(&c)] = true, true, true
				todo = append(todo, c)
				for _, m := range r.scroll("q:"+c.QualifiedName+"."+sym.Name, store.Filter{QualifiedName: c.QualifiedName + "." + sym.Name}) {
					if m.Kind == parser.KindMethod && m.Language == sym.Language && overridable(&m) {
						out = append(out, viaMethod{m, from})
					}
				}
			}
		}
	}
	return out
}

// overridable: a call of m on a base class can run the method of a subclass.
func overridable(m *parser.Symbol) bool {
	if slices.Contains([]string{"constructor", "__construct", "__init__", "__new__"}, m.Name) || strings.HasPrefix(m.Name, "#") {
		return false
	}
	if m.Language == "python" { // __name is private to its class, __name__ is not
		return !strings.HasPrefix(m.Name, "__") || strings.HasSuffix(m.Name, "__")
	}
	return !slices.Contains(modifiers(m), "private")
}

// modifiers are the words of the signature before the method's name.
func modifiers(m *parser.Symbol) []string {
	words := strings.FieldsFunc(m.Signature, func(r rune) bool { return r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return words[:max(0, slices.Index(words, m.Name))]
}

// callers lists at most limit symbols calling m. The sibling classes' calls are
// left out first: a base class can have hundreds.
func (m *viaMethod) callers(ctx context.Context, w *engine.Workspace, limit int) ([]parser.Symbol, bool, error) {
	if m.from == nil {
		return referrers(ctx, w, &m.Symbol, limit)
	}
	out, cut, err := referrers(ctx, w, &m.Symbol, store.MaxScroll)
	match := m.match(w.Root)
	out = slices.DeleteFunc(out, func(c parser.Symbol) bool {
		return !slices.ContainsFunc(c.Relations, func(r parser.Relation) bool { return match(&c, r) })
	})
	if len(out) > limit {
		out, cut = out[:limit], true
	}
	return out, cut, err
}

// match says whether relation r of c is a call of m that can run the asked
// method. For JavaScript and Python the index binds only this.m() and Base.m(),
// so the caller is a method of the class itself; PHP also binds $typed->m().
func (m *viaMethod) match(root string) func(c *parser.Symbol, r parser.Relation) bool {
	bound := targets(&m.Symbol)
	if m.from == nil {
		return func(_ *parser.Symbol, r parser.Relation) bool { return bound(r) }
	}
	files := map[string][]string{}
	return func(c *parser.Symbol, r parser.Relation) bool {
		on := strings.TrimSuffix(r.TargetQualifiedName, "."+m.Name)
		if !bound(r) || !exactRel(r, m.QualifiedName) || !m.from[on] || c.Language != "php" && ownerQN(c) != on {
			return false
		}
		lines, ok := files[c.FilePath]
		if !ok {
			lines = readLines(root, c.FilePath)
			files[c.FilePath] = lines
		}
		return r.Line < 1 || r.Line > len(lines) || !namesClass(lines[r.Line-1], shortName(c.Owner), m.Name, c.Language)
	}
}

var reCallOn = regexp.MustCompile(`([$\w]+)\s*(\??->|::|\??\.)\s*(\w+)`)

// namesClass: every call of method on the line is written on a class, as
// Base::m() or Base.m(), which picks that class's method for any object.
func namesClass(line, owner, method, lang string) bool {
	named := false
	for _, c := range reCallOn.FindAllStringSubmatch(line, -1) {
		if c[3] != method {
			continue
		}
		if lang == "php" && (c[2] != "::" || c[1] == "static" || c[1][0] == '$') || lang != "php" && c[1] != owner {
			return false
		}
		named = true
	}
	return named
}

// inheritors lists at most about limit classes that have sym unchanged: subclasses, Go types
// embedding its owner and PHP classes using it as a trait (a PHP class's only
// uses_type relations are its "use T;" lines, types in bodies belong to its
// members; a Go struct's are its field types), unless they declare their own.
func inheritors(ctx context.Context, w *engine.Workspace, sym *parser.Symbol, limit int) (out []parser.Symbol) {
	lang := sym.Language
	declares := func(cls string) bool {
		m, err := w.Scroll(ctx, store.Filter{Language: lang, Kinds: []parser.Kind{parser.KindMethod}, QualifiedName: cls + "." + sym.Name}, 1)
		return err != nil || len(live(w, m)) > 0
	}
	kinds := []parser.Kind{parser.KindClass}
	if lang == "go" { // a struct embedding ReadWriter has the methods of Writer
		kinds = append(kinds, parser.KindInterface)
	}
	owner := ownerQN(sym)
	down, inherits := []string{owner}, map[string]bool{owner: true}
	for len(down) > 0 && len(inherits) < limit {
		q := down[0]
		down = down[1:]
		users, err := w.Scroll(ctx, store.Filter{Language: lang, Kinds: kinds, TargetQualifiedNames: []string{q}}, limit)
		if err != nil {
			break
		}
		for _, h := range live(w, users) {
			c := h.Symbol
			if inherits[c.QualifiedName] || !slices.ContainsFunc(c.Relations, func(r parser.Relation) bool {
				return (r.Kind == parser.RelExtends || lang == "php" && r.Kind == parser.RelUsesType) && r.TargetQualifiedName == q
			}) || declares(c.QualifiedName) {
				continue
			}
			inherits[c.QualifiedName] = true
			down = append(down, c.QualifiedName)
			out = append(out, c)
		}
	}
	return out
}

// phpVia walks the interfaces sym's PHP class implements: directly, through
// a parent class or through an interface extending them, and those of its
// inheritors.
func phpVia(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) (out []parser.Symbol) {
	seen := map[string]bool{}
	queue := []store.Filter{{Language: "php", Kinds: []parser.Kind{parser.KindClass}, QualifiedName: ownerQN(sym)}}
	for _, c := range inheritors(ctx, w, sym, candidateLimit) {
		queue = append(queue, store.Filter{IDs: []string{c.ID}})
	}
	for len(queue) > 0 && len(seen) < candidateLimit {
		hits, err := w.Scroll(ctx, queue[0], candidateLimit)
		queue = queue[1:]
		if err != nil {
			return out
		}
		for _, h := range live(w, hits) {
			t := h.Symbol
			if seen[t.ID] || (t.Kind != parser.KindClass && t.Kind != parser.KindInterface) {
				continue
			}
			seen[t.ID] = true
			if t.Kind == parser.KindInterface {
				if m, err := w.Scroll(ctx, store.Filter{Language: "php", Kinds: []parser.Kind{parser.KindMethod}, QualifiedName: t.QualifiedName + "." + sym.Name}, candidateLimit); err == nil {
					for _, h := range live(w, m) {
						out = append(out, h.Symbol)
					}
				}
			}
			for _, r := range t.Relations {
				switch {
				case r.Kind != parser.RelExtends && r.Kind != parser.RelImplements:
				case r.TargetID != "":
					queue = append(queue, store.Filter{IDs: []string{r.TargetID}})
				case r.TargetQualifiedName != "":
					queue = append(queue, store.Filter{Language: "php", QualifiedName: r.TargetQualifiedName})
				}
			}
		}
	}
	return out
}

// goVia lists the methods named like sym of the workspace interfaces that
// sym's owner, or one of its inheritors, satisfies: it has, declared or
// promoted from an embedded type, every method the interface and the
// workspace interfaces it embeds declare.
// shortcut: signatures are compared as goShape writes them, not as the type
// checker does; a call through an interface that
// embeds the declaring one (s Store; s.Find() of Finder) counts for every type
// satisfying Finder, upgrade by keeping the operand's interface on the
// relation; unknown methods of an external
// embedded interface are not required; the first MaxScroll methods of sym's
// name only.
func goVia(ctx context.Context, w *engine.Workspace, sym *parser.Symbol) (out []parser.Symbol) {
	hits, err := w.Scroll(ctx, store.Filter{Language: "go", Kinds: []parser.Kind{parser.KindMethod}, Name: sym.Name}, store.MaxScroll)
	if err != nil {
		return nil
	}
	var cands []parser.Symbol
	for _, h := range live(w, hits) {
		if h.Symbol.Metadata["interface"] == "true" && len(cands) < candidateLimit {
			cands = append(cands, h.Symbol)
		}
	}
	if len(cands) == 0 { // most methods: one scroll
		return nil
	}
	carriers := []string{ownerQN(sym)}
	for _, c := range inheritors(ctx, w, sym, candidateLimit) {
		carriers = append(carriers, c.QualifiedName)
	}
	g := newGoSets(ctx, w)
	for _, m := range cands {
		need := g.need(ownerQN(&m))
		if slices.ContainsFunc(carriers, func(t string) bool { return g.covers(t, need) }) {
			out = append(out, m)
		}
	}
	return out
}

// relOverrides is the Usage.Kind of the methods found by overriders; the index
// has no such relation.
const relOverrides = "overrides"

// overriders lists the methods that override or implement the method sym:
// those of the classes below its own, and for a Go interface those of the
// types that satisfy it. more: over candidateLimit exist.
func overriders(ctx context.Context, w *engine.Workspace, r *receivers, sym *parser.Symbol) (out []parser.Symbol, more bool) {
	if sym.Kind != parser.KindMethod || sym.Owner == "" || !overridable(sym) {
		return nil, false
	}
	seen := map[string]bool{sym.ID: true}
	add := func(m *parser.Symbol) {
		if m != nil && !seen[m.ID] && m.Metadata["interface"] != "true" {
			seen[m.ID] = true
			out = append(out, *m)
		}
	}
	switch sym.Language {
	case "go":
		if sym.Metadata["interface"] != "true" {
			return nil, false
		}
		for _, i := range r.class(ownerKey(sym)) {
			impls, _ := goImplementers(ctx, w, &i, store.MaxScroll)
			lone := len(newGoSets(ctx, w).need(i.QualifiedName)) < 2
			for _, c := range impls {
				if !lone || c.Module == sym.Module { // many types satisfy a one-method interface by chance
					add(r.member(typ{kind: tObj, qn: classKey(&c), cls: []parser.Symbol{c}}, sym.Name))
				}
			}
		}
	case "javascript", "php", "python":
		down, done := []string{ownerQN(sym)}, map[string]bool{ownerQN(sym): true}
		for len(down) > 0 && len(out) <= candidateLimit {
			q := down[0]
			down = down[1:]
			subs, err := w.Scroll(ctx, store.Filter{Language: sym.Language, Kinds: []parser.Kind{parser.KindClass, parser.KindInterface}, TargetQualifiedNames: []string{q}}, store.MaxScroll)
			if err != nil {
				return out, true
			}
			for _, h := range live(w, subs) {
				c := h.Symbol
				if done[c.QualifiedName] || !slices.ContainsFunc(c.Relations, func(l parser.Relation) bool {
					return (l.Kind == parser.RelExtends || l.Kind == parser.RelImplements) && l.TargetQualifiedName == q
				}) {
					continue
				}
				done[c.QualifiedName] = true
				down = append(down, c.QualifiedName)
				for _, m := range r.scroll("q:"+c.QualifiedName+"."+sym.Name, store.Filter{QualifiedName: c.QualifiedName + "." + sym.Name}) {
					if m.Kind == parser.KindMethod {
						add(&m)
					}
				}
			}
		}
	}
	if len(out) > candidateLimit {
		return out[:candidateLimit], true
	}
	return out, false
}

// goImplementers lists at most limit+1 workspace types that satisfy the Go
// interface sym, as goVia decides it: Go has no implements clause, so the
// index holds no relation for them.
// shortcut: the limits of goVia; the first MaxScroll methods of a name only.
// outside are the interfaces it embeds whose methods are not known: those from
// outside the workspace and those behind another name.
func goImplementers(ctx context.Context, w *engine.Workspace, sym *parser.Symbol, limit int) (out []parser.Symbol, outside []string) {
	if sym.Language != "go" || sym.Kind != parser.KindInterface {
		return nil, nil
	}
	g := newGoSets(ctx, w)
	need := g.need(sym.QualifiedName)
	var rare []parser.Symbol // the methods of the needed name that the fewest types have
	for i, m := range need {
		hits, err := w.Scroll(ctx, store.Filter{Language: "go", Kinds: []parser.Kind{parser.KindMethod}, Name: m.name}, store.MaxScroll)
		if err != nil {
			return nil, nil
		}
		var ms []parser.Symbol // an interface's too: a struct embedding that interface has the method
		for _, h := range live(w, hits) {
			ms = append(ms, h.Symbol)
		}
		if i == 0 || len(ms) < len(rare) {
			rare = ms
		}
	}
	seen := map[string]bool{}
	for _, m := range rare {
		types := []string{ownerQN(&m)}
		for _, c := range inheritors(ctx, w, &m, store.MaxScroll) {
			types = append(types, c.QualifiedName)
		}
		for _, t := range types {
			if seen[t] || len(out) > limit || !g.covers(t, need) {
				continue
			}
			seen[t] = true
			for _, s := range g.typ(t) {
				if s.Kind != parser.KindInterface { // an interface embedding it is an extends usage
					out = append(out, s)
					break
				}
			}
		}
	}
	return out, g.outside
}

// goMethod is a method an interface asks for; shape "" accepts any signature.
// pkg is set for an unexported name, which only its own package can implement.
type goMethod struct{ name, shape, pkg string }

// goSets answers questions about the method sets of a workspace's Go types;
// every scroll is done once.
type goSets struct {
	ctx     context.Context
	w       *engine.Workspace
	found   map[string][]parser.Symbol // scroll cache, by filter key
	known   map[goHas]bool
	outside []string // embedded interfaces need could not follow
}

type goHas struct {
	typ string
	goMethod
}

func newGoSets(ctx context.Context, w *engine.Workspace) *goSets {
	return &goSets{ctx: ctx, w: w, found: map[string][]parser.Symbol{}, known: map[goHas]bool{}}
}

func (g *goSets) scroll(key string, f store.Filter) []parser.Symbol {
	if v, ok := g.found[key]; ok {
		return v
	}
	var v []parser.Symbol
	if hits, err := g.w.Scroll(g.ctx, f, candidateLimit); err == nil {
		for _, h := range live(g.w, hits) {
			v = append(v, h.Symbol)
		}
	}
	g.found[key] = v
	return v
}

// typ is the symbol of the type qualified t, with its build-tagged variants.
func (g *goSets) typ(t string) []parser.Symbol {
	return g.scroll("t:"+t, store.Filter{Language: "go", QualifiedName: t})
}

// methods are the declarations of method n of type t itself.
func (g *goSets) methods(t, n string) []parser.Symbol {
	return g.scroll("m:"+t+"."+n, store.Filter{Language: "go", Kinds: []parser.Kind{parser.KindMethod}, QualifiedName: t + "." + n})
}

// has: type t declares method m or, when it declares none of that name, gets
// it from the types it embeds, the least deep one that declares the name.
func (g *goSets) has(t string, m goMethod) (v bool) {
	k := goHas{t, m}
	if v, ok := g.known[k]; ok {
		return v
	}
	defer func() { g.known[k] = v }()
	seen := map[string]bool{t: true}
	for level := []string{t}; len(level) > 0; {
		var next []string
		declared := false
		for _, t := range level {
			for _, s := range g.methods(t, m.name) {
				if m.pkg != "" && s.Module != m.pkg {
					continue
				}
				declared = true
				if shape := goShape(s.Signature); m.shape == "" || shape == "" || shape == m.shape {
					return true
				}
			}
			for _, s := range g.typ(t) {
				for _, r := range s.Relations {
					if q := r.TargetQualifiedName; r.Kind == parser.RelExtends && q != "" && !seen[q] {
						seen[q] = true
						next = append(next, q)
					}
				}
			}
		}
		if declared {
			return false
		}
		level = next
	}
	return false
}

// covers: type t has every method of need.
func (g *goSets) covers(t string, need []goMethod) bool {
	return !slices.ContainsFunc(need, func(m goMethod) bool { return !g.has(t, m) })
}

// need lists the methods of the interface qualified qn and those of the
// workspace interfaces it embeds.
func (g *goSets) need(qn string) (need []goMethod) {
	iface := func(qn string) []parser.Symbol {
		return g.scroll("i:"+qn, store.Filter{Language: "go", Kinds: []parser.Kind{parser.KindInterface}, QualifiedName: qn})
	}
	seen := map[string]bool{}
	queue := iface(qn)
	for len(queue) > 0 && len(seen) < candidateLimit {
		i := queue[0]
		queue = queue[1:]
		if seen[i.ID] {
			continue
		}
		seen[i.ID] = true
		if i.Kind != parser.KindInterface { // type Reader = io.Reader
			g.skip(i.QualifiedName)
			continue
		}
		if ns := i.Metadata["methods"]; ns != "" {
			for _, n := range strings.Split(ns, ",") {
				m := goMethod{name: n}
				// a generic interface's T is another type in each implementation
				if ds := g.methods(i.QualifiedName, n); len(ds) == 1 && !strings.Contains(i.Signature, i.Name+"[") {
					m.shape = goShape(ds[0].Signature)
				}
				if !token.IsExported(n) {
					m.pkg = i.Module
				}
				need = append(need, m)
			}
		}
		for _, r := range i.Relations {
			switch {
			case r.Kind != parser.RelExtends:
			case r.TargetID != "":
				queue = append(queue, g.scroll("id:"+r.TargetID, store.Filter{IDs: []string{r.TargetID}})...)
			case r.TargetQualifiedName != "":
				up := iface(r.TargetQualifiedName)
				if queue = append(queue, up...); len(up) == 0 {
					g.skip(r.TargetQualifiedName)
				}
			case r.TargetName == "error":
				need = append(need, goMethod{name: "Error", shape: "func() string"})
			}
		}
	}
	return need
}

// skip notes an embedded interface whose methods are not known.
func (g *goSets) skip(qn string) {
	if !slices.Contains(g.outside, qn) {
		g.outside = append(g.outside, qn)
	}
}

var (
	goQualifier = regexp.MustCompile(`\b\w+\.`)
	goAliases   = strings.NewReplacer("interface{}", "any", "uint8", "byte", "int32", "rune")
)

// goShape writes the parameter and result types of a Go method, from its
// declaration or its line in an interface, without names and package
// qualifiers: "func(Context, *Task) error". "" for one that does not parse
// and for a method of a generic type, whose T is any type.
func goShape(sig string) string {
	src := "package p; type i interface{ " + sig + " }"
	if strings.HasPrefix(sig, "func") {
		src = "package p; " + sig
	}
	f, err := goparser.ParseFile(token.NewFileSet(), "", src, goparser.SkipObjectResolution)
	if err != nil || len(f.Decls) != 1 {
		return ""
	}
	var ft *ast.FuncType
	switch d := f.Decls[0].(type) {
	case *ast.FuncDecl:
		if d.Recv != nil && strings.Contains(types.ExprString(d.Recv.List[0].Type), "[") {
			return ""
		}
		ft = d.Type
	case *ast.GenDecl:
		ms := d.Specs[0].(*ast.TypeSpec).Type.(*ast.InterfaceType).Methods.List
		if len(ms) != 1 {
			return ""
		}
		ft, _ = ms[0].Type.(*ast.FuncType)
	}
	if ft == nil {
		return ""
	}
	ast.Inspect(ft, func(n ast.Node) bool { // "a, b int" becomes "int, int", in function-typed parameters too
		if t, ok := n.(*ast.FuncType); ok {
			for _, l := range []*ast.FieldList{t.Params, t.Results} {
				if l == nil {
					continue
				}
				var fields []*ast.Field
				for _, p := range l.List {
					for range max(1, len(p.Names)) {
						fields = append(fields, &ast.Field{Type: p.Type})
					}
				}
				l.List = fields
			}
		}
		return true
	})
	return goAliases.Replace(goQualifier.ReplaceAllString(types.ExprString(ft), ""))
}

// usedMembers names the members of an unused constant or variable (an object
// of functions, as "export const api = { list: ... }") that something calls,
// at most 10: zero usages of the object must not read as dead code.
func usedMembers(ctx context.Context, w *engine.Workspace, sym *parser.Symbol, total int) (used []string) {
	if total > 0 || (sym.Kind != parser.KindConstant && sym.Kind != parser.KindVariable) {
		return nil
	}
	hits, err := w.Scroll(ctx, store.Filter{FilePath: sym.FilePath}, store.MaxScroll)
	if err != nil {
		return nil
	}
	for _, h := range hits {
		rest, ok := strings.CutPrefix(h.Symbol.QualifiedName, sym.QualifiedName+".")
		if !ok || len(used) == 10 {
			continue
		}
		refs, _, _ := referrers(ctx, w, &h.Symbol, 20)
		if slices.ContainsFunc(refs, func(c parser.Symbol) bool { // a call bound by name only may be another symbol's
			return slices.ContainsFunc(c.Relations, func(r parser.Relation) bool {
				return (r.TargetID == h.Symbol.ID || r.TargetQualifiedName == h.Symbol.QualifiedName) && exactRel(r, h.Symbol.QualifiedName)
			})
		}) {
			used = append(used, sym.Name+"."+rest)
		}
	}
	sort.Strings(used)
	return used
}

// referrers lists at most limit symbols with a relation to sym, by target
// id and by target qualified name, deduplicated; cut says there were more.
// The limit counts live symbols: when files gone from disk took rows of a
// full scroll, it scrolls again up to MaxScroll.
func referrers(ctx context.Context, w *engine.Workspace, sym *parser.Symbol, limit int) (out []parser.Symbol, cut bool, err error) {
	limit = min(limit, store.MaxScroll-1) // one more than limit must fit a Scroll, or cut is never seen
	for n := limit + 1; ; n = store.MaxScroll {
		byID, err := w.Scroll(ctx, store.Filter{TargetIDs: []string{sym.ID}}, n)
		if err != nil {
			return nil, false, err
		}
		full, rows := len(byID) == n, len(byID)
		// A qualified name shared with another language's symbol is not this
		// one's: as the index resolves, code never calls across languages
		// (docs and html link into code on purpose). Each language is its own
		// scroll, so another language's rows never fill the cap.
		for _, l := range slices.Compact([]string{sym.Language, "docs", "html"}) {
			hs, err := w.Scroll(ctx, store.Filter{Language: l, TargetQualifiedNames: []string{sym.QualifiedName}}, n)
			if err != nil {
				return nil, false, err
			}
			full, rows = full || len(hs) == n, rows+len(hs)
			byID = append(byID, hs...)
		}
		alive := live(w, byID)
		// rows past a full scroll were not seen: dropped ones leave room for them
		unseen := full && len(alive) < rows
		if unseen && n < store.MaxScroll {
			continue
		}
		seen := map[string]bool{}
		for _, h := range alive {
			if !seen[h.Symbol.ID] {
				seen[h.Symbol.ID] = true
				out = append(out, h.Symbol)
			}
		}
		if len(out) > limit {
			return out[:limit], true, nil
		}
		return out, unseen, nil
	}
}

// exactRel says whether r links to the symbol qualified qn by its qualified
// name: it names qn itself (build-tagged variants), or the index matched its
// qualified name. A relation bound by the name alone is a guess (by_name).
func exactRel(r parser.Relation, qn string) bool {
	return r.Resolution == parser.ResolutionExact || (r.TargetQualifiedName != "" && r.TargetQualifiedName == qn)
}

func lineText(lines []string, n int) string {
	if n < 1 || n > len(lines) {
		return ""
	}
	s := strings.TrimSpace(lines[n-1])
	if len(s) > callLineCap {
		i := callLineCap
		for i > 0 && !utf8.RuneStart(s[i]) {
			i--
		}
		s = s[:i] + "…"
	}
	return s
}

// ---- rag_call_hierarchy ----

// HierarchyInput is the input of rag_call_hierarchy.
type HierarchyInput struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Required: absolute path of the repository root (the directory with .git; without git, the one with go.mod, package.json, ...), never a subdirectory."`
	Symbol        string `json:"symbol" jsonschema:"As in rag_find_usages."`
	Direction     string `json:"direction,omitempty" jsonschema:"incoming (callers), outgoing (callees) or both; default incoming."`
	Depth         int    `json:"depth,omitempty" jsonschema:"Levels to expand, default 2, max 4."`
	FilePath      string `json:"file_path,omitempty" jsonschema:"File that defines the symbol, when several share the name."`
}

// Node is one caller or callee in the hierarchy.
type Node struct {
	Candidate
	ByName      bool   `json:"by_name,omitempty"`      // linked by name only: the receiver's type is unknown, check it
	Via         string `json:"via,omitempty"`          // calls this interface's method (qualified name), which the parent implements
	TypeChecked bool   `json:"type_checked,omitempty"` // linked by the receiver's type as the source shows it, as in rag_find_usages
	ref         string // plainRef
}

// Group is one symbol and what calls it or what it calls. A list of groups,
// level by level, keeps the answer's start useful where a client cuts it: in a
// nested tree one busy branch hid all the others.
type Group struct {
	CallersOf string `json:"callers_of,omitempty"`
	CalleesOf string `json:"callees_of,omitempty"`
	FilePath  string `json:"file_path"`
	Callers   []Node `json:"callers,omitempty"`
	Callees   []Node `json:"callees,omitempty"`
	ref       string // plainRef of the symbol
}

type walker struct {
	w       *engine.Workspace
	visited map[string]bool
	nodes   int
	cut     bool // a node's callers were cut at candidateLimit
	open    int  // calls of the asked symbol's name left open
	last    int  // symbols of the last level, not followed
	guessed bool // a node is linked by its name only
	recv    *receivers
	ends    []string // symbols without a known caller, whose name has open calls
	err     error
}

const (
	maxEnds  = 20 // chains that may go on which an answer names
	endCalls = 3  // likely calls shown for each
)

// end notes a symbol nobody is known to call while calls of its name are left
// open whose receiver is of a class above its own or named like its class.
func (wk *walker) end(sym *parser.Symbol, open []pending) {
	n, shown := 0, []string{}
	for _, p := range open {
		if isTestFile(p.caller.FilePath) || !p.likely && !p.above {
			continue
		}
		if n++; n <= endCalls {
			shown = append(shown, row(fmt.Sprintf("%s:%d %s: %s", relPath(wk.w.Root, p.caller.FilePath), p.rel.Line, plainRef(&p.caller), lineText(readLines(wk.w.Root, p.caller.FilePath), p.rel.Line)),
				when(p.likely, "likely"), prefixed("a ", p.typ)))
		}
	}
	if n > 0 {
		wk.ends = append(wk.ends, strings.Join(append([]string{fmt.Sprintf("%s:%d %s: %d likely calls", relPath(wk.w.Root, sym.FilePath), sym.StartLine, plainRef(sym), n)}, shown...), "; "))
	}
}

func (t *tools) callHierarchy(ctx context.Context, req *mcp.CallToolRequest, in HierarchyInput) (*mcp.CallToolResult, any, error) {
	if strings.TrimSpace(in.Symbol) == "" {
		return fail("symbol is empty: pass the name or qualified name of the function")
	}
	switch in.Direction {
	case "":
		in.Direction = "incoming"
	case "incoming", "outgoing", "both":
	default:
		return fail("direction must be incoming, outgoing or both")
	}
	if in.Depth <= 0 {
		in.Depth = 2
	}
	asked := in.Depth
	in.Depth = min(in.Depth, maxDepth)
	w, res := t.openLookup(ctx, req, in.WorkspaceRoot)
	if res != nil {
		return res, nil, nil
	}
	g := t.startGrep(ctx, w.Root, "", in.Symbol, grepHits)
	defer g.stop()
	sym, note, res := resolveSymbol(ctx, w, in.Symbol, in.FilePath, g)
	if res != nil {
		return res, nil, nil
	}
	data := map[string]any{"symbol": toCandidate(*sym), "direction": in.Direction, "depth": in.Depth}
	var msg []string
	if note != "" {
		msg = append(msg, note)
	}
	for _, dir := range []string{"incoming", "outgoing"} {
		if in.Direction != "both" && in.Direction != dir {
			continue
		}
		wk := &walker{w: w, visited: map[string]bool{sym.ID: true}, nodes: 1, recv: newReceivers(ctx, w)}
		groups := wk.walk(ctx, *sym, dir == "incoming", in.Depth)
		if wk.err != nil {
			return lookupErr(ctx, w, wk.err)
		}
		data[dir] = groupRows(groups)
		direct := 0
		if len(groups) > 0 {
			direct = len(groups[0].Callers) + len(groups[0].Callees)
		}
		if dir == "incoming" {
			msg = append(msg, fmt.Sprintf("incoming: %d direct callers, then theirs, level by level; callers in test files come last", direct))
		} else {
			msg = append(msg, fmt.Sprintf("outgoing: %d direct callees", direct))
		}
		if wk.guessed {
			msg = append(msg, "by name marks a link made by the name only, check it; the others are confirmed")
		}
		switch {
		case wk.last > 0 && asked > maxDepth:
			msg = append(msg, fmt.Sprintf("depth %d was cut to %d, the most: %d symbols of the last level were not followed, ask again with one of them as symbol", asked, maxDepth, wk.last))
		case wk.last > 0 && dir == "incoming":
			msg = append(msg, fmt.Sprintf("the callers of the %d symbols of the last level are not looked up", wk.last))
		}
		if n := len(wk.ends); n > 0 {
			data["open_ends"] = wk.ends[:min(n, maxEnds)]
			msg = append(msg, fmt.Sprintf("%d chains may go on: the last symbol has no confirmed caller but likely ones, see data.open_ends", n))
		}
		if wk.nodes >= maxNodes {
			msg = append(msg, fmt.Sprintf("%s capped at %d nodes", dir, maxNodes))
			data[dir+"_truncated"] = true
		}
		if wk.cut {
			msg = append(msg, fmt.Sprintf("some %s nodes list only their first %d callers", dir, candidateLimit))
			data[dir+"_truncated"] = true
		}
		if wk.open > 0 {
			msg = append(msg, fmt.Sprintf("not in this tree: %s, rag_find_usages lists them", openCalls(sym, wk.open)))
		}
	}
	if !fullRows {
		data["symbol"] = shortCandidate(w.Root, sym)
	}
	return reply("ok", strings.Join(msg, "; "), data, w)
}

// testsLast orders two files: code before tests.
func testsLast(a, b string) int {
	switch x, y := isTestFile(a), isTestFile(b); {
	case x && !y:
		return 1
	case y && !x:
		return -1
	}
	return 0
}

// relPath is path from the root of the workspace, or path when it is not in it.
func relPath(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return path
}

// walk lists the hierarchy level by level, the code first and what test files
// call after it, so the node cap drops the deepest callers in tests first and
// never a direct caller.
func (wk *walker) walk(ctx context.Context, sym parser.Symbol, incoming bool, depth int) []Group {
	type item struct {
		sym   parser.Symbol
		depth int
	}
	type batch struct {
		of    item
		nodes []Node
		syms  []parser.Symbol
	}
	groups := []Group{}
	queue, testQueue := []item{{sym, depth}}, []item{}
	list := func(b batch) { // adds a group, up to the cap, and queues its symbols
		g := Group{FilePath: relPath(wk.w.Root, b.of.sym.FilePath), ref: plainRef(&b.of.sym)}
		n := min(len(b.nodes), maxNodes-wk.nodes)
		if n <= 0 {
			return
		}
		if incoming {
			g.CallersOf, g.Callers = b.of.sym.QualifiedName, b.nodes[:n]
		} else {
			g.CalleesOf, g.Callees = b.of.sym.QualifiedName, b.nodes[:n]
		}
		groups = append(groups, g)
		wk.nodes += n
		for i, s := range b.syms[:n] {
			wk.guessed = wk.guessed || b.nodes[i].ByName
			if !wk.visited[s.ID] { // else expanded elsewhere: listed, not re-walked
				wk.visited[s.ID] = true
				if isTestFile(s.FilePath) {
					testQueue = append(testQueue, item{s, b.of.depth - 1})
				} else {
					queue = append(queue, item{s, b.of.depth - 1})
				}
			}
		}
	}
	var tests []batch // listed after the code of every level: a function with 50 tests filled the node cap
	for len(queue)+len(tests)+len(testQueue) > 0 && wk.err == nil && wk.nodes < maxNodes {
		if len(queue) == 0 {
			late := tests
			tests = nil
			for _, b := range late {
				list(b)
			}
			if len(late) == 0 {
				queue, testQueue = testQueue, nil
			}
			continue
		}
		it := queue[0]
		queue = queue[1:]
		if it.depth == 0 {
			wk.last++
			continue
		}
		root := it.sym.ID == sym.ID
		next, exact, via, inferred := wk.next(ctx, it.sym, incoming, root)
		all := batch{of: it, syms: next}
		code := len(next)
		for i, s := range next {
			k := twinOf(&s)
			n := Node{Candidate: toCandidate(s), ByName: !exact[k] && !inferred[k], Via: via[k], TypeChecked: !exact[k] && inferred[k], ref: plainRef(&s)}
			n.ID, n.FilePath = "", relPath(wk.w.Root, s.FilePath) // up to maxNodes of them: short ones
			all.nodes = append(all.nodes, n)
			if code == len(next) && isTestFile(s.FilePath) {
				code = i // next has the tests last
			}
		}
		if root || isTestFile(it.sym.FilePath) {
			code = len(next) // the direct callers stay together
		}
		list(batch{it, all.nodes[:code], next[:code]})
		if code < len(next) {
			tests = append(tests, batch{it, all.nodes[code:], next[code:]})
		}
	}
	return groups
}

// next lists sym's neighbours, sorted, twins merged: the symbols referring
// to it (incoming) or the resolved targets of its own relations (outgoing),
// which of them are linked by a qualified name, and which only call an
// interface's method sym implements (via, as in rag_find_usages), and which
// the source links (inferred).
func (wk *walker) next(ctx context.Context, sym parser.Symbol, incoming, root bool) ([]parser.Symbol, map[twinKey]bool, map[twinKey]string, map[twinKey]bool) {
	var next []parser.Symbol
	inferred := map[twinKey]bool{}
	exact := map[twinKey]bool{} // linked by at least one relation naming a qualified name
	via := map[twinKey]string{}
	if incoming {
		sym := *vueDefault(ctx, wk.w, &sym) // as rag_find_usages answers for a component's name
		ps, _, err := unresolved(ctx, wk.w, &sym)
		if err != nil {
			wk.err = err
			return nil, nil, nil, nil
		}
		var links verdicts
		var yes, open []pending
		direct := map[twinKey]bool{}
		seen := map[string]bool{} // one limit for distinct direct and via callers
		for i, m := range append([]viaMethod{{Symbol: sym}}, viaMethods(ctx, wk.w, &sym)...) {
			callers, cut, err := m.callers(ctx, wk.w, candidateLimit)
			if err != nil {
				wk.err = err
				return nil, nil, nil, nil
			}
			if i == 0 {
				callers, links, yes, open = wk.recv.check(&sym, callers, ps)
				if wk.err = ctx.Err(); wk.err != nil {
					return nil, nil, nil, nil
				}
			}
			callers, dropped := keepWithin(callers, seen, candidateLimit)
			wk.cut = wk.cut || cut || dropped
			next = append(next, callers...)
			bound := targets(&m.Symbol)
			for _, c := range callers {
				k := twinOf(&c)
				if i > 0 && !direct[k] {
					via[k] = ownerQN(&m.Symbol)
				}
				for j, r := range c.Relations {
					if i == 0 && bound(r) {
						switch v, ok := links.yes[linkKey{c.ID, j}]; {
						case links.wrong[linkKey{c.ID, j}]:
						case ok && v != "":
							inferred[k], via[k] = true, v
						default:
							inferred[k], direct[k] = inferred[k] || ok, true
						}
					}
					if (r.TargetID == m.ID || r.TargetQualifiedName == m.QualifiedName) && exactRel(r, m.QualifiedName) {
						exact[twinOf(&c)] = true
					}
				}
			}
		}
		tags, _, err := vueTags(ctx, wk.w, &sym, candidateLimit) // by name: never marked exact
		if err != nil {
			wk.err = err
			return nil, nil, nil, nil
		}
		tags, dropped := keepWithin(tags, seen, candidateLimit)
		wk.cut = wk.cut || dropped
		next = append(next, tags...)
		for k := range direct {
			delete(via, k)
		}
		if root {
			wk.open = len(open)
		} else if len(next)+len(yes) == 0 && !isTestFile(sym.FilePath) {
			wk.end(&sym, open)
		}
		listed := map[string]bool{} // a function may hold hundreds of these calls
		for _, s := range next {
			listed[s.ID] = true
		}
		for _, p := range yes {
			if !listed[p.caller.ID] {
				kept, dropped := keepWithin([]parser.Symbol{p.caller}, seen, candidateLimit)
				if wk.cut = wk.cut || dropped; dropped {
					continue
				}
				listed[p.caller.ID] = true
				next = append(next, kept...)
			}
			k := twinOf(&p.caller)
			inferred[k] = true
			if p.via == "" {
				direct[k] = true
				delete(via, k)
			} else if !direct[k] {
				via[k] = p.via
			}
		}
	} else {
		// An ambiguous call naming a qualified name (build-tagged variants
		// of one function) lists every variant, as incoming does.
		target := func(r parser.Relation) (store.Filter, string, int) {
			if r.TargetID == "" && r.Resolution == parser.ResolutionAmbiguous && r.TargetQualifiedName != "" {
				return store.Filter{QualifiedName: r.TargetQualifiedName}, "qn:" + r.TargetQualifiedName, candidateLimit
			}
			return store.Filter{IDs: []string{r.TargetID}}, r.TargetID, 1
		}
		exactKey := map[string]bool{}
		for _, r := range sym.Relations {
			if _, key, _ := target(r); r.Kind == parser.RelCall && (r.Resolution == parser.ResolutionExact || strings.HasPrefix(key, "qn:")) {
				exactKey[key] = true
			}
		}
		seen := map[string]bool{}
		for _, r := range sym.Relations {
			f, key, n := target(r)
			if r.Kind != parser.RelCall || key == "" || seen[key] {
				continue
			}
			seen[key] = true
			hits, err := wk.w.Scroll(ctx, f, n)
			if t := hits; err == nil && r.TargetID != "" && len(t) == 1 && t[0].Symbol.Kind != parser.KindChunk && t[0].Symbol.QualifiedName != "" {
				// The target's twins (a getter and its setter) carry calls of their own.
				k := twinOf(&t[0].Symbol)
				hits, err = wk.w.Scroll(ctx, store.Filter{QualifiedName: t[0].Symbol.QualifiedName, FilePath: t[0].Symbol.FilePath}, candidateLimit)
				hits = slices.DeleteFunc(hits, func(h store.Hit) bool { return twinOf(&h.Symbol) != k })
			}
			if err != nil {
				wk.err = err
				return nil, nil, nil, nil
			}
			for _, h := range live(wk.w, hits) {
				if r.Resolution == parser.ResolutionUnique {
					kept, links, _, _ := wk.recv.check(&h.Symbol, []parser.Symbol{sym}, nil)
					if len(links.wrong) > 0 && len(kept) == 0 {
						continue // every call of that name here is on another type
					}
					for _, via := range links.yes {
						if via == "" {
							inferred[twinOf(&h.Symbol)] = true
						}
					}
				}
				// As the index resolves: code never calls across languages.
				if r.TargetID != "" || h.Symbol.Language == sym.Language || sym.Language == "docs" || sym.Language == "html" {
					next = append(next, h.Symbol)
					if exactKey[key] {
						exact[twinOf(&h.Symbol)] = true
					}
				}
			}
		}
	}
	next = mergeTwins(next, func(s *parser.Symbol) *parser.Symbol { return s })
	slices.SortFunc(next, func(a, b parser.Symbol) int {
		return cmp.Or(testsLast(a.FilePath, b.FilePath), cmp.Compare(a.QualifiedName, b.QualifiedName))
	})
	return next, exact, via, inferred
}
