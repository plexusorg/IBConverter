package converter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v4"
)

// Convert reads a TotalFreedomMod ban file, or an existing Plex indefbans.yml,
// and returns it in Plex's indefbans.yml format.
func Convert(input []byte, opts Options) (*Result, error) {
	cleaned := bytes.TrimPrefix(input, []byte{0xEF, 0xBB, 0xBF}) // strip UTF-8 BOM
	trimmed := bytes.TrimSpace(cleaned)

	res := &Result{
		Format: FormatUnknown,
	}

	if len(trimmed) == 0 {
		res.YAML = Render(nil, opts)
		return res, nil
	}

	chunks, det, err := parseToChunks(cleaned, trimmed)
	if err != nil {
		return nil, err
	}
	res.Format = det.detect()

	return finishChunks(chunks, det, opts)
}

func finishChunks(chunks []*parsedChunk, det formatDetector, opts Options) (*Result, error) {
	// A file read in one piece, like JSON, still has its bans split across cores for the steps below.
	if len(chunks) == 1 && len(chunks[0].entries) >= 8192 {
		c0 := chunks[0]
		ss := spans(len(c0.entries), 4096)
		if len(ss) > 1 {
			split := make([]*parsedChunk, len(ss))
			for i, s := range ss {
				sc := &parsedChunk{
					det:      c0.det,
					entries:  c0.entries[s.from:s.to],
					pool:     c0.pool,
					expiries: c0.expiries,
				}
				if i == 0 {
					sc.warnings = c0.warnings
				}
				split[i] = sc
			}
			chunks = split
		}
	}

	now := time.Now()
	seed := maphash.MakeSeed()
	numChunks := len(chunks)

	// Check and clean up every ban, one chunk per core.
	ready := make([]preparedChunk, numChunks)
	if numChunks == 1 {
		ready[0] = prepareChunk(chunks[0], det, opts, now, seed)
		chunks[0] = nil
	} else {
		var next atomic.Int64
		var wg sync.WaitGroup
		workers := min(runtime.GOMAXPROCS(0), numChunks)
		for range workers {
			wg.Go(func() {
				for {
					i := int(next.Add(1) - 1)
					if i >= numChunks {
						return
					}
					ready[i] = prepareChunk(chunks[i], det, opts, now, seed)
					chunks[i] = nil
				}
			})
		}
		wg.Wait()
	}

	// Accumulate totals and entry offsets.
	res := &Result{Format: det.detect()}
	chunkStartIdx := make([]int, numChunks)
	totalEntries := 0
	for i := range ready {
		r := &ready[i]
		chunkStartIdx[i] = totalEntries
		totalEntries += r.entryCount
		res.Stats.Entries += r.entryCount
		res.Stats.Usernames += r.usernames
		res.Stats.UUIDs += r.uuids
		res.Stats.IPs += r.ips
		res.Stats.SkippedExpired += r.skippedExpired
	}

	// Give out unique labels, and gather the warnings in file order.
	hasDups := false
	if !opts.NumericLabels && totalEntries > 0 {
		if totalEntries >= 4096 {
			hasDups = checkLabelDuplicatesParallel(ready, totalEntries)
		} else {
			hasDups = true // small file: just run exact sequential pass directly
		}
	}

	if !opts.NumericLabels && hasDups {
		resolveLabelsSequential(ready, totalEntries, &res.Warnings)
	} else {
		// With numeric labels, or no two bans asking for the same label, each ban keeps the
		// label it was cleaned up to.
		totalWarn := 0
		for i := range ready {
			totalWarn += len(ready[i].parseWarnings) + len(ready[i].warnings) + ready[i].renameWarnings
		}
		if totalWarn > 0 {
			res.Warnings = make([]Warning, 0, totalWarn)
			for i := range ready {
				r := &ready[i]
				res.Warnings = append(res.Warnings, r.parseWarnings...)
				if r.renameWarnings == 0 {
					res.Warnings = append(res.Warnings, r.warnings...)
				} else {
					var arena stringArena
					for j := range r.items {
						it := &r.items[j]
						res.Warnings = append(res.Warnings, r.warnings[it.warnFrom:it.warnTo]...)
						if !it.skip && it.renamed {
							res.Warnings = append(res.Warnings, Warning{
								Entry:   arena.clone(it.name),
								Message: arena.quotedInto("renamed label ", it.candidate, " to ", it.label, " so Plex accepts it"),
							})
						}
					}
				}
			}
		}
	}

	// Write the output, each chunk straight into its own part of one buffer.
	res.YAML = renderChunks(ready, chunkStartIdx, totalEntries, opts)
	return res, nil
}

