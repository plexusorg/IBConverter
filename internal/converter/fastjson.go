package converter

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// fastParseJSON parses a tfreedomorg JSON ban file (object or array of objects) directly
// from data without building a yaml.Node AST. Returns (nil, false) on any syntax error or
// unsupported structure so the caller can fall back to parseWhole.
func fastParseJSON(data []byte) (*parsedChunk, bool) {
	sc := jsonScanner{data: data}
	sc.skipWS()
	if sc.pos >= len(sc.data) {
		return nil, false
	}

	estEntries := max(16, len(data)/128)
	p := &parsedChunk{
		det:     formatDetector{isJSON: true},
		entries: make([]slabEntry, 0, estEntries),
		pool:    make([]string, 0, estEntries*2),
	}

	var tmpUsers, tmpUUIDs, tmpIPs []string

	switch sc.data[sc.pos] {
	case '{':
		sc.pos++
		sc.skipWS()
		if sc.pos < len(sc.data) && sc.data[sc.pos] == '}' {
			sc.pos++
			sc.skipWS()
			if sc.pos != len(sc.data) {
				return nil, false
			}
			return p, true
		}
		for {
			sc.skipWS()
			key, ok := sc.readString()
			if !ok {
				return nil, false
			}
			key = fastTrimSpace(key)
			if key == "" {
				return nil, false // let parseWhole produce exact line number
			}
			sc.skipWS()
			if !sc.consume(':') {
				return nil, false
			}
			sc.skipWS()
			if sc.pos >= len(sc.data) {
				return nil, false
			}
			if !sc.readObjectEntry(key, p, &tmpUsers, &tmpUUIDs, &tmpIPs) {
				return nil, false
			}
			sc.skipWS()
			if sc.consume(',') {
				continue
			}
			if sc.consume('}') {
				break
			}
			return nil, false
		}

	case '[':
		sc.pos++
		p.det.sawJSONObject = true
		sc.skipWS()
		if sc.pos < len(sc.data) && sc.data[sc.pos] == ']' {
			sc.pos++
			sc.skipWS()
			if sc.pos != len(sc.data) {
				return nil, false
			}
			return p, true
		}
		idx := 0
		for {
			idx++
			sc.skipWS()
			if sc.pos >= len(sc.data) {
				return nil, false
			}
			if !sc.readArrayEntry(idx, p, &tmpUsers, &tmpUUIDs, &tmpIPs) {
				return nil, false
			}
			sc.skipWS()
			if sc.consume(',') {
				continue
			}
			if sc.consume(']') {
				break
			}
			return nil, false
		}

	default:
		return nil, false
	}

	sc.skipWS()
	if sc.pos != len(sc.data) {
		return nil, false
	}
	return p, true
}

