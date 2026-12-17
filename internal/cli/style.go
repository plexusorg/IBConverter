package cli

import (
	"io"
	"os"
)

// style colors text with ANSI escape codes, but only when it's going to a terminal.
// NO_COLOR (https://no-color.org) turns colors off.
type style struct{ on bool }

func styleFor(w io.Writer) style {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return style{}
	}
	f, ok := w.(*os.File)
	return style{on: ok && enableColor(f)}
}

func (s style) wrap(code, text string) string {
	if !s.on || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s style) bold(t string) string   { return s.wrap("1", t) }
func (s style) gray(t string) string   { return s.wrap("90", t) }
func (s style) red(t string) string    { return s.wrap("1;31", t) }
func (s style) green(t string) string  { return s.wrap("32", t) }
func (s style) yellow(t string) string { return s.wrap("1;33", t) }
func (s style) cyan(t string) string   { return s.wrap("36", t) }
