//go:build !nogui

package gui

import (
	"bytes"
	"io"
	"os"
	"strings"
)

// lineBlockSize is how many lines apart the index records where a line starts. Finding a line
// means jumping to the nearest recorded one before it, then reading at most 63 lines.
const lineBlockSize = 64

// lineIndex finds any line of a large file or byte buffer quickly while keeping only one
// 8-byte offset per 64 lines in memory (< 1 MB for a 100 MB file).
type lineIndex struct {
	data        []byte   // set for in-memory buffers
	file        *os.File // set for disk-backed files
	size        int64
	checkpoints []int64 // checkpoints[k] = byte offset of line k*lineBlockSize
	lines       int
}

// buildFileLineIndex streams f from offset 0 in 256 KB chunks and records line checkpoints
// without loading the file into memory.
func buildFileLineIndex(f *os.File, size int64) (*lineIndex, error) {
	if size == 0 {
		return &lineIndex{file: f, size: 0}, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var b lineIndexBuilder
	buf := make([]byte, 256<<10)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			b.Feed(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return b.FinishFile(f, size), nil
}

// lineIndexBuilder records line checkpoints incrementally as bytes are streamed to a file.
type lineIndexBuilder struct {
	checkpoints []int64
	offset      int64
	lines       int // number of '\n' seen so far
	lastByte    byte
	hasBytes    bool
}

func (b *lineIndexBuilder) Reset() {
	b.checkpoints = b.checkpoints[:0]
	b.offset = 0
	b.lines = 0
	b.lastByte = 0
	b.hasBytes = false
}

func (b *lineIndexBuilder) Feed(p []byte) {
	if len(p) == 0 {
		return
	}
	if !b.hasBytes {
		b.checkpoints = append(b.checkpoints, 0)
		b.hasBytes = true
	}
	base := b.offset
	pos := 0
	for pos < len(p) {
		nl := bytes.IndexByte(p[pos:], '\n')
		if nl < 0 {
			break
		}
		pos += nl + 1
		b.lines++
		if b.lines%lineBlockSize == 0 {
			b.checkpoints = append(b.checkpoints, base+int64(pos))
		}
	}
	b.offset += int64(len(p))
	b.lastByte = p[len(p)-1]
}

func (b *lineIndexBuilder) FinishFile(f *os.File, size int64) *lineIndex {
	if !b.hasBytes || size == 0 {
		return &lineIndex{file: f, size: 0}
	}
	totalLines := b.lines + 1
	// A final newline ends the last line rather than starting an empty one.
	if b.lastByte == '\n' {
		totalLines = max(1, b.lines)
		if len(b.checkpoints) > 0 && b.checkpoints[len(b.checkpoints)-1] == size {
			b.checkpoints = b.checkpoints[:len(b.checkpoints)-1]
		}
	}
	return &lineIndex{
		file:        f,
		size:        size,
		checkpoints: b.checkpoints,
		lines:       totalLines,
	}
}

func (b *lineIndexBuilder) FinishBytes(data []byte) *lineIndex {
	idx := b.FinishFile(nil, int64(len(data)))
	idx.data = data
	return idx
}

// indexingFileWriter wraps an *os.File so ConvertStream indexes every 64th line as it writes,
// supporting Seek and Truncate for whole-file fallback.
type indexingFileWriter struct {
	file    *os.File
	builder lineIndexBuilder
}

func (w *indexingFileWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if n > 0 {
		w.builder.Feed(p[:n])
	}
	return n, err
}

func (w *indexingFileWriter) Seek(offset int64, whence int) (int64, error) {
	return w.file.Seek(offset, whence)
}

func (w *indexingFileWriter) Truncate(size int64) error {
	if size == 0 {
		w.builder.Reset()
	}
	return w.file.Truncate(size)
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

	block := start / lineBlockSize
	if block >= len(idx.checkpoints) {
		block = len(idx.checkpoints) - 1
	}
	baseOffset := idx.checkpoints[block]
	skipLines := start - block*lineBlockSize

	if idx.file != nil {
		return actualStart, actualCount, idx.sliceFromFile(baseOffset, skipLines, actualCount)
	}
	return actualStart, actualCount, idx.sliceFromBytes(int(baseOffset), skipLines, actualCount)
}

func (idx *lineIndex) sliceFromBytes(pos, skipLines, wantLines int) string {
	data := idx.data
	for range skipLines {
		if pos >= len(data) {
			return ""
		}
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			return ""
		}
		pos += nl + 1
	}
	startByte := pos
	for range wantLines {
		if pos >= len(data) {
			break
		}
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = len(data)
			break
		}
		pos += nl + 1
	}
	return trimLineSlice(data[startByte:pos])
}

func (idx *lineIndex) sliceFromFile(baseOffset int64, skipLines, wantLines int) string {
	// Read chunks from baseOffset using ReadAt (safe for concurrent calls without seeking).
	var buf []byte
	chunk := make([]byte, 64<<10)
	off := baseOffset
	linesFound := 0
	targetLines := skipLines + wantLines
	startByte := -1
	endByte := -1

	for endByte < 0 && off < idx.size {
		toRead := len(chunk)
		if rem := idx.size - off; rem < int64(toRead) {
			toRead = int(rem)
		}
		n, err := idx.file.ReadAt(chunk[:toRead], off)
		if n > 0 {
			prevLen := len(buf)
			buf = append(buf, chunk[:n]...)
			off += int64(n)

			// Scan newly read bytes for line boundaries.
			scanPos := prevLen
			if skipLines == 0 && startByte < 0 {
				startByte = 0
			}
			for scanPos < len(buf) {
				nl := bytes.IndexByte(buf[scanPos:], '\n')
				if nl < 0 {
					break
				}
				scanPos += nl + 1
				linesFound++
				if linesFound == skipLines && startByte < 0 {
					startByte = scanPos
				}
				if linesFound == targetLines {
					endByte = scanPos
					break
				}
			}
		}
		if err == io.EOF || n == 0 {
			break
		}
		if err != nil {
			return ""
		}
	}

	if startByte < 0 || startByte >= len(buf) {
		return ""
	}
	if endByte < 0 || endByte > len(buf) {
		endByte = len(buf)
	}
	return trimLineSlice(buf[startByte:endByte])
}

func trimLineSlice(slice []byte) string {
	if len(slice) > 0 && slice[len(slice)-1] == '\n' {
		slice = slice[:len(slice)-1]
	}
	if len(slice) > 0 && slice[len(slice)-1] == '\r' {
		slice = slice[:len(slice)-1]
	}
	if bytes.IndexByte(slice, '\r') < 0 {
		return string(slice)
	}
	return strings.ReplaceAll(string(slice), "\r\n", "\n")
}