// streamJSON reads a JSON object or array of bans from r in bounded ~256 KB rolling buffers
// and flushes every 8,192 entries through sc.processChunks, keeping RAM flat even on 100 MB+ JSON.
func streamJSON(r io.Reader, sc *streamContext) error {
	const batchEntries = 8192

	js := jsonStream{
		r:   r,
		buf: make([]byte, 0, 256<<10),
	}
	if err := js.refill(); err != nil && err != io.EOF {
		return err
	}
	js.skipWS()
	if js.pos >= len(js.buf) {
		return errNeedWholeParse
	}

	sc.det.isJSON = true
	var tmpUsers, tmpUUIDs, tmpIPs []string

	newBatch := func() *parsedChunk {
		return &parsedChunk{
			det:     formatDetector{isJSON: true},
			entries: make([]slabEntry, 0, 256),
			pool:    make([]string, 0, 512),
		}
	}

	flush := func(p *parsedChunk) error {
		sc.det.merge(p.det)
		if len(p.entries) == 0 && len(p.warnings) == 0 {
			return nil
		}
		return sc.processChunks([]*parsedChunk{p})
	}

	p := newBatch()
	switch js.buf[js.pos] {
	case '{':
		js.pos++
		js.skipWS()
		if js.pos < len(js.buf) && js.buf[js.pos] == '}' {
			js.pos++
			js.skipWS()
			if !js.atEOF() {
				return errNeedWholeParse
			}
			return flush(p)
		}
		for {
			js.compactIfNeeded()
			js.skipWS()
			elem, ok, err := js.readTopLevelObjectEntry()
			if err != nil {
				return err
			}
			if !ok {
				return errNeedWholeParse
			}
			sub := jsonScanner{data: elem.valBytes, arena: &js.arena}
			if !sub.readObjectEntry(elem.key, p, &tmpUsers, &tmpUUIDs, &tmpIPs) {
				return errNeedWholeParse
			}
			sub.skipWS()
			if sub.pos != len(sub.data) {
				return errNeedWholeParse
			}
			if len(p.entries) >= batchEntries {
				if err := flush(p); err != nil {
					return err
				}
				p = newBatch()
				js.arena = stringArena{}
			}
			js.skipWS()
			if js.consumeByte(',') {
				continue
			}
			if js.consumeByte('}') {
				break
			}
			return errNeedWholeParse
		}

	case '[':
		js.pos++
		p.det.sawJSONObject = true
		js.skipWS()
		if js.pos < len(js.buf) && js.buf[js.pos] == ']' {
			js.pos++
			js.skipWS()
			if !js.atEOF() {
				return errNeedWholeParse
			}
			return flush(p)
		}
		idx := 0
		for {
			idx++
			js.compactIfNeeded()
			js.skipWS()
			valBytes, ok, err := js.readBalancedValue()
			if err != nil {
				return err
			}
			if !ok {
				return errNeedWholeParse
			}
			sub := jsonScanner{data: valBytes, arena: &js.arena}
			if !sub.readArrayEntry(idx, p, &tmpUsers, &tmpUUIDs, &tmpIPs) {
				return errNeedWholeParse
			}
			sub.skipWS()
			if sub.pos != len(sub.data) {
				return errNeedWholeParse
			}
			if len(p.entries) >= batchEntries {
				if err := flush(p); err != nil {
					return err
				}
				p = newBatch()
				js.arena = stringArena{}
			}
			js.skipWS()
			if js.consumeByte(',') {
				continue
			}
			if js.consumeByte(']') {
				break
			}
			return errNeedWholeParse
		}

	default:
		return errNeedWholeParse
	}

	js.skipWS()
	if !js.atEOF() {
		return errNeedWholeParse
	}
	return flush(p)
}

type jsonStream struct {
	r     io.Reader
	buf   []byte
	pos   int
	eof   bool
	arena stringArena
}

func (js *jsonStream) refill() error {
	if js.eof {
		return io.EOF
	}
	if len(js.buf) == cap(js.buf) {
		if js.pos > 0 {
			n := copy(js.buf, js.buf[js.pos:])
			js.buf = js.buf[:n]
			js.pos = 0
		} else {
			newCap := max(256<<10, cap(js.buf)*2)
			grown := make([]byte, len(js.buf), newCap)
			copy(grown, js.buf)
			js.buf = grown
		}
	}
	n, err := js.r.Read(js.buf[len(js.buf):cap(js.buf)])
	js.buf = js.buf[:len(js.buf)+n]
	if err == io.EOF {
		js.eof = true
		return io.EOF
	}
	return err
}

func (js *jsonStream) compactIfNeeded() {
	if js.pos >= cap(js.buf)/2 {
		n := copy(js.buf, js.buf[js.pos:])
		js.buf = js.buf[:n]
		js.pos = 0
	}
}

func (js *jsonStream) ensureByte() bool {
	for js.pos >= len(js.buf) {
		if js.eof {
			return false
		}
		if err := js.refill(); err != nil && err != io.EOF {
			return false
		}
	}
	return true
}

func (js *jsonStream) atEOF() bool {
	js.skipWS()
	return !js.ensureByte()
}

func (js *jsonStream) skipWS() {
	for {
		for js.pos < len(js.buf) {
			switch js.buf[js.pos] {
			case ' ', '\t', '\n', '\r':
				js.pos++
			default:
				return
			}
		}
		if js.eof {
			return
		}
		if err := js.refill(); err != nil && err != io.EOF {
			return
		}
	}
}

