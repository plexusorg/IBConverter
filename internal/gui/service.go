//go:build !nogui

package gui

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/plexusorg/IBConverter/internal/converter"
)

// editableLimit is the largest file shown in an editable text box. A bigger one is kept on
// disk and shown in the line viewer, which only reads the lines currently on screen.
const editableLimit = 256 << 10

// initialVirtualLines is how many lines a View carries, so the first screen needs no extra request.
const initialVirtualLines = 256

// maxLinesPerRequest is the most lines one GetLines call returns.
const maxLinesPerRequest = 1000

// maxShownWarnings is how many warnings the Warnings dialog lists. A longer list is streamed
// directly to a log file instead of accumulating in memory.
const maxShownWarnings = 500

// Service holds the Go methods the frontend calls. Small inputs live in memory for live
// editing; large files stream directly from disk to a temporary output file with sparse
// line indexes so RAM stays flat even for 100 MB+ files.
type Service struct {
	window  application.Window
	lastDir string

	mu              sync.Mutex
	input           []byte // set only for small in-memory inputs (<= editableLimit)
	inputFile       *os.File
	inputPath       string
	inputIdx        *lineIndex
	name            string
	opts            converter.Options
	smallYAML       []byte // set only when converted output <= editableLimit
	outputFile      *os.File
	outputPath      string
	outputIdx       *lineIndex
	streamRes       *converter.StreamResult
	warningsLogPath string
}

// LineSlice is a range of lines returned to the virtualized viewer.
type LineSlice struct {
	Start int    `json:"start"`
	Count int    `json:"count"`
	Text  string `json:"text"`
}

// View is what the window shows after a conversion.
type View struct {
	Input           string   `json:"input"`        // the whole input, or its first lines in the viewer
	InputVirtual    bool     `json:"inputVirtual"` // the input is shown in the line viewer
	InputLines      int      `json:"inputLines"`   // the input's line count, for the viewer
	Name            string   `json:"name"`         // the loaded file's name
	YAML            string   `json:"yaml"`         // the whole output, or its first lines in the viewer
	YAMLVirtual     bool     `json:"yamlVirtual"`  // the output is shown in the line viewer
	YAMLLines       int      `json:"yamlLines"`    // the output's line count, for the viewer
	Format          string   `json:"format"`
	Summary         string   `json:"summary"`
	Warnings        []string `json:"warnings"`
	WarningCount    int      `json:"warningCount"`
	WarningsLogPath string   `json:"warningsLogPath"`
	Error           string   `json:"error"`
}

// Close releases any open file handles and temporary output files.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeInputLocked()
	s.closeOutputLocked()
}

func (s *Service) closeInputLocked() {
	if s.inputFile != nil {
		s.inputFile.Close()
		s.inputFile = nil
	}
	s.inputPath = ""
	s.inputIdx = nil
	s.input = nil
}

func (s *Service) closeOutputLocked() {
	if s.outputFile != nil {
		s.outputFile.Close()
		s.outputFile = nil
	}
	if s.outputPath != "" {
		os.Remove(s.outputPath)
		s.outputPath = ""
	}
	s.outputIdx = nil
	s.smallYAML = nil
	s.streamRes = nil
	s.warningsLogPath = ""
}

// Convert converts text typed or pasted into the input box.
func (s *Service) Convert(text string, opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeInputLocked()
	s.input, s.name, s.opts = []byte(text), "", opts
	return s.convertLocked()
}

// SetOptions converts the current input again with different options.
func (s *Service) SetOptions(opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts = opts
	v := s.convertLocked()
	v.Name = s.name
	if s.inputIdx != nil {
		v.InputVirtual = true
		v.InputLines = s.inputIdx.lines
	}
	return v
}

// Clear forgets the input and the result, freeing any temporary files.
func (s *Service) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeInputLocked()
	s.closeOutputLocked()
	s.name = ""
}

// GetLines returns lines of the input or the output ("input" or "output") for the line viewer.
func (s *Service) GetLines(pane string, start, count int) LineSlice {
	s.mu.Lock()
	var idx *lineIndex
	switch pane {
	case "input":
		idx = s.inputIdx
	case "output":
		idx = s.outputIdx
	}
	s.mu.Unlock()

	if idx == nil || count <= 0 {
		return LineSlice{}
	}
	count = min(count, maxLinesPerRequest)
	actualStart, actualCount, text := idx.Slice(start, count)
	return LineSlice{
		Start: actualStart,
		Count: actualCount,
		Text:  text,
	}
}

