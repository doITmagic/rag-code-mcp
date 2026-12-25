package main

import (
	"math"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetMemoryLimit(t *testing.T) {
	old := debug.SetMemoryLimit(-1)
	oldGC := debug.SetGCPercent(100)
	t.Cleanup(func() { debug.SetMemoryLimit(old); debug.SetGCPercent(oldGC) })

	t.Setenv("GOMEMLIMIT", "")
	t.Setenv("GOGC", "")
	debug.SetMemoryLimit(math.MaxInt64)
	setMemoryLimit()
	assert.Equal(t, int64(256<<20), debug.SetMemoryLimit(-1))
	assert.Equal(t, 50, debug.SetGCPercent(100))

	t.Setenv("GOMEMLIMIT", "2GiB") // the runtime already applied both; leave them alone
	t.Setenv("GOGC", "100")
	debug.SetMemoryLimit(math.MaxInt64)
	setMemoryLimit()
	assert.Equal(t, int64(math.MaxInt64), debug.SetMemoryLimit(-1))
	assert.Equal(t, 100, debug.SetGCPercent(100))
}