type preparedItem struct {
	label     string
	candidate string
	name      string
	reason    string
	message   string
	hash      uint64
	hash2     uint16
	userOff   uint32
	userLen   uint32
	uuidOff   uint32
	uuidLen   uint32
	ipOff     uint32
	ipLen     uint32
	warnFrom  uint32
	warnTo    uint32
	skip      bool
	renamed   bool
}

type preparedChunk struct {
	items          []preparedItem
	pool           []string
	parseWarnings  []Warning
	warnings       []Warning
	entryCount     int
	usernames      int
	uuids          int
	ips            int
	skippedExpired int
	renameWarnings int
}

func prepareChunk(c *parsedChunk, det formatDetector, opts Options, now time.Time, seed maphash.Seed) preparedChunk {
	ps := preparedChunk{
		items:         make([]preparedItem, 0, len(c.entries)),
		pool:          make([]string, 0, len(c.pool)),
		parseWarnings: c.warnings,
	}

	var arena stringArena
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

		// Determine display name (same precedence as rawEntry.displayName).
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

		// AtlasMediaGroup bans can have an expiry date.
		if re.expiryIdx > 0 {
			exp := c.expiries[re.expiryIdx-1]
			date := exp.Format("2006-01-02")
			switch {
			case exp.Before(now) && !opts.IncludeExpired:
				ps.skippedExpired++
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{Entry: arena.clone(name), Message: arena.concat2("skipped because it expired on ", date)})
			case exp.Before(now):
				ps.warnings = append(ps.warnings, Warning{Entry: arena.clone(name), Message: arena.concat2("kept even though it expired on ", date)})
			default:
				ps.warnings = append(ps.warnings, Warning{Entry: arena.clone(name), Message: arena.concat3("was set to expire on ", date, ", but Plex indefinite bans don't expire, so it's now permanent")})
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
						Entry:   arena.clone(name),
						Message: arena.quotedSingle("skipped invalid UUID ", prependedUUID, ""),
					})
				}
			}
			for _, rawUUID := range rawUUIDs {
				if u, ok := NormalizeUUID(rawUUID); ok {
					uuids.add(u)
				} else {
					ps.warnings = append(ps.warnings, Warning{
						Entry:   arena.clone(name),
						Message: arena.quotedSingle("skipped invalid UUID ", rawUUID, ""),
					})
				}
			}

			ips.reset()
			if prependedIP != "" {
				addNormalizedIP(prependedIP, name, opts, &ips, &ps.warnings, &arena)
			}
			for _, rawIP := range rawIPs {
				addNormalizedIP(rawIP, name, opts, &ips, &ps.warnings, &arena)
			}

			if len(users.items) == 0 && len(uuids.items) == 0 && len(ips.items) == 0 {
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{
					Entry:   arena.clone(name),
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
					// Determine label candidate (same precedence as rawEntry.labelCandidate).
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
					it.hash = maphash.String(seed, it.label)
					if cand != "" && it.label != cand && !strings.EqualFold(it.label, cand) {
						it.renamed = true
						ps.renameWarnings++
					}
				}
			}
		}

		it.warnTo = uint32(len(ps.warnings))
		ps.items = append(ps.items, it)
	}
	return ps
}

