package tools

import (
	"fmt"
	"slices"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

// fullRows keeps every field of a usage and of a caller, for the tests that
// look at them. An agent gets one line each: the fields took 260 characters
// a row, most of them the same in every row.
var fullRows = false

// plainRef is the name of s inside its file: Order.save.
func plainRef(s *parser.Symbol) string { return parser.Qualify("", s.Owner, s.Name) }

// classRef is the class of a qualified name without its module; a JavaScript
// default export goes by its file.
func classRef(qn string) string { return shortName(strings.TrimSuffix(qn, ".default")) }

// row is a line of an answer and its marks: `12 Cart.pay: o.save() [by name]`.
func row(line string, marks ...string) string {
	marks = slices.DeleteFunc(marks, func(m string) bool { return m == "" })
	if len(marks) == 0 {
		return line
	}
	return line + " [" + strings.Join(marks, ", ") + "]"
}

func when(yes bool, mark string) string {
	if yes {
		return mark
	}
	return ""
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

type usageLines struct {
	FilePath string   `json:"file_path"`
	Usages   []string `json:"usages"`
}

func usageRows(root string, files []FileUsages) any {
	if fullRows {
		return files
	}
	out := make([]usageLines, len(files))
	for i, f := range files {
		out[i].FilePath = relPath(root, f.FilePath)
		for _, u := range f.Usages {
			out[i].Usages = append(out[i].Usages, row(strings.TrimSuffix(fmt.Sprintf("%d %s: %s", u.Line, u.ref, u.Text), ": "),
				when(u.Kind != string(parser.RelCall), u.Kind), prefixed("on ", u.On), prefixed("via ", classRef(u.Via)), when(u.Via == "" && u.On == "", prefixed("a ", u.typ)), when(u.ByName, "by name")))
		}
	}
	return out
}

// shortCandidate is the asked symbol as an answer names it: no id, a path from
// the root like all others.
func shortCandidate(root string, sym *parser.Symbol) Candidate {
	c := toCandidate(*sym)
	c.ID, c.FilePath = "", relPath(root, c.FilePath)
	return c
}

type openLines struct {
	FilePath string   `json:"file_path"`
	Calls    []string `json:"calls"`
}

func openRows(root string, open []OpenCall) any {
	if fullRows {
		return open
	}
	var out []*openLines
	at := map[string]*openLines{}
	for _, o := range open {
		if at[o.FilePath] == nil {
			at[o.FilePath] = &openLines{FilePath: relPath(root, o.FilePath)}
			out = append(out, at[o.FilePath])
		}
		at[o.FilePath].Calls = append(at[o.FilePath].Calls, row(strings.TrimSuffix(fmt.Sprintf("%d %s: %s", o.Line, o.ref, o.Text), ": "), when(o.Likely, "likely"), prefixed("a ", o.typ)))
	}
	return out
}

type groupLines struct {
	CallersOf string   `json:"callers_of,omitempty"`
	CalleesOf string   `json:"callees_of,omitempty"`
	FilePath  string   `json:"file_path"`
	Callers   []string `json:"callers,omitempty"`
	Callees   []string `json:"callees,omitempty"`
}

func groupRows(groups []Group) any {
	if fullRows {
		return groups
	}
	lines := func(nodes []Node) (out []string) {
		for _, n := range nodes {
			out = append(out, row(fmt.Sprintf("%s:%d %s", n.FilePath, n.StartLine, n.ref),
				when(!slices.Contains([]string{"function", "method"}, n.Kind), n.Kind), prefixed("via ", classRef(n.Via)), when(n.ByName, "by name")))
		}
		return out
	}
	out := make([]groupLines, len(groups))
	for i, g := range groups {
		out[i] = groupLines{FilePath: g.FilePath, Callers: lines(g.Callers), Callees: lines(g.Callees)}
		if g.CallersOf != "" {
			out[i].CallersOf = g.ref
		} else {
			out[i].CalleesOf = g.ref
		}
	}
	return out
}

// searchRows writes the content, when the answer carries it, under the line.
func searchRows(root string, hits []SearchHit) any {
	if fullRows {
		return hits
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		line := fmt.Sprintf("%s:%d-%d %s %s", relPath(root, h.FilePath), h.StartLine, h.EndLine, h.Kind, h.ref)
		if h.Signature != "" {
			line += ": " + h.Signature
		}
		found := h.Match != "semantic" && h.Match != "text" // by its name or its code, not by a description
		if out[i] = row(line, when(found, h.Match)); h.Content != "" {
			out[i] += "\n" + h.Content
		}
	}
	return out
}

func grepRows(root string, hits []GrepHit) any {
	if fullRows {
		return hits
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = fmt.Sprintf("%s:%d %s", relPath(root, h.FilePath), h.Line, h.Text)
	}
	return out
}
