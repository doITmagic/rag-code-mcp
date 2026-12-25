package parser

import (
	"bytes"
	"fmt"
	"slices"
	"sync"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Tree-sitter helpers, used by every analyzer but golang and docs. Parsers are
// pooled per grammar, so analyzers stay stateless and concurrent calls never
// share a *gotreesitter.Parser.

// parseTimeoutMicros bounds one parse. Error recovery in gotreesitter is
// quadratic on cascades of unclosed brackets, so garbage that passes the
// indexer's binary check could otherwise run for minutes, and take 1 GB. A
// source over largeSource gets 4 times as long. Of 929 files over 24 KB of
// local projects no hand-written one took more than 0.44 s on a slow core of a
// desktop; bundles take up to 8 s. A variable for the tests, 15 times slower
// with -race.
var parseTimeoutMicros uint64 = 3 * 1000 * 1000

const (
	largeSource = 256 << 10
	// MaxSource is the largest source file the index takes, and the largest
	// module an analyzer reads to follow a re-export.
	MaxSource = 1 << 20
)

// ParseMemoryBudget bounds the memory of one parse; the library default is
// 512 MiB. A parse that needs more is done again by an older engine of the
// library, which loses declarations and reports nothing. 2,355 files of 24 KB
// to 1 MB from real projects give the same symbols at 64, 128 and 512 MiB; 28
// of them lose some or all at 16 MiB. PHP encoding tables peak at 240 MB of
// heap under this value and at 767 MB under 512 MiB.
// shortcut: over 400 KB of nothing but nested literals loses its declarations.
const ParseMemoryBudget = 128 << 20

// maxNesting is how deep the brackets of a file whose parse has errors may
// nest. Error recovery on a cascade of unclosed ones returns a tree without
// the file's declarations, so such a file is refused. Brackets inside strings
// and comments count, which is why a file that parses clean is never refused:
// a valid test of 149 KB has 2381, from terminal escapes ("\x1b[31m").
const maxNesting = 1000

// CheckNesting refuses a file with syntax errors whose brackets nest deeper
// than maxNesting.
func CheckNesting(grammar string, src []byte) error {
	if n := nesting(src); n > maxNesting {
		return fmt.Errorf("parser: %s: not parsed: syntax errors and brackets nested %d deep (limit %d)", grammar, n, maxNesting)
	}
	return nil
}

// nestingGuarded are the grammars the empty tree was measured on. Brackets mean
// nothing to the others (html), where a real 563 KB page nests 742 deep.
var nestingGuarded = map[string]bool{
	"php": true, "python": true, "javascript": true,
	"typescript": true, "tsx": true, "gdscript": true,
}

// nesting is the deepest count of (, [ and { open at once while reading src,
// strings and comments included.
func nesting(src []byte) int {
	depth, deepest := 0, 0
	for _, c := range src {
		switch c {
		case '(', '[', '{':
			depth++
			deepest = max(deepest, depth)
		case ')', ']', '}':
			depth = max(depth-1, 0)
		}
	}
	return deepest
}

// pooledSource is the largest source whose buffers are kept for the next
// parse. A parser and a tree arena stay as large as the largest file they held
// (over 100 MB for a minified bundle), so those of a larger file are dropped.
const pooledSource = 32 << 10

var (
	poolMu sync.Mutex
	pools  = map[string]*gotreesitter.ParserPool{}
)

// grammar returns the registered grammar entry for a name such as "python",
// "php", "blade", "vue", "gdscript", "markdown".
func grammar(name string) (*grammars.LangEntry, error) {
	e := grammars.DetectLanguageByName(name)
	if e == nil {
		return nil, fmt.Errorf("parser: no tree-sitter grammar named %q", name)
	}
	return e, nil
}

func pool(name string) (*gotreesitter.ParserPool, *gotreesitter.Language, error) {
	e, err := grammar(name)
	if err != nil {
		return nil, nil, err
	}
	poolMu.Lock()
	defer poolMu.Unlock()
	p, ok := pools[name]
	if !ok {
		p = newPool(e.Language(), 0)
		pools[name] = p
	}
	return p, p.Language(), nil
}

// newPool returns a pool for sources of up to size bytes.
func newPool(lang *gotreesitter.Language, size int) *gotreesitter.ParserPool {
	timeout := parseTimeoutMicros
	if size > largeSource {
		timeout *= 4
	}
	return gotreesitter.NewParserPool(lang, gotreesitter.WithParserPoolTimeoutMicros(timeout),
		gotreesitter.WithParserPoolMemoryBudgetBytes(ParseMemoryBudget))
}

// ParseTree parses src with the named grammar. The returned Language is
// needed for Node.Type and Node.ChildByFieldName. The caller gives the tree
// back with ReleaseTree.
func ParseTree(grammar string, src []byte) (*gotreesitter.Tree, *gotreesitter.Language, error) {
	p, lang, err := pool(grammar)
	if err != nil {
		return nil, nil, err
	}
	// The lexer ends the file at a raw NUL byte, which is valid inside a regex
	// or a template literal: parse a copy with spaces instead, offsets unchanged.
	if bytes.IndexByte(src, 0) >= 0 {
		src = bytes.ReplaceAll(src, []byte{0}, []byte{' '})
	}
	// The timeout does not stop all of error recovery, and that is quadratic
	// in the depth: 1 MB of unclosed brackets in a .js file ran for over 3
	// minutes. The limit is above maxNesting because nothing tells here if the
	// file is valid.
	if len(src) > largeSource && nestingGuarded[grammar] {
		if n := nesting(src); n > 10*maxNesting {
			return nil, nil, fmt.Errorf("parser: %s: not parsed: brackets nested %d deep (limit %d)", grammar, n, 10*maxNesting)
		}
	}
	if len(src) > pooledSource {
		p = newPool(lang, len(src)) // a parser of its own, garbage when the parse ends
	}
	t, err := p.Parse(src)
	if err != nil {
		return nil, nil, fmt.Errorf("parser: %s: %w", grammar, err)
	}
	// A parse the timeout cut short holds part of the file at best: an error,
	// so the file counts as failed and is tried again, instead of being
	// indexed as empty.
	if r := t.ParseStopReason(); r == gotreesitter.ParseStopTimeout {
		ReleaseTree(t)
		return nil, nil, fmt.Errorf("parser: %s: parse stopped: %s", grammar, r)
	}
	// For other sources the parse comes first: ParseMemoryBudget and the timeout
	// bound it, and only it tells brackets in a string from unclosed ones.
	if nestingGuarded[grammar] && t.RootNode().HasError() {
		if err := CheckNesting(grammar, src); err != nil {
			ReleaseTree(t)
			return nil, nil, err
		}
	}
	return t, lang, nil
}

// ReleaseTree gives back the memory of a tree; no node of it may be used after.
func ReleaseTree(t *gotreesitter.Tree) {
	big := len(t.Source()) > pooledSource
	t.Release()
	if big {
		gotreesitter.DrainArenaPools()
	}
}

// importMu lets one imported module be parsed at a time. The caller's own file
// holds the index's parse budget meanwhile, so one budget for both would
// deadlock.
var importMu sync.Mutex

// ParseImported is ParseTree for a module that the analyzer of another file
// reads (a re-export).
func ParseImported(grammar string, src []byte) (*gotreesitter.Tree, *gotreesitter.Language, error) {
	importMu.Lock() // held for one parse, never nested
	defer importMu.Unlock()
	return ParseTree(grammar, src)
}

// Swallowed returns an error when error recovery hid a declaration: one of
// the keyword tokens (class, def, function, func) lies inside an ERROR node.
// An analyzer that found no symbol calls it, so a file whose break shredded
// its class counts as failed instead of being indexed as empty.
func Swallowed(grammar string, root *gotreesitter.Node, lang *gotreesitter.Language, keywords ...string) error {
	var hidden func(n *gotreesitter.Node, inErr bool) bool
	hidden = func(n *gotreesitter.Node, inErr bool) bool {
		if !inErr && !n.HasError() {
			return false
		}
		if inErr && slices.Contains(keywords, n.Type(lang)) {
			return true
		}
		inErr = inErr || n.IsError()
		return slices.ContainsFunc(n.Children(), func(ch *gotreesitter.Node) bool { return hidden(ch, inErr) })
	}
	if hidden(root, false) {
		return fmt.Errorf("parser: %s: not parsed: syntax errors left no declaration", grammar)
	}
	return nil
}

// Walk visits every named node depth-first. Return false from fn to skip the
// node's children.
func Walk(n *gotreesitter.Node, fn func(n *gotreesitter.Node) bool) {
	if n == nil {
		return
	}
	if !fn(n) {
		return
	}
	for _, ch := range NamedChildren(n) {
		Walk(ch, fn)
	}
}

// NamedChildren returns the named children of n in order. Use it instead of
// NamedChildCount/NamedChild loops: gotreesitter rescans every child on each
// of those calls, which makes such loops quadratic in the number of siblings.
func NamedChildren(n *gotreesitter.Node) []*gotreesitter.Node {
	if n == nil {
		return nil
	}
	all := n.Children()
	out := make([]*gotreesitter.Node, 0, len(all))
	for _, ch := range all {
		if ch.IsNamed() {
			out = append(out, ch)
		}
	}
	// Error recovery may wrap a whole broken file in one ERROR node: the
	// declarations it completed are inside. Only those starting at column 0
	// are surely top-level; an indented one may be a method of a class the
	// error swallowed, which would come out with a wrong owner and kind.
	// shortcut: a top-level declaration after another on the same line
	// (minified code) is lost in such a file; fine while it is mid-edit.
	if len(out) == 1 && out[0].IsError() && n.Parent() == nil {
		errNode := out[0]
		out = out[:0]
		for _, ch := range NamedChildren(errNode) {
			if ch.StartPoint().Column == 0 && !ch.IsError() {
				out = append(out, ch)
			}
		}
	}
	return out
}

// Field returns the child for a field name, or nil.
func Field(n *gotreesitter.Node, lang *gotreesitter.Language, field string) *gotreesitter.Node {
	if n == nil {
		return nil
	}
	return n.ChildByFieldName(field, lang)
}

// Text returns the source text of a node, "" for nil.
func Text(n *gotreesitter.Node, src []byte) string {
	if n == nil {
		return ""
	}
	return n.Text(src)
}

// Lines returns 1-based start and end lines of a node.
func Lines(n *gotreesitter.Node) (int, int) {
	if n == nil {
		return 0, 0
	}
	return int(n.StartPoint().Row) + 1, int(n.EndPoint().Row) + 1
}

// ReleaseParsers drops the pooled parsers, the tree-sitter arenas and the
// decoded grammars (2 to 5 MB each, about 12 ms to decode again). Call it when
// no parse is due soon; debug.FreeOSMemory then hands the memory back to the OS.
func ReleaseParsers() {
	poolMu.Lock()
	pools = map[string]*gotreesitter.ParserPool{}
	poolMu.Unlock()
	gotreesitter.DrainArenaPools()
	grammars.PurgeEmbeddedLanguageCache()
}
