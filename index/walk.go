package index

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/doITmagic/rag-code-mcp/v2/parser"
)

const (
	// The central file of a large project is often a hand-written one of 300
	// to 900 KB, so source files are indexed up to 1 MiB. Over that size are
	// bundles and generated code; a parse then needs up to 1 GB.
	maxFileSize = parser.MaxSource
	// Over 256 KiB a source file is checked for being a bundle or generated
	// (bulk), and documents, HTML and Godot scenes are data: hundreds of
	// chunks nobody asks for by name.
	largeFile = 256 << 10
	// Source bytes parsed at once, whatever the CPU count; a file of this size
	// or more is parsed alone. A minified bundle needs up to 1000 times its
	// size. The modules a file imports are parsed one at a time besides
	// (parser.ParseImported).
	parseBudget = 64 << 10
	// Two workers: slower on many cores, but each holds a tree of 15 MB or
	// more, and a laptop needs its CPU for the embedding model.
	parseWorkers = 2
	headSize     = 8 << 10 // bytes inspected for the binary (NUL) check and by bulk
	// A line this long in the head means minified code or data: the longest
	// one there in some 100 hand-written files over 256 KiB is 1062 bytes.
	maxHeadLine = 2 << 10
)

// batchBytes is the source size parsed, embedded and upserted per batch: the
// symbols of one batch are held until the last of them is embedded.
var batchBytes int64 = 1 << 20

var lockfiles = map[string]bool{
	"package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true,
	"composer.lock": true, "go.sum": true, "cargo.lock": true, "poetry.lock": true,
}

// Walk lists the indexable files under root, sorted lexically. Hidden
// directories, directories whose name is in exclude, linked git worktrees and
// RagCode's own home (OwnHome) are pruned at any depth; files go through Skip.
func Walk(root string, exclude []string) ([]string, error) {
	return walk(root, exclude, nil, nil)
}

// walk is Walk; a file known reports (the state has it with this size and
// modification time) was text on the run that indexed it and is not opened
// for the binary check again. project gets every project file (ProjectLanguage).
func walk(root string, exclude []string, known func(path string, info fs.FileInfo) bool, project func(path string)) ([]string, error) {
	ex := set(exclude)
	text := map[string]bool{}
	home := OwnHome()
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			// A directory deleted mid-walk is not unreadable: its files leave the index silently.
			if d != nil && d.IsDir() && !errors.Is(err, fs.ErrNotExist) {
				// Its files leave the index on this run; say so, the tools cannot.
				slog.Warn("index: unreadable directory skipped, its files are not indexed", "dir", path, "err", err)
			}
			return nil // unreadable entry: skip it, keep walking
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || ex[d.Name()] || IsLinkedWorktree(path) || InOwnHome(path, home)) {
				return fs.SkipDir
			}
			return nil
		}
		if project != nil && ProjectLanguage(d.Name()) != "" {
			project(path)
		}
		if parser.ForFile(path) == nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if Skip(path, info, nil) == "" { // regular files only: a fifo or device is never opened below
			out = append(out, path)
			if known != nil && known(path, info) {
				text[path] = true
			}
		}
		return nil
	})
	if ign := GitIgnored(root, out); len(ign) > 0 {
		out = slices.DeleteFunc(out, func(f string) bool { return ign[f] })
	}
	// The binary check opens the file, which on Windows costs an antivirus
	// scan (about 10 ms a file not opened since boot): only files git keeps
	// are opened, never those of ignored directories or those known as text.
	out = slices.DeleteFunc(out, func(f string) bool { return !text[f] && bytes.IndexByte(readHead(f), 0) >= 0 })
	return out, err
}

// ProjectLanguage is the language whose files below its directory are named or
// linked through the project file name: a go.mod gives the import path of
// every Go package, a tsconfig or jsconfig the aliases of the imports,
// a package.json or pnpm-workspace.yaml the packages of a monorepo. "" for any
// other file.
func ProjectLanguage(name string) string {
	switch {
	case name == "go.mod":
		return "go"
	case name == "jsconfig.json", strings.HasPrefix(name, "tsconfig") && strings.HasSuffix(name, ".json"),
		name == "package.json", name == "pnpm-workspace.yaml":
		return "javascript"
	}
	return ""
}

