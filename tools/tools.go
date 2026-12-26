// Package tools registers the rag_* MCP tools on top of the engine. Every
// tool takes workspace_root (the absolute project path), answers with one
// JSON text block {status, message, data, index} and reports a dependency
// that is down instead of hanging.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	"github.com/doITmagic/rag-code-mcp/v2/internal/update"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/store"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Response is the JSON body of every tool answer.
type Response struct {
	Status  string     `json:"status"` // ok|not_indexed|indexing|dependency_down|low_memory|ambiguous|error
	Message string     `json:"message,omitempty"`
	Data    any        `json:"data,omitempty"`
	Index   *IndexInfo `json:"index,omitempty"`
}

// IndexInfo summarizes the workspace index state inside a response.
type IndexInfo struct {
	State   string `json:"state"`          // not_indexed|queued|indexing|updating|done|failed
	Done    int    `json:"done,omitempty"` // files of the run; only while it is not done
	Total   int    `json:"total,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Age     string `json:"age,omitempty"` // time since the last finished run
	Error   string `json:"error,omitempty"`
	Watch   string `json:"watch,omitempty"`   // set when edits are not indexed automatically
	Warning string `json:"warning,omitempty"` // the last run went on with less than asked (index.Status.Warning)
}

type tools struct {
	settled  sync.Map // root -> when an answer last waited in settle
	e        *engine.Engine
	cfg      config.Config
	version  string
	started  time.Time
	releases string // GitHub release URL of this version (update.Source); tests point it at a local server
	http     *http.Client

	rootsMu sync.Mutex
	roots   map[*mcp.ServerSession][]string // the projects each session has asked about

	refreshing atomic.Bool    // a background release check is running
	bg         sync.WaitGroup // background work, for tests to wait on
}

// Register adds every rag_* tool to server.
func Register(server *mcp.Server, e *engine.Engine, cfg config.Config, version string, startedAt time.Time) {
	t := &tools{e: e, cfg: cfg, version: version, started: startedAt,
		releases: update.Source(version),
		http:     http.DefaultClient}
	t.register(server)
}

func (t *tools) register(server *mcp.Server) {
	server.AddReceivingMiddleware(rootMiddleware)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_search", Description: "Search the code: by exact name for an identifier, by exact text for a piece of code such as items()->delete(), otherwise by meaning and words. Narrow it with language, path_prefix or kinds. The code itself comes with up to 4 results, or with full=true."}, t.search)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_find_usages", Description: "Every reference to a symbol (calls, extends, implements, uses), one line each: line, calling function, source. For an interface or a base class also the types and methods that implement or override it and the calls on them. Those marked by name need a check, the others are confirmed. The message compares the list with a text search of the name: no grep needed after it."}, t.findUsages)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_call_hierarchy", Description: "Callers (incoming) and callees (outgoing) of a function, also through other functions, up to depth 4."}, t.callHierarchy)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_list_package_exports", Description: "The exported symbols of a package or module, grouped by kind."}, t.listExports)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_read_file_context", Description: "Read a file of the workspace: a symbol with its relations, a line range, or the outline plus the first 120 lines."}, t.readFile)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_index_workspace", Description: "Index the workspace; runs start on their own. mode=incremental reads the changed files; mode=recreate builds a broken index again, which can take hours; a complete one only with force."}, t.indexWorkspace)
	mcp.AddTool(server, &mcp.Tool{Name: "rag_server_info", Description: "Server version, state, updates, languages and known workspaces."}, t.serverInfo)
}

// ---- responses ----

// reply answers from the index: an ok answer while a run is in progress or
// queued is indexing, since the results may be incomplete. Over an index that
// was complete it stays ok and says what is missing.
func reply(status, msg string, data any, w *engine.Workspace) (*mcp.CallToolResult, any, error) {
	return answer(status, msg, data, w, true)
}

// freeAfter is how long after the last answer idleFree runs: not at each one,
// an agent calls in bursts and the next parse decodes its grammar again.
var freeAfter = 10 * time.Second // tests shorten it

// idleFree hands back what the answers left behind (parsed trees, grammars,
// the text of searched files): a server can stay idle for days, and every open
// client window has one.
var idleFree = func() *time.Timer {
	t := time.AfterFunc(time.Hour, func() {
		parser.ReleaseParsers()
		runtime.GC() // the buffers of a sync.Pool outlive the one collection of FreeOSMemory
		debug.FreeOSMemory()
	})
	t.Stop() // armed by the first answer
	return t
}()

// answer is reply; partial says whether the answer depends on the index.
func answer(status, msg string, data any, w *engine.Workspace, partial bool) (*mcp.CallToolResult, any, error) {
	idleFree.Reset(freeAfter)
	r := Response{Status: status, Message: msg, Data: data}
	if w != nil {
		r.Index = indexInfo(w)
		if st := r.Index.State; partial && status == "ok" && st == "updating" {
			// Said to be incomplete, an agent reads all the code again.
			note := "; the index is complete up to its last run, files changed after it are being looked for"
			if n := r.Index.Total - r.Index.Done; n > 0 {
				note = fmt.Sprintf("; the index is complete except for %d changed files being read again", n)
			}
			r.Message = strings.TrimPrefix(r.Message+note, "; ")
		} else if partial && status == "ok" && (st == "indexing" || st == "queued") {
			r.Status = "indexing"
			r.Message = strings.TrimPrefix(r.Message+"; index run in progress: results may be incomplete until it ends", "; ")
		}
		if r.Message == "" && (r.Index.State == "failed" || r.Index.State == "interrupted") {
			why := ""
			if r.Index.Error != "" {
				why = " (" + r.Index.Error + ")"
			}
			r.Message = fmt.Sprintf("last index run %s%s; run rag_index_workspace to retry", r.Index.State, why)
		}
	}
	if update.Replaced() {
		r.Message = strings.TrimPrefix(r.Message+"; "+update.RestartNote, "; ")
	}
	text, err := encode(r)
	if err != nil {
		return fail("cannot encode the response: " + err.Error())
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

func encode(r any) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // an agent reads this: \u003c for every < costs 6 characters
	err := enc.Encode(r)
	return strings.TrimSuffix(b.String(), "\n"), err
}

// fail is a tool error: one actionable sentence, IsError set.
func fail(msg string) (*mcp.CallToolResult, any, error) {
	idleFree.Reset(freeAfter)
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
}

func indexInfo(w *engine.Workspace) *IndexInfo {
	s := w.Status()
	info := &IndexInfo{Done: s.Done, Total: s.Total, Branch: s.Branch, Error: s.LastError, Warning: s.Warning}
	if info.Error == "" && !s.Running && !s.Queued {
		info.Error = s.Error // after a restart: the error index_status.json kept
	}
	switch {
	case updating(s):
		info.State = "updating"
		info.Error = "" // of a run that waits for another process: the same thing twice
		if s.Phase == "done" {
			info.Done, info.Total = 0, 0 // of the run before
		}
	case s.Running:
		info.State = "indexing"
	case s.Queued:
		info.State = "queued"
	case s.Phase == "":
		info.State = "not_indexed"
	default:
		info.State = s.Phase
		if s.Phase == "done" {
			info.Done, info.Total = 0, 0
		}
	}
	if s.Unwatched != "" {
		info.Watch = "off (" + s.Unwatched + "): run rag_index_workspace after editing files"
	}
	if !s.EndedAt.IsZero() {
		info.Age = time.Since(s.EndedAt).Round(time.Second).String()
	}
	return info
}

// ---- workspace resolution ----

type assumedKey struct{} // context key of the *string resolveRoot leaves the root in that it assumed

// rootMiddleware lists workspace_root as required, since models leave out what
// is optional, while a call without it still gets to resolveRoot. An answer
// about a root that was assumed starts with that root.
func rootMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		assumed := ""
		res, err := next(context.WithValue(ctx, assumedKey{}, &assumed), method, req)
		switch r := res.(type) {
		case *mcp.ListToolsResult:
			if r == nil {
				break
			}
			list := *r
			list.Tools = slices.Clone(r.Tools)
			for i, tl := range list.Tools {
				if s, ok := tl.InputSchema.(*jsonschema.Schema); ok && s.Properties["workspace_root"] != nil {
					tool, schema := *tl, *s // the server checks calls against its own copy
					schema.Required = append([]string{"workspace_root"}, s.Required...)
					tool.InputSchema, list.Tools[i] = &schema, &tool
				}
			}
			return &list, err
		case *mcp.CallToolResult:
			if assumed == "" || r == nil || len(r.Content) != 1 {
				break
			}
			text, ok := r.Content[0].(*mcp.TextContent)
			if !ok {
				break
			}
			note := "workspace_root was missing: used " + assumed + ", the project of this session's earlier calls; check that it is the one you mean and pass it on every call"
			var a struct {
				Response
				Data json.RawMessage `json:"data,omitempty"` // as it is
			}
			if r.IsError || json.Unmarshal([]byte(text.Text), &a) != nil {
				text.Text = note + "; " + text.Text
				break
			}
			a.Message = strings.TrimSuffix(note+"; "+a.Message, "; ")
			if s, err := encode(a); err == nil {
				text.Text = s
			}
		}
		return res, err
	}
}

// resolveRoot returns the workspace for root; "" falls back to the client's
// roots when it lists exactly one, then to the only project the session has
// asked about.
func (t *tools) resolveRoot(ctx context.Context, req *mcp.CallToolRequest, root string) (*engine.Workspace, error) {
	if strings.TrimSpace(root) != "" {
		w, err := t.e.Workspace(root)
		if err == nil {
			t.remember(req, w.Root)
		}
		return w, err
	}
	w, err := t.clientRoot(ctx, req)
	if !errors.Is(err, errNoRoot) || req.Params.Name == "rag_index_workspace" { // what changes an index names its project
		return w, err
	}
	t.rootsMu.Lock()
	known := slices.Clone(t.roots[req.Session])
	t.rootsMu.Unlock()
	switch len(known) {
	case 0:
		return nil, err
	case 1:
		if w, err = t.e.Workspace(known[0]); err == nil {
			if assumed, ok := ctx.Value(assumedKey{}).(*string); ok {
				*assumed = w.Root
			}
		}
		return w, err
	}
	return nil, fmt.Errorf("%w; this session asked about several: %s", errNoRoot, strings.Join(known, ", "))
}

// remember notes that the session of req asked about root. Over HTTP every
// request is a session of its own: there is nothing to remember.
func (t *tools) remember(req *mcp.CallToolRequest, root string) {
	if req.Extra != nil && req.Extra.Header != nil {
		return
	}
	t.rootsMu.Lock()
	defer t.rootsMu.Unlock()
	if !slices.Contains(t.roots[req.Session], root) {
		if t.roots == nil {
			t.roots = map[*mcp.ServerSession][]string{}
		}
		t.roots[req.Session] = append(t.roots[req.Session], root)
	}
}

var errNoRoot = errors.New("workspace_root is missing: pass the absolute path of the project directory")

// clientRoot is the workspace of the one root the client lists; errNoRoot when
// it lists none or several.
func (t *tools) clientRoot(ctx context.Context, req *mcp.CallToolRequest) (*engine.Workspace, error) {
	// A client that did not declare roots need not answer roots/list: asking would hang the call.
	if p := req.Session.InitializeParams(); p == nil || p.Capabilities == nil || p.Capabilities.RootsV2 == nil {
		return nil, errNoRoot
	}
	res, err := req.Session.ListRoots(ctx, nil)
	if err != nil || len(res.Roots) != 1 {
		n := 0
		if res != nil {
			n = len(res.Roots)
		}
		slog.Debug("tools: no usable client root", "err", err, "roots", n)
		return nil, errNoRoot
	}
	u, err := url.Parse(res.Roots[0].URI)
	if err != nil || u.Scheme != "file" {
		return nil, errors.New("the client root is not a file:// URI: pass workspace_root, the absolute path of the project directory")
	}
	root := u.Path
	if h := u.Host; h != "" && !strings.EqualFold(h, "localhost") {
		if runtime.GOOS != "windows" {
			return nil, fmt.Errorf("the client root %s is on host %s, not a local path: pass workspace_root, the absolute path of the project directory on this machine", res.Roots[0].URI, h)
		}
		root = "//" + h + root // file://wsl.localhost/Ubuntu/x is the UNC path \\wsl.localhost\Ubuntu\x
	}
	if runtime.GOOS == "windows" && len(root) > 2 && root[0] == '/' && root[2] == ':' {
		root = root[1:] // file:///c:/x parses to /c:/x
	}
	w, err := t.e.Workspace(filepath.FromSlash(root))
	if err == nil {
		t.remember(req, w.Root)
	}
	return w, err
}

// resolve is the part of open that every tool shares: the workspace for root,
// or the answer to return.
func (t *tools) resolve(ctx context.Context, req *mcp.CallToolRequest, root string) (*engine.Workspace, *mcp.CallToolResult) {
	w, err := t.resolveRoot(ctx, req, root)
	if err != nil {
		res, _, _ := fail(err.Error())
		return nil, res
	}
	if err := ctx.Err(); err != nil {
		res, _, _ := fail(err.Error())
		return nil, res
	}
	return w, nil
}

// openLookup is open for the tools that read the index and embed nothing
// (usages, call hierarchy, package exports): they never wait for the embedder,
// which may be downloading its model, loading it or short of memory. A missing
// index comes back from the first read as not_indexed.
func (t *tools) openLookup(ctx context.Context, req *mcp.CallToolRequest, root string) (*engine.Workspace, *mcp.CallToolResult) {
	w, res := t.resolve(ctx, req, root)
	if res == nil {
		t.settle(ctx, w)
	}
	return w, res
}

var settleFor = time.Second // tests change it

// settle waits a moment while a run looks for the changed files of a complete
// index, at the start of a server mostly: it is over in less, and the answer
// then needs no word about it. Once in a while only, for a run that goes on.
func (t *tools) settle(ctx context.Context, w *engine.Workspace) {
	if at, ok := t.settled.Load(w.Root); !updating(w.Status()) || ok && time.Since(at.(time.Time)) < 30*time.Second {
		return
	}
	t.settled.Store(w.Root, time.Now())
	for end := time.Now().Add(settleFor); updating(w.Status()) && time.Now().Before(end) && ctx.Err() == nil; {
		time.Sleep(20 * time.Millisecond)
	}
}

// updating: a run is waiting or in progress and the one before it got through,
// also when it has not written its first status yet (Phase is still "done").
func updating(s engine.Status) bool {
	return s.Running && (s.Complete || s.Phase == "done") || s.Queued && !s.Running && s.Phase == "done"
}

// open resolves the root and checks the dependencies of a search: the embedder
// answers at once, or says that it is downloading, low on memory or down. The
// result is nil when the tool can go on; otherwise it is the answer to return.
func (t *tools) open(ctx context.Context, req *mcp.CallToolRequest, root string) (*engine.Workspace, *mcp.CallToolResult) {
	w, res := t.resolve(ctx, req, root)
	if res != nil {
		return nil, res
	}
	t.settle(ctx, w)
	if ok, msg := w.Ready(ctx); !ok && msg != engine.ErrNotIndexed.Error() {
		status := "dependency_down"
		if strings.HasPrefix(msg, embed.ErrLowMemory.Error()) {
			status = "low_memory"
		}
		res, _, _ := reply(status, msg, nil, w)
		return w, res
	}
	return w, nil
}

// notIndexed is the answer when a store call said the collection is missing;
// the engine has already queued the first run when auto_index is on.
func notIndexed(w *engine.Workspace) (*mcp.CallToolResult, any, error) {
	status := "not_indexed"
	if s := w.Status(); s.Running || s.Queued {
		status = "indexing"
	}
	return reply(status, engine.ErrNotIndexed.Error(), nil, w)
}

// storeErr maps an error from Search/Scroll to a response; a cancelled
// or expired request is a plain error, not a dependency that is down.
func storeErr(ctx context.Context, w *engine.Workspace, err error) (*mcp.CallToolResult, any, error) {
	if cerr := ctx.Err(); cerr != nil {
		return fail(cerr.Error())
	}
	if errors.Is(err, engine.ErrNotIndexed) {
		return notIndexed(w)
	}
	if errors.Is(err, embed.ErrLowMemory) {
		return reply("low_memory", err.Error(), nil, w)
	}
	if errors.Is(err, embed.ErrFetching) {
		return reply("dependency_down", engine.FetchingMsg, nil, w)
	}
	return reply("dependency_down", err.Error()+": see the embedder state in rag_server_info", nil, w)
}

// lookupErr is storeErr for the tools that embed nothing: a failure there is
// the index store's, not the embedder's.
func lookupErr(ctx context.Context, w *engine.Workspace, err error) (*mcp.CallToolResult, any, error) {
	if cerr := ctx.Err(); cerr != nil {
		return fail(cerr.Error())
	}
	if errors.Is(err, engine.ErrNotIndexed) {
		return notIndexed(w)
	}
	return reply("dependency_down", fmt.Sprintf("index store unavailable (%v)", err), nil, w)
}

// insideRoot resolves p (absolute or relative to root, symlinks followed like
// the engine does for root) and checks it stays under root. A path that does
// not exist is only cleaned; the caller's open or stat fails on it anyway.
func insideRoot(root, p string) (string, error) {
	if p == "" {
		return "", errors.New("file_path is empty")
	}
	p = strings.TrimPrefix(p, "res://") // Godot resource path: relative to the project root
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	// Windows paths ignore case; EvalSymlinks fixes the case of an existing path only.
	p, ok := within(root, p, runtime.GOOS == "windows")
	if !ok {
		return "", fmt.Errorf("%s is outside the workspace root %s", p, root)
	}
	return p, nil
}

// within reports whether p is root or under it, and returns p spelled with
// root's own case; fold compares case-insensitively.
func within(root, p string, fold bool) (string, bool) {
	n := len(root)
	if len(p) < n || (len(p) > n && p[n] != filepath.Separator) {
		return p, false
	}
	if p[:n] != root && (!fold || !strings.EqualFold(p[:n], root)) {
		return p, false
	}
	return root + p[n:], true
}

// live drops the hits whose file is gone from disk (deleted with the watcher
// off, while the server was down or within the debounce) and queues their
// purge. Each path is stat'ed once.
func live(w *engine.Workspace, hits []store.Hit) []store.Hit {
	alive := map[string]bool{}
	var gone []string
	var out []store.Hit
	for _, h := range hits {
		p := h.Symbol.FilePath
		ok, seen := alive[p]
		if !seen {
			_, err := os.Stat(p)
			ok = !errors.Is(err, fs.ErrNotExist)
			alive[p] = ok
			if !ok {
				gone = append(gone, p)
			}
		}
		if ok {
			out = append(out, h)
		}
	}
	w.IndexFiles(nil, gone)
	return out
}

// readLines returns the lines of an indexed file, nil when it cannot be read.
// The file may have changed since indexing: a symlink out of the root or to
// a secret file, a FIFO or a huge file is not read.
func readLines(root, path string) []string {
	p, err := insideRoot(root, path)
	if err != nil || index.Secret(p) {
		return nil
	}
	if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() || info.Size() > maxReadSize {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n")
}

// capLines keeps the first n lines of s, each cut at maxLineBytes.
func capLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	more := len(lines) > n
	if more {
		lines = lines[:n]
	}
	for i, l := range lines {
		lines[i] = capLine(l)
	}
	if more {
		lines = append(lines, "… (truncated)")
	}
	return strings.Join(lines, "\n")
}

func isTestFile(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	dir := filepath.ToSlash(filepath.Dir(path)) + "/"
	return strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasPrefix(base, "test_") || strings.Contains(dir, "/test/") || strings.Contains(dir, "/tests/") || strings.Contains(dir, "/__tests__/") || strings.Contains(dir, "/testdata/")
}
