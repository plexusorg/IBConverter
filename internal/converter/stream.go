package converter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"time"
)

// streamBatchSize is how much of the input ConvertStream reads at a time. Each batch is split
// across cores, and its buffers are reused for the next one, so memory stays about the same no
// matter how big the file is.
const streamBatchSize = 1 << 20

var errNeedWholeParse = errors.New("fallback to whole-file parse")

// streamContext holds reusable buffers and cross-batch state for ConvertStream.
type streamContext struct {
	opts          StreamOptions
	now           time.Time
	labels        *labelSet
	bw            *bufio.Writer
	det           formatDetector
	res           StreamResult
	headerWritten bool
	wroteAnyEntry bool
	renderBuf     []byte
	parsedScratch []*parsedChunk
	readyScratch  []preparedChunk
	arenaScratch  []stringArena
	renameArena   stringArena
}

func (sc *streamContext) emitWarning(w Warning) error {
	sc.res.WarningCount++
	if sc.opts.MaxWarnings <= 0 || len(sc.res.Warnings) < sc.opts.MaxWarnings {
		sc.res.Warnings = append(sc.res.Warnings, Warning{
			Entry:   strings.Clone(w.Entry),
			Message: strings.Clone(w.Message),
		})
	}
	if sc.opts.OnWarning != nil {
		return sc.opts.OnWarning(w)
	}
	return nil
}

func (sc *streamContext) writeHeader(hasEntries bool) error {
	if sc.headerWritten {
		return nil
	}
	sc.headerWritten = true
	if sc.opts.NoHeader {
		return nil
	}
	if _, err := sc.bw.WriteString(plexHeader); err != nil {
		return err
	}
	if hasEntries {
		if err := sc.bw.WriteByte('\n'); err != nil {
			return err
		}
	}
	return nil
}