// projectKey changes when a project file changes what the parsers take from
// it: the module line of a go.mod (its requirements do not count), the whole
// of a tsconfig, the packages a monorepo declares (keyed by the file that
// declares them: another package's entry point moves imports in all of it).
func projectKey(root, path string, shared *sync.Map) string {
	switch filepath.Base(path) {
	case "package.json", "pnpm-workspace.yaml":
		if k, ok := parser.ForLanguage("javascript").(parser.ProjectKeyer); ok {
			return k.ProjectKey(parser.File{Path: path, Root: root, Shared: shared})
		}
		return ""
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxFileSize {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if filepath.Base(path) == "go.mod" {
		for line := range bytes.Lines(data) {
			if f := strings.Fields(string(line)); len(f) > 1 && f[0] == "module" {
				return f[1]
			}
		}
		return ""
	}
	return contentHash(data)
}

var inSubmodule = regexp.MustCompile(`is in submodule '(.*)'`)

// GitIgnored returns the files among files that git ignores, by every
// .gitignore and the user's excludes; tracked files are never ignored. A
// directory with its own .git is a separate repository and follows its own
// rules, not its parent's, unless the repository around it ignores that
// directory (a legacy app kept as a nested repo under an ignored folder):
// then every file in it is ignored. Files outside any git work tree are
// never ignored.
func GitIgnored(root string, files []string) map[string]bool {
	repoOf := map[string]string{}
	var repo func(dir string) string
	repo = func(dir string) string {
		if r, ok := repoOf[dir]; ok {
			return r
		}
		r := root
		if len(dir) > len(root) {
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				r = dir
			} else {
				r = repo(filepath.Dir(dir))
			}
		}
		repoOf[dir] = r
		return r
	}
	groups := map[string][]string{}
	for _, f := range files {
		r := repo(filepath.Dir(f))
		groups[r] = append(groups[r], f)
	}
	// dropped: the nested repository r lies in a directory an enclosing one ignores.
	drop := map[string]bool{}
	var dropped func(r string) bool
	dropped = func(r string) bool {
		if r == root {
			return false
		}
		d, ok := drop[r]
		if !ok {
			parent := repo(filepath.Dir(r))
			d = dropped(parent) || exec.Command("git", "-C", parent, "check-ignore", "-q", r).Run() == nil
			drop[r] = d
		}
		return d
	}
	var ign map[string]bool
	for r, fs := range groups {
		if dropped(r) {
			if ign == nil {
				ign = map[string]bool{}
			}
			for _, f := range fs {
				ign[f] = true
			}
			continue
		}
		var out []byte
		for {
			cmd := exec.Command("git", "-C", r, "check-ignore", "--stdin", "-z")
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			cmd.Stdin = strings.NewReader(strings.Join(fs, "\x00"))
			var err error
			out, err = cmd.Output() // exit 1: nothing ignored; 128: not a repo or no git
			// A path in a submodule whose directory lost its .git ends git
			// there, and every path after it would count as not ignored: ask
			// again without that submodule's files.
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				break
			}
			m := inSubmodule.FindSubmatch(exit.Stderr)
			if m == nil {
				break
			}
			sub := filepath.Join(r, string(m[1])) + string(filepath.Separator)
			rest := slices.DeleteFunc(slices.Clone(fs), func(f string) bool { return strings.HasPrefix(f, sub) })
			if len(rest) == len(fs) || len(rest) == 0 {
				break
			}
			fs = rest
		}
		for _, p := range bytes.Split(out, []byte{0}) {
			if len(p) > 0 {
				if ign == nil {
					ign = map[string]bool{}
				}
				ign[string(p)] = true
			}
		}
	}
	return ign
}

// IsLinkedWorktree reports whether dir is a linked git worktree: its .git is
// a file naming a gitdir that has a commondir (a submodule's has none).
func IsLinkedWorktree(dir string) bool {
	// The repo controls .git: only a small regular file (one pointing at
	// /dev/zero or a FIFO would exhaust memory or hang).
	p := filepath.Join(dir, ".git")
	if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() || info.Size() > 4<<10 {
		return false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return false
	}
	if gitdir = strings.TrimSpace(gitdir); !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	_, err = os.Stat(filepath.Join(gitdir, "commondir"))
	return err == nil
}

