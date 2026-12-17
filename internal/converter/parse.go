package converter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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

	var doc yaml.Node
	if err := yaml.Unmarshal(cleaned, &doc); err != nil {
		return nil, fmt.Errorf("couldn't read the file as YAML or JSON: %w", err)
	}

	if doc.Kind == 0 || len(doc.Content) == 0 {
		res.YAML = Render(nil, opts)
		return res, nil
	}

	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		res.YAML = Render(nil, opts)
		return res, nil
	}

	var (
		rawEntries []rawEntry
		det        formatDetector
	)
	det.isJSON = isJSON

	switch root.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(root.Content); i += 2 {
			keyNode := root.Content[i]
			valNode := root.Content[i+1]
			key := strings.TrimSpace(keyNode.Value)
			if key == "" {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   fmt.Sprintf("line %d", keyNode.Line),
					Message: "skipped entry with empty key",
				})
				continue
			}
			re, ok := parseMappingValue(key, valNode, &det, res)
			if ok {
				rawEntries = append(rawEntries, re)
			}
		}
	case yaml.SequenceNode:
		// A list of ban objects instead of a map, e.g. a tfreedomorg database export.
		if isJSON {
			det.sawJSONObject = true
		}
		for idx, item := range root.Content {
			if item.Kind != yaml.MappingNode {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   fmt.Sprintf("#%d", idx+1),
					Message: "skipped an item in the list that isn't a ban",
				})
				continue
			}
			re, ok := parseObjectNode("", item, &det, res)
			if ok {
				rawEntries = append(rawEntries, re)
			}
		}
	default:
		return nil, errors.New("this doesn't look like a ban file; expected a list of bans keyed by name, or a JSON array of bans")
	}

	res.Format = det.detect()

	usedLabels := make(map[string]struct{}, len(rawEntries))
	for _, re := range rawEntries {
		// AtlasMediaGroup bans can have an expiry date.
		if re.hasExpiry {
			expired := re.expiry.Before(time.Now())
			if expired && !opts.IncludeExpired {
				res.Stats.SkippedExpired++
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("skipped because it expired on %s", re.expiry.Format("2006-01-02")),
				})
				continue
			}
			if expired {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("kept even though it expired on %s", re.expiry.Format("2006-01-02")),
				})
			} else {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("was set to expire on %s, but Plex indefinite bans don't expire, so it's now permanent", re.expiry.Format("2006-01-02")),
				})
			}
		}

		entry := normalizeEntry(re, opts, res)
		if len(entry.Usernames) == 0 && len(entry.UUIDs) == 0 && len(entry.IPs) == 0 {
			res.Warnings = append(res.Warnings, Warning{
				Entry:   re.displayName(),
				Message: "skipped because it has no username, UUID, or valid IP",
			})
			continue
		}

		if opts.NumericLabels {
			entry.Label = strconv.Itoa(len(res.Entries))
			usedLabels[entry.Label] = struct{}{}
		} else {
			candidate := re.labelCandidate()
			entry.Label = SanitizeLabel(candidate, usedLabels)
			if candidate != "" && entry.Label != candidate && !strings.EqualFold(entry.Label, candidate) {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("renamed label %q to %q so Plex accepts it", candidate, entry.Label),
				})
			}
		}

		res.Entries = append(res.Entries, entry)
		res.Stats.Entries++
		res.Stats.Usernames += len(entry.Usernames)
		res.Stats.UUIDs += len(entry.UUIDs)
		res.Stats.IPs += len(entry.IPs)
	}

	res.YAML = Render(res.Entries, opts)

	if err := VerifyPlexYAML(res.YAML); err != nil {
		return nil, fmt.Errorf("internal error: generated YAML failed Plex validation: %w", err)
	}

	return res, nil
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

func parseMappingValue(key string, val *yaml.Node, det *formatDetector, res *Result) (rawEntry, bool) {
	switch val.Kind {
	case yaml.SequenceNode:
		det.sawListEntry = true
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
		det.sawListEntry = true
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
		det.sawMapEntry = true
		if det.isJSON {
			det.sawJSONObject = true
		}
		return parseObjectNode(key, val, det, res)

	default:
		res.Warnings = append(res.Warnings, Warning{
			Entry:   key,
			Message: "skipped entry with unsupported YAML structure",
		})
		return rawEntry{}, false
	}
}

