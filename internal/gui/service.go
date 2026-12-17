//go:build !nogui

package gui

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/plexusorg/IBConverter/internal/converter"
)

// editableLimit is the largest file shown in an editable text box. A bigger one is shown in the
// line viewer, which only asks for the lines in view.
const editableLimit = 256 << 10

// initialVirtualLines is how many lines a View carries, so the first screen needs no extra request.
const initialVirtualLines = 256

// maxLinesPerRequest is the most lines one GetLines call returns.
const maxLinesPerRequest = 1000

// maxShownWarnings is how many warnings the Warnings dialog lists. A longer list is also written
// to a log file.
const maxShownWarnings = 500

// Service holds the Go methods the frontend calls. It keeps the input, the latest result, and
// line indexes for both, so a huge file is never sent to the window in one piece.
type Service struct {
	window  application.Window
	lastDir string

	mu              sync.Mutex
	input           []byte
	inputIdx        *lineIndex
	name            string
	opts            converter.Options
	result          *converter.Result
	outputIdx       *lineIndex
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

// Convert converts text typed or pasted into the input box.
func (s *Service) Convert(text string, opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.inputIdx, s.name, s.opts = []byte(text), nil, "", opts
	return s.convert()
}

// SetOptions converts the current input again with different options.
func (s *Service) SetOptions(opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts = opts
	v := s.convert()
	v.Name = s.name
	if s.inputIdx != nil {
		v.InputVirtual = true
		v.InputLines = s.inputIdx.lines
	}
	return v
}

// Clear forgets the input and the result.
func (s *Service) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.inputIdx, s.name, s.result, s.outputIdx, s.warningsLogPath = nil, nil, "", nil, nil, ""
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
	result := s.result
	s.mu.Unlock()
	if result == nil {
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
	if err := os.WriteFile(path, result.YAML, 0o644); err != nil {
		return "", err
	}
	s.lastDir = filepath.Dir(path)
	return filepath.Base(path), nil
}

// OpenWarningsLog opens the warnings log in the system's app for text files, writing it first if
// it isn't there yet.
func (s *Service) OpenWarningsLog() error {
	s.mu.Lock()
	path := s.warningsLogPath
	res := s.result
	name := s.name
	s.mu.Unlock()

	if res == nil || len(res.Warnings) == 0 {
		return nil
	}
	if path == "" {
		var err error
		path, err = writeAutoWarningsLog(name, res)
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.result == res {
			s.warningsLogPath = path
		}
		s.mu.Unlock()
	}
	return application.Get().Browser.OpenFile(path)
}

// SaveWarningsLog asks where to save every warning and writes them there.
func (s *Service) SaveWarningsLog() (string, error) {
	s.mu.Lock()
	res := s.result
	name := s.name
	s.mu.Unlock()
	if res == nil || len(res.Warnings) == 0 {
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
	if err := writeWarningsLogToPath(path, res); err != nil {
		return "", err
	}
	s.lastDir = filepath.Dir(path)
	return filepath.Base(path), nil
}

// CopyOutput puts the whole converted file on the clipboard.
func (s *Service) CopyOutput() error {
	s.mu.Lock()
	result := s.result
	s.mu.Unlock()
	if result == nil {
		return nil
	}
	if !application.Get().Clipboard.SetText(string(result.YAML)) {
		return fmt.Errorf("the clipboard didn't accept the text")
	}
	return nil
}

// AccentColor returns the system accent color as a CSS color.
func (s *Service) AccentColor() string {
	return application.Get().Env.GetAccentColor()
}

// load reads a ban file and converts it.
func (s *Service) load(path string) (*View, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s.lastDir = filepath.Dir(path)

	// A big input goes in the line viewer, which needs an index of where its lines start.
	var inputIdx *lineIndex
	if len(data) > editableLimit {
		inputIdx = buildLineIndex(data)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.inputIdx, s.name = data, inputIdx, filepath.Base(path)
	v := s.convert()
	if inputIdx != nil {
		_, _, initial := inputIdx.Slice(0, initialVirtualLines)
		v.Input = initial
		v.InputVirtual = true
		v.InputLines = inputIdx.lines
	} else {
		v.Input = string(data)
	}
	v.Name = s.name
	return &v, nil
}

// convert converts s.input with s.opts. The caller holds s.mu.
func (s *Service) convert() View {
	s.result = nil
	s.outputIdx = nil
	s.warningsLogPath = ""
	if len(bytes.TrimSpace(s.input)) == 0 {
		return View{}
	}
	res, err := converter.Convert(s.input, s.opts)
	if err != nil {
		return View{Error: err.Error()}
	}
	s.result = res

	v := View{
		Summary:      "Converted " + res.Stats.Summary(),
		WarningCount: len(res.Warnings),
		Warnings:     make([]string, 0, min(len(res.Warnings), maxShownWarnings)),
	}

	// A big output gets a line index and a long list of warnings gets a log file, at the same time.
	var wg sync.WaitGroup
	if len(res.YAML) > editableLimit {
		wg.Go(func() {
			idx := buildLineIndex(res.YAML)
			s.outputIdx = idx
			_, _, initial := idx.Slice(0, initialVirtualLines)
			v.YAML = initial
			v.YAMLVirtual = true
			v.YAMLLines = idx.lines
		})
	} else {
		v.YAML = string(res.YAML)
	}
	if len(res.Warnings) > maxShownWarnings {
		wg.Go(func() {
			if path, err := writeAutoWarningsLog(s.name, res); err == nil {
				s.warningsLogPath = path
				v.WarningsLogPath = path
			}
		})
	}
	wg.Wait()

	if res.Format != converter.FormatUnknown {
		v.Format = string(res.Format)
	}
	if n := res.Stats.SkippedExpired; n > 0 {
		v.Summary += ", skipped " + converter.Plural(n, "expired ban", "expired bans")
	}
	for _, w := range res.Warnings[:min(len(res.Warnings), maxShownWarnings)] {
		v.Warnings = append(v.Warnings, fmt.Sprintf("[%s] %s", w.Entry, w.Message))
	}
	return v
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

func writeAutoWarningsLog(inputName string, res *converter.Result) (string, error) {
	dir := filepath.Join(os.TempDir(), "IBConverter")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, defaultLogFilename(inputName))
	if err := writeWarningsLogToPath(path, res); err != nil {
		return "", err
	}
	return path, nil
}

func writeWarningsLogToPath(path string, res *converter.Result) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	writeErr := converter.WriteWarningsLog(f, res)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}
