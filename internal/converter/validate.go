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

// NormalizeUUID returns raw as a lowercase UUID with dashes. It accepts UUIDs with or without dashes.
func NormalizeUUID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	var hexOnly strings.Builder
	switch len(s) {
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return "", false
		}
		for i := 0; i < len(s); i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			c, ok := lowerHex(s[i])
			if !ok {
				return "", false
			}
			hexOnly.WriteByte(c)
		}
	case 32:
		for i := 0; i < len(s); i++ {
			c, ok := lowerHex(s[i])
			if !ok {
				return "", false
			}
			hexOnly.WriteByte(c)
		}
	default:
		return "", false
	}
	h := hexOnly.String()
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], true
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

// ValidateAndNormalizeIP checks an IP, CIDR range, or wildcard against Plex's BanIpRange rules.
// It also cleans up two things found in old TFM files: short wildcards like "192.0.*" become
// "192.0.*.*", and the leading slash Java's InetAddress.toString adds ("/192.0.2.1") is removed.
// It returns the cleaned-up value, whether it changed, and whether it's valid.
func ValidateAndNormalizeIP(raw string) (string, bool, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, false
	}

	normalized := false
	if strings.HasPrefix(s, "/") && !strings.Contains(s[1:], "/") {
		s = s[1:]
		normalized = true
	}

	// Wildcards like 192.0.2.*, 192.*.2.*, or the older short form 192.0.*
	if strings.Contains(s, "*") {
		if strings.Contains(s, "/") || strings.Contains(s, ":") {
			return "", false, false
		}
		n := strings.Count(s, ".") + 1
		if n < 2 || n > 4 {
			return "", false, false
		}
		rest := s
		last := ""
		for range n {
			last, rest, _ = strings.Cut(rest, ".")
			if last != "*" && !isValidIPv4Octet(last) {
				return "", false, false
			}
		}
		if n < 4 {
			// TFM's fuzzyIpMatch allowed short forms like "192.0.*" and "192.*", but Plex needs
			// all four octets, so pad them out with *.
			if last != "*" {
				return "", false, false
			}
			return s + strings.Repeat(".*", 4-n), true, true
		}
		return s, normalized, true
	}

	// CIDR ranges like 192.0.2.0/24
	if strings.Contains(s, "/") {
		host, bits, _ := strings.Cut(s, "/")
		if strings.Contains(bits, "/") {
			return "", false, false
		}
		addr, err := parseAddr(host)
		if err != nil {
			return "", false, false
		}
		prefix, err := strconv.Atoi(bits)
		if err != nil {
			return "", false, false
		}
		maxBits := 32
		if addr.Is6() {
			maxBits = 128
		}
		if prefix < 0 || prefix > maxBits {
			return "", false, false
		}
		return addr.String() + "/" + strconv.Itoa(prefix), normalized, true
	}

	// Plain IPv4 or IPv6 address
	addr, err := parseAddr(s)
	if err != nil {
		return "", false, false
	}
	return addr.String(), normalized, true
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
	if s == "" || len(s) > 3 {
		return false
	}
	// Guava's InetAddresses.forString rejects leading zeros like "01", so Plex does too.
	if len(s) > 1 && s[0] == '0' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n >= 0 && n <= 255
}

// IsValidPlexLabel reports whether Plex accepts label: not empty, no dots or line breaks,
// and at most MaxPlexLabelLength characters.
func IsValidPlexLabel(label string) bool {
	if label == "" || strings.Contains(label, ".") {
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

// SanitizeLabel turns candidate into a label Plex accepts. If that label is already in used,
// it adds -2, -3, and so on. The returned label is added to used.
func SanitizeLabel(candidate string, used map[string]struct{}) string {
	base := candidate
	// Most names are already fine as labels, and then nothing needs rebuilding.
	if base == "" || len(base) > MaxPlexLabelLength || base != strings.TrimSpace(base) ||
		strings.ContainsAny(base, ".\n\r\u0085\u2028\u2029") {
		var b strings.Builder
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
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}
