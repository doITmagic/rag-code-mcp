package parser

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The buffers of a large file do not stay in the pools, small files keep
// being parsed with small ones.
func TestLargeTreeLeavesNoBuffers(t *testing.T) {
	var big strings.Builder
	for i := 0; big.Len() < 150<<10; i++ {
		fmt.Fprintf(&big, "function f%d(a,b){return a?g(a,[b,%d],{x:a+b}):h(function(){return b})}", i, i)
	}
	parse := func(src string) {
		tree, _, err := ParseTree("javascript", []byte(src))
		require.NoError(t, err)
		ReleaseTree(tree)
	}
	live := func() int64 {
		for range 3 { // a sync.Pool is empty after two collections
			runtime.GC()
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	defer func(old uint64) { parseTimeoutMicros = old; ReleaseParsers() }(parseTimeoutMicros)
	parseTimeoutMicros *= 100 // -race
	parse("f(1)")
	before := live()
	parse(big.String())
	assert.Less(t, live()-before, int64(4<<20))

	ReleaseParsers()
	assert.Less(t, live(), before, "the grammar goes too")
}
