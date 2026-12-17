package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/plexusorg/IBConverter/internal/converter"
)

// VersionInfo holds the version, commit, and build date set with -ldflags. Version is a
// release's tag ("v1.0.0"), "canary" for a CI build of master, or "dev" for a local build.
type VersionInfo struct {
	Version string
	Commit  string
	Date    string
}

// Name is the version as people see it: "v1.0.0", "Canary 0bde696", or "Dev".
func (v VersionInfo) Name() string {
	switch v.Version {
	case "", "dev":
		return "Dev"
	case "canary":
		if v.Commit == "" || v.Commit == "none" {
			return "Canary"
		}
		return "Canary " + v.Commit
	default:
		return v.Version
	}
}

func (v VersionInfo) String() string {
	s := "IBConverter " + v.Name()
	if v.Date != "" && v.Date != "unknown" {
		s += ", built " + v.Date
	}
	return s
}

// Run runs the CLI and returns the exit code. With no arguments, it converts stdin
// to stdout if something is piped in, and otherwise opens the GUI.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, launchGUI func() error, ver VersionInfo) int {
	if len(args) == 0 {
		if isStdinPiped(stdin) {
			return runConvert(convertConfig{
				inputPath: "-",
				toStdout:  true,
			}, stdin, stdout, stderr)
		}
		if launchGUI != nil {
			if err := launchGUI(); err != nil {
				printError(stderr, "couldn't open the GUI: %v", err)
				return 1
			}
			return 0
		}
		printUsage(stderr, ver)
		return 1
	}

	var cfg convertConfig
	var showVersion bool
	var showHelp bool
	var openGUI bool

	fs := flag.NewFlagSet("IBConverter", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&cfg.inputPath, "i", "", "input file, or '-' for stdin")
	fs.StringVar(&cfg.inputPath, "input", "", "input file, or '-' for stdin")
	fs.StringVar(&cfg.outputPath, "o", "", "output file, or '-' for stdout (default: indefbans.yml)")
	fs.StringVar(&cfg.outputPath, "output", "", "output file, or '-' for stdout (default: indefbans.yml)")
	fs.BoolVar(&cfg.toStdout, "stdout", false, "write the result to stdout")
	fs.BoolVar(&cfg.force, "f", false, "allow the output to overwrite the input file")
	fs.BoolVar(&cfg.force, "force", false, "allow the output to overwrite the input file")
	fs.BoolVar(&cfg.opts.NumericLabels, "numeric-labels", false, "label bans 0, 1, 2, ... instead of by username")
	fs.BoolVar(&cfg.opts.IncludeExpired, "include-expired", false, "keep bans that have already expired")
	fs.BoolVar(&cfg.opts.KeepInvalidIPs, "keep-invalid-ips", false, "keep IPs that Plex can't read instead of skipping them")
	fs.BoolVar(&cfg.opts.NoHeader, "no-header", false, "leave out the comment block at the top of the file")
	fs.StringVar(&cfg.warningsLog, "warnings-log", "", "save every warning to a file")
	fs.BoolVar(&cfg.quiet, "q", false, "don't print the summary or warnings")
	fs.BoolVar(&cfg.quiet, "quiet", false, "don't print the summary or warnings")
	fs.BoolVar(&openGUI, "gui", false, "open the GUI")
	fs.BoolVar(&showVersion, "v", false, "print the version")
	fs.BoolVar(&showVersion, "version", false, "print the version")
	fs.BoolVar(&showHelp, "h", false, "show help")
	fs.BoolVar(&showHelp, "help", false, "show help")

	positional, err := parseFlags(fs, args)
	if err != nil {
		printError(stderr, "%v", err)
		printHint(stderr)
		return 2
	}

	if showHelp {
		printUsage(stdout, ver)
		return 0
	}

	if showVersion {
		fmt.Fprintln(stdout, ver.String())
		return 0
	}

	if openGUI {
		if launchGUI == nil {
			printError(stderr, "this build doesn't include the GUI")
			return 1
		}
		if err := launchGUI(); err != nil {
			printError(stderr, "couldn't open the GUI: %v", err)
			return 1
		}
		return 0
	}

	if cfg.inputPath == "" && len(positional) > 0 {
		cfg.inputPath = positional[0]
		positional = positional[1:]
	}
	if cfg.outputPath == "" && len(positional) > 0 {
		cfg.outputPath = positional[0]
		positional = positional[1:]
	}
	if len(positional) > 0 {
		printError(stderr, "unexpected extra arguments: %s", strings.Join(positional, " "))
		printHint(stderr)
		return 2
	}

	if cfg.inputPath == "" {
		if isStdinPiped(stdin) {
			cfg.inputPath = "-"
			if cfg.outputPath == "" {
				cfg.toStdout = true
			}
		} else {
			printError(stderr, "no input file given. Pass a file, '-' for stdin, or --gui.")
			printHint(stderr)
			return 2
		}
	}

	if cfg.outputPath == "-" {
		cfg.toStdout = true
	}
	if cfg.outputPath == "" && !cfg.toStdout {
		if cfg.inputPath == "-" {
			cfg.toStdout = true
		} else {
			cfg.outputPath = "indefbans.yml"
		}
	}

	return runConvert(cfg, stdin, stdout, stderr)
}

