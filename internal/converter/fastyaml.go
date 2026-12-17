package converter

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unsafe"
)

// bytesToString returns a read-only string view of b with zero allocation.
// The caller must guarantee b is not mutated while the string is in use and that the
// string does not escape Convert's lifetime without being copied.
func bytesToString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// parsedChunk holds raw parsed entries for one part of a file in a flat pool to avoid
// per-entry slice allocations.
type parsedChunk struct {
	det      formatDetector
	entries  []slabEntry
	pool     []string
	expiries []time.Time
	warnings []Warning
}

// slabEntry is a compact rawEntry whose string slices live inside parsedChunk.pool.
type slabEntry struct {
	mapKey       string
	reason       string
	message      string
	userOff      uint32
	userLen      uint32
	uuidOff      uint32
	uuidLen      uint32
	ipOff        uint32
	ipLen        uint32
	expiryIdx    int32 // 1-based index into parsedChunk.expiries; 0 means no expiry
	keyMayName   bool
	nullUsername bool
}

func (p *parsedChunk) addExpiry(t time.Time) int32 {
	p.expiries = append(p.expiries, t)
	return int32(len(p.expiries))
}

func (p *parsedChunk) reset() {
	p.det = formatDetector{}
	clear(p.entries)
	p.entries = p.entries[:0]
	clear(p.pool)
	p.pool = p.pool[:0]
	p.expiries = p.expiries[:0]
	clear(p.warnings)
	p.warnings = p.warnings[:0]
}

// fastParseYAMLPart reads a block-style YAML mapping straight into bans, without building a
// yaml.Node tree. It returns false for anything it can't read exactly the way yaml.Unmarshal
// would, so the caller can use yaml.Unmarshal instead.
func fastParseYAMLPart(data []byte, lineOffset int) (*parsedChunk, bool) {
	return fastParseYAMLPartInto(nil, data, lineOffset)
}