// processChunks prepares, claims labels, emits warnings, renders, and writes a batch of parsed chunks.
func (sc *streamContext) processChunks(chunks []*parsedChunk) error {
	numChunks := len(chunks)
	if numChunks == 0 {
		return nil
	}

	// If a single large chunk (e.g. a JSON batch of 8,192 entries), split across cores.
	if numChunks == 1 && len(chunks[0].entries) >= 1024 {
		c0 := chunks[0]
		ss := spans(len(c0.entries), 512)
		if len(ss) > 1 {
			split := make([]*parsedChunk, len(ss))
			for i, s := range ss {
				c := &parsedChunk{
					det:      c0.det,
					entries:  c0.entries[s.from:s.to],
					pool:     c0.pool,
					expiries: c0.expiries,
				}
				if i == 0 {
					c.warnings = c0.warnings
				}
				split[i] = c
			}
			chunks = split
			numChunks = len(chunks)
		}
	}

	if len(sc.readyScratch) < numChunks {
		sc.readyScratch = make([]preparedChunk, numChunks)
		sc.arenaScratch = make([]stringArena, numChunks)
	}
	ready := sc.readyScratch[:numChunks]
	arenas := sc.arenaScratch[:numChunks]
	runParallel(numChunks, func(i int) {
		arenas[i].reset()
		prepareChunkStreamInto(&ready[i], chunks[i], sc.det, sc.opts.Options, sc.now, sc.labels, &arenas[i])
	})

	// Claim unique labels & emit warnings in exact document order.
	chunkStartIdx := make([]int, numChunks)
	batchEntries := 0
	sc.renameArena.reset()
	for i := range ready {
		r := &ready[i]
		chunkStartIdx[i] = sc.res.Stats.Entries
		sc.res.Stats.SkippedExpired += r.skippedExpired
		for _, w := range r.parseWarnings {
			if err := sc.emitWarning(w); err != nil {
				return err
			}
		}
		for j := range r.items {
			it := &r.items[j]
			for _, w := range r.warnings[it.warnFrom:it.warnTo] {
				if err := sc.emitWarning(w); err != nil {
					return err
				}
			}
			if it.skip {
				continue
			}
			if !sc.opts.NumericLabels {
				claimed := sc.labels.claimWithHash(it.label, it.hash, it.hash2)
				it.label = claimed
				if it.candidate != "" && claimed != it.candidate && !strings.EqualFold(claimed, it.candidate) {
					w := Warning{
						Entry:   it.name,
						Message: sc.renameArena.quotedInto("renamed label ", it.candidate, " to ", claimed, " so Plex accepts it"),
					}
					if err := sc.emitWarning(w); err != nil {
						return err
					}
				}
			}
			batchEntries++
			sc.res.Stats.Entries++
			sc.res.Stats.Usernames += int(it.userLen)
			sc.res.Stats.UUIDs += int(it.uuidLen)
			sc.res.Stats.IPs += int(it.ipLen)
		}
	}

	if batchEntries == 0 {
		return nil
	}

	if err := sc.writeHeader(true); err != nil {
		return err
	}

	// Measure exact rendered byte length of this batch in parallel.
	sizes := make([]int, numChunks)
	runParallel(numChunks, func(ci int) {
		r := &ready[ci]
		if r.entryCount == 0 {
			return
		}
		pool := r.pool
		idx := chunkStartIdx[ci]
		n := 0
		if sc.opts.NumericLabels {
			for j := range r.items {
				it := &r.items[j]
				if it.skip {
					continue
				}
				if idx > 0 {
					n++
				}
				n += entryNumericRenderedLen(
					idx, it.reason, it.message,
					pool[it.userOff:it.userOff+it.userLen],
					pool[it.uuidOff:it.uuidOff+it.uuidLen],
					pool[it.ipOff:it.ipOff+it.ipLen],
				)
				idx++
			}
		} else {
			for j := range r.items {
				it := &r.items[j]
				if it.skip {
					continue
				}
				if idx > 0 {
					n++
				}
				n += entryRenderedLen(
					it.label, it.reason, it.message,
					pool[it.userOff:it.userOff+it.userLen],
					pool[it.uuidOff:it.uuidOff+it.uuidLen],
					pool[it.ipOff:it.ipOff+it.ipLen],
				)
				idx++
			}
		}
		sizes[ci] = n
	})

	offsets := make([]int, numChunks)
	totalBytes := 0
	for i, sz := range sizes {
		offsets[i] = totalBytes
		totalBytes += sz
	}

	// Reuse renderBuf across batches (only grow if this batch is larger than previous ones).
	if cap(sc.renderBuf) < totalBytes {
		sc.renderBuf = make([]byte, totalBytes)
	} else {
		sc.renderBuf = sc.renderBuf[:totalBytes]
	}
	renderBuf := sc.renderBuf

	runParallel(numChunks, func(ci int) {
		r := &ready[ci]
		if r.entryCount == 0 {
			return
		}
		pool := r.pool
		idx := chunkStartIdx[ci]
		off := offsets[ci]
		buf := renderBuf[off : off : off+sizes[ci]]
		if sc.opts.NumericLabels {
			for j := range r.items {
				it := &r.items[j]
				if it.skip {
					continue
				}
				if idx > 0 {
					buf = append(buf, '\n')
				}
				buf = appendNumericEntry(
					buf, idx, it.reason, it.message,
					pool[it.userOff:it.userOff+it.userLen],
					pool[it.uuidOff:it.uuidOff+it.uuidLen],
					pool[it.ipOff:it.ipOff+it.ipLen],
				)
				idx++
			}
		} else {
			for j := range r.items {
				it := &r.items[j]
				if it.skip {
					continue
				}
				if idx > 0 {
					buf = append(buf, '\n')
				}
				buf = appendEntry(
					buf, it.label, it.reason, it.message,
					pool[it.userOff:it.userOff+it.userLen],
					pool[it.uuidOff:it.uuidOff+it.uuidLen],
					pool[it.ipOff:it.ipOff+it.ipLen],
				)
				idx++
			}
		}
	})

	sc.wroteAnyEntry = true
	_, err := sc.bw.Write(renderBuf)
	return err
}

