package converter

import (
	"fmt"
	"strconv"
	"strings"
)

const plexHeader = `# Plex Indefinite Bans File
# Players with their UUID / IP / Usernames in here will be indefinitely banned until removed
# Use labels to organize the entries. Plex does not use these labels to decide who is banned.
# Choose any non-empty, unique label without dots (.), including numbers or names.
# Quote labels containing YAML punctuation, such as "case: repeated evasion".
# Each block can contain multiple related usernames, UUIDs, and IPs.
#
# If you want to get someone's UUID, use https://api.ashcon.app/mojang/v2/user/<username>
`

// Render writes entries in the same layout Plex uses for indefbans.yml (see IndefiniteBanYaml.java).
func Render(entries []Entry, opts Options) []byte {
	headerLen := 0
	if !opts.NoHeader {
		headerLen = len(plexHeader)
		if len(entries) > 0 {
			headerLen++
		}
	}
	if len(entries) == 0 {
		if headerLen == 0 {
			return nil
		}
		return []byte(plexHeader)
	}

	ss := spans(len(entries), 4096)
	sizes := make([]int, len(ss))
	eachSpan(ss, func(i int, s span) {
		n := 0
		for j := s.from; j < s.to; j++ {
			if j > 0 {
				n++
			}
			e := &entries[j]
			n += entryRenderedLen(e.Label, e.Reason, e.Message, e.Usernames, e.UUIDs, e.IPs)
		}
		sizes[i] = n
	})

	offsets := make([]int, len(ss))
	total := headerLen
	for i, sz := range sizes {
		offsets[i] = total
		total += sz
	}

	out := make([]byte, total)
	if !opts.NoHeader {
		copy(out, plexHeader)
		out[len(plexHeader)] = '\n'
	}

	eachSpan(ss, func(i int, s span) {
		buf := out[offsets[i] : offsets[i] : offsets[i]+sizes[i]]
		for j := s.from; j < s.to; j++ {
			if j > 0 {
				buf = append(buf, '\n')
			}
			e := &entries[j]
			buf = appendEntry(buf, e.Label, e.Reason, e.Message, e.Usernames, e.UUIDs, e.IPs)
		}
	})
	return out
}

func entryRenderedLen(label, reason, message string, usernames, uuids, ips []string) int {
	n := labelKeyLen(label) + 2 // ":\n"
	if reason != "" {
		n += 10 + quotedYAMLLen(reason) + 1 // "  reason: " + quoted + "\n"
	}
	if message != "" {
		n += 11 + quotedYAMLLen(message) + 1 // "  message: " + quoted + "\n"
	}
	if len(usernames) > 0 {
		n += 9 // "  users:\n"
		for _, u := range usernames {
			n += 6 + quotedYAMLLen(u) + 1 // "    - " + quoted + "\n"
		}
	}
	if len(uuids) > 0 {
		n += 9 // "  uuids:\n"
		for _, id := range uuids {
			n += 6 + len(id) + 1
		}
	}
	if len(ips) > 0 {
		n += 7 // "  ips:\n"
		for _, ip := range ips {
			n += 6 + ipValueLen(ip) + 1
		}
	}
	return n
}

func appendEntry(dst []byte, label, reason, message string, usernames, uuids, ips []string) []byte {
	dst = appendLabelKey(dst, label)
	dst = append(dst, ':', '\n')

	if reason != "" {
		dst = append(dst, "  reason: "...)
		dst = appendQuotedYAML(dst, reason)
		dst = append(dst, '\n')
	}
	if message != "" {
		dst = append(dst, "  message: "...)
		dst = appendQuotedYAML(dst, message)
		dst = append(dst, '\n')
	}
	if len(usernames) > 0 {
		dst = append(dst, "  users:\n"...)
		for _, u := range usernames {
			dst = append(dst, "    - "...)
			dst = appendQuotedYAML(dst, u)
			dst = append(dst, '\n')
		}
	}
	if len(uuids) > 0 {
		dst = append(dst, "  uuids:\n"...)
		for _, id := range uuids {
			dst = append(dst, "    - "...)
			dst = append(dst, id...)
			dst = append(dst, '\n')
		}
	}
	if len(ips) > 0 {
		dst = append(dst, "  ips:\n"...)
		for _, ip := range ips {
			dst = append(dst, "    - "...)
			dst = appendIPValue(dst, ip)
			dst = append(dst, '\n')
		}
	}
	return dst
}

// entryNumericRenderedLen calculates exact byte length when label is a non-negative integer.
func entryNumericRenderedLen(num int, reason, message string, usernames, uuids, ips []string) int {
	n := decimalLen(num) + 2
	if reason != "" {
		n += 10 + quotedYAMLLen(reason) + 1
	}
	if message != "" {
		n += 11 + quotedYAMLLen(message) + 1
	}
	if len(usernames) > 0 {
		n += 9
		for _, u := range usernames {
			n += 6 + quotedYAMLLen(u) + 1
		}
	}
	if len(uuids) > 0 {
		n += 9
		for _, id := range uuids {
			n += 6 + len(id) + 1
		}
	}
	if len(ips) > 0 {
		n += 7
		for _, ip := range ips {
			n += 6 + ipValueLen(ip) + 1
		}
	}
	return n
}

