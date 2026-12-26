package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client that sends capabilities {} (no "roots") and never answers
// server-to-client requests must get the missing-root error at once for an
// empty workspace_root, and the server must not send roots/list at all.
func TestEmptyRootClientWithoutRootsCapability(t *testing.T) {
	v := newEnv(t, false, nil)
	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	v.t.register(server)
	ct, st := mcp.NewInMemoryTransports()
	_, err := server.Connect(context.Background(), st, nil)
	require.NoError(t, err)

	var asked atomic.Int32
	c := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"},
		&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}) // no roots capability
	c.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "roots/list" {
				asked.Add(1)
				<-ctx.Done() // never answer, like the Z13 client
				return nil, ctx.Err()
			}
			return next(ctx, method, req)
		}
	})
	cs, err := c.Connect(context.Background(), ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(t, err)
	t.Cleanup(func() { cs.Close() })

	for name, args := range map[string]map[string]any{
		"rag_search":            {"workspace_root": "", "query": "x", "limit": 1},
		"rag_read_file_context": {"workspace_root": "", "file_path": "pkg/a.fk"},
		"rag_index_workspace":   {"workspace_root": ""},
	} {
		// Test-local deadline: today the call hangs on roots/list until it.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		cancel()
		require.NoError(t, err, "%s: no answer before the test deadline (server waits on roots/list)", name)
		assert.True(t, res.IsError, name)
		assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, "workspace_root is missing", name)
	}
	assert.Zero(t, asked.Load(), "roots/list was sent to a client that did not declare roots")
}

// fileURI is the file:// URI of the local path p on host: a Windows drive
// path gets the leading slash RFC 8089 puts before it (file:///C:/x).
func fileURI(host, p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + host + p
}

// A client root file://<host>/path names a path on another machine: outside
// Windows (where it is a UNC path) it is refused with an error naming the URI
// and asking for workspace_root, never opened as the local path. A root on
// file://localhost/ is local.
func TestClientRootFileURIHost(t *testing.T) {
	v := newEnv(t, true, nil)
	call := func(uri string) *mcp.CallToolResult {
		server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
		v.t.register(server)
		ct, st := mcp.NewInMemoryTransports()
		_, err := server.Connect(context.Background(), st, nil)
		require.NoError(t, err)
		client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil)
		client.AddRoots(&mcp.Root{URI: uri})
		cs, err := client.Connect(context.Background(), ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cs.Close() })
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "rag_search", Arguments: map[string]any{"query": "Foo"}})
		require.NoError(t, err)
		return res
	}

	assert.False(t, call(fileURI("localhost", v.root)).IsError, "file://localhost/ is this machine")

	if runtime.GOOS == "windows" {
		// VS Code sends the drive colon percent-encoded: file:///c%3A/Users/x.
		enc := "file:///" + strings.Replace(filepath.ToSlash(v.root), ":", "%3A", 1)
		assert.False(t, call(enc).IsError, enc)
		return // file://host/share/x is the UNC path \\host\share\x there
	}
	remote := fileURI("remote-host.example", v.root)
	res := call(remote)
	require.True(t, res.IsError, "a root on another host must not open the local %s", v.root)
	msg := res.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, msg, remote)
	assert.Contains(t, msg, "workspace_root")
}

// A call without workspace_root is about the project of the session's earlier
// calls, and the answer names it. With two projects it cannot be known which.
func TestMissingRootIsTheSessionsOnlyRoot(t *testing.T) {
	v := newEnv(t, true, nil)
	other := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(other, "go.mod"), []byte("module other\n"), 0o644))
	for _, protocol := range []string{"2025-11-25", ""} { // "": the newest, without a handshake
		connect := func() func(name string, args map[string]any) (bool, string) {
			server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
			v.t.register(server)
			ct, st := mcp.NewInMemoryTransports()
			_, err := server.Connect(context.Background(), st, nil)
			require.NoError(t, err)
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}).
				Connect(context.Background(), ct, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
			require.NoError(t, err)
			t.Cleanup(func() { _ = cs.Close() })
			return func(name string, args map[string]any) (bool, string) {
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
				require.NoError(t, err)
				return res.IsError, res.Content[0].(*mcp.TextContent).Text
			}
		}
		call := connect()
		failed, msg := call("rag_search", map[string]any{"query": "Foo"})
		assert.True(t, failed, "nothing is known yet")
		assert.Contains(t, msg, "workspace_root is missing")

		failed, msg = call("rag_search", map[string]any{"query": "Foo", "workspace_root": v.root})
		require.False(t, failed, msg)
		assert.NotContains(t, msg, "workspace_root was missing")
		for name, args := range map[string]map[string]any{
			"rag_search":               {"query": "Foo"},
			"rag_find_usages":          {"symbol": "Foo"},
			"rag_call_hierarchy":       {"symbol": "Foo"},
			"rag_list_package_exports": {"package": "pkg"},
			"rag_read_file_context":    {"file_path": "pkg/a.fk"},
		} {
			failed, msg = call(name, args)
			assert.False(t, failed, "%s: %s", name, msg)
			var r Response
			require.NoError(t, json.Unmarshal([]byte(msg), &r))
			assert.True(t, strings.HasPrefix(r.Message, "workspace_root was missing: used "+v.root+", the project of this session's earlier calls; check that it is the one you mean and pass it on every call"), "%s: %s", name, r.Message)
		}
		failed, _ = call("rag_index_workspace", map[string]any{"mode": "recreate"})
		assert.True(t, failed, "what changes an index names its project")

		failed, _ = connect()("rag_search", map[string]any{"query": "Foo"})
		assert.True(t, failed, "another session is another project")

		_, _ = call("rag_find_usages", map[string]any{"symbol": "Foo", "workspace_root": other})
		failed, msg = call("rag_search", map[string]any{"query": "Foo"})
		assert.True(t, failed)
		assert.Contains(t, msg, v.root)
		assert.Contains(t, msg, filepath.Base(other))
	}
}