// LinkedWorktreeOf returns the linked git worktree below root that contains
// path, or "". known caches IsLinkedWorktree per directory; nil caches nothing.
func LinkedWorktreeOf(root, path string, known map[string]bool) string {
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	dir := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		is, ok := known[dir]
		if !ok {
			is = IsLinkedWorktree(dir)
			if known != nil {
				known[dir] = is
			}
		}
		if is {
			return dir
		}
	}
	return ""
}

func set(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// sizeCap is the largest size at which the file at path is indexed.
func sizeCap(path string) int64 {
	a := parser.ForFile(path)
	if a == nil || a.Language() == "docs" || a.Language() == "html" || strings.EqualFold(filepath.Ext(path), ".tscn") {
		return largeFile
	}
	return maxFileSize
}

// generatedMark is a line that starts by saying a program wrote the file. The
// weaker "Generated by x" also stands above one table of a hand-written file,
// so it needs a "do not edit" next to it; the capitals keep out the second line
// of a sentence ("... the // code generated by protoc").
var generatedMark = regexp.MustCompile(`(?m)^[ \t/*#]*(?:(?i:@generated)\b` +
	`|C(?i:ode generated (?:by|via|from)\b)` +
	`|T(?i:his (?:file|code|module) (?:is|was|has been) (?:auto(?:matically)?[- ]?)?generated\b)` +
	`|(?i:(?:code )?(?:auto(?:matically)?[- ]?)?generated(?: (?:by|from|via|using|code|file)\b|:)(?s:.{0,200}?)\bdo not (?:edit|modify)\b))`)

// bulk reports why the source file over largeFile that starts with head is not
// worth its parse, "" when it looks hand-written.
// shortcut: a bundle that is not minified (rollup output) passes, its cost is
// bounded like that of any file; read more than the head if they fill indexes.
func bulk(head []byte) string {
	for l := range bytes.Lines(head) {
		if len(l) > maxHeadLine {
			return "over 256 KiB and minified"
		}
	}
	if generatedMark.Match(head) {
		return "over 256 KiB and generated"
	}
	return ""
}

// Skip reports why a file is left out of the index, or "" when it is
// indexed. head is the first bytes of the file (up to headSize), nil when the
// caller has none; a source file over largeFile is then opened to read them.
func Skip(path string, info fs.FileInfo, head []byte) string {
	if !info.Mode().IsRegular() {
		return "not a regular file"
	}
	if n := sizeCap(path); info.Size() > n {
		if n == largeFile {
			return "over 256 KiB"
		}
		return "over 1 MiB"
	}
	if !utf8.ValidString(path) {
		return "path is not valid UTF-8" // the store keeps paths as JSON text, which would alter it
	}
	base := strings.ToLower(filepath.Base(path))
	switch {
	case strings.HasSuffix(base, ".min.js"), strings.HasSuffix(base, ".min.css"), strings.HasSuffix(base, ".map"):
		return "minified"
	case lockfiles[base]:
		return "lockfile"
	case Secret(path):
		return "secret"
	}
	if parser.ForFile(path) == nil {
		return "no analyzer"
	}
	large := info.Size() > largeFile
	if large && head == nil {
		head = readHead(path)
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "binary"
	}
	if large {
		return bulk(head)
	}
	return ""
}

// Secret reports a file that holds credentials by its name. A secret inside
// a file with an ordinary name (config.toml) is not caught.
func Secret(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	ext := filepath.Ext(base)
	switch {
	case base == ".env", strings.HasPrefix(base, ".env."), strings.HasPrefix(base, "id_rsa"),
		base == ".npmrc", base == ".pypirc", base == ".netrc":
		return true
	case ext == ".pem", ext == ".key", ext == ".p12", ext == ".pfx":
		return true
	}
	// credentials.json, secrets.yaml: data files only, credentials.go is code.
	switch strings.TrimSuffix(base, ext) {
	case "credentials", "secrets":
		switch ext {
		case "", ".json", ".yaml", ".yml", ".toml", ".ini", ".xml", ".properties", ".conf", ".cfg", ".txt":
			return true
		}
	}
	return false
}

func readHead(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, headSize)
	n, _ := io.ReadFull(f, buf)
	return buf[:n]
}