// OpenFile asks for a ban file and converts it. It returns nil if the dialog was cancelled.
func (s *Service) OpenFile() (*View, error) {
	d := application.Get().Dialog.OpenFile().
		CanChooseFiles(true).
		AddFilter("Ban files", "*.yml;*.yaml;*.json").
		AddFilter("All files", "*.*").
		AttachToWindow(s.window)
	if s.lastDir != "" {
		d.SetDirectory(s.lastDir)
	}
	path, err := d.PromptForSingleSelection()
	if err != nil || path == "" {
		return nil, err
	}
	return s.load(path)
}

// SaveFile asks where to save the converted file and writes it there. It returns the
// file's name, or "" if the dialog was cancelled.
func (s *Service) SaveFile() (string, error) {
	s.mu.Lock()
	hasOutput := s.outputFile != nil || len(s.smallYAML) > 0
	s.mu.Unlock()
	if !hasOutput {
		return "", nil
	}
	d := application.Get().Dialog.SaveFile().
		SetFilename("indefbans.yml").
		AddFilter("YAML files", "*.yml;*.yaml").
		AttachToWindow(s.window)
	if s.lastDir != "" {
		d.SetDirectory(s.lastDir)
	}
	path, err := d.PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}

	s.mu.Lock()
	outPath := s.outputPath
	small := s.smallYAML
	s.mu.Unlock()

	if outPath != "" {
		if err := copyFileStream(outPath, path); err != nil {
			return "", err
		}
	} else if len(small) > 0 {
		if err := os.WriteFile(path, small, 0o644); err != nil {
			return "", err
		}
	} else {
		return "", nil
	}
	s.lastDir = filepath.Dir(path)
	return filepath.Base(path), nil
}

// OpenWarningsLog opens the warnings log in the system's app for text files, writing it first if
// it isn't there yet.
func (s *Service) OpenWarningsLog() error {
	s.mu.Lock()
	path := s.warningsLogPath
	res := s.streamRes
	name := s.name
	s.mu.Unlock()

	if res == nil || res.WarningCount == 0 {
		return nil
	}
	if path == "" {
		var err error
		path, err = writeSmallWarningsLogAuto(name, res)
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.streamRes == res {
			s.warningsLogPath = path
		}
		s.mu.Unlock()
	}
	return application.Get().Browser.OpenFile(path)
}

// SaveWarningsLog asks where to save every warning and writes them there.
func (s *Service) SaveWarningsLog() (string, error) {
	s.mu.Lock()
	res := s.streamRes
	logPath := s.warningsLogPath
	name := s.name
	s.mu.Unlock()
	if res == nil || res.WarningCount == 0 {
		return "", nil
	}
	d := application.Get().Dialog.SaveFile().
		SetFilename(defaultLogFilename(name)).
		AddFilter("Log files", "*.log;*.txt").
		AttachToWindow(s.window)
	if s.lastDir != "" {
		d.SetDirectory(s.lastDir)
	}
	path, err := d.PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	if logPath != "" {
		if err := copyFileStream(logPath, path); err != nil {
			return "", err
		}
	} else {
		if err := writeSmallWarningsLog(path, res); err != nil {
			return "", err
		}
	}
	s.lastDir = filepath.Dir(path)
	return filepath.Base(path), nil
}

// CopyOutput puts the whole converted file on the clipboard.
func (s *Service) CopyOutput() error {
	s.mu.Lock()
	outPath := s.outputPath
	small := s.smallYAML
	s.mu.Unlock()

	var text string
	switch {
	case outPath != "":
		data, err := os.ReadFile(outPath)
		if err != nil {
			return err
		}
		text = string(data)
	case len(small) > 0:
		text = string(small)
	default:
		return nil
	}
	if !application.Get().Clipboard.SetText(text) {
		return fmt.Errorf("the clipboard didn't accept the text")
	}
	return nil
}

// AccentColor returns the system accent color as a CSS color.
func (s *Service) AccentColor() string {
	return application.Get().Env.GetAccentColor()
}

