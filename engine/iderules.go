package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/update"
)

const ideRules = `# RagCode MCP

This workspace is indexed by RagCode MCP. Its tools know the symbols of the
code and how they refer to each other:

- rag_search: find code by name or by what it does; language, path_prefix and
  kinds narrow it.
- rag_find_usages: the references to a symbol, resolved through imports and types;
  for an interface also the types that implement it.
- rag_call_hierarchy: callers and callees of a function, also through other functions.
- rag_list_package_exports: the public surface of a package.
- rag_read_file_context: a symbol with its relations, a line range or a file outline.
- rag_index_workspace: index now. Runs start on their own; call it only after
  editing files when an answer's index block has "watch" (that workspace is not
  watched).

Use grep for string literals, struct fields, local variables and file types
RagCode does not parse (rag_server_info lists its languages).

Pass workspace_root on every call: the absolute path of this project's top
directory, the repository root (the directory with .git), also in a monorepo;
without git, the directory with the project file (go.mod, package.json, ...).
Never a subdirectory of it or a parent of several projects.
`

// commandRules tells an agent with a terminal about the ragcode command: it
// works in bundles of grep and sed, and a tool answers one question at a time.
const commandRules = `In a terminal, start with the command ragcode, also joined with other commands. It
takes several names at once, so ask for all you need in one call; no workspace_root,
it answers about the project of the current directory:

- ragcode show NAME...: the code of functions, methods and types, and who uses
  each; also FILE for its outline and FILE:10-40 for lines.
- ragcode uses NAME...: every reference, resolved through types and imports.
- ragcode callers NAME...: the callers, also through other functions, 4 levels up.
- ragcode find "TEXT"...: search by meaning, words or exact code.

A name is send, User.send, a qualified name or path/file.go:send. Use grep for
text that is no symbol: messages, struct fields, configuration.
`

var executable = os.Executable // tests replace it

// CommandRules is commandRules when the command is installed next to this
// server, "" otherwise. Where the PATH does not lead to it (the installer
// leaves the PATH of Windows alone, and a desktop program may not read
// ~/.bashrc) the rules name its whole path.
func CommandRules() string {
	exe, err := executable()
	if err != nil {
		return ""
	}
	command := update.CommandPath(exe)
	ours, err := os.Stat(command)
	if err != nil {
		return ""
	}
	if found, err := exec.LookPath("ragcode"); err == nil {
		if fi, err := os.Stat(found); err == nil && os.SameFile(fi, ours) {
			return commandRules
		}
	}
	command = filepath.ToSlash(command) // a backslash is an escape in Git Bash
	if strings.Contains(command, " ") {
		command = `"` + command + `"`
	}
	return strings.NewReplacer("command ragcode", "command "+command, "- ragcode ", "- "+command+" ").Replace(commandRules)
}

// IDEPointer is the line WriteIDERules adds to the PointerFiles.
const IDEPointer = "RagCode MCP: read .ragcode/RAGCODE.md and always pass workspace_root to the rag_* tools."

// WriteIDERules writes <root>/.ragcode/RAGCODE.md plus a .gitignore of "*"
// there, and adds a one-line pointer to .cursor/rules/ragcode.mdc (when
// .cursor/rules exists) and to each instructionFiles entry that exists, once,
// skipping the files git tracks. Called by the index tool, not the engine.
// A cloned repo controls these paths, so no write follows a symlink; a refused
// file is reported but does not stop the others.
func WriteIDERules(root string) error {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	var errs []error
	rules := ideRules
	if c := CommandRules(); c != "" {
		rules += "\n" + c
	}
	dir := filepath.Join(root, ".ragcode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		errs = append(errs, err)
	} else if info, err := os.Lstat(dir); err != nil || info.Mode()&os.ModeSymlink != 0 {
		// Even a link that stays inside the workspace: to "." it would put the
		// "*" below over the project's own .gitignore.
		errs = append(errs, fmt.Errorf("%s is a symlink, not writing there", dir))
	} else if err := index.WriteAtomic(filepath.Join(dir, "RAGCODE.md"), []byte(rules)); err != nil {
		errs = append(errs, err)
	} else if err := index.WriteAtomic(filepath.Join(dir, ".gitignore"), []byte("*\n")); err != nil {
		// Keeps .ragcode out of git without touching the repository's own ignores.
		errs = append(errs, err)
	}
	if info, err := os.Stat(filepath.Join(root, ".cursor", "rules")); err == nil && info.IsDir() {
		if err := appendPointer(real, filepath.Join(root, ".cursor", "rules", "ragcode.mdc"), "---\nalwaysApply: true\n---\n"); err != nil {
			errs = append(errs, err)
		}
	}
	for _, rel := range instructionFiles {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if fi, err := os.Stat(path); err != nil || fi.IsDir() {
			continue // only files the project already has (.clinerules may be a directory)
		}
		if err := appendPointer(real, path, ""); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PointerFiles is every path under root WriteIDERules may add IDEPointer to,
// whether or not it exists: what an uninstall has to strip.
func PointerFiles(root string) []string {
	paths := []string{filepath.Join(root, ".cursor", "rules", "ragcode.mdc")}
	for _, rel := range instructionFiles {
		paths = append(paths, filepath.Join(root, filepath.FromSlash(rel)))
	}
	return paths
}

// instructionFiles are the agent instruction files the pointer is appended
// to when they already exist: Claude Code, Codex/ChatGPT and most others
// (AGENTS.md), Gemini CLI, GitHub Copilot, Windsurf, Cline.
var instructionFiles = []string{"CLAUDE.md", "AGENTS.md", "GEMINI.md", ".github/copilot-instructions.md", ".windsurfrules", ".clinerules"}

// tracked reports whether git tracks path: a pointer there would leave the
// working tree dirty and can block a checkout or pull. Without git, false.
func tracked(path string) bool {
	return exec.Command("git", "-C", filepath.Dir(path), "ls-files", "--error-unmatch", "--", filepath.Base(path)).Run() == nil
}

// within refuses dir when, symlinks resolved, it is outside the real root.
func within(real, dir string) error {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if d != real && !strings.HasPrefix(d, real+string(filepath.Separator)) {
		return fmt.Errorf("%s resolves outside the workspace (%s), not writing there", dir, d)
	}
	return nil
}

// appendPointer adds IDEPointer to path unless it is already there; header
// starts a file that does not exist yet.
func appendPointer(real, path, header string) error {
	if err := within(real, filepath.Dir(path)); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink, not appending to it", path)
	} else if err == nil && !info.Mode().IsRegular() {
		// A FIFO would block the read below forever.
		return fmt.Errorf("%s is not a regular file, not appending to it", path)
	}
	if tracked(path) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if strings.Contains(string(data), IDEPointer) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	line := IDEPointer + "\n"
	switch {
	case len(data) == 0:
		line = header + line
	case data[len(data)-1] != '\n':
		line = "\n" + line
	}
	_, err = f.WriteString(line)
	return err
}
