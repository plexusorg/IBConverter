//go:build !nogui

package gui

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/plexusorg/IBConverter/internal/converter"
)

// previewSize is the most text the window puts in a text box. More than that makes the box
// slow, so a bigger file shows its beginning, and Save and Copy still use all of it.
const previewSize = 1 << 20

// maxShownWarnings is how many warnings the Warnings dialog lists.
const maxShownWarnings = 500

// Service holds the Go methods the frontend calls. It keeps the input and the latest result,
// so a big file is never sent through the window to be converted, saved, or copied.
type Service struct {
	window  application.Window
	lastDir string

	mu     sync.Mutex
	input  []byte
	name   string
	opts   converter.Options
	result *converter.Result
}

// View is what the window shows after a conversion.
type View struct {
	Input        string   `json:"input"`        // for a loaded file: what the input box shows
	InputPreview bool     `json:"inputPreview"` // the file is too big to show or edit in full
	Name         string   `json:"name"`         // the loaded file's name
	Size         string   `json:"size"`         // the loaded file's size, like "5.2 MB"
	YAML         string   `json:"yaml"`
	YAMLPreview  bool     `json:"yamlPreview"`
	Format       string   `json:"format"`
	Summary      string   `json:"summary"`
	Warnings     []string `json:"warnings"`
	WarningCount int      `json:"warningCount"`
	Error        string   `json:"error"`
}

// Convert converts text typed or pasted into the input box.
func (s *Service) Convert(text string, opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.name, s.opts = []byte(text), "", opts
	return s.convert()
}

// SetOptions converts the current input again with different options.
func (s *Service) SetOptions(opts converter.Options) View {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts = opts
	v := s.convert()
	v.Name = s.name
	return v
}

// Clear forgets the input and the result.
func (s *Service) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.name, s.result = nil, "", nil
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
	if err := os.WriteFile(path, []byte(result.YAML), 0o644); err != nil {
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
	if !application.Get().Clipboard.SetText(result.YAML) {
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

	s.mu.Lock()
	defer s.mu.Unlock()
	s.input, s.name = data, filepath.Base(path)
	v := s.convert()
	v.Input, v.InputPreview = preview(string(data))
	v.Name = s.name
	v.Size = fileSize(len(data))
	return &v, nil
}

// convert converts s.input with s.opts. The caller holds s.mu.
func (s *Service) convert() View {
	s.result = nil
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
	v.YAML, v.YAMLPreview = preview(res.YAML)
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

// preview returns text whole if it fits in a text box, and otherwise its first lines and true.
func preview(text string) (string, bool) {
	if len(text) <= previewSize {
		return text, false
	}
	cut := strings.LastIndexByte(text[:previewSize], '\n') + 1
	if cut == 0 {
		// One enormous line: cut at the size, but not through the middle of a character.
		cut = previewSize
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
	}
	return text[:cut], true
}

// fileSize formats a size in bytes, like "840 KB" or "5.2 MB".
func fileSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}