// parseFlags parses flags wherever they appear, so "in.yml -o out.yml" works the same as
// "-o out.yml in.yml", and returns the other arguments in order. Everything after "--" is
// taken as a file name.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for i, a := range args {
		if a == "--" {
			args, rest = args[:i], args[i+1:]
			break
		}
	}
	var positional []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	return append(positional, rest...), nil
}

type convertConfig struct {
	inputPath   string
	outputPath  string
	warningsLog string
	toStdout    bool
	force       bool
	quiet       bool
	opts        converter.Options
}

func runConvert(cfg convertConfig, stdin io.Reader, stdout, stderr io.Writer) int {
	if !cfg.toStdout {
		if err := checkOutputSafety(cfg.inputPath, cfg.outputPath, cfg.force); err != nil {
			printError(stderr, "%v", err)
			return 1
		}
	}

	var in io.Reader
	var inFile *os.File
	if cfg.inputPath == "-" {
		in = stdin
	} else {
		f, err := os.Open(cfg.inputPath)
		if err != nil {
			printError(stderr, "couldn't read %s: %v", cfg.inputPath, unwrapPath(err))
			return 1
		}
		inFile = f
		in = f
	}
	closeInput := func() {
		if inFile != nil {
			inFile.Close()
			inFile = nil
		}
	}
	defer closeInput()

	var out io.Writer
	var tmpFile *os.File
	var tmpPath string
	if cfg.toStdout {
		out = stdout
	} else {
		dir := filepath.Dir(cfg.outputPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				printError(stderr, "couldn't create %s: %v", dir, unwrapPath(err))
				return 1
			}
		} else {
			dir = "."
		}
		f, err := os.CreateTemp(dir, ".ibconverter-*.tmp")
		if err != nil {
			printError(stderr, "couldn't write %s: %v", cfg.outputPath, unwrapPath(err))
			return 1
		}
		tmpFile = f
		tmpPath = f.Name()
		out = f
	}
	cleanupTmp := func() {
		if tmpFile != nil {
			tmpFile.Close()
			tmpFile = nil
		}
		if tmpPath != "" {
			os.Remove(tmpPath)
			tmpPath = ""
		}
	}
	defer cleanupTmp()

	// Stream warnings straight to a log file once there are more than maxShownWarnings
	// (or from the very first warning when --warnings-log is passed), so huge warning lists
	// never accumulate in memory.
	wlog := newCLIWarningLog(cfg)
	defer wlog.abort()

	res, err := converter.ConvertStream(in, out, converter.StreamOptions{
		Options:     cfg.opts,
		MaxWarnings: maxShownWarnings,
		OnWarning:   wlog.write,
		OnReset:     wlog.reset,
	})
	if err != nil {
		printError(stderr, "couldn't convert the file: %v", err)
		return 1
	}

	// Close the input before renaming so --force overwriting the input file works on Windows.
	closeInput()

	if tmpFile != nil {
		if err := tmpFile.Close(); err != nil {
			printError(stderr, "couldn't write %s: %v", cfg.outputPath, unwrapPath(err))
			return 1
		}
		tmpFile = nil
		_ = os.Chmod(tmpPath, 0o644)
		if err := os.Rename(tmpPath, cfg.outputPath); err != nil {
			printError(stderr, "couldn't write %s: %v", cfg.outputPath, unwrapPath(err))
			return 1
		}
		tmpPath = ""
	}

	logPath, logErr := wlog.finish(res)

	if !cfg.quiet {
		// If the YAML is going to stdout, print the summary to stderr so it stays out of the output.
		if cfg.toStdout {
			printSummary(stderr, res, "", logPath, logErr)
		} else {
			printSummary(stdout, res, cfg.outputPath, logPath, logErr)
		}
	} else if logErr != nil {
		printError(stderr, "couldn't save the warnings: %v", unwrapPath(logErr))
	}

	return 0
}

