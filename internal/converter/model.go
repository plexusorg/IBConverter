package converter

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
)

// Format is the kind of ban file Convert detected.
type Format string

const (
	FormatUnknown                 Format = "Unknown"
	FormatTFM45PermbansYAML       Format = "TotalFreedomMod 2.x-5.x YAML (permban.yml / permbans.yml)"
	FormatTotalFreedomMCYAML      Format = "TotalFreedomMC YAML (indefinitebans.yml)"
	FormatAtlasMediaGroupYAML     Format = "AtlasMediaGroup YAML (indefinitebans.yml)"
	FormatTFreedomOrgPermbansJSON Format = "tfreedomorg JSON (permbans.json)"
	FormatMixedYAML               Format = "Mixed TotalFreedomMod YAML"
	FormatPlexYAML                Format = "Plex YAML (indefbans.yml)"
)

// Options controls conversion behavior.
type Options struct {
	// NumericLabels labels entries 0, 1, 2, ... instead of by username.
	NumericLabels bool
	// IncludeExpired keeps bans whose expiry date has already passed.
	IncludeExpired bool
	// KeepInvalidIPs keeps IPs that Plex's BanIpRange would reject.
	KeepInvalidIPs bool
	// NoHeader leaves out the comment block Plex puts at the top of indefbans.yml.
	NoHeader bool
}

// Entry is one ban in the Plex output.
type Entry struct {
	Label     string
	Reason    string
	Message   string
	Usernames []string
	UUIDs     []string
	IPs       []string
}

// Warning is something Convert changed or skipped. Entry names the ban it's about.
type Warning struct {
	Entry   string
	Message string
}

// Stats counts what was converted.
type Stats struct {
	Entries        int
	Usernames      int
	UUIDs          int
	IPs            int
	SkippedExpired int
}

// Summary describes the converted counts, e.g. "3 entries (2 usernames, 1 UUID, 4 IPs)".
func (s Stats) Summary() string {
	return fmt.Sprintf("%s (%s, %s, %s)",
		Plural(s.Entries, "entry", "entries"),
		Plural(s.Usernames, "username", "usernames"),
		Plural(s.UUIDs, "UUID", "UUIDs"),
		Plural(s.IPs, "IP", "IPs"))
}

// Plural formats n followed by the singular or plural form of a word, like "1 entry" or
// "12,500 entries".
func Plural(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return Count(n) + " " + plural
}

// Count formats n with commas between thousands, like "12,500".
func Count(n int) string {
	if n < 0 {
		return "-" + Count(-n)
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var buf [32]byte
	pos := len(buf)
	for i, digits := len(s)-1, 0; i >= 0; i-- {
		if digits == 3 {
			pos--
			buf[pos] = ','
			digits = 0
		}
		pos--
		buf[pos] = s[i]
		digits++
	}
	return string(buf[pos:])
}

// Result is what Convert returns: the Plex YAML, plus the detected format, warnings, and counts.
type Result struct {
	Format   Format
	YAML     []byte
	Warnings []Warning
	Stats    Stats
}

// WriteWarningsLog writes a short summary and then every warning in res to w.
func WriteWarningsLog(w io.Writer, res *Result) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	fmt.Fprintf(bw, "IBConverter warnings log\n")
	if res.Format != FormatUnknown {
		fmt.Fprintf(bw, "Format: %s\n", res.Format)
	}
	fmt.Fprintf(bw, "Converted: %s\n", res.Stats.Summary())
	if res.Stats.SkippedExpired > 0 {
		fmt.Fprintf(bw, "Skipped expired: %s\n", Count(res.Stats.SkippedExpired))
	}
	fmt.Fprintf(bw, "Warnings: %s\n\n", Count(len(res.Warnings)))
	for _, warn := range res.Warnings {
		bw.WriteByte('[')
		bw.WriteString(warn.Entry)
		bw.WriteString("] ")
		bw.WriteString(warn.Message)
		bw.WriteByte('\n')
	}
	return bw.Flush()
}
