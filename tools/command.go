package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	commandBudget = 28_000 // bytes of one answer: a terminal tool cuts at about 30,000
	showSame      = 3      // symbols of one name shown with their code
	showLines     = 250    // lines of one function
	classLines    = 120    // a longer class is shown as its head and a list of its members
	showUses      = 12     // callers listed under a symbol
)

// Commands are the verbs of Command, for the usage text.
const Commands = `ragcode show NAME...     the code of functions, methods, types, and who uses each; also FILE (its outline) and FILE:10-40
ragcode uses NAME...     every reference, resolved through types and imports
ragcode callers NAME...  the callers, also through other functions, 4 levels up
ragcode find "TEXT"...   search by meaning, words or exact code`

// Command answers one terminal command about the workspace at root, as plain
// text: an agent asks for several names in one go, next to its other commands.
func Command(ctx context.Context, e *engine.Engine, cfg config.Config, root, verb string, args []string) (string, error) {
	t := &tools{e: e, cfg: cfg, started: time.Now()}
	w, err := e.Workspace(root)
	if err != nil {
		return "", err
	}
	if len(args) == 0 {
		return "", fmt.Errorf("nothing to look for\n%s", Commands)
	}
	for _, a := range args {
		if verb != "find" && strings.HasPrefix(a, "-") {
			return "", fmt.Errorf("%s: a command takes no options\n%s", a, Commands)
		}
	}
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "command"}}
	var one func(string) string
	switch verb {
	case "show":
		one = func(a string) string { return t.show(ctx, req, w, a) }
	case "uses":
		one = func(a string) string {
			file, name := fileAndName(w.Root, a)
			return plain(t.findUsages(ctx, req, UsagesInput{WorkspaceRoot: root, Symbol: name, FilePath: file}))
		}
	case "callers":
		one = func(a string) string {
			file, name := fileAndName(w.Root, a)
			return plain(t.callHierarchy(ctx, req, HierarchyInput{WorkspaceRoot: root, Symbol: name, FilePath: file, Depth: 4}))
		}
	case "find":
		one = func(a string) string {
			return plain(t.search(ctx, req, SearchInput{WorkspaceRoot: root, Query: a}))
		}
	default:
		return "", fmt.Errorf("unknown command %q\n%s", verb, Commands)
	}
	var b strings.Builder
	for i, a := range args {
		if b.Len() > commandBudget {
			fmt.Fprintf(&b, "\nthe answer is full; ask again for: %s\n", strings.Join(args[i:], " "))
			break
		}
		if verb != "show" && len(args) > 1 {
			fmt.Fprintf(&b, "== %s\n", a)
		}
		b.WriteString(strings.TrimRight(one(a), "\n") + "\n")
	}
	return b.String(), nil
}

var fileArg = regexp.MustCompile(`^(.+?)(?::(\d+)(?:-(\d+))?)?$`)

// fileAndName splits path/file.go:Name, as the answers write a symbol, when
// that file exists; any other argument is a name.
func fileAndName(root, arg string) (file, name string) {
	if i := strings.LastIndex(arg, ":"); i > 0 && i < len(arg)-1 {
		if p, err := insideRoot(root, arg[:i]); err == nil {
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				return p, arg[i+1:]
			}
		}
	}
	return "", arg
}

