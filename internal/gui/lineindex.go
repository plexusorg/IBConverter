//go:build !nogui

package gui

import (
	"bytes"
	"runtime"
	"strings"
	"sync"
)

// lineBlockSize is how many lines apart the index records where a line starts. Finding a line
// means jumping to the nearest recorded one before it, then reading at most 63 lines.
const lineBlockSize = 64

// lineIndex finds any line of a large buffer quickly.
type lineIndex struct {
	data        []byte
	checkpoints []int // checkpoints[k] = byte offset of line k*lineBlockSize
	lines       int
}

// buildLineIndex indexes data, splitting a big buffer across cores.
func buildLineIndex(data []byte) *lineIndex {
	if len(data) == 0 {
		return &lineIndex{data: data}
	}

	// A final newline ends the last line rather than starting an empty one.
	effective := data
	if effective[len(effective)-1] == '\n' {
		effective = effective[:len(effective)-1]
	}
	if len(effective) == 0 {
		return &lineIndex{data: data, checkpoints: []int{0}, lines: 1}
	}

	const parallelThreshold = 256 << 10
	if len(effective) < parallelThreshold {
		return buildLineIndexSerial(data, effective)
	}

	// Cut the buffer into chunks that end at line breaks.
	workers := min(runtime.GOMAXPROCS(0), max(1, len(effective)/(128<<10)))
	if workers <= 1 {
		return buildLineIndexSerial(data, effective)
	}

	bounds := make([]int, 0, workers+1)
	bounds = append(bounds, 0)
	for i := 1; i < workers; i++ {
		target := i * len(effective) / workers
		if target <= bounds[len(bounds)-1] {
			continue
		}
		nl := bytes.IndexByte(effective[target:], '\n')
		if nl < 0 {
			break
		}
		nextStart := target + nl + 1
		if nextStart < len(effective) {
			bounds = append(bounds, nextStart)
		}
	}
	bounds = append(bounds, len(effective))
	numChunks := len(bounds) - 1

	// First count the lines in each chunk, in parallel.
	counts := make([]int, numChunks)
	var wg sync.WaitGroup
	for i := range numChunks {
		wg.Go(func() {
			counts[i] = bytes.Count(effective[bounds[i]:bounds[i+1]], []byte{'\n'})
		})
	}
	wg.Wait()

	// Work out the line each chunk starts on.
	chunkStartLine := make([]int, numChunks)
	totalNewlines := 0
	for i := range numChunks {
		chunkStartLine[i] = totalNewlines
		totalNewlines += counts[i]
	}
	totalLines := totalNewlines + 1
	numCheckpoints := (totalLines + lineBlockSize - 1) / lineBlockSize
	checkpoints := make([]int, numCheckpoints)
	checkpoints[0] = 0

	// Then record where every lineBlockSize-th line starts, in parallel.
	for i := range numChunks {
		wg.Go(func() {
			startOff := bounds[i]
			endOff := bounds[i+1]
			line := chunkStartLine[i]
			if line%lineBlockSize == 0 {
				checkpoints[line/lineBlockSize] = startOff
			}
			pos := startOff
			for pos < endOff {
				nl := bytes.IndexByte(effective[pos:endOff], '\n')
				if nl < 0 {
					break
				}
				pos += nl + 1
				line++
				if line < totalLines && line%lineBlockSize == 0 {
					checkpoints[line/lineBlockSize] = pos
				}
			}
		})
	}
	wg.Wait()

	return &lineIndex{
		data:        data,
		checkpoints: checkpoints,
		lines:       totalLines,
	}
}

func buildLineIndexSerial(data, effective []byte) *lineIndex {
	totalNewlines := bytes.Count(effective, []byte{'\n'})
	totalLines := totalNewlines + 1
	checkpoints := make([]int, (totalLines+lineBlockSize-1)/lineBlockSize)
	checkpoints[0] = 0
	pos := 0
	line := 0
	for pos < len(effective) {
		nl := bytes.IndexByte(effective[pos:], '\n')
		if nl < 0 {
			break
		}
		pos += nl + 1
		line++
		if line%lineBlockSize == 0 {
			checkpoints[line/lineBlockSize] = pos
		}
	}
	return &lineIndex{
		data:        data,
		checkpoints: checkpoints,
		lines:       totalLines,
	}
}

// Slice returns up to count lines from start, joined by '\n' without any '\r', along with the
// start and count it actually used.
func (idx *lineIndex) Slice(start, count int) (actualStart, actualCount int, text string) {
	if idx == nil || idx.lines == 0 || count <= 0 {
		return 0, 0, ""
	}
	if start < 0 {
		start = 0
	}
	if start >= idx.lines {
		return idx.lines, 0, ""
	}
	end := min(idx.lines, start+count)
	actualStart = start
	actualCount = end - start

	// Jump to the nearest recorded line before start, then read forward to it.
	block := start / lineBlockSize
	pos := idx.checkpoints[block]
	cur := block * lineBlockSize
	data := idx.data
	for cur < start && pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = len(data)
			break
		}
		pos += nl + 1
		cur++
	}

	startByte := pos
	for cur < end && pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = len(data)
			cur++
			break
		}
		pos += nl + 1
		cur++
	}

	slice := data[startByte:pos]
	// Drop the line break after the last line.
	if len(slice) > 0 && slice[len(slice)-1] == '\n' {
		slice = slice[:len(slice)-1]
	}
	if len(slice) > 0 && slice[len(slice)-1] == '\r' {
		slice = slice[:len(slice)-1]
	}

	// Most files have no '\r', so there's nothing to replace.
	if bytes.IndexByte(slice, '\r') < 0 {
		return actualStart, actualCount, string(slice)
	}
	return actualStart, actualCount, strings.ReplaceAll(string(slice), "\r\n", "\n")
}
