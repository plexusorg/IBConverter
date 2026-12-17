package converter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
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

	isJSON := (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed)
	p, err := parse(cleaned, isJSON)
	if err != nil {
		return nil, err
	}
	res.Format = p.det.detect()
	res.Warnings = p.warnings

	// Each ban is checked on its own, so ranges of them are prepared at the same time. Labels
	// have to be unique across the file, so they are given out afterwards, in order.
	now := time.Now()
	ss := spans(len(p.entries), 4096)
	ready := make([]preparedSpan, len(ss))
	eachSpan(ss, func(i int, s span) {
		ready[i] = prepare(p.entries[s.from:s.to], p.det, opts, now)
	})
	p.entries = nil

	total := 0
	for _, r := range ready {
		total += len(r.items)
	}
	usedLabels := make(map[string]struct{}, total)
	res.Entries = make([]Entry, 0, total)
	for i := range ready {
		r := &ready[i]
		res.Stats.SkippedExpired += r.skippedExpired
		for _, it := range r.items {
			res.Warnings = append(res.Warnings, r.warnings[it.warnFrom:it.warnTo]...)
			if it.skip {
				continue
			}
			entry := it.entry
			if opts.NumericLabels {
				entry.Label = strconv.Itoa(len(res.Entries))
				usedLabels[entry.Label] = struct{}{}
			} else {
				entry.Label = SanitizeLabel(it.candidate, usedLabels)
				if it.candidate != "" && entry.Label != it.candidate && !strings.EqualFold(entry.Label, it.candidate) {
					res.Warnings = append(res.Warnings, Warning{
						Entry:   it.name,
						Message: fmt.Sprintf("renamed label %q to %q so Plex accepts it", it.candidate, entry.Label),
					})
				}
			}
			res.Entries = append(res.Entries, entry)
			res.Stats.Entries++
			res.Stats.Usernames += len(entry.Usernames)
			res.Stats.UUIDs += len(entry.UUIDs)
			res.Stats.IPs += len(entry.IPs)
		}
		*r = preparedSpan{}
	}

	res.YAML = Render(res.Entries, opts)
	return res, nil
}

// prepared is a ban that has been checked and cleaned up, but has no label yet. Its warnings
// are warnings[warnFrom:warnTo] of its preparedSpan.
type prepared struct {
	entry            Entry
	name             string // what warnings call the ban
	candidate        string // the label it asks for
	warnFrom, warnTo int
	skip             bool
}

type preparedSpan struct {
	items          []prepared
	warnings       []Warning
	skippedExpired int
}

func prepare(raw []rawEntry, det formatDetector, opts Options, now time.Time) preparedSpan {
	ps := preparedSpan{items: make([]prepared, 0, len(raw))}
	for i := range raw {
		re := raw[i]
		raw[i] = rawEntry{} // lets the memory go as the conversion moves through the file
		re.applyKey(det)
		it := prepared{name: re.displayName(), warnFrom: len(ps.warnings)}

		// AtlasMediaGroup bans can have an expiry date.
		if re.hasExpiry {
			date := re.expiry.Format("2006-01-02")
			switch {
			case re.expiry.Before(now) && !opts.IncludeExpired:
				ps.skippedExpired++
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{Entry: it.name, Message: "skipped because it expired on " + date})
			case re.expiry.Before(now):
				ps.warnings = append(ps.warnings, Warning{Entry: it.name, Message: "kept even though it expired on " + date})
			default:
				ps.warnings = append(ps.warnings, Warning{Entry: it.name, Message: "was set to expire on " + date + ", but Plex indefinite bans don't expire, so it's now permanent"})
			}
		}

		if !it.skip {
			it.entry = normalizeEntry(re, it.name, opts, &ps.warnings)
			if len(it.entry.Usernames) == 0 && len(it.entry.UUIDs) == 0 && len(it.entry.IPs) == 0 {
				it.skip = true
				ps.warnings = append(ps.warnings, Warning{Entry: it.name, Message: "skipped because it has no username, UUID, or valid IP"})
			} else {
				it.candidate = re.labelCandidate()
			}
		}
		it.warnTo = len(ps.warnings)
		ps.items = append(ps.items, it)
	}
	return ps
}

// parsed holds the bans read from a file, or from one part of it, before conversion.
type parsed struct {
	det      formatDetector
	entries  []rawEntry
	warnings []Warning
}

// parse reads every ban in the file. A large YAML file is cut at its top-level keys and the
// parts are parsed at the same time, each part's YAML tree dropped as soon as its bans are read.
// That is several times faster and keeps memory low. Anything that can't be cut safely, and
// JSON, is parsed in one piece.
func parse(data []byte, isJSON bool) (*parsed, error) {
	if !isJSON {
		if parts := splitTopLevel(data); len(parts) > 1 {
			if p, ok := parseParts(parts); ok {
				return p, nil
			}
		}
	}
	return parseWhole(data, isJSON)
}