func parseObjectNode(mapKey string, obj *yaml.Node, det *formatDetector, res *Result) (rawEntry, bool) {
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
			det.sawPlexFields = true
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
			det.sawPlexFields = true
			re.uuids = append(re.uuids, extractStringList(fv)...)
		case "ips", "ip":
			re.ips = append(re.ips, extractStringList(fv)...)
		case "reason":
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				re.reason = strings.TrimSpace(fv.Value)
			}
		case "message":
			det.sawPlexFields = true
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				re.message = fv.Value
			}
		case "expiry", "expires":
			det.sawExpiry = true
			if fv.Kind == yaml.ScalarNode && fv.Tag != "!!null" {
				rawDate := strings.TrimSpace(fv.Value)
				if rawDate != "" {
					parsed, ok := parseTFMExpiry(rawDate)
					if ok {
						re.expiry = parsed
						re.hasExpiry = true
					} else {
						res.Warnings = append(res.Warnings, Warning{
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
	} else if mapKey != "" && !det.sawPlexFields && !sawNullUsername {
		// No username field, so the key is the player. TotalFreedomMC and AtlasMediaGroup
		// always key bans by username, but in tfreedomorg's JSON the key can also be an IP or UUID.
		if det.isJSON {
			if _, _, isIP := ValidateAndNormalizeIP(mapKey); isIP {
				re.ips = append([]string{mapKey}, re.ips...)
			} else if _, isUUID := NormalizeUUID(mapKey); isUUID {
				re.uuids = append([]string{mapKey}, re.uuids...)
			} else {
				re.usernames = []string{mapKey}
			}
		} else {
			re.usernames = []string{mapKey}
		}
	}

	return re, true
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

func normalizeEntry(re rawEntry, opts Options, res *Result) Entry {
	entry := Entry{
		Reason:  re.reason,
		Message: re.message,
	}

	seenUsers := make(map[string]struct{})
	for _, u := range re.usernames {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		key := strings.ToLower(u)
		if _, dup := seenUsers[key]; dup {
			continue
		}
		seenUsers[key] = struct{}{}
		entry.Usernames = append(entry.Usernames, u)
	}

	seenUUIDs := make(map[string]struct{})
	for _, rawUUID := range re.uuids {
		u, ok := NormalizeUUID(rawUUID)
		if !ok {
			res.Warnings = append(res.Warnings, Warning{
				Entry:   re.displayName(),
				Message: fmt.Sprintf("skipped invalid UUID %q", rawUUID),
			})
			continue
		}
		if _, dup := seenUUIDs[u]; dup {
			continue
		}
		seenUUIDs[u] = struct{}{}
		entry.UUIDs = append(entry.UUIDs, u)
	}

	seenIPs := make(map[string]struct{})
	for _, rawIP := range re.ips {
		trimmedIP := strings.TrimSpace(rawIP)
		if trimmedIP == "" {
			continue
		}
		ip, wasNormalized, ok := ValidateAndNormalizeIP(trimmedIP)
		if !ok {
			if opts.KeepInvalidIPs {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("kept invalid IP %q (Plex will skip it and log a warning)", trimmedIP),
				})
				if _, dup := seenIPs[trimmedIP]; !dup {
					seenIPs[trimmedIP] = struct{}{}
					entry.IPs = append(entry.IPs, trimmedIP)
				}
			} else {
				res.Warnings = append(res.Warnings, Warning{
					Entry:   re.displayName(),
					Message: fmt.Sprintf("skipped IP %q because Plex can't read it", trimmedIP),
				})
			}
			continue
		}
		if wasNormalized {
			res.Warnings = append(res.Warnings, Warning{
				Entry:   re.displayName(),
				Message: fmt.Sprintf("changed IP %q to %q so Plex accepts it", trimmedIP, ip),
			})
		}
		if _, dup := seenIPs[ip]; dup {
			continue
		}
		seenIPs[ip] = struct{}{}
		entry.IPs = append(entry.IPs, ip)
	}

	return entry
}