func addNormalizedIP(rawIP, name string, opts Options, ips *uniqueList, warnings *[]Warning, arena *stringArena) {
	trimmedIP := fastTrimSpace(rawIP)
	if trimmedIP == "" {
		return
	}
	ip, wasNormalized, ok := validateAndNormalizeIP(trimmedIP, arena)
	if !ok {
		if opts.KeepInvalidIPs {
			*warnings = append(*warnings, Warning{
				Entry:   arena.clone(name),
				Message: arena.quotedSingle("kept invalid IP ", trimmedIP, " (Plex will skip it and log a warning)"),
			})
			ips.add(trimmedIP)
		} else {
			*warnings = append(*warnings, Warning{
				Entry:   arena.clone(name),
				Message: arena.quotedSingle("skipped IP ", trimmedIP, " because Plex can't read it"),
			})
		}
		return
	}
	if wasNormalized {
		*warnings = append(*warnings, Warning{
			Entry:   arena.clone(name),
			Message: arena.quotedInto("changed IP ", trimmedIP, " to ", ip, " so Plex accepts it"),
		})
	}
	ips.add(ip)
}

// labelSlot is one slot of the hash tables that look for repeated labels. It holds no pointers,
// so the garbage collector doesn't have to scan the tables.
type labelSlot struct {
	hash     uint64
	chunk    uint32
	itemPlus uint32 // 1-based index into ready[chunk].items; 0 means empty slot
}

// checkLabelDuplicatesParallel reports whether any two kept bans ask for the same label. It splits
// the labels into shards by hash and checks the shards in parallel. False means every cleaned-up
// label is already unique.
func checkLabelDuplicatesParallel(ready []preparedChunk, totalEntries int) bool {
	const numShards = 32
	const shardShift = 59 // use top 5 bits for shard selection, low bits for table probing

	numChunks := len(ready)
	// Count entries per (chunk, shard) and pack pointer-free refs in parallel.
	type ref struct {
		hash  uint64
		chunk uint32
		item  uint32
	}
	buckets := make([][numShards][]ref, numChunks)

	runParallel(numChunks, func(ci int) {
		r := &ready[ci]
		estPerShard := max(4, r.entryCount/numShards+4)
		for s := range numShards {
			buckets[ci][s] = make([]ref, 0, estPerShard)
		}
		for j := range r.items {
			it := &r.items[j]
			if it.skip {
				continue
			}
			s := it.hash >> shardShift
			buckets[ci][s] = append(buckets[ci][s], ref{
				hash:  it.hash,
				chunk: uint32(ci),
				item:  uint32(j),
			})
		}
	})

	// Check each shard independently in parallel with a compact open-addressed hash table.
	var hasDup atomic.Bool
	runParallel(numShards, func(s int) {
		if hasDup.Load() {
			return
		}
		shardCount := 0
		for ci := range numChunks {
			shardCount += len(buckets[ci][s])
		}
		if shardCount <= 1 {
			return
		}
		capPow2 := 16
		for capPow2 < shardCount*2 {
			capPow2 <<= 1
		}
		mask := uint64(capPow2 - 1)
		table := make([]labelSlot, capPow2)

		for ci := range numChunks {
			if hasDup.Load() {
				return
			}
			for _, rf := range buckets[ci][s] {
				idx := rf.hash & mask
				for {
					sl := &table[idx]
					if sl.itemPlus == 0 {
						sl.hash = rf.hash
						sl.chunk = rf.chunk
						sl.itemPlus = rf.item + 1
						break
					}
					if sl.hash == rf.hash {
						existing := ready[sl.chunk].items[sl.itemPlus-1].label
						cur := ready[rf.chunk].items[rf.item].label
						if existing == cur {
							hasDup.Store(true)
							return
						}
					}
					idx = (idx + 1) & mask
				}
			}
		}
	})
	return hasDup.Load()
}