func parseWhole(data []byte, isJSON bool) (*parsed, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("couldn't read the file as YAML or JSON: %w", err)
	}
	p := &parsed{det: formatDetector{isJSON: isJSON}}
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

// splitTopLevel cuts a block-style YAML mapping into parts of about partSize bytes, each
// starting at a top-level key. It returns nil for a small file, and for one where a cut
// could change what the YAML means: a top-level list, flow-style braces or brackets, document
// markers, directives, or complex keys.
func splitTopLevel(data []byte) []part {
	const partSize = 256 << 10
	if len(data) < 2*partSize {
		return nil
	}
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

// parseParts parses the parts at the same time. It reports false if any part isn't a plain
// YAML mapping, so the caller can parse the file in one piece instead.
func parseParts(parts []part) (*parsed, bool) {
	results := make([]*parsed, len(parts))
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
				var doc yaml.Node
				if err := yaml.Unmarshal(parts[i].data, &doc); err != nil {
					failed.Store(true)
					return
				}
				p := &parsed{}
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
		return nil, false
	}

	total := 0
	for _, r := range results {
		total += len(r.entries)
	}
	all := &parsed{entries: make([]rawEntry, 0, total)}
	for i, r := range results {
		all.det.merge(r.det)
		all.entries = append(all.entries, r.entries...)
		all.warnings = append(all.warnings, r.warnings...)
		results[i] = nil
	}
	return all, true
}

// mapping reads a mapping of bans, keyed by player, IP, or label. lineOffset is added to the
// line numbers in warnings, for a part that doesn't start at the top of the file.
func (p *parsed) mapping(root *yaml.Node, lineOffset int) {
	if cap(p.entries) == 0 {
		p.entries = make([]rawEntry, 0, len(root.Content)/2)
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

// sequence reads a list of ban objects instead of a map, e.g. a tfreedomorg database export.
func (p *parsed) sequence(root *yaml.Node) {
	if p.det.isJSON {
		p.det.sawJSONObject = true
	}
	p.entries = make([]rawEntry, 0, len(root.Content))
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

type rawEntry struct {
	mapKey    string
	usernames []string
	uuids     []string
	ips       []string
	reason    string
	message   string
	expiry    time.Time
	hasExpiry bool

	// keyMayName is set for a ban object with no username inside it, where the key may say
	// who is banned. applyKey decides once the whole file has been read.
	keyMayName   bool
	nullUsername bool
}

// applyKey uses the key of a ban object with no username inside it. TotalFreedomMC and
// AtlasMediaGroup always key bans by username. In tfreedomorg's JSON the key can also be an
// IP or UUID, and then the username is missing or null. In a Plex file the key is only a label.
func (r *rawEntry) applyKey(det formatDetector) {
	if !r.keyMayName || det.sawPlexFields {
		return
	}
	_, _, keyIsIP := ValidateAndNormalizeIP(r.mapKey)
	_, keyIsUUID := NormalizeUUID(r.mapKey)
	switch {
	case det.isJSON && keyIsIP:
		r.ips = append([]string{r.mapKey}, r.ips...)
	case det.isJSON && keyIsUUID:
		r.uuids = append([]string{r.mapKey}, r.uuids...)
	case !r.nullUsername:
		r.usernames = []string{r.mapKey}
	}
}

func (r rawEntry) displayName() string {
	if r.mapKey != "" {
		return r.mapKey
	}
	if len(r.usernames) > 0 {
		return r.usernames[0]
	}
	if len(r.uuids) > 0 {
		return r.uuids[0]
	}
	if len(r.ips) > 0 {
		return r.ips[0]
	}
	return "(unnamed)"
}

func (r rawEntry) labelCandidate() string {
	if len(r.usernames) == 1 && strings.EqualFold(r.mapKey, r.usernames[0]) {
		return r.usernames[0]
	}
	if r.mapKey != "" {
		return r.mapKey
	}
	if len(r.usernames) > 0 {
		return r.usernames[0]
	}
	if len(r.uuids) > 0 {
		return r.uuids[0]
	}
	return "ban"
}

type formatDetector struct {
	isJSON        bool
	sawListEntry  bool
	sawMapEntry   bool
	sawExpiry     bool
	sawJSONObject bool
	sawPlexFields bool
}

// merge adds what another part of the same file showed.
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

func (p *parsed) mappingValue(key string, val *yaml.Node) (rawEntry, bool) {
	switch val.Kind {
	case yaml.SequenceNode:
		p.det.sawListEntry = true
		re := rawEntry{
			mapKey: key,
			ips:    extractStringList(val),
		}
		if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
			re.ips = append([]string{key}, re.ips...)
		} else {
			re.usernames = []string{key}
		}
		return re, true

	case yaml.ScalarNode:
		p.det.sawListEntry = true
		re := rawEntry{
			mapKey: key,
		}
		if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
			re.ips = []string{key}
		} else {
			re.usernames = []string{key}
		}
		if val.Tag != "!!null" {
			v := strings.TrimSpace(val.Value)
			if v != "" && v != "[]" {
				re.ips = append(re.ips, v)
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
		return rawEntry{}, false
	}
}

func (p *parsed) object(mapKey string, obj *yaml.Node) rawEntry {
	re := rawEntry{
		mapKey: mapKey,
	}

	var explicitUsers []string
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
			explicitUsers = append(explicitUsers, extractStringList(fv)...)
		case "uuid":
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				if u := strings.TrimSpace(fv.Value); u != "" {
					re.uuids = append(re.uuids, u)
				}
			} else if fv.Kind == yaml.SequenceNode {
				re.uuids = append(re.uuids, extractStringList(fv)...)
			}
		case "uuids":
			p.det.sawPlexFields = true
			re.uuids = append(re.uuids, extractStringList(fv)...)
		case "ips", "ip":
			re.ips = append(re.ips, extractStringList(fv)...)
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
						re.expiry = parsed
						re.hasExpiry = true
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
		// Prefer the username inside the object over the key. tfreedomorg's permbans.json
		// keys bans by the lowercased name but keeps the original casing inside.
		re.usernames = explicitUsers
	} else if mapKey != "" {
		re.keyMayName = true
		re.nullUsername = sawNullUsername
	}
	return re
}

func extractStringList(node *yaml.Node) []string {
	switch node.Kind {
	case yaml.SequenceNode:
		out := make([]string, 0, len(node.Content))
		for _, item := range node.Content {
			if item.Kind == yaml.ScalarNode && item.Tag != "!!null" {
				v := strings.TrimSpace(item.Value)
				if v != "" && v != "[]" {
					out = append(out, v)
				}
			}
		}
		return out
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return nil
		}
		v := strings.TrimSpace(node.Value)
		if v == "" || v == "[]" {
			return nil
		}
		return []string{v}
	default:
		return nil
	}
}

