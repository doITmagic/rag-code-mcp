package config

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDefaultMatchesEmbeddedYAML(t *testing.T) {
	fromFile := Config{EmbedThreads: Default().EmbedThreads} // machine-dependent: commented out in default.yaml
	require.NoError(t, yaml.Unmarshal(defaultYAML, &fromFile))
	assert.Equal(t, 2048, fromFile.EmbedMaxTokens)
	fromFile.EmbedMaxTokens = Default().EmbedMaxTokens // the one key that differs, see Default
	assert.Equal(t, Default(), fromFile)
	assert.NoError(t, Default().Validate())
}

func TestLoadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
embed_runtime: cpu
log_level: debug
watch_debounce: 250ms
exclude_patterns: [foo]
`), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "cpu", cfg.EmbedRuntime)
	assert.Empty(t, cfg.EmbedModel, "untouched keys keep defaults")
	assert.Equal(t, 8192, cfg.EmbedMaxTokens, "a file from before the key keeps its index")
	assert.Equal(t, Default().MinFreeMemoryMB, cfg.MinFreeMemoryMB)
	assert.Equal(t, "debug", cfg.LogLevel)
	assert.Equal(t, 250*time.Millisecond, cfg.WatchDebounce)
	assert.Equal(t, []string{"foo"}, cfg.ExcludePatterns)
}

func TestLoadMissingFileWritesDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "config.yaml")
	cfg, err := Load(path)
	require.NoError(t, err)
	want := Default()
	want.EmbedMaxTokens = 2048
	assert.Equal(t, want, cfg)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, defaultYAML, data)
	again, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, cfg, again, "the second start reads what the first one used, or it would re-embed everything")
}

func TestLoadInvalidYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("log_level: [\n"), 0o644))
	_, err := Load(path)
	assert.ErrorContains(t, err, "parse")
}

func TestEnvOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("embed_model: "+abs("/file/m.gguf")+"\nembed_runtime: cpu\nallowed_workspace_paths: ['"+abs("/from/file")+"']\n"), 0o644))
	t.Setenv("RAGCODE_EMBED_MODEL", abs("/env/m.gguf"))
	t.Setenv("RAGCODE_LLAMA_SERVER", abs("/env/llama-server"))
	t.Setenv("RAGCODE_EMBED_RUNTIME", "vulkan")
	t.Setenv("MCP_LOG_LEVEL", "warn")
	t.Setenv("RAGCODE_ALLOWED_PATHS", strings.Join([]string{abs("/a"), " " + abs("/b") + " ", ""}, string(os.PathListSeparator)))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, abs("/env/m.gguf"), cfg.EmbedModel, "env wins over file")
	assert.Equal(t, abs("/env/llama-server"), cfg.LlamaServer)
	assert.Equal(t, "vulkan", cfg.EmbedRuntime, "env wins over file")
	assert.Equal(t, "warn", cfg.LogLevel)
	assert.Equal(t, []string{abs("/a"), abs("/b")}, cfg.AllowedWorkspacePaths)
}

// abs makes a Unix-style absolute test path absolute on Windows too (C:\a).
func abs(p string) string {
	if runtime.GOOS == "windows" {
		return "C:" + filepath.FromSlash(p)
	}
	return p
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"relative embed model", func(c *Config) { c.EmbedModel = "m.gguf" }, "embed_model"},
		{"embed model not gguf", func(c *Config) { c.EmbedModel = abs("/m/model.bin") }, "embed_model"},
		{"absolute embed model ok", func(c *Config) { c.EmbedModel = abs("/m/model.gguf") }, ""},
		{"relative llama server", func(c *Config) { c.LlamaServer = "llama-server" }, "llama_server"},
		{"absolute llama server ok", func(c *Config) { c.LlamaServer = abs("/opt/llama-server") }, ""},
		{"bad embed runtime", func(c *Config) { c.EmbedRuntime = "cuda" }, "embed_runtime"},
		{"empty embed runtime", func(c *Config) { c.EmbedRuntime = "" }, "embed_runtime"},
		{"vulkan ok", func(c *Config) { c.EmbedRuntime = "vulkan" }, ""},
		{"bad level", func(c *Config) { c.LogLevel = "verbose" }, "log_level"},
		{"zero log size", func(c *Config) { c.LogMaxSizeMB = 0 }, "log_max_size_mb"},
		{"negative embed threads", func(c *Config) { c.EmbedThreads = -1 }, "embed_threads"},
		{"zero embed tokens", func(c *Config) { c.EmbedMaxTokens = 0 }, "embed_max_tokens"},
		{"embed tokens under a context", func(c *Config) { c.EmbedMaxTokens = 255 }, "embed_max_tokens"},
		{"embed tokens over the bound", func(c *Config) { c.EmbedModel = abs("/m/x.gguf"); c.EmbedMaxTokens = 32769 }, "embed_max_tokens"},
		{"embed tokens over the built-in model", func(c *Config) { c.EmbedMaxTokens = 8193 }, "built-in model"},
		{"embed tokens of an own model", func(c *Config) { c.EmbedModel = abs("/m/x.gguf"); c.EmbedMaxTokens = 16384 }, ""},
		{"fewer embed tokens", func(c *Config) { c.EmbedMaxTokens = 256 }, ""},
		{"negative embed idle stop", func(c *Config) { c.EmbedIdleStop = -time.Minute }, "embed_idle_stop"},
		{"embed idle stop under a minute", func(c *Config) { c.EmbedIdleStop = 59 * time.Second }, "embed_idle_stop"},
		{"embed idle stop of a minute", func(c *Config) { c.EmbedIdleStop = time.Minute }, ""},
		{"embed idle stop never", func(c *Config) { c.EmbedIdleStop = 0 }, ""},
		{"negative max files", func(c *Config) { c.MaxFiles = -1 }, "max_files"},
		{"negative free memory", func(c *Config) { c.MinFreeMemoryMB = -1 }, "min_free_memory_mb"},
		{"negative debounce", func(c *Config) { c.WatchDebounce = -1 }, "watch_debounce"},
		{"relative allowed path", func(c *Config) { c.AllowedWorkspacePaths = []string{"rel"} }, "allowed_workspace_paths"},
		{"zero debounce ok", func(c *Config) { c.WatchDebounce = 0 }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			tt.mutate(&cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLoadValidationError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("log_level: loud\n"), 0o644))
	_, err := Load(path)
	assert.ErrorContains(t, err, "log_level")
}

func TestHomeDirAndDefaultPath(t *testing.T) {
	t.Setenv("RAGCODE_HOME", abs("/custom"))
	assert.Equal(t, abs("/custom"), HomeDir())
	assert.Equal(t, filepath.Join(abs("/custom"), "config.yaml"), DefaultPath())
	t.Setenv("RAGCODE_HOME", "")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".ragcode"), HomeDir())
}

// A relative RAGCODE_HOME is resolved against the working directory: the
// embedding server runs with another working directory and would not find
// a relative binary or model.
func TestHomeDirIsAbsolute(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	want, err := filepath.Abs(cwd)
	require.NoError(t, err)

	t.Setenv("RAGCODE_HOME", filepath.Join("rel", "..", "rel", "home")+string(filepath.Separator))
	assert.Equal(t, filepath.Join(want, "rel", "home"), HomeDir())
	assert.Equal(t, filepath.Join(want, "rel", "home", "config.yaml"), DefaultPath())

	t.Setenv("RAGCODE_HOME", ".")
	assert.Equal(t, want, HomeDir())
}

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger("warn", &buf)
	log.Info("hidden")
	log.Warn("shown", "k", "v")
	assert.NotContains(t, buf.String(), "hidden")
	assert.Contains(t, buf.String(), "level=WARN msg=shown k=v")

	buf.Reset()
	NewLogger("bogus", &buf).Info("info-at-fallback")
	assert.Contains(t, buf.String(), "info-at-fallback")
}

func TestOpenLogFileRotatesOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ragcode.log")
	old := bytes.Repeat([]byte("x"), 1<<20+1)
	require.NoError(t, os.WriteFile(path, old, 0o644))

	w, err := OpenLogFile(path, 1)
	require.NoError(t, err)
	_, err = w.Write([]byte("fresh\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "fresh\n", string(data))
	rotated, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, old, rotated)
}

func TestOpenLogFileRotatesEvery1000Writes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ragcode.log")
	w, err := OpenLogFile(path, 1)
	require.NoError(t, err)
	defer w.Close()

	line := bytes.Repeat([]byte("y"), 1100) // 1000 lines > 1 MiB
	for i := 0; i < 999; i++ {
		_, err := w.Write(line)
		require.NoError(t, err)
	}
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(999*1100), st.Size(), "no rotation before the 1000th write")

	_, err = w.Write(line) // 1000th write: over the cap, rotate first
	require.NoError(t, err)
	st, err = os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(1100), st.Size())
	st, err = os.Stat(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, int64(999*1100), st.Size())
}

func TestOpenLogFileKeepsWritingWhenRotationFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ragcode.log")
	w, err := OpenLogFile(path, 0)
	require.NoError(t, err)
	defer w.Close()
	// A non-empty directory at path+".1" makes the rename fail.
	require.NoError(t, os.MkdirAll(filepath.Join(path+".1", "x"), 0o755))

	for i := 0; i < 1001; i++ {
		_, err := w.Write([]byte("z"))
		require.NoError(t, err, "write %d", i+1)
	}
	st, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, int64(1001), st.Size(), "no line lost when rotation fails")
}

// A v1 config.yaml still carries the Qdrant keys; they are
// ignored, not an error.
func TestLoadIgnoresOldQdrantKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("qdrant_url: http://x:6333\nqdrant_api_key: k\n"), 0o644))
	_, err := Load(path)
	require.NoError(t, err)
}

// Two servers share the log. When one rotates it twice, the other's next
// line must not land in the overwritten (unlinked) file.
func TestOpenLogFileFollowsRotationByAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ragcode.log")
	busy, err := OpenLogFile(path, 1)
	require.NoError(t, err)
	defer busy.Close()
	quiet, err := OpenLogFile(path, 1)
	require.NoError(t, err)
	defer quiet.Close()

	line := bytes.Repeat([]byte("y"), 1100)
	for i := 0; i < 2000; i++ { // rotates at writes 1000 and 2000
		_, err := busy.Write(line)
		require.NoError(t, err)
	}
	_, err = quiet.Write([]byte("quiet-line\n"))
	require.NoError(t, err)

	cur, _ := os.ReadFile(path)
	rot, _ := os.ReadFile(path + ".1")
	assert.True(t, bytes.Contains(cur, []byte("quiet-line")) || bytes.Contains(rot, []byte("quiet-line")), "line lost in a rotated-away file")
}

// embed_threads defaults to a third of the logical CPUs (at least 2), so a
// CPU-only llama.cpp does not take every core; 0 hands the choice to llama.cpp.
func TestEmbedThreads(t *testing.T) {
	assert.Equal(t, max(2, runtime.NumCPU()/3), Default().EmbedThreads)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("embed_threads: 0\n"), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Zero(t, cfg.EmbedThreads)
	require.NoError(t, os.WriteFile(path, []byte("embed_threads: -1\n"), 0o644))
	_, err = Load(path)
	assert.ErrorContains(t, err, "embed_threads")
}

// Redacted hides the password of a user:password@ URL and leaves any other
// value (a URL without one, a local path) as it is.
func TestRedacted(t *testing.T) {
	assert.Equal(t, "http://u:xxxxx@h:11434", Redacted("http://u:secret@h:11434"))
	assert.Equal(t, "http://h:11434", Redacted("http://h:11434"))
	assert.Equal(t, `C:\rel\latest.json`, Redacted(`C:\rel\latest.json`))
	assert.Equal(t, "xxxxx@h:11434", Redacted("http:u:secret@h:11434"))
	assert.Equal(t, "/srv/@scope/latest.json", Redacted("/srv/@scope/latest.json"))
}

func TestEmbedIdleStopAndWarmStart(t *testing.T) {
	assert.Equal(t, 30*time.Minute, Default().EmbedIdleStop)
	assert.False(t, Default().EmbedWarmStart)
	load := func(yml string) (Config, error) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(yml), 0o644))
		return Load(path)
	}
	cfg, err := load("embed_idle_stop: 2h\nembed_warm_start: true\n")
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, cfg.EmbedIdleStop)
	assert.True(t, cfg.EmbedWarmStart)
	cfg, err = load("embed_idle_stop: 0\n")
	require.NoError(t, err)
	assert.Zero(t, cfg.EmbedIdleStop, "0 is a choice, not a missing key: it is not replaced by the default")
	cfg, err = load("watch_debounce: 0\n")
	require.NoError(t, err)
	assert.Zero(t, cfg.WatchDebounce)
	_, err = load("embed_idle_stop: 30s\n")
	assert.ErrorContains(t, err, "embed_idle_stop")
	_, err = load("embed_idle_stop: soon\n")
	assert.ErrorContains(t, err, "parse")
}
