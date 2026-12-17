package converter

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxPlexLabelLength matches PunishmentManager.IndefiniteBan.MAX_LABEL_LENGTH in Plex.
const MaxPlexLabelLength = 122

// fastTrimSpace trims whitespace, avoiding strings.TrimSpace when the ends are printable ASCII.
func fastTrimSpace(s string) string {
	n := len(s)
	if n == 0 {
		return s
	}
	if s[0] > ' ' && s[0] < 0x7f && s[n-1] > ' ' && s[n-1] < 0x7f {
		return s
	}
	return strings.TrimSpace(s)
}

// NormalizeUUID returns raw as a lowercase UUID with dashes. It accepts UUIDs with or without dashes.
func NormalizeUUID(raw string) (string, bool) {
	s := fastTrimSpace(raw)
	switch len(s) {
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return "", false
		}
		hasUpper := false
		for i := 0; i < 36; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			b := s[i]
			if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') {
				continue
			}
			if b >= 'A' && b <= 'F' {
				hasUpper = true
				continue
			}
			return "", false
		}
		if !hasUpper {
			return s, true
		}
		var buf [36]byte
		for i := 0; i < 36; i++ {
			b := s[i]
			if b >= 'A' && b <= 'F' {
				b += 'a' - 'A'
			}
			buf[i] = b
		}
		return string(buf[:]), true

	case 32:
		var buf [36]byte
		dst := 0
		for i := 0; i < 32; i++ {
			if i == 8 || i == 12 || i == 16 || i == 20 {
				buf[dst] = '-'
				dst++
			}
			c, ok := lowerHex(s[i])
			if !ok {
				return "", false
			}
			buf[dst] = c
			dst++
		}
		return string(buf[:]), true

	default:
		return "", false
	}
}

func lowerHex(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b, true
	case b >= 'a' && b <= 'f':
		return b, true
	case b >= 'A' && b <= 'F':
		return b + ('a' - 'A'), true
	default:
		return 0, false
	}
}

// looksLikeIPCandidate quickly rejects strings (like usernames) that can never be a valid IP,
// wildcard, or CIDR range.
func looksLikeIPCandidate(s string) bool {
	if len(s) < 3 {
		return false
	}
	hasSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' || c == ':' {
			hasSep = true
			continue
		}
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '*' || c == '/' || c <= ' ' {
			continue
		}
		return false
	}
	return hasSep
}

// ValidateAndNormalizeIP checks an IP, CIDR range, or wildcard against Plex's BanIpRange rules.
// It also cleans up two things found in old TFM files: short wildcards like "192.0.*" become
// "192.0.*.*", and the leading slash Java's InetAddress.toString adds ("/192.0.2.1") is removed.
// It returns the cleaned-up value, whether it changed, and whether it's valid.
func ValidateAndNormalizeIP(raw string) (string, bool, bool) {
	return validateAndNormalizeIP(raw, nil)
}

func validateAndNormalizeIP(raw string, arena *stringArena) (string, bool, bool) {
	s := fastTrimSpace(raw)
	if s == "" {
		return "", false, false
	}

	normalized := false
	if s[0] == '/' {
		if strings.IndexByte(s[1:], '/') >= 0 {
			return "", false, false
		}
		s = s[1:]
		if s == "" {
			return "", false, false
		}
		normalized = true
	}

	// Single scan to classify IPv4, wildcard, CIDR, or IPv6.
	var hasStar, hasSlash, hasColon bool
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '*':
			hasStar = true
		case '/':
			hasSlash = true
		case ':':
			hasColon = true
		}
	}

	// Wildcards like 192.0.2.*, 192.*.2.*, or the older short form 192.0.*
	if hasStar {
		if hasSlash || hasColon {
			return "", false, false
		}
		return validateWildcardIP(s, normalized, arena)
	}

	// Plain IPv4 fast path (zero allocations).
	if !hasSlash && !hasColon {
		if isCanonicalIPv4(s) {
			return s, normalized, true
		}
		return "", false, false
	}

	// CIDR ranges like 192.0.2.0/24 or 2001:db8::/32
	if hasSlash {
		slash := strings.IndexByte(s, '/')
		host := s[:slash]
		bits := s[slash+1:]
		if strings.IndexByte(bits, '/') >= 0 {
			return "", false, false
		}
		if !hasColon {
			if !isCanonicalIPv4(host) {
				return "", false, false
			}
			prefix, canonicalBits, ok := parsePrefixBits(bits, 32)
			if !ok {
				return "", false, false
			}
			if canonicalBits {
				return s, normalized, true
			}
			return host + "/" + strconv.Itoa(prefix), normalized, true
		}
		addr, err := parseAddr(host)
		if err != nil {
			return "", false, false
		}
		maxBits := 32
		if addr.Is6() {
			maxBits = 128
		}
		prefix, _, ok := parsePrefixBits(bits, maxBits)
		if !ok {
			return "", false, false
		}
		return addr.String() + "/" + strconv.Itoa(prefix), normalized, true
	}

	// Plain IPv6 address (hasColon).
	addr, err := parseAddr(s)
	if err != nil {
		return "", false, false
	}
	return addr.String(), normalized, true
}

func validateWildcardIP(s string, normalized bool, arena *stringArena) (string, bool, bool) {
	parts := 0
	lastStar := false
	start := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] != '.' {
			continue
		}
		parts++
		if parts > 4 {
			return "", false, false
		}
		part := s[start:i]
		if part == "*" {
			lastStar = true
		} else {
			if !isValidIPv4Octet(part) {
				return "", false, false
			}
			lastStar = false
		}
		start = i + 1
	}
	if parts < 2 {
		return "", false, false
	}
	if parts < 4 {
		// TFM's fuzzyIpMatch allowed short forms like "192.0.*" and "192.*", but Plex needs
		// all four octets, so pad them out with *.
		if !lastStar {
			return "", false, false
		}
		suffix := ".*"
		if parts == 2 {
			suffix = ".*.*"
		}
		if arena != nil {
			return arena.concat2(s, suffix), true, true
		}
		return s + suffix, true, true
	}
	return s, normalized, true
}

