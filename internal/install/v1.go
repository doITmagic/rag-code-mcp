package install

import (
	"context"
	"errors"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/internal/idepaths"
	"github.com/doITmagic/rag-code-mcp/v2/internal/uninstall"
)

// qdrantImage is only used to delete v1's root-owned Qdrant data; v2 runs no
// Qdrant.
const qdrantImage = "qdrant/qdrant:v1.19.1"

// removeV1 deletes a RagCode v1 install (~/.local/share/ragcode): what v1's
// own uninstaller removes, plus the PATH line and Qdrant data it leaves.
// Nothing from v1 is reusable by v2. Failures are warned and skipped.
func removeV1(ctx context.Context, home string, out io.Writer) {
	share := filepath.Join(home, ".local", "share")
	installDir := filepath.Join(share, "ragcode")
	if _, err := os.Stat(installDir); err != nil {
		return
	}
	if within(installDir, config.HomeDir()) {
		warn(out, "RAGCODE_HOME is inside the v1 directory "+installDir+": v1 is not removed")
		return
	}
	step(out, "Removing RagCode v1 (its indexes are not compatible with v2; projects are indexed again)")
	// The v1 Ollama container is removed by removeOllama, which Run calls after this.
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", "ragcode-qdrant").Run()

	removeV1IDE(home, v1ConfigDir(runtime.GOOS, home), out)

	// A v1 server left running would serve from deleted files without Qdrant.
	v1Bin := filepath.Join(installDir, "bin", "rag-code-mcp")
	if runtime.GOOS == "windows" {
		v1Bin += ".exe"
	}
	uninstall.StopProcess(ctx, v1Bin)
	if err := os.RemoveAll(installDir); err != nil {
		warn(out, err.Error())
	}
	export := `export PATH="` + filepath.Join(installDir, "bin") + `:$PATH"`
	for _, rc := range []string{".bashrc", ".zshrc", ".profile"} {
		p := filepath.Join(home, rc)
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		kept := lines[:0:0]
		for _, l := range lines {
			if strings.TrimSpace(l) != export {
				kept = append(kept, l)
			}
		}
		if len(kept) != len(lines) {
			if err := os.WriteFile(p, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
				warn(out, err.Error())
			}
		}
	}

	// ~/.local/share/qdrant is a generic path a user's own Qdrant may share:
	// only v1's collections (prefix "ragcode") go, and the directory only when
	// no other collection is left and it holds nothing but what Qdrant writes
	// next to them.
	entries, err := os.ReadDir(filepath.Join(share, "qdrant", "collections"))
	foreign := err != nil && !errors.Is(err, fs.ErrNotExist) // unreadable: it may hold anything
	if foreign {
		warn(out, "kept "+filepath.Join(share, "qdrant")+": "+err.Error())
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ragcode") {
			removeRootOwned(ctx, share, filepath.Join("qdrant", "collections", e.Name()), out)
		} else {
			foreign = true
		}
	}
	others, _ := os.ReadDir(filepath.Join(share, "qdrant"))
	for _, e := range others {
		if !slices.Contains([]string{"collections", "aliases", "raft_state.json", ".deleted"}, e.Name()) {
			foreign = true
			warn(out, "kept "+filepath.Join(share, "qdrant")+": "+e.Name()+" is not of RagCode v1")
			break
		}
	}
	if !foreign {
		removeRootOwned(ctx, share, "qdrant", out)
	}
	ok(out, "RagCode v1 removed")
}

// v1ConfigDir is where v1 wrote the Claude Desktop and VS Code configs.
func v1ConfigDir(goos, home string) string {
	switch {
	case goos == "darwin":
		return filepath.Join(home, "Library", "Application Support")
	case goos == "windows" && os.Getenv("APPDATA") != "":
		return os.Getenv("APPDATA")
	}
	return filepath.Join(home, ".config")
}

// removeV1IDE removes the ragcode entry from every IDE file v1 wrote; cfg is
// v1ConfigDir.
func removeV1IDE(home, cfg string, out io.Writer) {
	mcp, servers := []string{"mcpServers"}, []string{"servers"}
	for _, t := range []idepaths.Target{
		{Path: filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), Keys: mcp},
		{Path: filepath.Join(home, ".cursor", "mcp.config.json"), Keys: mcp},
		{Path: filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"), Keys: mcp},
		{Path: filepath.Join(home, ".aitk", "mcp.json"), Keys: servers},
		{Path: filepath.Join(home, ".config", "mcp-servers.json"), Keys: mcp},
		{Path: filepath.Join(cfg, "Claude", "mcp-servers.json"), Keys: mcp},
		{Path: filepath.Join(cfg, "Code", "User", "mcp.json"), Keys: servers},
		{Path: filepath.Join(cfg, "Code", "User", "globalStorage", "mcp-servers.json"), Keys: servers},
	} {
		if err := t.Remove(); err != nil {
			warn(out, err.Error())
		}
	}
}

// within reports whether p is dir or inside it, through symlinks, a relative
// path or a case-insensitive file system; when either path cannot be
// resolved it reports true, so the caller keeps what it would delete.
func within(dir, p string) bool {
	di, err := os.Stat(dir)
	if err != nil {
		return true
	}
	if p, err = filepath.Abs(p); err == nil {
		p, err = filepath.EvalSymlinks(p)
	}
	if err != nil {
		return true
	}
	for {
		if fi, err := os.Stat(p); err == nil && os.SameFile(di, fi) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// removeRootOwned deletes share/rel. The v1 Qdrant container wrote its data
// as root, so a plain delete can fail: it is retried inside a container.
func removeRootOwned(ctx context.Context, share, rel string, out io.Writer) {
	p := filepath.Join(share, rel)
	if os.RemoveAll(p) == nil {
		return
	}
	if exec.CommandContext(ctx, "docker", "run", "--rm", "-v", share+":/p", "--entrypoint", "rm", qdrantImage, "-rf", "/p/"+filepath.ToSlash(rel)).Run() != nil {
		warn(out, "could not delete "+p+"; run: sudo rm -rf "+p)
	}
}
