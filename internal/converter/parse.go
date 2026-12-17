package converter

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v4"
)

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

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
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