// load opens a ban file and converts it. Small files load into memory for live editing;
// large files stay on disk and stream directly to a temporary output file.
func (s *Service) load(path string) (*View, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	s.lastDir = filepath.Dir(path)

	if fi.Size() <= editableLimit {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closeInputLocked()
		s.input, s.name = data, filepath.Base(path)
		v := s.convertLocked()
		v.Input = string(data)
		v.Name = s.name
		return &v, nil
	}

	// Large file: keep it on disk and build a sparse line index with a 256 KB buffer.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	inputIdx, err := buildFileLineIndex(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeInputLocked()
	s.inputFile = f
	s.inputPath = path
	s.inputIdx = inputIdx
	s.name = filepath.Base(path)

	v := s.convertLocked()
	_, _, initial := inputIdx.Slice(0, initialVirtualLines)
	v.Input = initial
	v.InputVirtual = true
	v.InputLines = inputIdx.lines
	v.Name = s.name
	return &v, nil
}

// convertLocked converts the current input (either in-memory bytes or on-disk file) with s.opts.
// The caller holds s.mu.
func (s *Service) convertLocked() View {
	s.closeOutputLocked()

	if s.inputFile == nil && len(bytes.TrimSpace(s.input)) == 0 {
		return View{}
	}

	// Open a separate read handle for streaming so concurrent GetLines ReadAt calls never race
	// with the streaming reader's seek position.
	var reader io.Reader
	var streamInFile *os.File
	if s.inputFile != nil {
		f, err := os.Open(s.inputPath)
		if err != nil {
			return View{Error: err.Error()}
		}
		streamInFile = f
		reader = f
		defer streamInFile.Close()
	} else {
		reader = bytes.NewReader(s.input)
	}

	// Small in-memory input: convert directly into a small buffer unless output grows large.
	if s.inputFile == nil {
		var outBuf bytes.Buffer
		wlog := newGUIWarningLog(s.name)
		defer wlog.abort()

		sr, err := converter.ConvertStream(reader, &outBuf, converter.StreamOptions{
			Options:     s.opts,
			MaxWarnings: maxShownWarnings,
			OnWarning:   wlog.write,
			OnReset:     wlog.reset,
		})
		if err != nil {
			return View{Error: err.Error()}
		}
		logPath := wlog.finish(sr)
		s.streamRes = sr
		s.warningsLogPath = logPath

		v := buildViewMeta(sr, logPath)
		yamlBytes := outBuf.Bytes()
		if len(yamlBytes) > editableLimit {
			var b lineIndexBuilder
			b.Feed(yamlBytes)
			idx := b.FinishBytes(yamlBytes)
			s.outputIdx = idx
			s.smallYAML = yamlBytes
			_, _, initial := idx.Slice(0, initialVirtualLines)
			v.YAML = initial
			v.YAMLVirtual = true
			v.YAMLLines = idx.lines
		} else {
			s.smallYAML = yamlBytes
			v.YAML = string(yamlBytes)
		}
		return v
	}

	// Large file: stream directly to a temporary output file, indexing output lines on the fly.
	tempDir := filepath.Join(os.TempDir(), "IBConverter")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return View{Error: err.Error()}
	}
	tmpOut, err := os.CreateTemp(tempDir, "output-*.yml")
	if err != nil {
		return View{Error: err.Error()}
	}
	tmpOutPath := tmpOut.Name()

	idxWriter := &indexingFileWriter{file: tmpOut}
	wlog := newGUIWarningLog(s.name)
	defer wlog.abort()

	sr, err := converter.ConvertStream(reader, idxWriter, converter.StreamOptions{
		Options:     s.opts,
		MaxWarnings: maxShownWarnings,
		OnWarning:   wlog.write,
		OnReset:     wlog.reset,
	})
	if err != nil {
		tmpOut.Close()
		os.Remove(tmpOutPath)
		return View{Error: err.Error()}
	}

	outSize := idxWriter.builder.offset
	logPath := wlog.finish(sr)
	s.streamRes = sr
	s.warningsLogPath = logPath

	v := buildViewMeta(sr, logPath)

	if outSize <= editableLimit {
		// Output turned out small (e.g. many expired bans skipped): load into textarea and drop temp file.
		data := make([]byte, outSize)
		_, rerr := tmpOut.ReadAt(data, 0)
		tmpOut.Close()
		os.Remove(tmpOutPath)
		if rerr != nil && rerr != io.EOF {
			return View{Error: rerr.Error()}
		}
		s.smallYAML = data
		v.YAML = string(data)
		return v
	}

	outIdx := idxWriter.builder.FinishFile(tmpOut, outSize)
	s.outputFile = tmpOut
	s.outputPath = tmpOutPath
	s.outputIdx = outIdx

	_, _, initial := outIdx.Slice(0, initialVirtualLines)
	v.YAML = initial
	v.YAMLVirtual = true
	v.YAMLLines = outIdx.lines
	return v
}