func fastParseYAMLPartInto(dst *parsedChunk, data []byte, lineOffset int) (*parsedChunk, bool) {
	// Guess the number of bans (about 44 bytes each in a dense file) so the slices grow once.
	estEntries := max(16, len(data)/44)
	p := dst
	if p == nil {
		p = &parsedChunk{
			entries: make([]slabEntry, 0, estEntries),
			pool:    make([]string, 0, estEntries*3),
		}
	} else {
		p.reset()
		if cap(p.entries) < estEntries {
			p.entries = make([]slabEntry, 0, estEntries)
		}
		if cap(p.pool) < estEntries*3 {
			p.pool = make([]string, 0, estEntries*3)
		}
	}

	var sc yamlLineScanner
	sc.init(data)

	// Scratch slices for a ban's fields, reused from one ban to the next.
	var tmpUsers, tmpUUIDs, tmpIPs []string

	for sc.hasLine() {
		indent, content, ok := sc.peekContent()
		if !ok {
			return nil, false // tab indentation
		}
		if content == nil {
			break // EOF
		}
		if indent != 0 {
			return nil, false // unexpected top-level indentation
		}
		if content[0] == '-' || content[0] == '.' || content[0] == '%' || content[0] == '?' ||
			content[0] == '{' || content[0] == '}' || content[0] == '[' || content[0] == ']' {
			return nil, false
		}

		key, rest, ok := parseYAMLMappingLine(content)
		if !ok {
			return nil, false
		}
		key = fastTrimSpace(key)
		if key == "" {
			return nil, false // let yaml.Unmarshal handle empty keys with exact line numbers
		}
		sc.advance()

		val, isNull, isEmptySeq, hasVal, ok := parseYAMLInlineValue(rest)
		if !ok {
			return nil, false
		}

		if hasVal {
			// Inline value must not be followed by indented continuation lines.
			nextIndent, nextContent, ok := sc.peekContent()
			if !ok {
				return nil, false
			}
			if nextContent != nil && nextIndent > 0 {
				return nil, false
			}

			p.det.sawListEntry = true
			re := slabEntry{mapKey: key}
			if looksLikeIPCandidate(key) {
				if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
					re.ipOff = uint32(len(p.pool))
					p.pool = append(p.pool, key)
					re.ipLen = 1
				} else {
					re.userOff = uint32(len(p.pool))
					p.pool = append(p.pool, key)
					re.userLen = 1
				}
			} else {
				re.userOff = uint32(len(p.pool))
				p.pool = append(p.pool, key)
				re.userLen = 1
			}
			if !isEmptySeq && !isNull {
				v := fastTrimSpace(val)
				if v != "" && v != "[]" {
					if re.ipLen == 0 {
						re.ipOff = uint32(len(p.pool))
					}
					p.pool = append(p.pool, v)
					re.ipLen++
				}
			}
			p.entries = append(p.entries, re)
			continue
		}

		// Empty inline value: inspect the next non-blank/comment line to see if it's a
		// null scalar, a block sequence, or a nested mapping.
		nextIndent, nextContent, ok := sc.peekContent()
		if !ok {
			return nil, false
		}
		if nextContent == nil || nextIndent == 0 {
			// Null scalar (e.g. "NameOnlyBan:")
			p.det.sawListEntry = true
			re := slabEntry{mapKey: key}
			if looksLikeIPCandidate(key) {
				if _, _, isIP := ValidateAndNormalizeIP(key); isIP {
					re.ipOff = uint32(len(p.pool))
					p.pool = append(p.pool, key)
					re.ipLen = 1
				} else {
					re.userOff = uint32(len(p.pool))
					p.pool = append(p.pool, key)
					re.userLen = 1
				}
			} else {
				re.userOff = uint32(len(p.pool))
				p.pool = append(p.pool, key)
				re.userLen = 1
			}
			p.entries = append(p.entries, re)
			continue
		}

		if isYAMLSeqItem(nextContent) {
			// A list under a top-level key, like in permban.yml.
			p.det.sawListEntry = true
			seqIndent := nextIndent
			re := slabEntry{mapKey: key}

			keyIsIP := false
			if looksLikeIPCandidate(key) {
				_, _, keyIsIP = ValidateAndNormalizeIP(key)
			}
			if !keyIsIP {
				re.userOff = uint32(len(p.pool))
				p.pool = append(p.pool, key)
				re.userLen = 1
				re.ipOff = uint32(len(p.pool))
			} else {
				re.ipOff = uint32(len(p.pool))
				p.pool = append(p.pool, key)
				re.ipLen = 1
			}

			for {
				ind, ln, ok := sc.peekContent()
				if !ok {
					return nil, false
				}
				if ln == nil || ind == 0 {
					break
				}
				if ind != seqIndent || !isYAMLSeqItem(ln) {
					return nil, false
				}
				itemRest := ln[1:]
				itemVal, itemNull, itemEmptySeq, _, ok := parseYAMLInlineValue(itemRest)
				if !ok || itemEmptySeq {
					return nil, false
				}
				sc.advance()
				// Ensure no nested lines belong to this sequence item.
				afterInd, afterLn, ok := sc.peekContent()
				if !ok {
					return nil, false
				}
				if afterLn != nil && afterInd > seqIndent {
					return nil, false
				}
				if !itemNull {
					v := fastTrimSpace(itemVal)
					if v != "" && v != "[]" {
						p.pool = append(p.pool, v)
						re.ipLen++
					}
				}
			}
			p.entries = append(p.entries, re)
			continue
		}

		// A mapping under a top-level key, like in indefinitebans.yml or indefbans.yml.
		p.det.sawMapEntry = true
		mapIndent := nextIndent
		re := slabEntry{mapKey: key}
		tmpUsers = tmpUsers[:0]
		tmpUUIDs = tmpUUIDs[:0]
		tmpIPs = tmpIPs[:0]
		sawUsersField := false
		sawNullUsername := false

		for {
			ind, ln, ok := sc.peekContent()
			if !ok {
				return nil, false
			}
			if ln == nil || ind == 0 {
				break
			}
			if ind != mapIndent || isYAMLSeqItem(ln) {
				return nil, false
			}

			fKey, fRest, ok := parseYAMLMappingLine(ln)
			if !ok {
				return nil, false
			}
			fKey = fastTrimSpace(fKey)
			sc.advance()

			fVal, fNull, fEmptySeq, fHasVal, ok := parseYAMLInlineValue(fRest)
			if !ok {
				return nil, false
			}

			// Check if this field has indented child lines (or a sequence at mapIndent).
			cInd, cLn, ok := sc.peekContent()
			if !ok {
				return nil, false
			}
			hasChildSeq := false
			if fHasVal {
				if cLn != nil && cInd > mapIndent {
					return nil, false
				}
			} else if cLn != nil && ((cInd > mapIndent) || (cInd == mapIndent && isYAMLSeqItem(cLn))) {
				if !isYAMLSeqItem(cLn) {
					return nil, false // nested mapping under field -> fall back
				}
				hasChildSeq = true
			}

			fieldKind := classifyField(fKey)
			switch fieldKind {
			case fieldUsername:
				if hasChildSeq {
					if !skipYAMLSeq(&sc, cInd) {
						return nil, false
					}
				} else if fEmptySeq {
					// SequenceNode ignored for username field, same as parse.go
				} else if !fHasVal || fNull {
					sawNullUsername = true
				} else if u := fastTrimSpace(fVal); u != "" {
					tmpUsers = append(tmpUsers, u)
					sawUsersField = true
				}

			case fieldUsers:
				p.det.sawPlexFields = true
				sawUsersField = true
				if hasChildSeq {
					var ok bool
					tmpUsers, ok = readYAMLSeq(&sc, cInd, tmpUsers)
					if !ok {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					if v := fastTrimSpace(fVal); v != "" && v != "[]" {
						tmpUsers = append(tmpUsers, v)
					}
				}

			case fieldUUID:
				if hasChildSeq {
					var ok bool
					tmpUUIDs, ok = readYAMLSeq(&sc, cInd, tmpUUIDs)
					if !ok {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					if u := fastTrimSpace(fVal); u != "" {
						tmpUUIDs = append(tmpUUIDs, u)
					}
				}

			case fieldUUIDs:
				p.det.sawPlexFields = true
				if hasChildSeq {
					var ok bool
					tmpUUIDs, ok = readYAMLSeq(&sc, cInd, tmpUUIDs)
					if !ok {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					if v := fastTrimSpace(fVal); v != "" && v != "[]" {
						tmpUUIDs = append(tmpUUIDs, v)
					}
				}

			case fieldIPs:
				if hasChildSeq {
					var ok bool
					tmpIPs, ok = readYAMLSeq(&sc, cInd, tmpIPs)
					if !ok {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					if v := fastTrimSpace(fVal); v != "" && v != "[]" {
						tmpIPs = append(tmpIPs, v)
					}
				}

			case fieldReason:
				if hasChildSeq {
					if !skipYAMLSeq(&sc, cInd) {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					re.reason = fastTrimSpace(fVal)
				}

			case fieldMessage:
				p.det.sawPlexFields = true
				if hasChildSeq {
					if !skipYAMLSeq(&sc, cInd) {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					re.message = fVal
				}

			case fieldExpiry:
				p.det.sawExpiry = true
				if hasChildSeq {
					if !skipYAMLSeq(&sc, cInd) {
						return nil, false
					}
				} else if !fEmptySeq && fHasVal && !fNull {
					rawDate := fastTrimSpace(fVal)
					if rawDate != "" {
						t, ok := parseTFMExpiry(rawDate)
						if ok {
							re.expiryIdx = p.addExpiry(t)
						} else {
							p.warnings = append(p.warnings, Warning{
								Entry:   strings.Clone(key),
								Message: fmt.Sprintf("couldn't read expiry date %q (expected yyyy-MM-dd), so it's now permanent", rawDate),
							})
						}
					}
				}

			default:
				if hasChildSeq {
					if !skipYAMLSeq(&sc, cInd) {
						return nil, false
					}
				}
			}
		}

		if sawUsersField {
			if len(tmpUsers) > 0 {
				re.userOff = uint32(len(p.pool))
				p.pool = append(p.pool, tmpUsers...)
				re.userLen = uint32(len(tmpUsers))
			}
		} else if key != "" {
			re.keyMayName = true
			re.nullUsername = sawNullUsername
		}
		if len(tmpUUIDs) > 0 {
			re.uuidOff = uint32(len(p.pool))
			p.pool = append(p.pool, tmpUUIDs...)
			re.uuidLen = uint32(len(tmpUUIDs))
		}
		if len(tmpIPs) > 0 {
			re.ipOff = uint32(len(p.pool))
			p.pool = append(p.pool, tmpIPs...)
			re.ipLen = uint32(len(tmpIPs))
		}
		p.entries = append(p.entries, re)
	}

	_ = lineOffset
	return p, true
}

type fieldID uint8

const (
	fieldOther fieldID = iota
	fieldUsername
	fieldUsers
	fieldUUID
	fieldUUIDs
	fieldIPs
	fieldReason
	fieldMessage
	fieldExpiry
)

func classifyField(s string) fieldID {
	n := len(s)
	if n < 2 || n > 9 {
		return fieldOther
	}
	var low [9]byte
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		low[i] = c
	}
	switch string(low[:n]) {
	case "username", "user", "name":
		return fieldUsername
	case "users", "usernames":
		return fieldUsers
	case "uuid":
		return fieldUUID
	case "uuids":
		return fieldUUIDs
	case "ips", "ip":
		return fieldIPs
	case "reason":
		return fieldReason
	case "message":
		return fieldMessage
	case "expiry", "expires":
		return fieldExpiry
	default:
		return fieldOther
	}
}

func readYAMLSeq(sc *yamlLineScanner, seqIndent int, dst []string) ([]string, bool) {
	for {
		ind, ln, ok := sc.peekContent()
		if !ok {
			return nil, false
		}
		if ln == nil || ind < seqIndent {
			return dst, true
		}
		if ind > seqIndent {
			return nil, false
		}
		if !isYAMLSeqItem(ln) {
			return dst, true
		}
		val, isNull, isEmptySeq, _, ok := parseYAMLInlineValue(ln[1:])
		if !ok || isEmptySeq {
			return nil, false
		}
		sc.advance()
		afterInd, afterLn, ok := sc.peekContent()
		if !ok {
			return nil, false
		}
		if afterLn != nil && afterInd > seqIndent {
			return nil, false
		}
		if !isNull {
			v := fastTrimSpace(val)
			if v != "" && v != "[]" {
				dst = append(dst, v)
			}
		}
	}
}

func skipYAMLSeq(sc *yamlLineScanner, seqIndent int) bool {
	for {
		ind, ln, ok := sc.peekContent()
		if !ok {
			return false
		}
		if ln == nil || ind < seqIndent {
			return true
		}
		if ind > seqIndent {
			return false
		}
		if !isYAMLSeqItem(ln) {
			return true
		}
		_, _, isEmptySeq, _, ok := parseYAMLInlineValue(ln[1:])
		if !ok || isEmptySeq {
			return false
		}
		sc.advance()
		afterInd, afterLn, ok := sc.peekContent()
		if !ok {
			return false
		}
		if afterLn != nil && afterInd > seqIndent {
			return false
		}
	}
}

func isYAMLSeqItem(content []byte) bool {
	return len(content) > 0 && content[0] == '-' && (len(content) == 1 || content[1] == ' ' || content[1] == '\t')
}

type yamlLineScanner struct {
	data    []byte
	pos     int
	peeked  bool
	indent  int
	content []byte
	nextPos int
	badTab  bool
}

func (s *yamlLineScanner) init(data []byte) {
	s.data = data
}

func (s *yamlLineScanner) hasLine() bool {
	return s.peeked || s.pos < len(s.data)
}

func (s *yamlLineScanner) peekContent() (indent int, content []byte, ok bool) {
	if s.peeked {
		return s.indent, s.content, !s.badTab
	}
	pos := s.pos
	data := s.data
	for pos < len(data) {
		end := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		if end < 0 {
			line = data[pos:]
			pos = len(data)
		} else {
			line = data[pos : pos+end]
			pos += end + 1
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		ind := 0
		for ind < len(line) && line[ind] == ' ' {
			ind++
		}
		if ind == len(line) {
			continue // blank line
		}
		if line[ind] == '#' {
			continue // comment line
		}
		if line[ind] == '\t' {
			// Tab in whitespace-only line is allowed in YAML; tab before content is an error.
			j := ind
			for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			if j == len(line) || line[j] == '#' {
				continue
			}
			s.peeked = true
			s.badTab = true
			return 0, nil, false
		}
		s.peeked = true
		s.indent = ind
		s.content = line[ind:]
		s.nextPos = pos
		return ind, s.content, true
	}
	s.peeked = true
	s.indent = 0
	s.content = nil
	s.nextPos = len(data)
	return 0, nil, true
}

func (s *yamlLineScanner) advance() {
	s.pos = s.nextPos
	s.peeked = false
}

func parseYAMLMappingLine(content []byte) (key string, rest []byte, ok bool) {
	if len(content) == 0 {
		return "", nil, false
	}
	switch content[0] {
	case '"':
		k, after, ok := parseYAMLDoubleQuoted(content)
		if !ok {
			return "", nil, false
		}
		after = trimLeftSpaceTab(after)
		if len(after) == 0 || after[0] != ':' {
			return "", nil, false
		}
		if len(after) > 1 && after[1] != ' ' && after[1] != '\t' {
			return "", nil, false
		}
		return k, after[1:], true

	case '\'':
		k, after, ok := parseYAMLSingleQuoted(content)
		if !ok {
			return "", nil, false
		}
		after = trimLeftSpaceTab(after)
		if len(after) == 0 || after[0] != ':' {
			return "", nil, false
		}
		if len(after) > 1 && after[1] != ' ' && after[1] != '\t' {
			return "", nil, false
		}
		return k, after[1:], true

	case '-', '?', ':', ',', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '%', '@', '`':
		return "", nil, false
	}

	// Plain unquoted key: find ':' followed by EOL or space/tab.
	colon := -1
	for i := 0; i < len(content); i++ {
		c := content[i]
		if c == ':' && (i+1 == len(content) || content[i+1] == ' ' || content[i+1] == '\t') {
			colon = i
			break
		}
		if c == '"' || c == '\'' || c == '[' || c == ']' || c == '{' || c == '}' || c == '&' || c == '*' || c == '!' {
			return "", nil, false
		}
		if c == '#' && i > 0 && (content[i-1] == ' ' || content[i-1] == '\t') {
			return "", nil, false
		}
	}
	if colon <= 0 {
		return "", nil, false
	}
	kb := trimRightSpaceTab(content[:colon])
	return bytesToString(kb), content[colon+1:], true
}

func parseYAMLInlineValue(rest []byte) (val string, isNull, isEmptySeq, hasVal, ok bool) {
	rest = trimLeftSpaceTab(rest)
	if len(rest) == 0 || rest[0] == '#' {
		return "", true, false, false, true
	}

	switch rest[0] {
	case '[':
		if len(rest) >= 2 && rest[1] == ']' {
			tail := trimLeftSpaceTab(rest[2:])
			if len(tail) == 0 || tail[0] == '#' {
				return "", false, true, true, true
			}
		}
		return "", false, false, false, false

	case '"':
		v, tail, ok := parseYAMLDoubleQuoted(rest)
		if !ok {
			return "", false, false, false, false
		}
		tail = trimLeftSpaceTab(tail)
		if len(tail) > 0 && tail[0] != '#' {
			return "", false, false, false, false
		}
		return v, false, false, true, true

	case '\'':
		v, tail, ok := parseYAMLSingleQuoted(rest)
		if !ok {
			return "", false, false, false, false
		}
		tail = trimLeftSpaceTab(tail)
		if len(tail) > 0 && tail[0] != '#' {
			return "", false, false, false, false
		}
		return v, false, false, true, true

	case '&', '*', '!', '|', '>', '{', '}', ']', '?', '%', '@', '`', ',':
		return "", false, false, false, false

	case '-', ':':
		if len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t' {
			return "", false, false, false, false
		}
	}

	// Plain scalar: strip inline comment (# preceded by space/tab).
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '#' && i > 0 && (rest[i-1] == ' ' || rest[i-1] == '\t') {
			end = i
			break
		}
		if c == ':' && (i+1 == len(rest) || rest[i+1] == ' ' || rest[i+1] == '\t') {
			return "", false, false, false, false
		}
	}
	pb := trimRightSpaceTab(rest[:end])
	if len(pb) == 0 {
		return "", true, false, false, true
	}
	if len(pb) > 0 && pb[len(pb)-1] == ':' {
		return "", false, false, false, false
	}
	s := bytesToString(pb)
	if isYAMLNullPlain(s) {
		return "", true, false, true, true
	}
	return s, false, false, true, true
}

func isYAMLNullPlain(s string) bool {
	return s == "~" || s == "null" || s == "Null" || s == "NULL"
}

func parseYAMLDoubleQuoted(b []byte) (string, []byte, bool) {
	// Fast path: no backslash escapes.
	for i := 1; i < len(b); i++ {
		c := b[i]
		if c == '"' {
			return bytesToString(b[1:i]), b[i+1:], true
		}
		if c == '\\' {
			return parseYAMLDoubleQuotedEscaped(b)
		}
	}
	return "", nil, false
}

func parseYAMLDoubleQuotedEscaped(b []byte) (string, []byte, bool) {
	var out strings.Builder
	out.Grow(len(b))
	for i := 1; i < len(b); i++ {
		c := b[i]
		if c == '"' {
			return out.String(), b[i+1:], true
		}
		if c == '\\' {
			i++
			if i >= len(b) {
				return "", nil, false
			}
			switch b[i] {
			case '"':
				out.WriteByte('"')
			case '\\':
				out.WriteByte('\\')
			case '/':
				out.WriteByte('/')
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			case 'f':
				out.WriteByte('\f')
			default:
				return "", nil, false // \x, \u, \U, \N, etc. -> fall back to yaml.Unmarshal
			}
			continue
		}
		out.WriteByte(c)
	}
	return "", nil, false
}

func parseYAMLSingleQuoted(b []byte) (string, []byte, bool) {
	for i := 1; i < len(b); i++ {
		if b[i] == '\'' {
			if i+1 < len(b) && b[i+1] == '\'' {
				return "", nil, false // escaped '' -> fall back
			}
			return bytesToString(b[1:i]), b[i+1:], true
		}
	}
	return "", nil, false
}

func trimLeftSpaceTab(b []byte) []byte {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	return b[i:]
}

func trimRightSpaceTab(b []byte) []byte {
	i := len(b)
	for i > 0 && (b[i-1] == ' ' || b[i-1] == '\t') {
		i--
	}
	return b[:i]
}