// isCanonicalIPv4 reports whether s is a valid dotted-quad IPv4 address with no leading zeros,
// matching netip.ParseAddr(s).String() == s.
func isCanonicalIPv4(s string) bool {
	n := len(s)
	if n < 7 || n > 15 {
		return false
	}
	octets := 0
	i := 0
	for octets < 4 {
		if i >= n {
			return false
		}
		c0 := s[i]
		if c0 < '0' || c0 > '9' {
			return false
		}
		val := int(c0 - '0')
		i++
		if i < n && s[i] != '.' {
			if c0 == '0' {
				return false // leading zero
			}
			c1 := s[i]
			if c1 < '0' || c1 > '9' {
				return false
			}
			val = val*10 + int(c1-'0')
			i++
			if i < n && s[i] != '.' {
				c2 := s[i]
				if c2 < '0' || c2 > '9' {
					return false
				}
				val = val*10 + int(c2-'0')
				if val > 255 {
					return false
				}
				i++
			}
		}
		octets++
		if octets < 4 {
			if i >= n || s[i] != '.' {
				return false
			}
			i++
		}
	}
	return i == n
}

func parsePrefixBits(s string, maxBits int) (prefix int, canonical bool, ok bool) {
	if s == "" {
		return 0, false, false
	}
	// Match strconv.Atoi behavior for non-negative integers in [0, maxBits].
	sign := false
	i := 0
	if s[0] == '+' {
		sign = true
		i = 1
		if i >= len(s) {
			return 0, false, false
		}
	}
	leadingZero := len(s)-i > 1 && s[i] == '0'
	val := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false, false
		}
		val = val*10 + int(c-'0')
		if val > maxBits {
			return 0, false, false
		}
	}
	return val, !sign && !leadingZero, true
}

func parseAddr(s string) (netip.Addr, error) {
	// Plex rejects zone IDs like fe80::1%eth0, so reject them here too.
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, err
	}
	if addr.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("zone not allowed")
	}
	// Turn IPv4-mapped addresses like ::ffff:192.0.2.1 into plain IPv4, the same as Plex's canonicalIp.
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	return addr, nil
}

func isValidIPv4Octet(s string) bool {
	switch len(s) {
	case 1:
		return s[0] >= '0' && s[0] <= '9'
	case 2:
		return s[0] >= '1' && s[0] <= '9' && s[1] >= '0' && s[1] <= '9'
	case 3:
		if s[0] < '1' || s[0] > '2' || s[1] < '0' || s[1] > '9' || s[2] < '0' || s[2] > '9' {
			return false
		}
		return int(s[0]-'0')*100+int(s[1]-'0')*10+int(s[2]-'0') <= 255
	default:
		return false
	}
}

// IsValidPlexLabel reports whether Plex accepts label: not empty, no dots or line breaks,
// and at most MaxPlexLabelLength characters.
func IsValidPlexLabel(label string) bool {
	if label == "" || strings.IndexByte(label, '.') >= 0 {
		return false
	}
	if utf8.RuneCountInString(label) > MaxPlexLabelLength {
		return false
	}
	for _, r := range label {
		if isYAMLLineBreak(r) {
			return false
		}
	}
	return true
}

func isYAMLLineBreak(r rune) bool {
	return r == '\n' || r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029'
}

// sanitizeLabelBase cleans candidate into a valid Plex label without checking uniqueness.
func sanitizeLabelBase(candidate string) string {
	n := len(candidate)
	if n > 0 && n <= MaxPlexLabelLength && candidate[0] > ' ' && candidate[n-1] > ' ' {
		clean := true
		for i := 0; i < n; i++ {
			c := candidate[i]
			if c == '.' || c == '\n' || c == '\r' || c >= 0x80 {
				clean = false
				break
			}
		}
		if clean {
			return candidate
		}
	}

	base := candidate
	if base == "" || len(base) > MaxPlexLabelLength || base != strings.TrimSpace(base) ||
		strings.ContainsAny(base, ".\n\r\u0085\u2028\u2029") {
		var b strings.Builder
		b.Grow(min(len(candidate), MaxPlexLabelLength))
		for _, r := range strings.TrimSpace(candidate) {
			switch {
			case isYAMLLineBreak(r):
				b.WriteByte(' ')
			case r == '.':
				b.WriteByte('_')
			default:
				b.WriteRune(r)
			}
		}
		base = strings.TrimSpace(b.String())
		if base == "" {
			base = "ban"
		}
		base = truncateRunes(base, MaxPlexLabelLength)
	}
	return base
}

// SanitizeLabel turns candidate into a label Plex accepts. If that label is already in used,
// it adds -2, -3, and so on. The returned label is added to used.
func SanitizeLabel(candidate string, used map[string]struct{}) string {
	return claimLabel(sanitizeLabelBase(candidate), used)
}

func claimLabel(base string, used map[string]struct{}) string {
	if _, exists := used[base]; !exists {
		used[base] = struct{}{}
		return base
	}

	for i := 2; ; i++ {
		suffix := "-" + strconv.Itoa(i)
		trimmed := truncateRunes(base, MaxPlexLabelLength-len(suffix))
		label := trimmed + suffix
		if _, exists := used[label]; !exists {
			used[label] = struct{}{}
			return label
		}
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}
