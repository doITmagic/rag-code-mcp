package tools

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
)

const (
	checkHits  = 2000 // lines with the name a text check looks at, more are not checked
	textOnly   = 10   // of those the index does not know, how many are shown
	otherNames = 6    // other symbols of the name that are named
	callSpan   = 30   // lines from the start of a call to the name in it: a chain over several lines
)

// Lines that name a function without using it. The declarations come from the
// index.
var (
	reImport  = regexp.MustCompile(`^\s*((import|from|use)\b|export\s*[{*])`)
	reNames   = regexp.MustCompile(`^\s*(type\s+)?\w+(\s+as\s+\w+)?\s*,?\s*$`)
	reComment = regexp.MustCompile(`^\s*(//|#($|[^\[])|\*|/\*|--|<!--)`)
)

// spot is a place in the source a relation or a declaration starts at.
type spot struct {
	file string
	line int
}

// textCheck compares the source lines holding the name of sym with what the
// index knows about them, so an agent need not grep the name again to see
// whether the answer is complete. listed and open are the calls the answer
// holds; recv.others are the symbols of the name that calls were left out for, named
// so that an agent need not look those lines up. "" when the lines are too many to say.
func textCheck(ctx context.Context, w *engine.Workspace, g *grepRun, sym *parser.Symbol, listed, open []spot, recv *receivers, data map[string]any) string {
	<-g.done
	if g.truncated || g.word != sym.Name {
		return ""
	}
	others := recv.others
	lines, group := map[string][]int{}, map[spot]string{}
	text := map[spot]string{}
	for _, h := range g.hits {
		if a := parser.ForFile(h.FilePath); a != nil && a.Language() == sym.Language {
			lines[h.FilePath] = append(lines[h.FilePath], h.Line)
			text[spot{h.FilePath, h.Line}] = h.Text
		}
	}
	mark := func(s spot, as string) bool {
		at := lines[s.file]
		if i := sort.SearchInts(at, s.line); i < len(at) && at[i] <= s.line+callSpan {
			if k := (spot{s.file, at[i]}); group[k] == "" {
				group[k] = as
				return true
			}
		}
		return false
	}
	for _, s := range listed {
		mark(s, "listed")
	}
	for _, s := range open {
		mark(s, "open")
	}
	for _, f := range []store.Filter{{Language: sym.Language, TargetNames: []string{sym.Name}}, {Language: sym.Language, Name: sym.Name}} {
		for {
			hits, err := w.Scroll(ctx, f, store.MaxScroll)
			if err != nil {
				return ""
			}
			for _, h := range hits {
				if f.Name != "" {
					mark(spot{h.Symbol.FilePath, h.Symbol.StartLine}, "no use")
					continue
				}
				for _, r := range h.Symbol.Relations {
					if r.TargetName == sym.Name && r.Kind != parser.RelImports {
						if mark(spot{h.Symbol.FilePath, r.Line}, "other") && r.TargetQualifiedName != "" {
							if o := shortRef(r.TargetQualifiedName); !slices.Contains(others, o) {
								others = append(others, o)
							}
						}
					}
				}
			}
			if len(hits) < store.MaxScroll {
				break
			}
			f.AfterID = hits[len(hits)-1].Symbol.ID
		}
	}
	n, src := map[string]int{}, map[string][]string{}
	var rest []spot
	for s, t := range text {
		as := group[s]
		if as == "" && (reImport.MatchString(t) || reComment.MatchString(t) || !textUse(t, sym.Name, sym.Kind == parser.KindMethod)) {
			as = "no use"
		}
		if as == "" {
			if _, ok := src[s.file]; !ok {
				src[s.file] = readLines(w.Root, s.file)
			}
			if noCode(src[s.file], s.line, sym.Language) {
				as = "no use"
			}
		}
		if as == "" {
			rest = append(rest, s)
		}
		n[as]++
	}
	slices.Sort(others)
	others = slices.Compact(others)
	named := ""
	if k := len(others); k > 0 {
		if named = " (" + strings.Join(others[:min(k, otherNames)], ", "); k > otherNames {
			named += fmt.Sprintf(" and %d more", k-otherNames)
		}
		named += ")"
	}
	var parts []string
	for _, p := range []struct{ as, says string }{
		{"listed", "in this list"}, {"open", "in data.unresolved"}, {"other", "of other symbols of that name" + named}, {"no use", "declarations, imports, comments or other text"},
	} {
		if n[p.as] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[p.as], p.says))
		}
	}
	end := ": a grep finds nothing more"
	if len(rest) > 0 {
		call := func(s spot) int { return strings.Count(text[s], sym.Name+"(") }
		slices.SortFunc(rest, func(a, b spot) int {
			return cmp.Or(testsLast(a.file, b.file), cmp.Compare(call(b), call(a)), cmp.Compare(a.file, b.file), cmp.Compare(a.line, b.line))
		})
		end = fmt.Sprintf(", %d not known to the index, in data.text_only", len(rest))
		if len(rest) > textOnly {
			end += fmt.Sprintf(" (the first %d)", textOnly)
		}
		var out []string
		for _, s := range rest[:min(len(rest), textOnly)] {
			out = append(out, fmt.Sprintf("%s:%d %s%s", relPath(w.Root, s.file), s.line, recv.holder(s, sym.Language), text[s]))
		}
		data["text_only"] = out
	}
	return fmt.Sprintf("; text check: %q is on %d lines of the %s files: %s%s", sym.Name, len(text), sym.Language, strings.Join(parts, ", "), end)
}