// ConvertStream converts a ban file from r to out one batch at a time (see streamBatchSize), so a
// huge file needs little more memory than a small one.
func ConvertStream(r io.Reader, out io.Writer, opts StreamOptions) (*StreamResult, error) {
	// Record starting position if r is seekable, in case we need whole-file fallback.
	var startPos int64
	rs, isSeekable := r.(io.ReadSeeker)
	if isSeekable {
		var err error
		startPos, err = rs.Seek(0, io.SeekCurrent)
		if err != nil {
			isSeekable = false
		}
	}

	sc := &streamContext{
		opts:   opts,
		now:    time.Now(),
		labels: newLabelSet(),
		bw:     bufio.NewWriterSize(out, 256<<10),
	}

	// Read the first batch to strip a BOM and tell JSON from YAML. Nothing is written yet, so if
	// it needs yaml.Unmarshal, the whole file can still be read that way instead.
	buf := make([]byte, streamBatchSize)
	n, eof, err := readUpTo(r, buf)
	if err != nil {
		return nil, err
	}

	// Strip UTF-8 BOM at start of stream.
	data := buf[:n]
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		n = copy(buf, data[3:])
		data = buf[:n]
	}

	// Find first non-whitespace byte across initial chunks (handles files starting with whitespace).
	firstByte := byte(0)
	for {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > 0 {
			firstByte = trimmed[0]
			break
		}
		if eof {
			// Empty or whitespace-only file.
			if err := sc.writeHeader(false); err != nil {
				return nil, err
			}
			if err := sc.bw.Flush(); err != nil {
				return nil, err
			}
			sc.res.Format = FormatUnknown
			return &sc.res, nil
		}
		n, eof, err = readUpTo(r, buf)
		if err != nil {
			return nil, err
		}
		data = buf[:n]
	}

	// JSON path: stream JSON entries in bounded batches.
	if firstByte == '{' || firstByte == '[' {
		var fullR io.Reader = bytes.NewReader(data)
		if !eof {
			fullR = io.MultiReader(fullR, r)
		}
		err = streamJSON(fullR, sc)
		if err == nil {
			if !sc.wroteAnyEntry {
				if err := sc.writeHeader(false); err != nil {
					return nil, err
				}
			}
			if err := sc.bw.Flush(); err != nil {
				return nil, err
			}
			sc.res.Format = sc.det.detect()
			return &sc.res, nil
		}
		if !errors.Is(err, errNeedWholeParse) {
			return nil, err
		}
		return fallbackWholeStream(r, rs, isSeekable, startPos, data, eof, out, opts, sc.headerWritten)
	}

	// Block-style YAML: read and convert batches that end at a top-level key.
	err = streamYAML(r, rs, isSeekable, buf, n, eof, sc)
	if err == nil {
		if !sc.wroteAnyEntry {
			if err := sc.writeHeader(false); err != nil {
				return nil, err
			}
		}
		if err := sc.bw.Flush(); err != nil {
			return nil, err
		}
		sc.res.Format = sc.det.detect()
		return &sc.res, nil
	}
	if !errors.Is(err, errNeedWholeParse) {
		return nil, err
	}
	return fallbackWholeStream(r, rs, isSeekable, startPos, buf[:n], eof, out, opts, sc.headerWritten)
}

