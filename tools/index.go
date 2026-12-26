package tools

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/embed"
	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/update"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- rag_index_workspace ----

// IndexInput is the input of rag_index_workspace.
type IndexInput struct {
	WorkspaceRoot string `json:"workspace_root,omitempty" jsonschema:"Required: absolute path of the repository root (it holds .git; without git, go.mod, package.json, ...), never a subdirectory."`
	Mode          string `json:"mode,omitempty" jsonschema:"incremental (default) or recreate."`
	Force         bool   `json:"force,omitempty" jsonschema:"With recreate: drop a complete index too. Only when the user asked for a rebuild from scratch."`
	Confirm       bool   `json:"confirm,omitempty" jsonschema:"True only when a tool called workspace_root doubtful and the user then confirmed this directory in this conversation, never on your own."`
}

func (t *tools) indexWorkspace(ctx context.Context, req *mcp.CallToolRequest, in IndexInput) (*mcp.CallToolResult, any, error) {
	switch in.Mode {
	case "":
		in.Mode = "incremental"
	case "incremental", "recreate":
	default:
		return fail("mode must be incremental or recreate")
	}
	if in.Confirm && strings.TrimSpace(in.WorkspaceRoot) != "" {
		_ = t.e.ConfirmRoot(in.WorkspaceRoot) // a refused root is reported by resolveRoot below
	}
	// Not open: it waits for the embedder, which on first use downloads the
	// runtime and loads the model. The run is queued at once and reports an
	// embedder that cannot start as its own failure.
	w, err := t.resolveRoot(ctx, req, in.WorkspaceRoot)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return fail(err.Error())
	}
	var notes []string
	if in.Mode == "recreate" && !in.Force && complete(w.Status()) {
		in.Mode = "incremental"
		notes = append(notes, "the index is complete, so it is kept and only the files that changed are read again; if the user asked for a rebuild from scratch, call again with mode=recreate and force=true")
	}
	data := map[string]any{"root": w.Root, "collection": w.Collection, "mode": in.Mode}
	if st, err := index.LoadState(w.Root); in.Mode == "incremental" && err == nil && len(st.Files) > 0 {
		if tokens := index.EmbedTokens(t.cfg.EmbedMaxTokens); st.Format != index.Format {
			data["full_reindex"] = fmt.Sprintf("index format %d -> %d: every file is re-indexed", st.Format, index.Format)
		} else if st.EmbedTokens != tokens {
			data["full_reindex"] = fmt.Sprintf("embed_max_tokens %d -> %d: every file is re-indexed", st.EmbedTokens, tokens)
		}
	}
	if t.cfg.AutoCreateIDERules {
		if err := engine.WriteIDERules(w.Root); err != nil {
			notes = append(notes, "IDE rules not written: "+err.Error())
		}
	}
	w.Index(in.Mode == "recreate")
	return reply("indexing", strings.Join(append([]string{"queued an index run (" + in.Mode + "); poll rag_server_info for progress"}, notes...), "; "), data, w)
}

// ---- rag_server_info ----

// InfoInput is the (empty) input of rag_server_info.
type InfoInput struct{}

// Update is the result of the release check.
type Update struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"` // "unknown" when the check failed
	Available bool   `json:"available"`
}

// KnownRoot is one workspace from roots.json with its persisted index state.
type KnownRoot struct {
	Root    string `json:"root"`
	State   string `json:"state"` // not_indexed|queued|indexing|done|failed|interrupted|<phase>
	Files   int    `json:"last_run_files"`
	Total   int    `json:"total,omitempty"` // files of the run in progress
	Ended   string `json:"ended_at,omitempty"`
	Warning string `json:"warning,omitempty"` // index.Status.Warning of the last run
}

func (t *tools) serverInfo(_ context.Context, _ *mcp.CallToolRequest, _ InfoInput) (*mcp.CallToolResult, any, error) {
	// Nothing here waits: the embedder reports its state without starting,
	// and the release check never delays the answer (see update).
	data := map[string]any{
		"version":   t.version,
		"pid":       os.Getpid(),
		"uptime":    time.Since(t.started).Round(time.Second).String(),
		"embedder":  embedderStatus(t.e.Embedder()),
		"update":    t.update(),
		"languages": parser.Languages(),
		"roots":     knownRoots(t.e),
	}
	return reply("ok", "", data, nil)
}

// embedderStatus is the embedder's own report, or just its model name for
// one that has no state to report.
func embedderStatus(em embed.Embedder) embed.Status {
	if s, ok := em.(interface{ Status() embed.Status }); ok {
		return s.Status()
	}
	return embed.Status{Model: em.Model(), State: "running"}
}

// update returns the latest release tag (cached for 24 h by update.Latest)
// and whether it is newer than this server.
// update answers from the cached release check. A missing or old cache is
// refreshed in the background, for the next answer: GitHub may be slow or
// unreachable, and no clock decides how long that is.
func (t *tools) update() Update {
	u := Update{Current: t.version, Latest: "unknown"}
	l, fresh := update.Cached(t.releases)
	if !fresh && t.refreshing.CompareAndSwap(false, true) {
		t.bg.Add(1)
		go func() {
			defer t.bg.Done()
			defer t.refreshing.Store(false)
			update.Latest(context.Background(), t.http, t.releases)
		}()
	}
	if l != "" {
		u.Latest = l
		u.Available = update.Less(t.version, l)
	}
	return u
}

// knownRoots lists roots.json with the persisted status of each root, or the
// live one for a root this process is indexing or has queued.
func knownRoots(e *engine.Engine) []KnownRoot {
	roots, _ := engine.ReadRoots() // the engine logs an unreadable file
	out := make([]KnownRoot, 0, len(roots))
	for _, r := range roots {
		k := KnownRoot{Root: r, State: "not_indexed"}
		// The index status lives under ~/.ragcode, so it outlives a deleted root.
		if fi, err := os.Stat(r); err != nil || !fi.IsDir() {
			k.State = "missing"
			out = append(out, k)
			continue
		}
		if s, ok := index.ReadStatus(r); ok {
			k.State, k.Files, k.Warning = s.Phase, s.Done, s.Warning
			switch {
			case !s.EndedAt.IsZero():
				k.Ended = s.EndedAt.Format(time.RFC3339)
			case s.Phase != "" && !index.Running(r):
				k.State = "interrupted"
			}
		}
		if w := e.Loaded(r); w != nil {
			if s := w.Status(); s.Running || s.Queued {
				info := indexInfo(w)
				k.State, k.Files, k.Total, k.Ended = info.State, info.Done, info.Total, ""
			}
		}
		out = append(out, k)
	}
	return out
}

// complete: the index holds the whole project, up to the files that changed since.
func complete(s engine.Status) bool { return updating(s) || !s.Running && s.Phase == "done" }