func (js *jsonStream) consumeByte(c byte) bool {
	if !js.ensureByte() {
		return false
	}
	if js.buf[js.pos] == c {
		js.pos++
		return true
	}
	return false
}

type jsonObjectElem struct {
	key      string
	valBytes []byte
}

func (js *jsonStream) readTopLevelObjectEntry() (jsonObjectElem, bool, error) {
	keyBytes, ok, err := js.readStringBytes()
	if err != nil || !ok {
		return jsonObjectElem{}, false, err
	}
	sc := jsonScanner{data: keyBytes, arena: &js.arena}
	key, ok := sc.readString()
	if !ok {
		return jsonObjectElem{}, false, nil
	}
	key = fastTrimSpace(key)
	if key == "" {
		return jsonObjectElem{}, false, nil
	}
	js.skipWS()
	if !js.consumeByte(':') {
		return jsonObjectElem{}, false, nil
	}
	js.skipWS()
	valBytes, ok, err := js.readBalancedValue()
	if err != nil || !ok {
		return jsonObjectElem{}, false, err
	}
	return jsonObjectElem{key: key, valBytes: valBytes}, true, nil
}

func (js *jsonStream) readStringBytes() ([]byte, bool, error) {
	if !js.ensureByte() || js.buf[js.pos] != '"' {
		return nil, false, nil
	}
	start := js.pos
	i := start + 1
	escaped := false
	for {
		for i < len(js.buf) {
			c := js.buf[i]
			if escaped {
				escaped = false
				i++
				continue
			}
			if c == '\\' {
				escaped = true
				i++
				continue
			}
			if c == '"' {
				end := i + 1
				js.pos = end
				return js.buf[start:end], true, nil
			}
			if c < 0x20 {
				return nil, false, nil
			}
			i++
		}
		if js.eof {
			return nil, false, nil
		}
		delta := i - start
		js.pos = start
		if err := js.refill(); err != nil && err != io.EOF {
			return nil, false, err
		}
		start = js.pos
		i = start + delta
	}
}

func (js *jsonStream) readBalancedValue() ([]byte, bool, error) {
	if !js.ensureByte() {
		return nil, false, nil
	}
	c0 := js.buf[js.pos]
	if c0 != '{' && c0 != '[' {
		// Scalar value (e.g. non-ban element in JSON array): scan until ',' or ']' or '}' or whitespace.
		if c0 == '"' {
			return js.readStringBytes()
		}
		start := js.pos
		i := start
		for {
			for i < len(js.buf) {
				switch js.buf[i] {
				case ',', ']', '}', ' ', '\t', '\n', '\r':
					js.pos = i
					return js.buf[start:i], i > start, nil
				}
				i++
			}
			if js.eof {
				js.pos = i
				return js.buf[start:i], i > start, nil
			}
			delta := i - start
			js.pos = start
			if err := js.refill(); err != nil && err != io.EOF {
				return nil, false, err
			}
			start = js.pos
			i = start + delta
		}
	}

	start := js.pos
	i := start
	depth := 0
	inStr := false
	escaped := false
	for {
		for i < len(js.buf) {
			c := js.buf[i]
			if inStr {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inStr = false
				}
				i++
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					end := i + 1
					js.pos = end
					return js.buf[start:end], true, nil
				}
			}
			i++
		}
		if js.eof {
			return nil, false, nil
		}
		delta := i - start
		js.pos = start
		if err := js.refill(); err != nil && err != io.EOF {
			return nil, false, err
		}
		start = js.pos
		i = start + delta
	}
}

type jsonScanner struct {
	data  []byte
	pos   int
	arena *stringArena // non-nil in streaming mode so strings survive buffer compaction
}

func (s *jsonScanner) makeString(b []byte) string {
	if s.arena != nil {
		return s.arena.clone(bytesToString(b))
	}
	return bytesToString(b)
}

