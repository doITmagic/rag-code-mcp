package embed

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server keeps the memory of the longest text it has read, so one that an
// index run made grow stops soon after the run and not after IdleStop.
func TestLlamaLongTextStopsTheServerSooner(t *testing.T) {
	defer func(d time.Duration) { longIdle = d }(longIdle)
	longIdle = 300 * time.Millisecond
	l, _, _ := newTestLlama(t)
	ctx := context.Background()

	_, err := l.Embed(ctx, []string{strings.Repeat("a", longText)})
	require.NoError(t, err)
	pid := serverPid(t, l)
	time.Sleep(3 * longIdle)
	assert.True(t, pidAlive(pid), "a server that read only short texts waits for IdleStop")

	_, err = l.Embed(ctx, []string{"b", strings.Repeat("a", longText+1)})
	require.NoError(t, err)
	waitDead(t, pid)

	_, err = l.Embed(ctx, []string{"c"})
	require.NoError(t, err)
	pid = serverPid(t, l)
	time.Sleep(3 * longIdle)
	assert.True(t, pidAlive(pid), "the next server starts small")

	l.IdleStop = IdleNever
	_, err = l.Embed(ctx, []string{strings.Repeat("a", longText+1)})
	require.NoError(t, err)
	time.Sleep(3 * longIdle)
	assert.True(t, pidAlive(pid), "never means never")
}

// On a slow machine a request of several texts stays near batchTime, so a
// search does not wait for 8 KiB of an index run.
func TestLlamaBatchFollowsTheSpeed(t *testing.T) {
	t.Setenv("RAGCODE_FAKE_MS_PER_KB", "400") // 2.5 KB a second
	l, _, log := newTestLlama(t)
	texts := make([]string, 12)
	for i := range texts {
		texts[i] = strings.Repeat(string(rune('a'+i)), 500)
	}
	vecs, err := l.Embed(context.Background(), texts)
	require.NoError(t, err)
	for i, s := range texts {
		assert.Equal(t, fakeVec(s), vecs[i])
	}
	lines := logLines(t, log, "emb")
	assert.Equal(t, "emb n=2 bytes=1000", lines[0], "small until the speed is known")
	for _, line := range lines[1:] {
		var n, bytes int
		_, err := fmt.Sscanf(line, "emb n=%d bytes=%d", &n, &bytes)
		require.NoError(t, err)
		assert.LessOrEqual(t, bytes, 2560, "what the server reads in a second")
	}
	assert.GreaterOrEqual(t, len(lines), 3)
}
