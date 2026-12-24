package javascript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"gopkg.in/yaml.v3"
)

// packages are the packages of one npm, yarn, pnpm or bun workspace by name.
type packages struct {
	decl   string // the root-relative file that declares the workspace
	byName map[string]pkg
	sum    string // hash of byName, "" without packages
}

// pkg is one package: its root-relative directory and what its subpaths ("."
// for the bare name, "./sub") may stand for, relative to that directory.
type pkg struct {
	dir     string
	exports []pathAlias // in the order Node tries them
}

// maxGlobDirs bounds the directories the globs of one workspace read, and those its "!" globs read.
// shortcut: packages past it stay unresolved, raise it for a repository that needs more.
const maxGlobDirs = 20000

var (
	// unindexed are the directories the index leaves out by default: a target there links to nothing.
	unindexed = map[string]bool{"node_modules": true, "vendor": true, "target": true, "build": true, "dist": true}
	// outputs are the directories builds write to: x.js there is the source only when there is no src/x.
	outputs = map[string]bool{"dist": true, "build": true, "lib": true, "out": true, "es": true, "esm": true, "cjs": true}
	// builtins are Node's modules without the node: prefix: they win over a package of that name.
	builtins = map[string]bool{}
)

func init() {
	for _, m := range strings.Fields(`assert assert/strict async_hooks buffer child_process cluster console constants crypto
		dgram diagnostics_channel dns dns/promises domain events fs fs/promises http http2 https inspector inspector/promises
		module net os path path/posix path/win32 perf_hooks process punycode querystring readline readline/promises repl
		stream stream/consumers stream/promises stream/web string_decoder sys timers timers/promises tls trace_events tty
		url util util/types v8 vm wasi worker_threads zlib`) {
		builtins[m] = true
	}
}

// packageSpec resolves "name" or "name/sub" of a package of the workspace to
// its source module, "" when there is no such package or file. The targets a
// package.json names are mostly build output, so every condition is tried and
// a target counts when its source exists, then the usual src/index and index.
func (c *fileCtx) packageSpec(spec string) string {
	if c.root == "" || builtins[spec] {
		return ""
	}
	parts := strings.SplitN(spec, "/", 3)
	n := 1
	if strings.HasPrefix(spec, "@") {
		n = min(2, len(parts))
	}
	name := strings.Join(parts[:n], "/")
	p, ok := packagesOf(c.shared, c.root, c.dir).byName[name]
	if !ok {
		return ""
	}
	sub := "." + spec[len(name):]
	var try, built, decls []string
	add := func(t string) {
		t, decl := strings.CutSuffix(path.Clean(t), ".d.ts")
		head, tail, _ := strings.Cut(t, "/")
		if outputs[head] {
			try = append(try, path.Join("src", tail))
		} else {
			try = append(try, t)
		}
		switch {
		case unindexed[head]:
		case decl:
			decls = append(decls, t+".d")
		case outputs[head]:
			built = append(built, t)
		}
	}
	for _, a := range p.exports {
		star, ok := a.match(sub)
		if !ok {
			continue
		}
		for _, t := range a.targets {
			if !a.wildcard || strings.Contains(t, "*") { // else one bundle for every subpath
				add(strings.ReplaceAll(t, "*", star))
			}
		}
		break
	}
	usual := []string{"src/index", "index"}
	switch src := filepath.Join(c.root, filepath.FromSlash(p.dir), "src", "index"); {
	case sub != ".":
		add(sub)
		usual = []string{path.Join("src", sub)}
	case len(try) == 0: // no field names an entry: Node loads index
		slices.Reverse(usual)
	case fileExists(src+".ts") || fileExists(src+".tsx"): // lib/x.js is compiled from it, else it may be the source itself
		try = append(try, "src/index")
	}
	for _, t := range slices.Concat(try, built, usual, decls) {
		if m := c.existing(path.Join(p.dir, t)); m != "" {
			return m
		}
	}
	return ""
}

// ProjectKey is, for the file that declares a workspace, a hash of the names,
// directories and entry points of its packages, "" for any other file: a
// dependency or version bump in a package.json does not change it.
func (analyzer) ProjectKey(f parser.File) string {
	rel, err := filepath.Rel(f.Root, f.Path)
	if err != nil {
		return ""
	}
	if f.Shared == nil {
		f.Shared = &sync.Map{}
	}
	rel = filepath.ToSlash(rel)
	if ps := packagesOf(f.Shared, f.Root, path.Dir(rel)); ps.decl == rel {
		return ps.sum
	}
	return ""
}

// packagesOf returns the packages of the nearest workspace declared in dir or
// above it, never nil. They are read once per shared: once in an index run.
func packagesOf(shared *sync.Map, root, dir string) *packages {
	v, _ := shared.LoadOrStore("js packages\x00"+root+"\x00"+dir, sync.OnceValue(func() *packages {
		if ps := readPackages(root, dir); ps != nil {
			return ps
		}
		if dir == "." || dir == "/" || dir == "" {
			return &packages{}
		}
		return packagesOf(shared, root, path.Dir(dir))
	}))
	return v.(func() *packages)()
}

// packageJSON holds the fields read from a package.json. The entry points
// stay raw: their shape varies (source may be a list, exports nests).
type packageJSON struct {
	Name       string          `json:"name"`
	Workspaces json.RawMessage `json:"workspaces"`
	Exports    json.RawMessage `json:"exports"`
	Source     json.RawMessage `json:"source"`
	Types      json.RawMessage `json:"types"`
	Module     json.RawMessage `json:"module"`
	Main       json.RawMessage `json:"main"`
}