func appendNumericEntry(dst []byte, num int, reason, message string, usernames, uuids, ips []string) []byte {
	dst = strconv.AppendInt(dst, int64(num), 10)
	dst = append(dst, ':', '\n')

	if reason != "" {
		dst = append(dst, "  reason: "...)
		dst = appendQuotedYAML(dst, reason)
		dst = append(dst, '\n')
	}
	if message != "" {
		dst = append(dst, "  message: "...)
		dst = appendQuotedYAML(dst, message)
		dst = append(dst, '\n')
	}
	if len(usernames) > 0 {
		dst = append(dst, "  users:\n"...)
		for _, u := range usernames {
			dst = append(dst, "    - "...)
			dst = appendQuotedYAML(dst, u)
			dst = append(dst, '\n')
		}
	}
	if len(uuids) > 0 {
		dst = append(dst, "  uuids:\n"...)
		for _, id := range uuids {
			dst = append(dst, "    - "...)
			dst = append(dst, id...)
			dst = append(dst, '\n')
		}
	}
	if len(ips) > 0 {
		dst = append(dst, "  ips:\n"...)
		for _, ip := range ips {
			dst = append(dst, "    - "...)
			dst = appendIPValue(dst, ip)
			dst = append(dst, '\n')
		}
	}
	return dst
}

func decimalLen(n int) int {
	if n < 10 {
		return 1
	}
	if n < 100 {
		return 2
	}
	if n < 1000 {
		return 3
	}
	if n < 10000 {
		return 4
	}
	if n < 100000 {
		return 5
	}
	if n < 1000000 {
		return 6
	}
	if n < 10000000 {
		return 7
	}
	if n < 100000000 {
		return 8
	}
	var buf [20]byte
	return len(strconv.AppendInt(buf[:0], int64(n), 10))
}

func labelKeyLen(label string) int {
	if isPlainSafeLabel(label) {
		return len(label)
	}
	return quotedYAMLLen(label)
}

func appendLabelKey(dst []byte, label string) []byte {
	if isPlainSafeLabel(label) {
		return append(dst, label...)
	}
	return appendQuotedYAML(dst, label)
}

func isPlainSafeLabel(s string) bool {
	if s == "" {
		return false
	}
	if s[0] >= '0' && s[0] <= '9' {
		return isCanonicalNonNegInt(s)
	}
	if isYAML11SpecialKeyword(s) {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || c0 == '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func isCanonicalNonNegInt(s string) bool {
	if s == "0" {
		return true
	}
	if len(s) == 0 || len(s) > 18 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Unquoted, YAML 1.1 reads these as booleans, null, or special floats instead of strings.
func isYAML11SpecialKeyword(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	var low [5]byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		low[i] = c
	}
	switch string(low[:len(s)]) {
	case "y", "n", "yes", "no", "true", "false", "on", "off", "null", "~", ".nan", ".inf", "-.inf", "+.inf":
		return true
	default:
		return false
	}
}

func ipValueLen(ip string) int {
	if isPlainSafeIP(ip) {
		return len(ip)
	}
	return quotedYAMLLen(ip)
}

func appendIPValue(dst []byte, ip string) []byte {
	if isPlainSafeIP(ip) {
		return append(dst, ip...)
	}
	return appendQuotedYAML(dst, ip)
}

func isPlainSafeIP(ip string) bool {
	if ip == "" || ip[0] == '*' {
		return false
	}
	for i := 0; i < len(ip); i++ {
		switch ip[i] {
		case ':', ' ', '\t', '"', '\'', '\\', '#', '[', ']', '{', '}', ',', '&', '!', '|', '>', '%', '@', '`':
			return false
		}
	}
	return true
}

func quotedYAMLLen(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
			return quotedYAMLLenSlow(s)
		}
	}
	return len(s) + 2
}

func quotedYAMLLenSlow(s string) int {
	n := 2
	for _, r := range s {
		switch r {
		case '\\', '"', '\n', '\r', '\t', '\b', '\f', '\u0085', '\u2028', '\u2029':
			n += 2
		default:
			if r < 0x20 || r == 0x7f {
				n += 4 // \xNN
			} else if r < 0x80 {
				n++
			} else if r < 0x800 {
				n += 2
			} else if r < 0x10000 {
				n += 3
			} else {
				n += 4
			}
		}
	}
	return n
}

func appendQuotedYAML(dst []byte, s string) []byte {
	dst = append(dst, '"')
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
			clean = false
			break
		}
	}
	if clean {
		dst = append(dst, s...)
		return append(dst, '"')
	}

	const hexDigits = "0123456789abcdef"
	for _, r := range s {
		switch r {
		case '\\':
			dst = append(dst, '\\', '\\')
		case '"':
			dst = append(dst, '\\', '"')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\u0085':
			dst = append(dst, '\\', 'N')
		case '\u2028':
			dst = append(dst, '\\', 'L')
		case '\u2029':
			dst = append(dst, '\\', 'P')
		default:
			if r < 0x20 || r == 0x7f {
				dst = append(dst, '\\', 'x', hexDigits[r>>4], hexDigits[r&0x0f])
			} else {
				dst = append(dst, string(r)...)
			}
		}
	}
	return append(dst, '"')
}

// quoteYAMLString returns s as a double-quoted string that reads the same in YAML 1.1 and 1.2.
func quoteYAMLString(s string) string {
	var b strings.Builder
	b.Grow(quotedYAMLLen(s))
	buf := appendQuotedYAML(make([]byte, 0, quotedYAMLLen(s)), s)
	b.Write(buf)
	return b.String()
}

// formatQuoted returns a Go-quoted string like fmt.Sprintf("%q", s), avoiding reflection for
// common printable ASCII strings.
func formatQuoted(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '\\' || c == '"' {
			return fmt.Sprintf("%q", s)
		}
	}
	var buf [128]byte
	if len(s)+2 <= len(buf) {
		buf[0] = '"'
		copy(buf[1:], s)
		buf[len(s)+1] = '"'
		return string(buf[:len(s)+2])
	}
	return `"` + s + `"`
}
