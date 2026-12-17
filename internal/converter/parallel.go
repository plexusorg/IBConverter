package converter

import (
	"runtime"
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