func (s *jsonScanner) readObjectEntry(key string, p *parsedChunk, tmpUsers, tmpUUIDs, tmpIPs *[]string) bool {
	if s.pos >= len(s.data) {
		return false
	}
	switch s.data[s.pos] {
	case '{':
		p.det.sawMapEntry = true
		p.det.sawJSONObject = true
		re, ok := s.readBanObject(key, p, tmpUsers, tmpUUIDs, tmpIPs)
		if !ok {
			return false
		}
		p.entries = append(p.entries, re)
		return true
	case '[':
		p.det.sawListEntry = true
		re := slabEntry{mapKey: key}
		keyIsIP := false
		if looksLikeIPCandidate(key) {
			_, _, keyIsIP = ValidateAndNormalizeIP(key)
		}
		if keyIsIP {
			re.ipOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.ipLen = 1
		} else {
			re.userOff = uint32(len(p.pool))
			p.pool = append(p.pool, key)
			re.userLen = 1
			re.ipOff = uint32(len(p.pool))
		}
		var ok bool
		*tmpIPs = (*tmpIPs)[:0]
		*tmpIPs, ok = s.readStringArray(*tmpIPs)
		if !ok {
			return false
		}
		if len(*tmpIPs) > 0 {
			p.pool = append(p.pool, *tmpIPs...)
			re.ipLen += uint32(len(*tmpIPs))
		}
		p.entries = append(p.entries, re)
		return true
	default:
		return false
	}
}

func (s *jsonScanner) readArrayEntry(idx int, p *parsedChunk, tmpUsers, tmpUUIDs, tmpIPs *[]string) bool {
	if s.pos >= len(s.data) {
		return false
	}
	if s.data[s.pos] == '{' {
		re, ok := s.readBanObject("", p, tmpUsers, tmpUUIDs, tmpIPs)
		if !ok {
			return false
		}
		p.entries = append(p.entries, re)
		return true
	}
	if !s.skipValue() {
		return false
	}
	p.warnings = append(p.warnings, Warning{
		Entry:   "#" + strconv.Itoa(idx),
		Message: "skipped an item in the list that isn't a ban",
	})
	return true
}

func (s *jsonScanner) skipWS() {
	d := s.data
	i := s.pos
	for i < len(d) {
		switch d[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			s.pos = i
			return
		}
	}
	s.pos = i
}

func (s *jsonScanner) consume(c byte) bool {
	if s.pos < len(s.data) && s.data[s.pos] == c {
		s.pos++
		return true
	}
	return false
}

func (s *jsonScanner) readString() (string, bool) {
	d := s.data
	if s.pos >= len(d) || d[s.pos] != '"' {
		return "", false
	}
	start := s.pos + 1
	for i := start; i < len(d); i++ {
		c := d[i]
		if c == '"' {
			s.pos = i + 1
			return s.makeString(d[start:i]), true
		}
		if c == '\\' {
			return s.readEscapedString()
		}
		if c < 0x20 {
			return "", false
		}
	}
	return "", false
}

func (s *jsonScanner) readEscapedString() (string, bool) {
	d := s.data
	var b strings.Builder
	i := s.pos + 1
	for i < len(d) {
		c := d[i]
		if c == '"' {
			s.pos = i + 1
			return b.String(), true
		}
		if c == '\\' {
			i++
			if i >= len(d) {
				return "", false
			}
			switch d[i] {
			case '"', '\\', '/':
				b.WriteByte(d[i])
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				return "", false // \uXXXX -> fall back to parseWhole
			}
			i++
			continue
		}
		if c < 0x20 {
			return "", false
		}
		b.WriteByte(c)
		i++
	}
	return "", false
}

func (s *jsonScanner) readScalar() (val string, isNull bool, ok bool) {
	if s.pos >= len(s.data) {
		return "", false, false
	}
	switch s.data[s.pos] {
	case '"':
		v, ok := s.readString()
		return v, false, ok
	case 'n':
		if s.pos+4 <= len(s.data) && string(s.data[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return "", true, true
		}
		return "", false, false
	case 't':
		if s.pos+4 <= len(s.data) && string(s.data[s.pos:s.pos+4]) == "true" {
			s.pos += 4
			return "true", false, true
		}
		return "", false, false
	case 'f':
		if s.pos+5 <= len(s.data) && string(s.data[s.pos:s.pos+5]) == "false" {
			s.pos += 5
			return "false", false, true
		}
		return "", false, false
	default:
		// JSON number
		start := s.pos
		if s.data[s.pos] == '-' {
			s.pos++
		}
		digits := 0
		for s.pos < len(s.data) {
			c := s.data[s.pos]
			if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
				if c >= '0' && c <= '9' {
					digits++
				}
				s.pos++
				continue
			}
			break
		}
		if digits == 0 {
			return "", false, false
		}
		return s.makeString(s.data[start:s.pos]), false, true
	}
}