func buildViewMeta(sr *converter.StreamResult, logPath string) View {
	v := View{
		Summary:         "Converted " + sr.Stats.Summary(),
		WarningCount:    sr.WarningCount,
		Warnings:        make([]string, 0, len(sr.Warnings)),
		WarningsLogPath: logPath,
	}
	if sr.Format != converter.FormatUnknown {
		v.Format = string(sr.Format)
	}
	if n := sr.Stats.SkippedExpired; n > 0 {
		v.Summary += ", skipped " + converter.Plural(n, "expired ban", "expired bans")
	}
	for _, w := range sr.Warnings {
		v.Warnings = append(v.Warnings, fmt.Sprintf("[%s] %s", w.Entry, w.Message))
	}
	return v
}

type guiWarningLog struct {
	inputName string
	path      string
	seen      int
	buffered  []converter.Warning
	file      *os.File
	bw        *bufio.Writer
	err       error
}

func newGUIWarningLog(inputName string) *guiWarningLog {
	return &guiWarningLog{inputName: inputName}
}

func (l *guiWarningLog) write(w converter.Warning) error {
	if l.err != nil {
		return nil
	}
	l.seen++
	if l.file == nil {
		if l.seen <= maxShownWarnings {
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

func (l *guiWarningLog) open() error {
	dir := filepath.Join(os.TempDir(), "IBConverter")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, defaultLogFilename(l.inputName))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	if _, err := bw.WriteString("IBConverter warnings log\n\n"); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	for _, w := range l.buffered {
		if err := converter.WriteWarningLine(bw, w); err != nil {
			f.Close()
			os.Remove(path)
			return err
		}
	}
	l.buffered = nil
	l.path = path
	l.file = f
	l.bw = bw
	return nil
}

func (l *guiWarningLog) reset() error {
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

func (l *guiWarningLog) finish(sr *converter.StreamResult) string {
	if l.file == nil {
		return ""
	}
	if l.err == nil {
		l.err = converter.WriteWarningsSummary(l.bw, sr.Format, sr.Stats, sr.WarningCount)
	}
	if l.err == nil {
		l.err = l.bw.Flush()
	}
	closeErr := l.file.Close()
	l.file = nil
	l.bw = nil
	if l.err != nil || closeErr != nil {
		return ""
	}
	return l.path
}

func (l *guiWarningLog) abort() {
	if l.file != nil {
		l.file.Close()
		l.file = nil
		if l.path != "" {
			os.Remove(l.path)
		}
	}
}

func defaultLogFilename(inputName string) string {
	if inputName == "" {
		return "ibconverter-warnings.log"
	}
	stem := strings.TrimSuffix(inputName, filepath.Ext(inputName))
	if stem == "" {
		return "ibconverter-warnings.log"
	}
	return stem + "-warnings.log"
}

func writeSmallWarningsLogAuto(inputName string, sr *converter.StreamResult) (string, error) {
	dir := filepath.Join(os.TempDir(), "IBConverter")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, defaultLogFilename(inputName))
	if err := writeSmallWarningsLog(path, sr); err != nil {
		return "", err
	}
	return path, nil
}

func writeSmallWarningsLog(path string, sr *converter.StreamResult) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	res := &converter.Result{
		Format:   sr.Format,
		Warnings: sr.Warnings,
		Stats:    sr.Stats,
	}
	writeErr := converter.WriteWarningsLog(f, res)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func copyFileStream(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	_, copyErr := io.CopyBuffer(dst, src, buf)
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