func streamYAML(r io.Reader, rs io.ReadSeeker, isSeekable bool, buf []byte, n int, eof bool, sc *streamContext) error {
	checkedPlexAhead := false
	lineNum := 1
	batchIndex := 0

	for n > 0 || !eof {
		// Find the last top-level key boundary in buf[:n] so we never split mid-entry.
		var batch []byte
		var nextLine int
		var tailLen int

		if eof {
			if !validateTopLevelChunk(buf[:n]) {
				return errNeedWholeParse
			}
			batch = buf[:n]
			tailLen = 0
		} else {
			cutPos, cutLine, ok := findLastTopLevelCut(buf[:n], lineNum)
			if !ok {
				return errNeedWholeParse
			}
			if cutPos == 0 {
				// One huge entry spans the entire buffer; grow and read more until a boundary or EOF.
				grown := make([]byte, len(buf)*2)
				copy(grown, buf[:n])
				buf = grown
				more, moreEOF, err := readUpTo(r, buf[n:])
				if err != nil {
					return err
				}
				n += more
				eof = moreEOF
				continue
			}
			batch = buf[:cutPos]
			nextLine = cutLine
			tailLen = n - cutPos
		}

		// Split the batch into small chunks and parse them in parallel, reusing sc.parsedScratch from
		// the last batch.
		parts := splitBatchParts(batch, lineNum)
		parsed, batchDet, ok := parsePartsInto(&sc.parsedScratch, parts)
		if !ok {
			return errNeedWholeParse
		}
		sc.det.merge(batchDet)

		// Whether a key names a player depends on whether the file turns out to be a Plex file. If
		// this batch has a ban with no username and no Plex fields have shown up yet, look through the
		// rest of the file for them once, so applyKey decides the same way it would for the whole file.
		if !checkedPlexAhead && !sc.det.sawPlexFields && !eof && hasKeyMayName(parsed) {
			checkedPlexAhead = true
			if isSeekable {
				found, err := scanRemainingForPlexFields(rs, buf[len(batch):n])
				if err == nil && found {
					sc.det.sawPlexFields = true
				}
			}
		}

		if err := sc.processChunks(parsed); err != nil {
			return err
		}
		batchIndex++
		_ = batchIndex

		if eof {
			break
		}

		// Compact leftover tail to the front of buf and refill for the next batch.
		copy(buf, buf[len(batch):n])
		lineNum = nextLine
		n = tailLen
		more, moreEOF, err := readUpTo(r, buf[n:])
		if err != nil {
			return err
		}
		n += more
		eof = moreEOF
	}
	return nil
}

func validateTopLevelChunk(data []byte) bool {
	for pos := 0; pos < len(data); {
		switch data[pos] {
		case '-', '.', '%', '?', '{', '}', '[', ']':
			return false
		}
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}
		pos += next + 1
	}
	return true
}

func findLastTopLevelCut(data []byte, startLine int) (cutPos, cutLine int, ok bool) {
	line := startLine
	for pos := 0; pos < len(data); line++ {
		switch data[pos] {
		case '-', '.', '%', '?', '{', '}', '[', ']':
			return 0, 0, false
		case ' ', '\t', '#', '\r', '\n':
		default:
			if pos > 0 {
				cutPos = pos
				cutLine = line
			}
		}
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}
		pos += next + 1
	}
	return cutPos, cutLine, true
}

func splitBatchParts(data []byte, startLine int) []part {
	if len(data) < 48<<10 {
		return []part{{data: data, line: startLine}}
	}
	partSize := clampInt(len(data)/runtime.GOMAXPROCS(0), 32<<10, 96<<10)
	var parts []part
	start, sLine, line := 0, startLine, startLine
	for pos := 0; pos < len(data); line++ {
		switch data[pos] {
		case ' ', '\t', '#', '\r', '\n':
		default:
			if pos-start >= partSize {
				parts = append(parts, part{data[start:pos], sLine})
				start, sLine = pos, line
			}
		}
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}
		pos += next + 1
	}
	return append(parts, part{data[start:], sLine})
}

func hasKeyMayName(chunks []*parsedChunk) bool {
	for _, c := range chunks {
		for i := range c.entries {
			if c.entries[i].keyMayName {
				return true
			}
		}
	}
	return false
}

