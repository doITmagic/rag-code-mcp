// Command rag-code-mcp is the RagCode MCP server: stdio by default, or
// Streamable HTTP with --http. Nothing but the stdio transport writes to
// stdout; logs go to $RAGCODE_HOME/logs/ragcode.log.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/doITmagic/rag-code-mcp/v2/engine"
	"github.com/doITmagic/rag-code-mcp/v2/index"
	"github.com/doITmagic/rag-code-mcp/v2/internal/app"
	"github.com/doITmagic/rag-code-mcp/v2/internal/config"
	"github.com/doITmagic/rag-code-mcp/v2/internal/uninstall"
	"github.com/doITmagic/rag-code-mcp/v2/internal/update"
	"github.com/doITmagic/rag-code-mcp/v2/parser"
	"github.com/doITmagic/rag-code-mcp/v2/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is set at build time: -ldflags "-X main.Version=v2.x.y" (goreleaser: {{.Tag}}).
var Version = "dev"

// closeTimeout is how long a stop waits for open HTTP requests; tests shorten it.
var closeTimeout = 10 * time.Second

func versionLine() string { return "rag-code-mcp " + Version }

func main() {
	cfgPath := flag.String("config", config.DefaultPath(), "configuration file")
	httpAddr := flag.String("http", "", "serve Streamable HTTP on this address instead of stdio (e.g. 127.0.0.1:39000)")
	logLevel := flag.String("log-level", "", "debug, info, warn or error (overrides the config)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	doUninstall := flag.Bool("uninstall", false, "remove RagCode MCP from this machine and exit")
	doUpdate := flag.Bool("update", false, "install a newer release over the installed binary and exit")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Commands, run inside an indexed project:\n%s\n\nServer flags:\n", tools.Commands)
		flag.PrintDefaults()
	}
	flag.Parse()
	if len(os.Args) == 1 && strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "ragcode" { // the command's name: no server
		flag.Usage()
		os.Exit(2)
	}
	// Parsing stops at the first non-flag argument; flags after it would be ignored silently.
	if flag.NArg() > 0 {
		if err := command(*cfgPath, flag.Args()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}

	if *showVersion {
		fmt.Println(versionLine())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *doUninstall {
		if err := uninstall.Run(ctx, uninstall.Options{}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *doUpdate {
		if err := updateNow(ctx, *cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx, *cfgPath, *httpAddr, *logLevel); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// command answers one terminal command (tools.Commands) about the project
// around the current directory, from the index the servers keep up to date: it
// starts no index run and no watcher.
func command(cfgPath string, args []string) error {
	if !slices.Contains([]string{"show", "uses", "callers", "find"}, args[0]) {
		return fmt.Errorf("unexpected argument %q (see -h); commands:\n%s", args[0], tools.Commands)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	setMemoryLimit()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	cfg.WatchEnabled, cfg.AutoIndex, cfg.EmbedWarmStart = false, false, false
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	known, err := engine.ReadRoots()
	if err != nil {
		return err
	}
	root := dir
	for !slices.Contains(known, root) {
		up := filepath.Dir(root)
		if up == root {
			return fmt.Errorf("%s is in no indexed project", dir)
		}
		root = up
	}
	a, err := app.New(app.Options{Config: cfg, Version: Version})
	if err != nil {
		return err
	}
	defer a.Close(context.Background())
	out, err := tools.Command(ctx, a.Engine, cfg, root, args[0], args[1:])
	fmt.Print(out)
	return err
}

// updateNow is -update: install a newer release from update_source (GitHub
// when empty) over the installed binary, without the daily cache.
func updateNow(ctx context.Context, cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	src := cmp.Or(cfg.UpdateSource, update.Source(Version))
	v, err := update.Run(ctx, src, uninstall.Binary(config.HomeDir()), Version)
	switch {
	case errors.Is(err, index.ErrLocked):
		return errors.New("another process is installing an update; nothing was checked, try again in a minute")
	case err != nil:
		return err
	case v == "":
		fmt.Println("no newer release than", Version, "at", config.Redacted(src))
	default:
		fmt.Printf("updated %s -> %s; restart the MCP clients to use it\n", Version, v)
	}
	return nil
}

// autoUpdate installs a newer release when this process is the installed
// binary (not a dev build, Homebrew or a copy elsewhere). GitHub is asked at
// most once a day through the update.json cache.
func autoUpdate(ctx context.Context, source string, log *slog.Logger) {
	target := uninstall.Binary(config.HomeDir())
	if exe, err := os.Executable(); err != nil || !sameFile(exe, target) {
		log.Debug("update: not the installed binary, skipped", "exe", exe, "installed", target)
		return
	}
	if source == "" {
		source = update.Source(Version)
		if l := update.Latest(ctx, http.DefaultClient, source); !update.Less(Version, l) {
			return
		}
	}
	v, err := update.Run(ctx, source, target, Version)
	switch {
	case errors.Is(err, index.ErrLocked):
		log.Debug("update: another process is installing one")
	case err != nil && ctx.Err() == nil:
		log.Warn("update: failed", "source", config.Redacted(source), "err", err)
	case v != "":
		log.Info("update: installed; restart the MCP clients to use it", "from", Version, "to", v)
	}
}

// removeOllama removes, once per home, the ragcode-ollama container of the
// v2 versions that embedded through Ollama, and the volume it mounted. An
// auto-update replaces only the binary, so without this the container
// (--restart always) would keep its memory until someone ran the installer.
// Only a container that is RagCode's is removed (uninstall.FindOllama); one
// that is not is left with a warning. The file cache/ollama-volume-pending is
// written before the container is removed: it is the proof that a volume of
// that name was RagCode's, so a start that finds the container gone and the
// volume still there removes the volume, and a volume without that proof is
// never touched. The marker cache/ollama-removed is written only when nothing
// is left to retry: Docker answered, and the container is absent, foreign, or
// removed together with its volume. A daemon that is down, a refused removal
// or a stopped server leave no marker, so the next start asks again.
func removeOllama(ctx context.Context, home string, log *slog.Logger) {
	cache := filepath.Join(home, "cache")
	marker := filepath.Join(cache, "ollama-removed")
	pending := filepath.Join(cache, "ollama-volume-pending")
	if _, err := os.Stat(marker); err == nil {
		return
	}
	_, statErr := os.Stat(pending)
	volume := statErr == nil
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, time.Minute) // a daemon that hangs must not hold a goroutine forever
	defer cancel()
	fail := func(msg string, err error) {
		if parent.Err() == nil { // the server stopping is not a problem
			log.Warn(msg, "err", err)
		}
	}

	c, name, err := uninstall.FindOllama(ctx)
	switch {
	case errors.Is(err, uninstall.ErrNoDocker):
		log.Debug("ollama: container not checked", "err", err)
		return
	case err != nil:
		fail("ollama: the ragcode-ollama container could not be checked", err)
		return
	case c == uninstall.Foreign:
		if !volume {
			log.Warn("ollama: a container named ragcode-ollama is not an Ollama of RagCode; left alone")
		}
	case c == uninstall.Ours:
		if name != "" {
			if err := os.MkdirAll(cache, 0o755); err != nil {
				fail("ollama: the ragcode-ollama container is no longer used and was not removed", err)
				return
			}
			if err := os.WriteFile(pending, nil, 0o644); err != nil {
				fail("ollama: the ragcode-ollama container is no longer used and was not removed", err)
				return
			}
			volume = true
		}
		if err := uninstall.DropOllamaContainer(ctx); err != nil {
			fail("ollama: the ragcode-ollama container is no longer used and could not be removed", err)
			return
		}
		log.Info("ollama: removed the ragcode-ollama container; RagCode runs the embedding model itself")
	}
	if volume {
		if err := uninstall.RemoveOllamaVolume(ctx); err != nil {
			fail("ollama: the ragcode-ollama volume could not be removed; it is tried again at the next start", err)
			return
		}
		_ = os.Remove(pending)
		log.Info("ollama: removed the ragcode-ollama volume")
	}
	if err := os.MkdirAll(cache, 0o755); err == nil {
		_ = os.WriteFile(marker, nil, 0o644)
	}
}

func sameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// setMemoryLimit keeps garbage from piling up on a computer with little
// memory: a collection at half the live heap instead of all of it, and a soft
// limit, near which it collects more often. The limit is twice what one parse
// may hold: with less, collecting takes half the CPU while a large file is
// parsed, and on a slow processor that parse runs into its timeout. GOGC and
// GOMEMLIMIT win.
func setMemoryLimit() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(2 * parser.ParseMemoryBudget)
	}
}

func run(ctx context.Context, cfgPath, httpAddr, logLevel string) error {
	setMemoryLimit()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if logLevel != "" {
		cfg.LogLevel = logLevel
		if err := cfg.Validate(); err != nil {
			return err
		}
	}
	logPath := filepath.Join(config.HomeDir(), "logs", "ragcode.log")
	var out io.Writer = os.Stderr
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err == nil {
		if f, err := config.OpenLogFile(logPath, cfg.LogMaxSizeMB); err == nil {
			defer f.Close()
			out = f
		} else {
			fmt.Fprintln(os.Stderr, "logging to stderr:", err)
		}
	}
	log := config.NewLogger(cfg.LogLevel, out).With("pid", os.Getpid()) // every server process writes the same file

	bin := uninstall.Binary(config.HomeDir())
	exe, err := os.Executable()
	installed := err == nil && sameFile(exe, bin)
	if installed { // before app.New, whose instructions name the command
		if err := update.LinkCommand(bin); err != nil {
			log.Warn("the command ragcode could not be made", "err", err)
		}
	}
	a, err := app.New(app.Options{Config: cfg, Version: Version, Log: log})
	if err != nil {
		return err
	}
	// The engine stops when its cancelled run returns: no clock, so a slow
	// disk is not cut off with its state half written.
	defer a.Close(context.Background())
	log.Info("rag-code-mcp starting", "version", Version, "http", httpAddr)
	if installed {
		update.Remember(bin) // tool answers ask for a restart once it is replaced
		// Only the installed binary: a build run from elsewhere (a test, a
		// second home) must not remove a container another install uses.
		go removeOllama(ctx, config.HomeDir(), log)
	}
	if cfg.AutoUpdate {
		go autoUpdate(ctx, cfg.UpdateSource, log)
	}

	// The SDK waits for in-flight calls before it returns; closing the engine
	// first ends a call stuck in a watcher walk (fsnotify refuses new watches).
	defer context.AfterFunc(ctx, a.Engine.Close)()
	// Loads the model in the background when embed_warm_start is set; it ends
	// with ctx, and a.Close stops a load still going.
	go a.Warm(ctx)
	if httpAddr == "" {
		go a.Engine.Resume(ctx)
		closeEngine := sync.OnceFunc(func() { go a.Engine.Close() })
		err = a.Server.Run(ctx, &mcp.IOTransport{Reader: onEOF{os.Stdin, closeEngine}, Writer: nopWriteCloser{os.Stdout}})
	} else {
		err = serveHTTP(ctx, httpAddr, a, log)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("server stopped", "err", err)
		return err
	}
	log.Info("rag-code-mcp stopped")
	return nil
}

// onEOF runs f when the client closes stdin.
type onEOF struct {
	io.ReadCloser
	f func()
}

func (r onEOF) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		r.f()
	}
	return n, err
}

// nopWriteCloser keeps stdout open, as mcp.StdioTransport does.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// httpHandler serves the MCP endpoint at / and GET /health.
func httpHandler(server *mcp.Server, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"version": Version, "pid": os.Getpid()})
	})
	mux.Handle("/", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: log}))
	return mux
}

// serveHTTP listens on addr until ctx is done; Resume starts once the
// listener is up.
func serveHTTP(ctx context.Context, addr string, a *app.App, log *slog.Logger) error {
	srv := &http.Server{Addr: addr, Handler: httpHandler(a.Server, log), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	go a.Engine.Resume(ctx)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		err := srv.Shutdown(sctx)
		if errors.Is(err, context.DeadlineExceeded) { // the stop was asked for: a slow client is no failure of it
			log.Warn("server stopped with requests still open", "waited", closeTimeout)
			return srv.Close()
		}
		return err
	}
}