func (t *tools) show(ctx context.Context, req *mcp.CallToolRequest, w *engine.Workspace, arg string) string {
	m := fileArg.FindStringSubmatch(arg)
	if strings.ContainsAny(m[1], "./") {
		if p, err := insideRoot(w.Root, m[1]); err == nil {
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				start, _ := strconv.Atoi(m[2])
				end, _ := strconv.Atoi(m[3])
				return showFile(w, p, start, end)
			}
		}
	}
	file, arg := fileAndName(w.Root, arg)
	hits, err := byName(ctx, w, store.Filter{FilePath: file}, arg, candidateLimit)
	if err != nil {
		return plain(lookupErr(ctx, w, err))
	}
	hits = live(w, hits)
	isCode := func(h store.Hit) bool { return h.Symbol.Kind != parser.KindChunk && h.Symbol.Kind != parser.KindScene }
	if slices.ContainsFunc(hits, isCode) {
		hits = slices.DeleteFunc(hits, func(h store.Hit) bool { return !isCode(h) })
	}
	hits = mergeTwins(hits, func(h *store.Hit) *parser.Symbol { return &h.Symbol })
	slices.SortStableFunc(hits, func(a, b store.Hit) int { return testsLast(a.Symbol.FilePath, b.Symbol.FilePath) })
	var b strings.Builder
	if len(hits) == 0 { // an inherited method, or only text
		sym, _, _ := inheritedMethod(ctx, w, arg, store.Filter{})
		if sym == nil || sym.Metadata[inheritedMark] != "" { // a library's method, or none: no code to show
			return "== " + arg + "\n" + plain(t.findUsages(ctx, req, UsagesInput{WorkspaceRoot: w.Root, Symbol: arg}))
		}
		fmt.Fprintf(&b, "%s is inherited:\n", arg)
		hits = []store.Hit{{Symbol: *sym}}
	}
	for i, h := range hits {
		if i == showSame {
			fmt.Fprintf(&b, "%d more named %s:\n", len(hits)-i, arg)
		}
		if i >= showSame {
			fmt.Fprintf(&b, " %s:%d %s %s\n", relPath(w.Root, h.Symbol.FilePath), h.Symbol.StartLine, h.Symbol.Kind, plainRef(&h.Symbol))
			continue
		}
		b.WriteString(t.showSymbol(ctx, req, w, h.Symbol))
	}
	return b.String()
}

// showSymbol is the code of s as it is on disk now, and its users.
func (t *tools) showSymbol(ctx context.Context, req *mcp.CallToolRequest, w *engine.Workspace, s parser.Symbol) string {
	lines := readLines(w.Root, s.FilePath)
	file := s.FilePath
	syms, _ := parser.Analyze(parser.File{Path: file, Root: w.Root, Source: []byte(strings.Join(lines, "\n"))})
	id := s.ID
	near := -1
	for i, n := range syms { // the lines may have moved since the index run
		if n.QualifiedName == s.QualifiedName && n.Kind == s.Kind && (near < 0 || abs(n.StartLine-s.StartLine) < abs(syms[near].StartLine-s.StartLine)) {
			near = i
		}
	}
	if near >= 0 {
		s = syms[near]
	}
	start, end := max(s.StartLine, 1), min(s.EndLine, len(lines))
	var b strings.Builder
	rel := relPath(w.Root, file)
	fmt.Fprintf(&b, "== %s:%d-%d %s %s\n", rel, start, end, s.Kind, plainRef(&s))
	var members []string
	first := end + 1
	if end-start >= classLines {
		for _, m := range syms {
			if m.StartLine > start && m.EndLine <= end && m.EndLine-m.StartLine < end-start && (m.Kind == parser.KindMethod || m.Kind == parser.KindFunction) {
				members = append(members, outlineRow(m))
				first = min(first, m.StartLine)
			}
		}
	}
	last := min(end, start+showLines-1)
	if len(members) > 0 {
		last = min(first-1, start+classLines-1)
	}
	for _, l := range lines[min(start-1, len(lines)):max(last, start-1)] {
		b.WriteString(capLine(l) + "\n")
	}
	if len(members) > 0 {
		fmt.Fprintf(&b, "%d members:\n %s\n", len(members), strings.Join(members, "\n "))
	} else if last < end {
		fmt.Fprintf(&b, "… %d more lines: ragcode show %s:%d-%d\n", end-last, rel, last+1, end)
	}
	if s.Kind == parser.KindConstant || s.Kind == parser.KindVariable || s.Kind == parser.KindChunk {
		return b.String()
	}
	res, _, _ := t.findUsages(ctx, req, UsagesInput{WorkspaceRoot: w.Root, Symbol: id})
	var a struct {
		Data struct {
			Files []usageLines `json:"files"`
		} `json:"data"`
	}
	if res == nil || res.IsError || json.Unmarshal([]byte(resultText(res)), &a) != nil {
		return b.String()
	}
	var rows []string
	for _, f := range a.Data.Files {
		for _, u := range f.Usages {
			rows = append(rows, " "+f.FilePath+" "+u)
		}
	}
	if len(rows) == 0 {
		b.WriteString("used by: nothing found\n")
		return b.String()
	}
	fmt.Fprintf(&b, "used by %d:\n%s\n", len(rows), strings.Join(rows[:min(len(rows), showUses)], "\n"))
	if n := len(rows) - showUses; n > 0 {
		fmt.Fprintf(&b, " %d more: ragcode uses %s\n", n, plainRef(&s))
	}
	return b.String()
}