// scanRemainingForPlexFields streams forward through rs in 256 KB chunks to check whether any
// indented Plex-specific field (users, usernames, uuids, message) appears later in the file,
// then restores rs to its original offset.
func scanRemainingForPlexFields(rs io.ReadSeeker, tail []byte) (bool, error) {
	if bytesContainPlexField(tail) {
		return true, nil
	}
	curPos, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return false, err
	}
	defer rs.Seek(curPos, io.SeekStart)

	buf := make([]byte, 256<<10)
	carry := 0
	for {
		n, err := rs.Read(buf[carry:])
		total := carry + n
		if total > 0 {
			if bytesContainPlexField(buf[:total]) {
				return true, nil
			}
			// Keep the last incomplete line in case a field keyword straddles the buffer boundary.
			nl := bytes.LastIndexByte(buf[:total], '\n')
			if nl >= 0 && total-nl-1 < 256 {
				carry = copy(buf, buf[nl+1:total])
			} else {
				carry = 0
			}
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func bytesContainPlexField(data []byte) bool {
	for pos := 0; pos < len(data); {
		end := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		if end < 0 {
			line = data[pos:]
			pos = len(data)
		} else {
			line = data[pos : pos+end]
			pos += end + 1
		}
		if len(line) == 0 || line[0] != ' ' {
			continue
		}
		i := 0
		for i < len(line) && line[i] == ' ' {
			i++
		}
		rest := line[i:]
		colon := bytes.IndexByte(rest, ':')
		if colon < 5 || colon > 9 {
			continue
		}
		switch classifyField(bytesToString(rest[:colon])) {
		case fieldUsers, fieldUUIDs, fieldMessage:
			return true
		}
	}
	return false
}

func readUpTo(r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, rerr := r.Read(buf[n:])
		n += m
		if rerr == io.EOF {
			return n, true, nil
		}
		if rerr != nil {
			return n, false, rerr
		}
	}
	return n, false, nil
}

type seekTruncater interface {
	io.Seeker
	Truncate(int64) error
}

func fallbackWholeStream(r io.Reader, rs io.ReadSeeker, isSeekable bool, startPos int64, initial []byte, eof bool, out io.Writer, opts StreamOptions, wroteOutput bool) (*StreamResult, error) {
	if opts.OnReset != nil {
		if err := opts.OnReset(); err != nil {
			return nil, err
		}
	}
	if wroteOutput {
		st, ok := out.(seekTruncater)
		if !ok || !isSeekable {
			return nil, errors.New("couldn't read the file as YAML or JSON: unexpected YAML syntax mid-file")
		}
		if err := st.Truncate(0); err != nil {
			return nil, err
		}
		if _, err := st.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}

	var all []byte
	var err error
	if isSeekable {
		if _, err := rs.Seek(startPos, io.SeekStart); err != nil {
			return nil, err
		}
		all, err = io.ReadAll(rs)
	} else if eof {
		all = initial
	} else {
		var buf bytes.Buffer
		buf.Write(initial)
		_, err = io.Copy(&buf, r)
		all = buf.Bytes()
	}
	if err != nil {
		return nil, err
	}

	cleaned := bytes.TrimPrefix(all, []byte{0xEF, 0xBB, 0xBF})
	trimmed := bytes.TrimSpace(cleaned)
	isJSON := len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed)
	c, err := parseWhole(cleaned, isJSON)
	if err != nil {
		return nil, err
	}

	sc := &streamContext{
		opts:   opts,
		now:    time.Now(),
		labels: newLabelSet(),
		bw:     bufio.NewWriterSize(out, 256<<10),
		det:    c.det,
	}
	if err := sc.processChunks([]*parsedChunk{c}); err != nil {
		return nil, err
	}
	if !sc.wroteAnyEntry {
		if err := sc.writeHeader(false); err != nil {
			return nil, err
		}
	}
	if err := sc.bw.Flush(); err != nil {
		return nil, err
	}
	sc.res.Format = sc.det.detect()
	return &sc.res, nil
}