func (s *jsonScanner) readStringArray(dst []string) ([]string, bool) {
	if !s.consume('[') {
		return nil, false
	}
	s.skipWS()
	if s.consume(']') {
		return dst, true
	}
	for {
		s.skipWS()
		if s.pos >= len(s.data) {
			return nil, false
		}
		switch s.data[s.pos] {
		case '{', '[':
			if !s.skipValue() {
				return nil, false
			}
		default:
			v, isNull, ok := s.readScalar()
			if !ok {
				return nil, false
			}
			if !isNull {
				v = fastTrimSpace(v)
				if v != "" && v != "[]" {
					dst = append(dst, v)
				}
			}
		}
		s.skipWS()
		if s.consume(',') {
			continue
		}
		if s.consume(']') {
			return dst, true
		}
		return nil, false
	}
}

func (s *jsonScanner) readStringList(dst []string) ([]string, bool) {
	if s.pos >= len(s.data) {
		return nil, false
	}
	switch s.data[s.pos] {
	case '[':
		return s.readStringArray(dst)
	case '{':
		if !s.skipValue() {
			return nil, false
		}
		return dst, true
	default:
		v, isNull, ok := s.readScalar()
		if !ok {
			return nil, false
		}
		if !isNull {
			v = fastTrimSpace(v)
			if v != "" && v != "[]" {
				dst = append(dst, v)
			}
		}
		return dst, true
	}
}