// reHolder are the kinds of source nodes that give their name to the code in them.
var reHolder = regexp.MustCompile(`^(class|interface|trait|enum|function|method|public_field|field|generator_function|abstract_class)_(declaration|definition)$|^variable_declarator$`)

// holder is "Class.member: " or "name: " of what is declared around a line,
// also of what is no symbol of the index: queue = throttle(() => {...}). ""
// for a line outside of all, or a file that is not parsed.
func (r *receivers) holder(s spot, lang string) string {
	lines := readLines(r.w.Root, s.file)
	src := strings.Join(lines, "\n")
	if s.line > len(lines) || len(src) > maxHeld/4 {
		return ""
	}
	if lang == "php" { // unit writes it
		src = strings.Replace(src, "<?php", "", 1)
	}
	u := r.unit(&parser.Symbol{ID: "file:" + s.file, FilePath: s.file, Language: lang, Content: src, StartLine: 1})
	if u == nil {
		return ""
	}
	rows := bytes.SplitAfterN(u.src, []byte("\n"), s.line+1)
	at := 0
	for _, l := range rows[:s.line-1] {
		at += len(l)
	}
	at += len(rows[s.line-1]) - len(bytes.TrimLeft(rows[s.line-1], " \t"))
	var names []string
	inner := true // what a class holds gives a name too, what a function holds does not
	walk(u.root, func(n *node) bool {
		if int(n.from) > at || int(n.to) <= at || !inner {
			return false
		}
		if reHolder.MatchString(n.kind) {
			if name := u.text(u.field(n, "name", "property")); name != "" {
				names = append(names, name)
				inner = !strings.Contains(n.kind, "function") && !strings.Contains(n.kind, "method") && !strings.Contains(n.kind, "field") && n.kind != "variable_declarator"
			}
		} else if n.kind == "assignment" && lang == "python" {
			names = append(names, u.text(u.field(n, "left")))
			inner = false
		}
		return true
	})
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, ".") + ": "
}

// textUse says whether a source line may use the function or method name: the
// name in code, after an object for a method, or as a whole string or the end
// of a dotted one ("shop.tasks.run" in a mock, 'Controller@run' in a route). It
// reads one line only and is no parser.
func textUse(line, name string, method bool) bool {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\':
			i++
			continue
		case quote == 0 && (c == '"' || c == '\'' || c == '`'):
			quote = c
			continue
		case quote != 0 && c == quote:
			quote = 0
			continue
		case quote == 0 && (strings.HasPrefix(line[i:], "//") || c == '#' && strings.HasPrefix(line[i:], "# ")):
			return false
		}
		if !strings.HasPrefix(line[i:], name) || i > 0 && wordByte(line[i-1]) {
			continue
		}
		end := i + len(name)
		if end < len(line) && wordByte(line[end]) {
			continue
		}
		before, after := strings.TrimRight(line[:i], " \t"), strings.TrimLeft(line[end:], " \t")
		object := strings.HasSuffix(before, ".") || strings.HasSuffix(before, "->") || strings.HasSuffix(before, "::")
		code := quote == 0 || quote == '`' && strings.LastIndex(line[:i], "${") > strings.LastIndexByte(line[:i], '}')
		if !code {
			if strings.ContainsRune(".:@\\"+string(quote), rune(line[max(i-1, 0)])) && (end == len(line) || line[end] == quote || line[end] == '.' && !strings.Contains(line[end:], " ")) {
				return true
			}
			continue
		}
		if method && !object {
			continue
		}
		if after == "" || strings.ContainsRune("().,;]}<", rune(after[0])) || strings.HasPrefix(after, "?.") {
			return true
		}
	}
	return false
}

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// noCode says whether line n (from 1) is inside a docstring or a block comment,
// or one of the names of an import over several lines.
func noCode(lines []string, n int, lang string) bool {
	if n > len(lines) {
		return false
	}
	in := false
	for _, l := range lines[:n-1] {
		if lang == "python" {
			in = in != ((strings.Count(l, `"""`)+strings.Count(l, "'''"))%2 == 1)
		} else if in {
			in = !strings.Contains(l, "*/")
		} else {
			in = strings.HasPrefix(strings.TrimSpace(l), "/*") && !strings.Contains(l, "*/")
		}
	}
	if in {
		return true
	}
	for i := n - 1; i >= 0; i-- {
		if !reNames.MatchString(lines[i]) {
			return i < n-1 && reImport.MatchString(lines[i])
		}
	}
	return false
}

// shortRef is Class.method of a qualified name.
func shortRef(qn string) string {
	parts := strings.Split(strings.ReplaceAll(parser.Normalize(qn), ".default", ""), ".")
	return strings.Join(parts[max(0, len(parts)-2):], ".")
}