// prepareChunkStreamInto prepares one chunk into a reusable preparedChunk and stringArena,
// computing both labelSet hashes in parallel so sequential label claiming performs zero hashing.
func prepareChunkStreamInto(ps *preparedChunk, c *parsedChunk, det formatDetector, opts Options, now time.Time, labels *labelSet, arena *stringArena) {
	clear(ps.items)
	ps.items = ps.items[:0]
	if cap(ps.items) < len(c.entries) {
		ps.items = make([]preparedItem, 0, len(c.entries))
	}
	clear(ps.pool)
	ps.pool = ps.pool[:0]
	if cap(ps.pool) < len(c.pool) {
		ps.pool = make([]string, 0, len(c.pool))
	}
	clear(ps.warnings)
	ps.warnings = ps.warnings[:0]
	ps.parseWarnings = c.warnings
	ps.entryCount = 0
	ps.usernames = 0
	ps.uuids = 0
	ps.ips = 0
	ps.skippedExpired = 0
	ps.renameWarnings = 0

	var users uniqueList
	users.fold = true
	var uuids uniqueList
	var ips uniqueList

	for i := range c.entries {
		re := &c.entries[i]
		rawUsers := c.pool[re.userOff : re.userOff+re.userLen]
		rawUUIDs := c.pool[re.uuidOff : re.uuidOff+re.uuidLen]
		rawIPs := c.pool[re.ipOff : re.ipOff+re.ipLen]

		var prependedIP, prependedUUID, appliedUser string
		if re.keyMayName && !det.sawPlexFields {
			if det.isJSON {
				keyIsIP := false
				if looksLikeIPCandidate(re.mapKey) {
					_, _, keyIsIP = validateAndNormalizeIP(re.mapKey, nil)
				}
				if keyIsIP {
					prependedIP = re.mapKey
				} else if _, keyIsUUID := NormalizeUUID(re.mapKey); keyIsUUID {
					prependedUUID = re.mapKey
				} else if !re.nullUsername {
					appliedUser = re.mapKey
				}
			} else if !re.nullUsername {
				appliedUser = re.mapKey
			}
		}

		name := re.mapKey
		if name == "" {
			switch {
			case appliedUser != "":
				name = appliedUser
			case len(rawUsers) > 0:
				name = rawUsers[0]
			case prependedUUID != "":
				name = prependedUUID
			case len(rawUUIDs) > 0:
				name = rawUUIDs[0]
			case prependedIP != "":
				name = prependedIP
			case len(rawIPs) > 0:
				name = rawIPs[0]
			default:
				name = "(unnamed)"
			}
		}

		it := preparedItem{
			name:     name,
			warnFrom: uint32(len(ps.warnings)),
		}

		if re.expiryIdx > 0 {
			exp := c.expiries[re.expiryIdx-1]
			date := exp.Format("2006-01-02")
			switch {
			case exp.Before(now) && !opts.IncludeExpired:
				ps.skippedExpired++
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{Entry: name, Message: arena.concat2("skipped because it expired on ", date)})
			case exp.Before(now):
				ps.warnings = append(ps.warnings, Warning{Entry: name, Message: arena.concat2("kept even though it expired on ", date)})
			default:
				ps.warnings = append(ps.warnings, Warning{Entry: name, Message: arena.concat3("was set to expire on ", date, ", but Plex indefinite bans don't expire, so it's now permanent")})
			}
		}

		if !it.skip {
			users.reset()
			if appliedUser != "" {
				if u := fastTrimSpace(appliedUser); u != "" {
					users.add(u)
				}
			} else {
				for _, u := range rawUsers {
					if u = fastTrimSpace(u); u != "" {
						users.add(u)
					}
				}
			}

			uuids.reset()
			if prependedUUID != "" {
				if u, ok := NormalizeUUID(prependedUUID); ok {
					uuids.add(u)
				} else {
					ps.warnings = append(ps.warnings, Warning{
						Entry:   name,
						Message: arena.quotedSingle("skipped invalid UUID ", prependedUUID, ""),
					})
				}
			}
			for _, rawUUID := range rawUUIDs {
				if u, ok := NormalizeUUID(rawUUID); ok {
					uuids.add(u)
				} else {
					ps.warnings = append(ps.warnings, Warning{
						Entry:   name,
						Message: arena.quotedSingle("skipped invalid UUID ", rawUUID, ""),
					})
				}
			}

			ips.reset()
			if prependedIP != "" {
				addNormalizedIPStream(prependedIP, name, opts, &ips, &ps.warnings, arena)
			}
			for _, rawIP := range rawIPs {
				addNormalizedIPStream(rawIP, name, opts, &ips, &ps.warnings, arena)
			}

			if len(users.items) == 0 && len(uuids.items) == 0 && len(ips.items) == 0 {
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{
					Entry:   name,
					Message: "skipped because it has no username, UUID, or valid IP",
				})
			} else {
				it.reason = re.reason
				it.message = re.message
				if len(users.items) > 0 {
					it.userOff = uint32(len(ps.pool))
					ps.pool = append(ps.pool, users.items...)
					it.userLen = uint32(len(users.items))
				}
				if len(uuids.items) > 0 {
					it.uuidOff = uint32(len(ps.pool))
					ps.pool = append(ps.pool, uuids.items...)
					it.uuidLen = uint32(len(uuids.items))
				}
				if len(ips.items) > 0 {
					it.ipOff = uint32(len(ps.pool))
					ps.pool = append(ps.pool, ips.items...)
					it.ipLen = uint32(len(ips.items))
				}

				ps.entryCount++
				ps.usernames += int(it.userLen)
				ps.uuids += int(it.uuidLen)
				ps.ips += int(it.ipLen)

				if !opts.NumericLabels {
					var cand string
					switch {
					case appliedUser != "" && strings.EqualFold(re.mapKey, appliedUser):
						cand = appliedUser
					case len(rawUsers) == 1 && appliedUser == "" && strings.EqualFold(re.mapKey, rawUsers[0]):
						cand = rawUsers[0]
					case re.mapKey != "":
						cand = re.mapKey
					case appliedUser != "":
						cand = appliedUser
					case len(rawUsers) > 0:
						cand = rawUsers[0]
					case prependedUUID != "":
						cand = prependedUUID
					case len(rawUUIDs) > 0:
						cand = rawUUIDs[0]
					default:
						cand = "ban"
					}
					it.candidate = cand
					it.label = sanitizeLabelBase(cand)
					it.hash, it.hash2 = labels.hash(it.label)
				}
			}
		}

		it.warnTo = uint32(len(ps.warnings))
		ps.items = append(ps.items, it)
	}
}

func addNormalizedIPStream(rawIP, name string, opts Options, ips *uniqueList, warnings *[]Warning, arena *stringArena) {
	trimmedIP := fastTrimSpace(rawIP)
	if trimmedIP == "" {
		return
	}
	ip, wasNormalized, ok := validateAndNormalizeIP(trimmedIP, arena)
	if !ok {
		if opts.KeepInvalidIPs {
			*warnings = append(*warnings, Warning{
				Entry:   name,
				Message: arena.quotedSingle("kept invalid IP ", trimmedIP, " (Plex will skip it and log a warning)"),
			})
			ips.add(trimmedIP)
		} else {
			*warnings = append(*warnings, Warning{
				Entry:   name,
				Message: arena.quotedSingle("skipped IP ", trimmedIP, " because Plex can't read it"),
			})
		}
		return
	}
	if wasNormalized {
		*warnings = append(*warnings, Warning{
			Entry:   name,
			Message: arena.quotedInto("changed IP ", trimmedIP, " to ", ip, " so Plex accepts it"),
		})
	}
	ips.add(ip)
}