// resolveLabelsSequential assigns unique labels in exact document order when duplicates exist
// (or for small files where a single sequential pass is faster than sharding).
func resolveLabelsSequential(ready []preparedChunk, totalEntries int, warnings *[]Warning) {
	used := make(map[string]struct{}, totalEntries)
	for i := range ready {
		r := &ready[i]
		*warnings = append(*warnings, r.parseWarnings...)
		for j := range r.items {
			it := &r.items[j]
			*warnings = append(*warnings, r.warnings[it.warnFrom:it.warnTo]...)
			if it.skip {
				continue
			}
			it.label = claimLabel(it.label, used)
			if it.candidate != "" && it.label != it.candidate && !strings.EqualFold(it.label, it.candidate) {
				*warnings = append(*warnings, Warning{
					Entry:   strings.Clone(it.name),
					Message: "renamed label " + formatQuoted(it.candidate) + " to " + formatQuoted(it.label) + " so Plex accepts it",
				})
			}
		}
	}
}

func renderChunks(ready []preparedChunk, chunkStartIdx []int, totalEntries int, opts Options) []byte {
	headerLen := 0
	if !opts.NoHeader {
		headerLen = len(plexHeader)
		if totalEntries > 0 {
			headerLen++
		}
	}
	if totalEntries == 0 {
		if headerLen == 0 {
			return nil
		}
		return []byte(plexHeader)
	}

	numChunks := len(ready)
	sizes := make([]int, numChunks)

	// Measure exact rendered byte size per chunk in parallel.
	runParallel(numChunks, func(ci int) {
		r := &ready[ci]
		if r.entryCount == 0 {
			return
		}
		pool := r.pool
		idx := chunkStartIdx[ci]
		n := 0
		if opts.NumericLabels {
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
	totalBytes := headerLen
	for i, sz := range sizes {
		offsets[i] = totalBytes
		totalBytes += sz
	}

	out := make([]byte, totalBytes)
	if !opts.NoHeader {
		copy(out, plexHeader)
		out[len(plexHeader)] = '\n'
	}

	// Render directly into each chunk's exact slice of out in parallel.
	runParallel(numChunks, func(ci int) {
		r := &ready[ci]
		if r.entryCount == 0 {
			return
		}
		pool := r.pool
		idx := chunkStartIdx[ci]
		off := offsets[ci]
		buf := out[off : off : off+sizes[ci]]
		if opts.NumericLabels {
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

	return out
}

func runParallel(n int, fn func(i int)) {
	if n <= 1 {
		if n == 1 {
			fn(0)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	workers := min(runtime.GOMAXPROCS(0), n)
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		})
	}
	wg.Wait()
}

// parseToChunks reads every ban in the file. A large YAML file is cut at its top-level keys and
// fastParseYAMLPart reads the parts in parallel. JSON goes to fastParseJSON. Anything either one
// can't read exactly the way the YAML library would goes to yaml.Unmarshal instead.
func parseToChunks(cleaned, trimmed []byte) ([]*parsedChunk, formatDetector, error) {
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if c, ok := fastParseJSON(trimmed); ok {
			return []*parsedChunk{c}, c.det, nil
		}
		isJSON := json.Valid(trimmed)
		c, err := parseWhole(cleaned, isJSON)
		if err != nil {
			return nil, formatDetector{}, err
		}
		return []*parsedChunk{c}, c.det, nil
	}

	if parts := splitTopLevel(cleaned); len(parts) > 1 {
		if chunks, det, ok := parseParts(parts); ok {
			return chunks, det, nil
		}
	} else {
		if c, ok := fastParseYAMLPart(cleaned, 0); ok {
			return []*parsedChunk{c}, c.det, nil
		}
	}

	c, err := parseWhole(cleaned, false)
	if err != nil {
		return nil, formatDetector{}, err
	}
	return []*parsedChunk{c}, c.det, nil
}

func parseWhole(data []byte, isJSON bool) (*parsedChunk, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("couldn't read the file as YAML or JSON: %w", err)
	}
	p := &parsedChunk{det: formatDetector{isJSON: isJSON}}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return p, nil
	}
	root := doc.Content[0]
	switch {
	case root.Kind == yaml.MappingNode:
		p.mapping(root, 0)
	case root.Kind == yaml.SequenceNode:
		p.sequence(root)
	case root.Kind == yaml.ScalarNode && root.Tag == "!!null":
	default:
		return nil, errors.New("this doesn't look like a ban file; expected a list of bans keyed by name, or a JSON array of bans")
	}
	return p, nil
}

// part is a piece of a YAML file that starts at a top-level key, and the line it starts on.
type part struct {
	data []byte
	line int
}

// splitTopLevel cuts a block-style YAML mapping into parts, each starting at a top-level key.
// It returns nil for a small file, and for one where a cut could change what the YAML means:
// a top-level list, flow-style braces or brackets, document markers, directives, or complex keys.
func splitTopLevel(data []byte) []part {
	const minSplitSize = 128 << 10
	if len(data) < minSplitSize {
		return nil
	}
	partSize := clampInt(len(data)/(runtime.GOMAXPROCS(0)*2), 64<<10, 512<<10)
	var parts []part
	start, startLine, line := 0, 1, 1
	for pos := 0; pos < len(data); line++ {
		switch data[pos] {
		case '-', '.', '%', '?', '{', '}', '[', ']':
			return nil
		case ' ', '\t', '#', '\r', '\n':
		default:
			if pos-start >= partSize {
				parts = append(parts, part{data[start:pos], startLine})
				start, startLine = pos, line
			}
		}
		next := bytes.IndexByte(data[pos:], '\n')
		if next < 0 {
			break
		}
		pos += next + 1
	}
	return append(parts, part{data[start:], startLine})
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// parseParts reads the parts at the same time. A part fastParseYAMLPart can't read goes to
// yaml.Unmarshal. It reports false if a part isn't a plain YAML mapping, so the caller can read
// the file in one piece.
func parseParts(parts []part) ([]*parsedChunk, formatDetector, bool) {
	var scratch []*parsedChunk
	return parsePartsInto(&scratch, parts)
}

func parsePartsInto(scratch *[]*parsedChunk, parts []part) ([]*parsedChunk, formatDetector, bool) {
	if len(*scratch) < len(parts) {
		old := *scratch
		grown := make([]*parsedChunk, len(parts))
		copy(grown, old)
		*scratch = grown
	}
	results := (*scratch)[:len(parts)]
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(parts)) {
		wg.Go(func() {
			for !failed.Load() {
				i := int(next.Add(1) - 1)
				if i >= len(parts) {
					return
				}
				if p, ok := fastParseYAMLPartInto(results[i], parts[i].data, parts[i].line-1); ok {
					results[i] = p
					continue
				}
				var doc yaml.Node
				if err := yaml.Unmarshal(parts[i].data, &doc); err != nil {
					failed.Store(true)
					return
				}
				p := results[i]
				if p == nil {
					p = &parsedChunk{}
				} else {
					p.reset()
				}
				if len(doc.Content) > 0 {
					root := doc.Content[0]
					if root.Kind != yaml.MappingNode {
						failed.Store(true)
						return
					}
					p.mapping(root, parts[i].line-1)
				}
				results[i] = p
			}
		})
	}
	wg.Wait()
	if failed.Load() {
		return nil, formatDetector{}, false
	}

	var det formatDetector
	for _, r := range results {
		det.merge(r.det)
	}
	return results, det, true
}

// mapping reads a mapping of bans from a yaml.Node, for files the fast parsers can't read.
func (p *parsedChunk) mapping(root *yaml.Node, lineOffset int) {
	if cap(p.entries) == 0 {
		p.entries = make([]slabEntry, 0, len(root.Content)/2)
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		key := strings.TrimSpace(keyNode.Value)
		if key == "" {
			p.warnings = append(p.warnings, Warning{
				Entry:   fmt.Sprintf("line %d", keyNode.Line+lineOffset),
				Message: "skipped entry with empty key",
			})
			continue
		}
		if re, ok := p.mappingValue(key, root.Content[i+1]); ok {
			p.entries = append(p.entries, re)
		}
	}
}

// sequence reads a list of ban objects from a yaml.Node, for files the fast parsers can't read.
func (p *parsedChunk) sequence(root *yaml.Node) {
	if p.det.isJSON {
		p.det.sawJSONObject = true
	}
	p.entries = make([]slabEntry, 0, len(root.Content))
	for idx, item := range root.Content {
		if item.Kind != yaml.MappingNode {
			p.warnings = append(p.warnings, Warning{
				Entry:   fmt.Sprintf("#%d", idx+1),
				Message: "skipped an item in the list that isn't a ban",
			})
			continue
		}
		p.entries = append(p.entries, p.object("", item))
	}
}

type formatDetector struct {
	isJSON        bool
	sawListEntry  bool
	sawMapEntry   bool
	sawExpiry     bool
	sawJSONObject bool
	sawPlexFields bool
}

func (d *formatDetector) merge(o formatDetector) {
	d.sawListEntry = d.sawListEntry || o.sawListEntry
	d.sawMapEntry = d.sawMapEntry || o.sawMapEntry
	d.sawExpiry = d.sawExpiry || o.sawExpiry
	d.sawJSONObject = d.sawJSONObject || o.sawJSONObject
	d.sawPlexFields = d.sawPlexFields || o.sawPlexFields
}

func (d formatDetector) detect() Format {
	if d.isJSON {
		return FormatTFreedomOrgPermbansJSON
	}
	if d.sawPlexFields && !d.sawListEntry {
		return FormatPlexYAML
	}
	if d.sawListEntry && d.sawMapEntry {
		return FormatMixedYAML
	}
	if d.sawExpiry {
		return FormatAtlasMediaGroupYAML
	}
	if d.sawMapEntry {
		return FormatTotalFreedomMCYAML
	}
	if d.sawListEntry {
		return FormatTFM45PermbansYAML
	}
	return FormatUnknown
}

func (p *parsedChunk) mappingValue(key string, val *yaml.Node) (slabEntry, bool) {
	switch val.Kind {
	case yaml.SequenceNode:
		p.det.sawListEntry = true
		re := slabEntry{mapKey: key}
		if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
			re.ipOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.ipLen = 1
		} else {
			re.userOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.userLen = 1
			re.ipOff = uint32(len(p.pool))
		}
		before := len(p.pool)
		p.pool = appendStringList(p.pool, val)
		re.ipLen += uint32(len(p.pool) - before)
		return re, true

	case yaml.ScalarNode:
		p.det.sawListEntry = true
		re := slabEntry{mapKey: key}
		if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
			re.ipOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.ipLen = 1
		} else {
			re.userOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.userLen = 1
		}
		if val.Tag != "!!null" {
			v := strings.TrimSpace(val.Value)
			if v != "" && v != "[]" {
				if re.ipLen == 0 {
					re.ipOff = uint32(len(p.pool))
				}
				p.pool = append(p.pool, v)
				re.ipLen++
			}
		}
		return re, true

	case yaml.MappingNode:
		p.det.sawMapEntry = true
		if p.det.isJSON {
			p.det.sawJSONObject = true
		}
		return p.object(key, val), true

	default:
		p.warnings = append(p.warnings, Warning{
			Entry:   key,
			Message: "skipped entry with unsupported YAML structure",
		})
		return slabEntry{}, false
	}
}