// readPackages reads the workspace declared in dir, nil when dir declares
// none. A nested one does not see the packages of the one around it.
func readPackages(root, dir string) *packages {
	ps := &packages{decl: path.Join(dir, "pnpm-workspace.yaml"), byName: map[string]pkg{}}
	var globs struct{ Packages []string }
	_ = yaml.Unmarshal(readConfig(root, ps.decl), &globs)
	if len(globs.Packages) == 0 { // no such file, or pnpm settings only
		ps.decl = path.Join(dir, "package.json")
		var j packageJSON
		_ = json.Unmarshal(readConfig(root, ps.decl), &j)
		if json.Unmarshal(j.Workspaces, &globs.Packages) != nil {
			_ = json.Unmarshal(j.Workspaces, &globs) // yarn: {"packages": [...], "nohoist": [...]}
		}
	}
	if len(globs.Packages) == 0 { // yarn's nohoist alone, in a member package
		return nil
	}
	found := map[bool]map[string]bool{false: {dir: true}, true: {}} // negated: directories; the declaring package counts too
	seen := map[bool]map[string]bool{false: {}, true: {}}
	for _, g := range globs.Packages {
		g, not := strings.CutPrefix(g, "!")
		if g = path.Join(dir, g); !strings.HasPrefix(g, "..") {
			expand(root, ".", strings.Split(g, "/"), seen[not], found[not])
		}
	}
	h := sha256.New()
	for _, d := range slices.Sorted(maps.Keys(found[false])) {
		var j packageJSON
		if raw := readConfig(root, path.Join(d, "package.json")); found[true][d] || raw == nil || json.Unmarshal(raw, &j) != nil || j.Name == "" {
			continue
		}
		if _, ok := ps.byName[j.Name]; !ok {
			p := pkg{d, j.entries()}
			ps.byName[j.Name] = p
			fmt.Fprintf(h, "%q %+v\n", j.Name, p)
		}
	}
	if len(ps.byName) > 0 {
		ps.sum = hex.EncodeToString(h.Sum(nil))
	}
	return ps
}

// expand adds to found the directories below dir that the glob segments segs
// name. Like the index walk it enters no hidden, unindexed or symlinked one.
// shortcut: {a,b} is not expanded, add it when a repository needs it.
func expand(root, dir string, segs []string, seen, found map[string]bool) {
	if len(segs) == 0 {
		found[dir] = true
		return
	}
	if !strings.ContainsAny(segs[0], "*?[") {
		d := path.Join(dir, segs[0])
		if fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(d))); err == nil && fi.IsDir() {
			expand(root, d, segs[1:], seen, found)
		}
		return
	}
	key := dir + "\x00" + strings.Join(segs, "/")
	if seen[key] || len(seen) >= maxGlobDirs {
		return
	}
	seen[key] = true
	if segs[0] == "**" {
		expand(root, dir, segs[1:], seen, found)
	}
	entries, _ := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || unindexed[e.Name()] {
			continue
		}
		if segs[0] == "**" {
			expand(root, path.Join(dir, e.Name()), segs, seen, found)
		} else if ok, _ := path.Match(segs[0], e.Name()); ok {
			expand(root, path.Join(dir, e.Name()), segs[1:], seen, found)
		}
	}
}

// entries lists what the subpaths of the package may stand for: "exports",
// then for the bare name the older fields.
func (j packageJSON) entries() []pathAlias {
	exports := map[string]json.RawMessage{}
	if json.Unmarshal(j.Exports, &exports) != nil || !slices.ContainsFunc(slices.Collect(maps.Keys(exports)), func(k string) bool { return strings.HasPrefix(k, ".") }) {
		exports = map[string]json.RawMessage{".": j.Exports} // a target or conditions for the bare name only
	}
	if _, ok := exports["."]; !ok { // the older fields count also then
		exports["."] = nil
	}
	var out []pathAlias
	for _, k := range slices.Sorted(maps.Keys(exports)) {
		a := newPathAlias(k)
		a.targets = leaves(exports[k], 0)
		if k == "." {
			for _, f := range []json.RawMessage{j.Source, j.Types, j.Module, j.Main} {
				a.targets = append(a.targets, leaves(f, 0)...)
			}
		}
		out = append(out, a)
	}
	slices.SortStableFunc(out, func(a, b pathAlias) int {
		if a.wildcard != b.wildcard {
			if b.wildcard {
				return -1
			}
			return 1
		}
		return len(b.prefix) - len(a.prefix)
	})
	return out
}

// leaves lists the targets in an "exports" value, in the order they are
// written: a string, a list, or conditions nested at most 8 deep.
func leaves(raw json.RawMessage, depth int) (out []string) {
	var s string
	var list []json.RawMessage
	switch {
	case len(raw) == 0 || depth > 8:
	case json.Unmarshal(raw, &s) == nil:
		if s != "" { // null too
			out = append(out, s)
		}
	case json.Unmarshal(raw, &list) == nil:
		for _, v := range list {
			out = append(out, leaves(v, depth+1)...)
		}
	default:
		d := json.NewDecoder(bytes.NewReader(raw))
		if t, _ := d.Token(); t != json.Delim('{') {
			return nil
		}
		for d.More() {
			var v json.RawMessage
			k, err := d.Token()
			if err != nil || d.Decode(&v) != nil {
				return out
			}
			if k != "test" { // a mock, never what importers get
				out = append(out, leaves(v, depth+1)...)
			}
		}
	}
	return out
}
