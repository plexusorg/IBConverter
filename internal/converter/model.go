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

// StreamOptions configures ConvertStream.
type StreamOptions struct {
	Options
	// MaxWarnings caps how many warnings are kept in StreamResult.Warnings.
	// If <= 0, all warnings are kept in memory.
	MaxWarnings int
	// OnWarning, if non-nil, is called for every warning in document order
	// (including warnings beyond MaxWarnings) so callers can stream them directly to a log file.
	OnWarning func(Warning) error
	// OnReset, if non-nil, is called if ConvertStream falls back to whole-file parsing after
	// emitting warnings, so a streaming warning log can be cleared before replaying from the start.
	OnReset func() error
}

// StreamResult summarizes a streaming conversion without holding the full YAML in memory.
type StreamResult struct {
	Format       Format
	Warnings     []Warning
	WarningCount int
	Stats        Stats
}

// WriteWarningLine writes a single warning line in the log format.
func WriteWarningLine(w *bufio.Writer, warn Warning) error {
	if err := w.WriteByte('['); err != nil {
		return err
	}
	if _, err := w.WriteString(warn.Entry); err != nil {
		return err
	}
	if _, err := w.WriteString("] "); err != nil {
		return err
	}
	if _, err := w.WriteString(warn.Message); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

// WriteWarningsSummary writes the conversion summary footer for a streamed warnings log.
func WriteWarningsSummary(w *bufio.Writer, format Format, stats Stats, warningCount int) error {
	if _, err := w.WriteString("\n---\n"); err != nil {
		return err
	}
	if format != FormatUnknown {
		if _, err := fmt.Fprintf(w, "Format: %s\n", format); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Converted: %s\n", stats.Summary()); err != nil {
		return err
	}
	if stats.SkippedExpired > 0 {
		if _, err := fmt.Fprintf(w, "Skipped expired: %s\n", Count(stats.SkippedExpired)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "Warnings: %s\n", Count(warningCount))
	return err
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
		if err := WriteWarningLine(bw, warn); err != nil {
			return err
		}
	}
	return bw.Flush()
}
