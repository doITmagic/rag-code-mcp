package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxReadSize  = 8 << 20
	defaultLines = 120
	maxLineBytes = 2000 // per returned line: a minified file is one huge line
	maxSigBytes  = 200
)

// ReadInput is the input of rag_read_file_context.
type ReadInput struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Required: absolute path of the project's top directory, the same on every call: the repository root (the directory with .git), also in a monorepo; without git, the directory with the project file (go.mod, package.json, ...). Never a subdirectory of it or a parent of several projects."`
	FilePath      string `json:"file_path" jsonschema:"File to read, absolute or relative to the root."`
	Symbol        string `json:"symbol,omitempty" jsonschema:"Return only this symbol (name or qualified name) with its relations."`
	StartLine     int    `json:"start_line,omitempty" jsonschema:"First line to return (1-based)."`
	EndLine       int    `json:"end_line,omitempty" jsonschema:"Last line to return; default start_line+119."`
}

// Outline is one symbol of the file outline.
type Outline struct {
	Name          string `json:"name"`
	QualifiedName string `json:"qualified_name"`
	Kind          string `json:"kind"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	Signature     string `json:"signature,omitempty"`
	Exported      bool   `json:"exported"`
}

// SymbolContext is one symbol read with its code.
type SymbolContext struct {
	QualifiedName string            `json:"qualified_name"`
	Name          string            `json:"name,omitempty"` // shownName
	Kind          string            `json:"kind"`
	StartLine     int               `json:"start_line"`
	EndLine       int               `json:"end_line"`
	Signature     string            `json:"signature,omitempty"`
	Doc           string            `json:"doc,omitempty"`
	Content       string            `json:"content"`
	Relations     []string          `json:"relations,omitempty"` // "call pkg.F": each kind and target once
	Metadata      map[string]string `json:"metadata,omitempty"`
}

func (t *tools) readFile(ctx context.Context, req *mcp.CallToolRequest, in ReadInput) (*mcp.CallToolResult, any, error) {
	w, err := t.resolveRoot(ctx, req, in.WorkspaceRoot)
	if err != nil {
		return fail(err.Error())
	}
	path, err := insideRoot(w.Root, in.FilePath)
	if err != nil {
		return fail(err.Error())
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return fail(fmt.Sprintf("cannot read %s: %v", path, err))
	case !info.Mode().IsRegular():
		return fail(path + " is not a regular file")
	case in.StartLine < 0 || in.EndLine < 0:
		return fail(fmt.Sprintf("start_line and end_line are 1-based; got start_line %d, end_line %d", in.StartLine, in.EndLine))
	case in.EndLine > 0 && in.EndLine < max(in.StartLine, 1):
		return fail(fmt.Sprintf("end_line %d is before start_line %d", in.EndLine, max(in.StartLine, 1)))
	}
	ranged := in.Symbol == "" && (in.StartLine > 0 || in.EndLine > 0) // a symbol has its own lines
	big := info.Size() > maxReadSize
	if big && !ranged {
		return fail(fmt.Sprintf("%s is %d bytes, over the 8 MiB limit; pass start_line and end_line", path, info.Size()))
	}
	if index.Secret(path) {
		return fail(path + " looks like a secret file (keys, tokens, credentials); its content is not returned")
	}
	start, end := max(in.StartLine, 1), in.EndLine
	if end <= 0 {
		end = start + defaultLines - 1
	}
	var src []byte
	var lines []string // file lines first..first+len-1; the newline ending the last line starts no new one
	first, total := 1, 0
	if big {
		// Only the requested lines are kept: the file is streamed, not loaded.
		// src holds its first 8 KiB, for the binary check below.
		src, lines, total, err = lineRange(path, start, end)
		first = start
	} else if src, err = os.ReadFile(path); err == nil && len(src) > 0 {
		lines = strings.Split(strings.TrimSuffix(string(src), "\n"), "\n")
		total = len(lines)
	}
	if err != nil {
		return fail(fmt.Sprintf("cannot read %s: %v", path, err))
	}
	data := map[string]any{"file_path": path, "total_lines": total}
	if ranged {
		end = min(end, total)
		if start > end && (total > 0 || start > 1) { // an empty file reads as nothing from line 1
			return fail(fmt.Sprintf("start_line %d is past the end of the file (%d lines)", start, total))
		}
		data["start_line"], data["end_line"] = start, end
		if bytes.IndexByte(src[:min(len(src), 8<<10)], 0) >= 0 || (big && strings.ContainsRune(strings.Join(lines, ""), 0)) {
			return answer("ok", "the file is binary; its content is not returned", data, w, false)
		}
		data["lines"] = numbered(lines, first, start, end)
		return answer("ok", "", data, w, false) // parsed on the spot: complete during a run
	}
	// A file the index skips (minified, over the size cap, a bundle, binary) is not parsed
	// either: parsing a 5 MB bundle took 42 s and 1.3 GB.
	head := src[:min(len(src), 8<<10)]
	why := index.Skip(path, info, head)
	if why == "no analyzer" && bytes.IndexByte(head, 0) >= 0 {
		why = "binary"
	}
	if why != "" && (why != "no analyzer" || in.Symbol != "") {
		if in.Symbol != "" {
			return fail(fmt.Sprintf("%s is not parsed (%s); pass start_line and end_line", path, why))
		}
		if why == "binary" { // raw bytes are no use as lines
			return answer("ok", "no outline: the file is not parsed (binary); its content is not returned", data, w, false)
		}
		end = min(defaultLines, len(lines))
		data["start_line"], data["end_line"] = 1, end
		data["lines"] = numbered(lines, 1, 1, end)
		return answer("ok", "no outline: the file is not parsed ("+why+")", data, w, false)
	}
	syms, err := parser.Analyze(parser.File{Path: path, Root: w.Root, Source: src})
	if err != nil {
		return fail(fmt.Sprintf("cannot parse %s: %v", path, err))
	}
	if len(syms) > 0 {
		data["language"] = syms[0].Language
	}
	if in.Symbol != "" {
		var found []SymbolContext
		budget := contentBudget // for all of them: a class can be most of a file of 1 MiB
		for _, s := range syms {
			if s.Name != in.Symbol && !parser.MatchQualified(s.QualifiedName, in.Symbol) && !parser.MatchQualified(declaredName(s), in.Symbol) {
				continue
			}
			lines := strings.Split(s.Content, "\n")
			for i, l := range lines { // a symbol's content can hold a minified line too
				lines[i] = capLine(l)
				if budget -= len(lines[i]) + 1; budget < 0 {
					lines = append(lines[:i], fmt.Sprintf("… (cut, the answer would be too large: pass start_line %d and end_line without symbol for the rest)", s.StartLine+i))
					break
				}
			}
			c := SymbolContext{QualifiedName: s.QualifiedName, Name: shownName(s), Kind: string(s.Kind), StartLine: s.StartLine, EndLine: s.EndLine,
				Signature: clip(s.Signature, maxSigBytes), Doc: s.Doc, Content: strings.Join(lines, "\n"), Metadata: s.Metadata}
			for _, r := range s.Relations {
				if rel := string(r.Kind) + " " + cmp.Or(r.TargetQualifiedName, r.TargetName); !slices.Contains(c.Relations, rel) {
					c.Relations = append(c.Relations, rel)
				}
			}
			found = append(found, c)
		}
		if len(found) == 0 {
			return fail(fmt.Sprintf("no symbol %q in %s; call without symbol for the outline", in.Symbol, path))
		}
		data["symbols"] = found
		return answer("ok", fmt.Sprintf("%d symbols named %q", len(found), in.Symbol), data, w, false)
	}
	rows := make([]Outline, len(syms))
	for i, s := range syms {
		rows[i] = Outline{Name: s.Name, QualifiedName: s.QualifiedName, Kind: string(s.Kind), StartLine: s.StartLine,
			EndLine: s.EndLine, Signature: clip(s.Signature, maxSigBytes), Exported: s.Exported}
	}
	outline, more, msg := cutOutline(rows)
	if len(more) > 0 {
		data["more_symbols"] = more
	}
	end = min(defaultLines, len(lines))
	data["outline"] = outline
	data["start_line"], data["end_line"] = 1, end
	data["lines"] = numbered(lines, 1, 1, end)
	if why != "" {
		msg = "no outline: the file is not parsed (" + why + ")"
	}
	return answer("ok", msg, data, w, false)
}

// cutOutline keeps the outline of a file with hundreds of symbols within
// contentBudget. The names go first, so that each symbol can be asked for: the
// rows that still fit stay whole, the others become "start_line name" in more.
func cutOutline(rows []Outline) (whole []Outline, more []string, msg string) {
	size := func(o Outline) int { return len(o.Name) + len(o.QualifiedName) + len(o.Signature) + 120 } // 120: the JSON around them
	all := 0
	for _, o := range rows {
		all += size(o)
	}
	if all <= contentBudget {
		return rows, nil, ""
	}
	prefix := rows[0].QualifiedName // the package or module they share
	for _, o := range rows {
		for !strings.HasPrefix(o.QualifiedName, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	prefix = prefix[:strings.LastIndexAny(prefix, `.\:`)+1]
	names, left := make([]string, len(rows)), contentBudget
	for i, o := range rows {
		name := strings.TrimPrefix(o.QualifiedName, prefix)
		if !parser.MatchQualified(o.QualifiedName, name) { // cut inside a route path
			name = o.QualifiedName
		}
		names[i] = fmt.Sprintf("%d %s", o.StartLine, name)
		left -= len(names[i]) + 3 // the quotes and the comma
	}
	n, end := 0, len(rows)
	for ; left < 0; end-- { // a table of thousands of constants
		left += len(names[end-1]) + 3
	}
	for ; n < end && end == len(rows); n++ {
		if left -= size(rows[n]) - len(names[n]) - 3; left < 0 {
			break
		}
	}
	msg = fmt.Sprintf("%d symbols are too many for a whole outline: %d are in outline, %d in more_symbols as \"start_line name\"; pass such a name as symbol", len(rows), n, end-n)
	if end < len(rows) {
		msg += fmt.Sprintf(". The other %d, from line %d on, are left out; pass start_line and end_line to read there", len(rows)-end, rows[end].StartLine)
	}
	return rows[:n], names[n:end], msg
}

// numbered formats lines start..end (1-based, inclusive) with line numbers,
// each cut at maxLineBytes; lines[0] is line first.
func numbered(lines []string, first, start, end int) string {
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%5d | %s\n", i, capLine(lines[i-first]))
	}
	return b.String()
}

// lineRange streams path and returns its first 8 KiB, its lines start..end
// (end clamped) and its line count.
// shortcut: one line is read whole before capLine cuts it; a multi-GB line
// would be held in memory. Upgrade to a capped reader if that shows up.
func lineRange(path string, start, end int) ([]byte, []string, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 8<<10)
	head, _ := r.Peek(8 << 10) // a short file gives what it has; a read error shows below
	head = bytes.Clone(head)
	var got []string
	n := 0
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			n++
			if n >= start && n <= end {
				got = append(got, strings.TrimSuffix(line, "\n"))
			}
		}
		if err == io.EOF {
			return head, got, n, nil
		}
		if err != nil {
			return nil, nil, 0, err
		}
	}
}

// capLine cuts l at maxLineBytes and says how much was left out.
func capLine(l string) string {
	if c := clip(l, maxLineBytes); len(c) < len(l) {
		return fmt.Sprintf("%s … (+%d more bytes)", c, len(l)-len(c))
	}
	return l
}

// clip cuts s to at most n bytes without splitting a UTF-8 character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
