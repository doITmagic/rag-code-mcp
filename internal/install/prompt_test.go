package install

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installed returns the path of a server binary with the content "old".
func installed(t *testing.T) string {
	t.Helper()
	home, _ := env(t)
	binary := filepath.Join(home, ".ragcode", "bin", "rag-code-mcp")
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("old"), 0o755))
	return binary
}

// lateCancel reads as a closed input and cancels a moment later, as a Windows
// console does on Ctrl+C.
type lateCancel struct{ cancel func() }

func (l lateCancel) Read([]byte) (int, error) {
	time.AfterFunc(20*time.Millisecond, l.cancel)
	return 0, io.EOF
}

// Ctrl+C at the question ends Run and leaves the installed binary.
func TestRunCtrlCAtPromptChangesNothing(t *testing.T) {
	for _, name := range []string{"read goes on", "read ends first"} {
		t.Run(name, func(t *testing.T) {
			binary := installed(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var in io.Reader = lateCancel{cancel}
			if name == "read goes on" {
				r, w := io.Pipe()
				defer w.Close()
				in = r
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			done := make(chan error, 1)
			go func() {
				done <- Run(ctx, Options{SkipIDE: true, SkipDownload: true, In: in, Out: io.Discard, srcDir: src(t)})
			}()
			select {
			case err := <-done:
				assert.ErrorContains(t, err, "cancelled")
			case <-time.After(5 * time.Second):
				t.Fatal("Run still waits for an answer after Ctrl+C")
			}
			data, _ := os.ReadFile(binary)
			assert.Equal(t, "old", string(data))
			assert.NoFileExists(t, filepath.Join(filepath.Dir(binary), "..", "config.yaml"))
		})
	}
}

// A closed stdin means yes, and output that is not a terminal has no colours.
func TestRunClosedStdinReplaces(t *testing.T) {
	binary := installed(t)
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), Options{SkipIDE: true, SkipDownload: true, In: bytes.NewReader(nil), Out: &out, srcDir: src(t)}))
	data, _ := os.ReadFile(binary)
	assert.NotEqual(t, "old", string(data))
	assert.NotContains(t, out.String(), "\x1b")
}