type cliWarningLog struct {
	targetPath string
	threshold  int // open once warning count exceeds threshold (0 for explicit --warnings-log)
	enabled    bool

	seen     int
	buffered []converter.Warning
	file     *os.File
	bw       *bufio.Writer
	err      error
}

func newCLIWarningLog(cfg convertConfig) *cliWarningLog {
	if cfg.warningsLog != "" {
		return &cliWarningLog{
			targetPath: cfg.warningsLog,
			threshold:  0,
			enabled:    true,
		}
	}
	if cfg.quiet {
		return &cliWarningLog{}
	}
	path := defaultWarningsLogPath(cfg.outputPath)
	if cfg.toStdout {
		path = filepath.Join(os.TempDir(), "ibconverter-warnings.log")
	}
	return &cliWarningLog{
		targetPath: path,
		threshold:  maxShownWarnings,
		enabled:    true,
	}
}

func (l *cliWarningLog) write(w converter.Warning) error {
	if !l.enabled || l.err != nil {
		return nil
	}
	l.seen++
	if l.file == nil {
		if l.seen <= l.threshold {
			l.buffered = append(l.buffered, converter.Warning{
				Entry:   strings.Clone(w.Entry),
				Message: strings.Clone(w.Message),
			})
			return nil
		}
		if err := l.open(); err != nil {
			l.err = err
			l.buffered = nil
			return nil
		}
	}
	if err := converter.WriteWarningLine(l.bw, w); err != nil {
		l.err = err
	}
	return nil
}

func (l *cliWarningLog) open() error {
	if dir := filepath.Dir(l.targetPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	f, err := os.Create(l.targetPath)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	if _, err := bw.WriteString("IBConverter warnings log\n\n"); err != nil {
		f.Close()
		os.Remove(l.targetPath)
		return err
	}
	for _, w := range l.buffered {
		if err := converter.WriteWarningLine(bw, w); err != nil {
			f.Close()
			os.Remove(l.targetPath)
			return err
		}
	}
	l.buffered = nil
	l.file = f
	l.bw = bw
	return nil
}

func (l *cliWarningLog) reset() error {
	l.seen = 0
	l.buffered = l.buffered[:0]
	if l.file != nil {
		l.bw.Reset(l.file)
		_ = l.file.Truncate(0)
		_, _ = l.file.Seek(0, io.SeekStart)
		_, _ = l.bw.WriteString("IBConverter warnings log\n\n")
	}
	return nil
}

func (l *cliWarningLog) finish(res *converter.StreamResult) (string, error) {
	if l.file == nil {
		return "", l.err
	}
	if l.err == nil {
		l.err = converter.WriteWarningsSummary(l.bw, res.Format, res.Stats, res.WarningCount)
	}
	if l.err == nil {
		l.err = l.bw.Flush()
	}
	closeErr := l.file.Close()
	l.file = nil
	l.bw = nil
	if l.err != nil {
		return "", l.err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return l.targetPath, nil
}

func (l *cliWarningLog) abort() {
	if l.file != nil {
		l.file.Close()
		l.file = nil
		os.Remove(l.targetPath)
	}
}

func defaultWarningsLogPath(outputPath string) string {
	ext := filepath.Ext(outputPath)
	base := strings.TrimSuffix(outputPath, ext)
	if base == "" {
		return "ibconverter-warnings.log"
	}
	return base + "-warnings.log"
}

func printSummary(w io.Writer, res *converter.StreamResult, savedTo, logPath string, logErr error) {
	st := styleFor(w)
	row := func(label, value string) {
		fmt.Fprintf(w, "%s  %s\n", st.gray(fmt.Sprintf("%-9s", label)), value)
	}
	row("Format", string(res.Format))
	row("Converted", res.Stats.Summary())
	if n := res.Stats.SkippedExpired; n > 0 {
		row("Skipped", converter.Plural(n, "expired ban", "expired bans")+st.gray(" (--include-expired keeps them)"))
	}
	if savedTo != "" {
		row("Saved to", st.green(savedTo))
	}
	if logPath != "" {
		row("Warnings", st.yellow(logPath))
	}

	if res.WarningCount == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s\n", st.yellow(converter.Plural(res.WarningCount, "warning", "warnings")))
	shown := res.Warnings[:min(len(res.Warnings), maxShownWarnings)]
	width := 0
	for _, warn := range shown {
		width = max(width, utf8.RuneCountInString(warn.Entry))
	}
	width = min(width, 24)
	for _, warn := range shown {
		pad := max(0, width-utf8.RuneCountInString(warn.Entry))
		fmt.Fprintf(w, "  %s%s  %s\n", st.cyan(warn.Entry), strings.Repeat(" ", pad), warn.Message)
	}
	if more := res.WarningCount - len(shown); more > 0 {
		fmt.Fprintf(w, "  %s\n", st.gray("...and "+converter.Count(more)+" more"))
	}
	if logErr != nil {
		fmt.Fprintf(w, "  %s\n", st.red("couldn't save the warnings: "+unwrapPath(logErr).Error()))
	}
}

// maxShownWarnings is how many warnings the summary lists. A huge file can have hundreds of
// thousands, and nobody reads past the first screenful.
const maxShownWarnings = 50

func printError(w io.Writer, format string, args ...any) {
	fmt.Fprintf(w, "%s %s\n", styleFor(w).red("Error:"), fmt.Sprintf(format, args...))
}

func printHint(w io.Writer) {
	fmt.Fprintln(w, styleFor(w).gray("Run IBConverter --help to see how to use it."))
}

// unwrapPath drops the operation and path from file errors, since the messages that
// use them already name the file.
func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func checkOutputSafety(inputPath, outputPath string, force bool) error {
	if force {
		return nil
	}
	if inputPath != "" && inputPath != "-" {
		inAbs, errIn := filepath.Abs(inputPath)
		outAbs, errOut := filepath.Abs(outputPath)
		if errIn == nil && errOut == nil && samePath(inAbs, outAbs) {
			return fmt.Errorf("%q is the input file; pick a different output path with -o, or pass --force to overwrite it", outputPath)
		}
	}
	return nil
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	// Catches paths that only differ by case on Windows and macOS.
	fiA, errA := os.Stat(a)
	fiB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(fiA, fiB)
	}
	return false
}

func isStdinPiped(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return r != nil
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) == 0
}

