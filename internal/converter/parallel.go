package converter

import (
	"runtime"
	"sync"
)

// span is a range of a list, from (inclusive) to (exclusive).
type span struct{ from, to int }

// spans cuts a list of n items into about one span per CPU, with at least minSize items in
// each, so a short list stays in one span and runs without starting any goroutines.
func spans(n, minSize int) []span {
	k := max(1, min(runtime.GOMAXPROCS(0), n/minSize))
	out := make([]span, k)
	for i := range k {
		out[i] = span{i * n / k, (i + 1) * n / k}
	}
	return out
}

// eachSpan runs fn on every span at the same time and waits for all of them.
func eachSpan(ss []span, fn func(i int, s span)) {
	if len(ss) == 1 {
		fn(0, ss[0])
		return
	}
	var wg sync.WaitGroup
	for i, s := range ss {
		wg.Go(func() { fn(i, s) })
	}
	wg.Wait()
}