func (s *jsonScanner) readBanObject(mapKey string, p *parsedChunk, tmpUsers, tmpUUIDs, tmpIPs *[]string) (slabEntry, bool) {
	if !s.consume('{') {
		return slabEntry{}, false
	}
	re := slabEntry{mapKey: mapKey}
	*tmpUsers = (*tmpUsers)[:0]
	*tmpUUIDs = (*tmpUUIDs)[:0]
	*tmpIPs = (*tmpIPs)[:0]
	sawUsersField := false
	sawNullUsername := false

	s.skipWS()
	if !s.consume('}') {
		for {
			s.skipWS()
			fk, ok := s.readString()
			if !ok {
				return slabEntry{}, false
			}
			s.skipWS()
			if !s.consume(':') {
				return slabEntry{}, false
			}
			s.skipWS()
			if s.pos >= len(s.data) {
				return slabEntry{}, false
			}

			switch classifyField(fastTrimSpace(fk)) {
			case fieldUsername:
				if s.data[s.pos] == '{' || s.data[s.pos] == '[' {
					if !s.skipValue() {
						return slabEntry{}, false
					}
				} else {
					v, isNull, ok := s.readScalar()
					if !ok {
						return slabEntry{}, false
					}
					if isNull {
						sawNullUsername = true
					} else if u := fastTrimSpace(v); u != "" {
						*tmpUsers = append(*tmpUsers, u)
						sawUsersField = true
					}
				}

			case fieldUsers:
				p.det.sawPlexFields = true
				sawUsersField = true
				var ok bool
				*tmpUsers, ok = s.readStringList(*tmpUsers)
				if !ok {
					return slabEntry{}, false
				}

			case fieldUUID:
				if s.data[s.pos] == '[' {
					var ok bool
					*tmpUUIDs, ok = s.readStringArray(*tmpUUIDs)
					if !ok {
						return slabEntry{}, false
					}
				} else if s.data[s.pos] == '{' {
					if !s.skipValue() {
						return slabEntry{}, false
					}
				} else {
					v, isNull, ok := s.readScalar()
					if !ok {
						return slabEntry{}, false
					}
					if !isNull {
						if u := fastTrimSpace(v); u != "" {
							*tmpUUIDs = append(*tmpUUIDs, u)
						}
					}
				}

			case fieldUUIDs:
				p.det.sawPlexFields = true
				var ok bool
				*tmpUUIDs, ok = s.readStringList(*tmpUUIDs)
				if !ok {
					return slabEntry{}, false
				}

			case fieldIPs:
				var ok bool
				*tmpIPs, ok = s.readStringList(*tmpIPs)
				if !ok {
					return slabEntry{}, false
				}

			case fieldReason:
				if s.data[s.pos] == '{' || s.data[s.pos] == '[' {
					if !s.skipValue() {
						return slabEntry{}, false
					}
				} else {
					v, isNull, ok := s.readScalar()
					if !ok {
						return slabEntry{}, false
					}
					if !isNull {
						re.reason = fastTrimSpace(v)
					}
				}

			case fieldMessage:
				p.det.sawPlexFields = true
				if s.data[s.pos] == '{' || s.data[s.pos] == '[' {
					if !s.skipValue() {
						return slabEntry{}, false
					}
				} else {
					v, isNull, ok := s.readScalar()
					if !ok {
						return slabEntry{}, false
					}
					if !isNull {
						re.message = v
					}
				}

			case fieldExpiry:
				p.det.sawExpiry = true
				if s.data[s.pos] == '{' || s.data[s.pos] == '[' {
					if !s.skipValue() {
						return slabEntry{}, false
					}
				} else {
					v, isNull, ok := s.readScalar()
					if !ok {
						return slabEntry{}, false
					}
					if !isNull {
						rawDate := fastTrimSpace(v)
						if rawDate != "" {
							t, ok := parseTFMExpiry(rawDate)
							if ok {
								re.expiryIdx = p.addExpiry(t)
							} else {
								p.warnings = append(p.warnings, Warning{
									Entry:   strings.Clone(mapKey),
									Message: fmt.Sprintf("couldn't read expiry date %q (expected yyyy-MM-dd), so it's now permanent", rawDate),
								})
							}
						}
					}
				}

			default:
				if !s.skipValue() {
					return slabEntry{}, false
				}
			}

			s.skipWS()
			if s.consume(',') {
				continue
			}
			if s.consume('}') {
				break
			}
			return slabEntry{}, false
		}
	}

	if sawUsersField {
		if len(*tmpUsers) > 0 {
			re.userOff = uint32(len(p.pool))
			p.pool = append(p.pool, *tmpUsers...)
			re.userLen = uint32(len(*tmpUsers))
		}
	} else if mapKey != "" {
		re.keyMayName = true
		re.nullUsername = sawNullUsername
	}
	if len(*tmpUUIDs) > 0 {
		re.uuidOff = uint32(len(p.pool))
		p.pool = append(p.pool, *tmpUUIDs...)
		re.uuidLen = uint32(len(*tmpUUIDs))
	}
	if len(*tmpIPs) > 0 {
		re.ipOff = uint32(len(p.pool))
		p.pool = append(p.pool, *tmpIPs...)
		re.ipLen = uint32(len(*tmpIPs))
	}
	return re, true
}

func (s *jsonScanner) skipValue() bool {
	s.skipWS()
	if s.pos >= len(s.data) {
		return false
	}
	switch s.data[s.pos] {
	case '{':
		s.pos++
		s.skipWS()
		if s.consume('}') {
			return true
		}
		for {
			s.skipWS()
			if _, ok := s.readString(); !ok {
				return false
			}
			s.skipWS()
			if !s.consume(':') {
				return false
			}
			if !s.skipValue() {
				return false
			}
			s.skipWS()
			if s.consume(',') {
				continue
			}
			if s.consume('}') {
				return true
			}
			return false
		}
	case '[':
		s.pos++
		s.skipWS()
		if s.consume(']') {
			return true
		}
		for {
			if !s.skipValue() {
				return false
			}
			s.skipWS()
			if s.consume(',') {
				continue
			}
			if s.consume(']') {
				return true
			}
			return false
		}
	default:
		_, _, ok := s.readScalar()
		return ok
	}
}
