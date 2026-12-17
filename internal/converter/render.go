package converter

import (
	"fmt"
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
func Render(entries []Entry, opts Options) string {
	// Ranges of entries are written at the same time and then joined in order.
	ss := spans(len(entries), 8192)
	parts := make([]string, len(ss))
	eachSpan(ss, func(i int, s span) {
		var b strings.Builder
		b.Grow(renderedSize(entries[s.from:s.to]))
		for j := s.from; j < s.to; j++ {
			if j > 0 {
				b.WriteByte('\n')
			}
			writeEntry(&b, entries[j])
		}
		parts[i] = b.String()
	})

	var b strings.Builder
	n := len(plexHeader) + 1
	for _, part := range parts {
		n += len(part)
	}
	b.Grow(n)
	if !opts.NoHeader {
		b.WriteString(plexHeader)
		if len(entries) > 0 {
			b.WriteByte('\n')
		}
	}
	for _, part := range parts {
		b.WriteString(part)
	}
	return b.String()
}

func writeEntry(b *strings.Builder, e Entry) {
	b.WriteString(formatLabelKey(e.Label))
	b.WriteString(":\n")

	if e.Reason != "" {
		b.WriteString("  reason: ")
		b.WriteString(quoteYAMLString(e.Reason))
		b.WriteByte('\n')
	}
	if e.Message != "" {
		b.WriteString("  message: ")
		b.WriteString(quoteYAMLString(e.Message))
		b.WriteByte('\n')
	}
	if len(e.Usernames) > 0 {
		b.WriteString("  users:\n")
		for _, u := range e.Usernames {
			b.WriteString("    - ")
			b.WriteString(quoteYAMLString(u))
			b.WriteByte('\n')
		}
	}
	if len(e.UUIDs) > 0 {
		b.WriteString("  uuids:\n")
		for _, id := range e.UUIDs {
			b.WriteString("    - ")
			b.WriteString(id)
			b.WriteByte('\n')
		}
	}
	if len(e.IPs) > 0 {
		b.WriteString("  ips:\n")
		for _, ip := range e.IPs {
			b.WriteString("    - ")
			b.WriteString(formatIPValue(ip))
			b.WriteByte('\n')
		}
	}
}

// formatLabelKey leaves a label unquoted when SnakeYAML (YAML 1.1, which Paper and Plex use)
// would read it back as the same string, and quotes it otherwise.
func formatLabelKey(label string) string {
	if isPlainSafeLabel(label) {
		return label
	}
	return quoteYAMLString(label)
}

func isPlainSafeLabel(s string) bool {
	if s == "" {
		return false
	}
	// Numbers without leading zeros, like 0 or 42, are fine unquoted.
	if isCanonicalNonNegInt(s) {
		return true
	}
	if isYAML11SpecialKeyword(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter && c != '_' {
				return false
			}
		} else {
			if !isLetter && !isDigit && c != '_' && c != '-' {
				return false
			}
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
	switch strings.ToLower(s) {
	case "y", "n", "yes", "no", "true", "false", "on", "off", "null", "~", ".nan", ".inf", "-.inf", "+.inf":
		return true
	default:
		return false
	}
}

// formatIPValue leaves ordinary IPv4 addresses, ranges, and wildcards unquoted like Plex does,
// and quotes anything YAML might misread, such as a leading * or an IPv6 address.
func formatIPValue(ip string) string {
	if isPlainSafeIP(ip) {
		return ip
	}
	return quoteYAMLString(ip)
}

func isPlainSafeIP(ip string) bool {
	if ip == "" || ip[0] == '*' {
		return false
	}
	// Colons (IPv6) get quoted because YAML 1.1 can read colon-separated digits as a base-60 number.
	if strings.ContainsAny(ip, ": \t\"'\\#[]{},&!|>%@`") {
		return false
	}
	return true
}

// quoteYAMLString returns s as a double-quoted string that reads the same in YAML 1.1 and 1.2.
func quoteYAMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\u0085':
			b.WriteString(`\N`)
		case '\u2028':
			b.WriteString(`\L`)
		case '\u2029':
			b.WriteString(`\P`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// renderedSize estimates how long the entries are once written, so a buffer is allocated once.
func renderedSize(entries []Entry) int {
	n := 0
	for _, e := range entries {
		n += len(e.Label) + len(e.Reason) + len(e.Message) + 64
		for _, list := range [][]string{e.Usernames, e.UUIDs, e.IPs} {
			for _, v := range list {
				n += len(v) + 10
			}
		}
	}
	return n
}