func printUsage(w io.Writer, ver VersionInfo) {
	st := styleFor(w)
	name, details, _ := strings.Cut(ver.String(), " ")
	fmt.Fprintf(w, "%s %s\n", st.red(name), st.gray(details))
	fmt.Fprint(w, `Converts a TotalFreedomMod ban file to Plex's indefbans.yml.

Works with permban.yml, permbans.yml, indefinitebans.yml, and permbans.json
from TotalFreedomMod and its forks. The format is detected automatically.
`)

	table := func(title string, rows [][2]string) {
		fmt.Fprintf(w, "\n%s\n", st.bold(title))
		width := 0
		for _, r := range rows {
			width = max(width, len(r[0]))
		}
		for _, r := range rows {
			fmt.Fprintf(w, "  %s%s  %s\n", st.cyan(r[0]), strings.Repeat(" ", width-len(r[0])), r[1])
		}
	}
	table("Usage:", [][2]string{
		{"IBConverter", "Open the GUI (or convert stdin if it's piped)"},
		{"IBConverter [flags] <input> [output]", "Convert a file"},
		{"IBConverter --gui", "Open the GUI"},
	})
	table("Flags:", [][2]string{
		{"-i, --input <path>", "Input file, or '-' for stdin"},
		{"-o, --output <path>", "Output file, or '-' for stdout (default: indefbans.yml)"},
		{"    --stdout", "Write the result to stdout"},
		{"-f, --force", "Allow the output to overwrite the input file"},
		{"    --numeric-labels", "Label bans 0, 1, 2, ... instead of by username"},
		{"    --include-expired", "Keep bans that have already expired"},
		{"    --keep-invalid-ips", "Keep IPs that Plex can't read instead of skipping them"},
		{"    --no-header", "Leave out the comment block at the top of the file"},
		{"    --warnings-log <path>", "Save every warning to a file (done for you when there are over 50)"},
		{"-q, --quiet", "Don't print the summary or warnings"},
		{"    --gui", "Open the GUI"},
		{"-v, --version", "Print the version"},
		{"-h, --help", "Show this help"},
	})

	fmt.Fprintf(w, "\n%s\n", st.bold("Examples:"))
	for _, e := range []string{
		"IBConverter indefinitebans.yml",
		"IBConverter -o plugins/Plex/indefbans.yml permbans.json",
		"cat permbans.yml | IBConverter > indefbans.yml",
	} {
		fmt.Fprintf(w, "  %s\n", e)
	}
}