func (p *parsedChunk) object(mapKey string, obj *yaml.Node) slabEntry {
	re := slabEntry{mapKey: mapKey}

	var explicitUsers []string
	var uuids []string
	var ips []string
	var sawUsersField bool
	var sawNullUsername bool

	for i := 0; i+1 < len(obj.Content); i += 2 {
		fk := strings.ToLower(strings.TrimSpace(obj.Content[i].Value))
		fv := obj.Content[i+1]

		switch fk {
		case "username", "user", "name":
			if fv.Kind == yaml.ScalarNode && fv.Tag == "!!null" {
				sawNullUsername = true
			} else if fv.Kind == yaml.ScalarNode {
				if u := strings.TrimSpace(fv.Value); u != "" {
					explicitUsers = append(explicitUsers, u)
					sawUsersField = true
				}
			}
		case "users", "usernames":
			p.det.sawPlexFields = true
			sawUsersField = true
			explicitUsers = appendStringList(explicitUsers, fv)
		case "uuid":
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				if u := strings.TrimSpace(fv.Value); u != "" {
					uuids = append(uuids, u)
				}
			} else if fv.Kind == yaml.SequenceNode {
				uuids = appendStringList(uuids, fv)
			}
		case "uuids":
			p.det.sawPlexFields = true
			uuids = appendStringList(uuids, fv)
		case "ips", "ip":
			ips = appendStringList(ips, fv)
		case "reason":
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				re.reason = strings.TrimSpace(fv.Value)
			}
		case "message":
			p.det.sawPlexFields = true
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				re.message = fv.Value
			}
		case "expiry", "expires":
			p.det.sawExpiry = true
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				rawDate := strings.TrimSpace(fv.Value)
				if rawDate != "" {
					parsed, ok := parseTFMExpiry(rawDate)
					if ok {
						re.expiryIdx = p.addExpiry(parsed)
					} else {
						p.warnings = append(p.warnings, Warning{
							Entry:   mapKey,
							Message: fmt.Sprintf("couldn't read expiry date %q (expected yyyy-MM-dd), so it's now permanent", rawDate),
						})
					}
				}
			}
		}
	}

	if sawUsersField {
		if len(explicitUsers) > 0 {
			re.userOff = uint32(len(p.pool))
			p.pool = append(p.pool, explicitUsers...)
			re.userLen = uint32(len(explicitUsers))
		}
	} else if mapKey != "" {
		re.keyMayName = true
		re.nullUsername = sawNullUsername
	}
	if len(uuids) > 0 {
		re.uuidOff = uint32(len(p.pool))
		p.pool = append(p.pool, uuids...)
		re.uuidLen = uint32(len(uuids))
	}
	if len(ips) > 0 {
		re.ipOff = uint32(len(p.pool))
		p.pool = append(p.pool, ips...)
		re.ipLen = uint32(len(ips))
	}
	return re
}