func abs(n int) int { return max(n, -n) }

func outlineRow(s parser.Symbol) string {
	sig, _, _ := strings.Cut(strings.TrimSpace(s.Signature), "\n")
	if sig == "" {
		sig = string(s.Kind) + " " + plainRef(&s)
	}
	return fmt.Sprintf("%d %s", s.StartLine, clip(sig, maxSigBytes))
}

// showFile is lines start..end of the file, or its outline without them.
func showFile(w *engine.Workspace, path string, start, end int) string {
	rel := relPath(w.Root, path)
	if index.Secret(path) {
		return rel + " looks like a secret file; its content is not shown"
	}
	lines := readLines(w.Root, path)
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if start > 0 {
		if end = min(max(end, start), len(lines)); start > end {
			return fmt.Sprintf("%s has %d lines", rel, len(lines))
		}
		return fmt.Sprintf("== %s:%d-%d\n%s\n", rel, start, end, capLines(strings.Join(lines[start-1:end], "\n"), 2*showLines))
	}
	head := fmt.Sprintf("== %s (%d lines)\n", rel, len(lines))
	if info, err := os.Stat(path); err == nil && index.Skip(path, info, []byte(strings.Join(lines[:min(len(lines), 100)], "\n"))) == "" {
		if syms, err := parser.Analyze(parser.File{Path: path, Root: w.Root, Source: []byte(strings.Join(lines, "\n"))}); err == nil && len(syms) > 0 {
			rows := make([]string, len(syms))
			for i, s := range syms {
				rows[i] = outlineRow(s)
			}
			return head + capLines(strings.Join(rows, "\n"), 400) + "\n"
		}
	}
	return head + capLines(strings.Join(lines, "\n"), defaultLines) + "\n"
}

func resultText(res *mcp.CallToolResult) string {
	if len(res.Content) == 1 {
		if c, ok := res.Content[0].(*mcp.TextContent); ok {
			return c.Text
		}
	}
	return ""
}

var raiseLimit = regexp.MustCompile(`: raise limit[^;]*`)

var commandNames = strings.NewReplacer("rag_find_usages", "ragcode uses", "rag_call_hierarchy", "ragcode callers", "rag_search", "ragcode find", "data.", "")

// plain writes the JSON answer of a tool as text, one line per row.
func plain(res *mcp.CallToolResult, _ any, _ error) string {
	var r struct {
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	text := resultText(res)
	if res.IsError || json.Unmarshal([]byte(text), &r) != nil {
		return commandNames.Replace(text) + "\n"
	}
	var b strings.Builder
	if r.Message != "" { // a command has no limit to raise
		b.WriteString(commandNames.Replace(raiseLimit.ReplaceAllString(r.Message, "")) + "\n")
	}
	keys := make([]string, 0, len(r.Data))
	for k, v := range r.Data {
		if k != "symbol" && k != "direction" && k != "depth" && v != false { // what the command itself asked for, and flags not set
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if i := slices.Index(keys, "files"); i > 0 {
		keys = slices.Insert(slices.Delete(keys, i, i+1), 0, "files")
	}
	for _, k := range keys {
		if k != "files" && k != "results" {
			b.WriteString(k + ":\n")
		}
		writePlain(&b, r.Data[k], "")
	}
	return b.String()
}

func writePlain(b *strings.Builder, v any, indent string) {
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			writePlain(b, x, indent)
		}
	case map[string]any:
		var head []string
		var lists []string
		for k, x := range v {
			if _, ok := x.([]any); ok {
				lists = append(lists, k)
			} else if k == "file_path" {
				head = append(head, fmt.Sprint(x))
			} else {
				head = append(head, strings.ReplaceAll(k, "_", " ")+" "+fmt.Sprint(x))
			}
		}
		slices.Sort(head)
		slices.Sort(lists)
		b.WriteString(indent + strings.Join(head, " ") + "\n")
		for _, k := range lists {
			writePlain(b, v[k], indent+" ")
		}
	default:
		fmt.Fprintf(b, "%s%v\n", indent, v)
	}
}
