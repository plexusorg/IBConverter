//go:build !nogui

package gui

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/plexusorg/IBConverter/internal/converter"
)

// Service holds the Go methods the frontend calls.
type Service struct {
	window  application.Window
	lastDir string
}

// File is a ban file read from disk.
type File struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Conversion is the result of converting the input box. Error is set instead of the
// other fields when the input couldn't be converted.
type Conversion struct {
	YAML     string   `json:"yaml"`
	Format   string   `json:"format"`
	Summary  string   `json:"summary"`
	Warnings []string `json:"warnings"`
	Error    string   `json:"error"`
}

// Convert converts the text in the input box.
func (s *Service) Convert(input string, opts converter.Options) Conversion {
	res, err := converter.Convert([]byte(input), opts)
	if err != nil {
		return Conversion{Error: err.Error()}
	}
	c := Conversion{
		YAML:     res.YAML,
		Summary:  "Converted " + res.Stats.Summary(),
		Warnings: []string{},
	}
	if res.Format != converter.FormatUnknown {
		c.Format = string(res.Format)
	}
	if n := res.Stats.SkippedExpired; n > 0 {
		c.Summary += ", skipped " + converter.Plural(n, "expired ban", "expired bans")
	}
	for _, w := range res.Warnings {
		c.Warnings = append(c.Warnings, fmt.Sprintf("[%s] %s", w.Entry, w.Message))
	}
	return c
}

// OpenFile asks for a ban file and reads it. It returns nil if the dialog was cancelled.
func (s *Service) OpenFile() (*File, error) {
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
func (s *Service) SaveFile(content string) (string, error) {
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
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	s.lastDir = filepath.Dir(path)
	return filepath.Base(path), nil
}

// AccentColor returns the system accent color as a CSS color.
func (s *Service) AccentColor() string {
	return application.Get().Env.GetAccentColor()
}

func (s *Service) load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s.lastDir = filepath.Dir(path)
	return &File{Name: filepath.Base(path), Text: string(data)}, nil
}