func appendStringList(dst []string, node *yaml.Node) []string {
	switch node.Kind {
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if item.Kind == yaml.ScalarNode && item.Tag != "!!null" {
				v := strings.TrimSpace(item.Value)
				if v != "" && v != "[]" {
					dst = append(dst, v)
				}
			}
		}
		return dst
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return dst
		}
		v := strings.TrimSpace(node.Value)
		if v == "" || v == "[]" {
			return dst
		}
		return append(dst, v)
	default:
		return dst
	}
}

func parseTFMExpiry(raw string) (time.Time, bool) {
	// Fast path for yyyy-MM-dd (the standard TFM format).
	if len(raw) == 10 && raw[4] == '-' && raw[7] == '-' {
		if t, err := time.Parse("2006-01-02", raw); err == nil {
			return t, true
		}
		return time.Time{}, false
	}
	layouts := [...]string{
		"2006-01-02",
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// uniqueList collects values without repeats, comparing case-insensitively when fold is set.
// Most bans list a few values, so it scans them, and builds a map only once a list gets long.
type uniqueList struct {
	fold  bool
	items []string
	index map[string]struct{}
}

func (l *uniqueList) reset() {
	l.items = l.items[:0]
	if l.index != nil {
		clear(l.index)
		l.index = nil
	}
}

func (l *uniqueList) add(v string) {
	if l.index != nil {
		key := l.key(v)
		if _, dup := l.index[key]; dup {
			return
		}
		l.index[key] = struct{}{}
	} else {
		for _, x := range l.items {
			if x == v || (l.fold && strings.EqualFold(x, v)) {
				return
			}
		}
	}
	l.items = append(l.items, v)
	if l.index == nil && len(l.items) == 32 {
		l.index = make(map[string]struct{}, 64)
		for _, x := range l.items {
			l.index[l.key(x)] = struct{}{}
		}
	}
}

func (l *uniqueList) key(v string) string {
	if l.fold {
		return strings.ToLower(v)
	}
	return v
}