func parseTFMExpiry(raw string) (time.Time, bool) {
	layouts := []string{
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

func normalizeEntry(re rawEntry, name string, opts Options, warnings *[]Warning) Entry {
	entry := Entry{
		Reason:  re.reason,
		Message: re.message,
	}

	users := uniqueList{fold: true}
	for _, u := range re.usernames {
		if u = strings.TrimSpace(u); u != "" {
			users.add(u)
		}
	}
	entry.Usernames = users.items

	uuids := uniqueList{}
	for _, rawUUID := range re.uuids {
		u, ok := NormalizeUUID(rawUUID)
		if !ok {
			*warnings = append(*warnings, Warning{
				Entry:   name,
				Message: fmt.Sprintf("skipped invalid UUID %q", rawUUID),
			})
			continue
		}
		uuids.add(u)
	}
	entry.UUIDs = uuids.items

	ips := uniqueList{}
	for _, rawIP := range re.ips {
		trimmedIP := strings.TrimSpace(rawIP)
		if trimmedIP == "" {
			continue
		}
		ip, wasNormalized, ok := ValidateAndNormalizeIP(trimmedIP)
		if !ok {
			if opts.KeepInvalidIPs {
				*warnings = append(*warnings, Warning{
					Entry:   name,
					Message: fmt.Sprintf("kept invalid IP %q (Plex will skip it and log a warning)", trimmedIP),
				})
				ips.add(trimmedIP)
			} else {
				*warnings = append(*warnings, Warning{
					Entry:   name,
					Message: fmt.Sprintf("skipped IP %q because Plex can't read it", trimmedIP),
				})
			}
			continue
		}
		if wasNormalized {
			*warnings = append(*warnings, Warning{
				Entry:   name,
				Message: fmt.Sprintf("changed IP %q to %q so Plex accepts it", trimmedIP, ip),
			})
		}
		ips.add(ip)
	}
	entry.IPs = ips.items

	return entry
}

// uniqueList collects values without repeats, comparing case-insensitively when fold is set.
// Most bans list a few values, so it scans them, and builds a map only once a list gets long.
type uniqueList struct {
	fold  bool
	items []string
	index map[string]struct{}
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
			if x == v || l.fold && strings.EqualFold(x, v) {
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
