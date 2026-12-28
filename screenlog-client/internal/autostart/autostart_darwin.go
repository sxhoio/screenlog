//go:build darwin

package autostart

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const DefaultLabel = "com.screenlog.client"

// DarwinManager manages a macOS per-user LaunchAgent plist file.
type DarwinManager struct {
	label     string
	plistPath string
}

func newPlatformManager() Manager {
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, "Library", "LaunchAgents", DefaultLabel+".plist")
	return NewDarwinManager(DefaultLabel, p)
}

// NewDarwinManager constructs a manager pointing to a custom label/path (useful for tests).
func NewDarwinManager(label, plistPath string) *DarwinManager {
	if strings.TrimSpace(label) == "" {
		label = DefaultLabel
	}
	return &DarwinManager{label: label, plistPath: plistPath}
}

func (m *DarwinManager) Supported() bool { return true }
func (m *DarwinManager) Path() string    { return m.plistPath }

func (m *DarwinManager) Enabled() (bool, error) {
	if m.plistPath == "" {
		return false, errors.New("launch agent path is empty")
	}
	info, err := os.Stat(m.plistPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir(), nil
}

func (m *DarwinManager) SetEnabled(enabled bool, execPath string, args []string) error {
	if m.plistPath == "" {
		return errors.New("launch agent path is empty")
	}
	if !enabled {
		if err := os.Remove(m.plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove launch agent %s: %w", m.plistPath, err)
		}
		return nil
	}
	execPath = strings.TrimSpace(execPath)
	if execPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable path: %w", err)
		}
		execPath = exe
	}
	if err := os.MkdirAll(filepath.Dir(m.plistPath), 0o755); err != nil {
		return fmt.Errorf("create LaunchAgents dir: %w", err)
	}
	progArgs := make([]string, 0, 1+len(args))
	progArgs = append(progArgs, execPath)
	progArgs = append(progArgs, args...)
	content := renderPlist(m.label, progArgs)
	tmp := m.plistPath + ".tmp"
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		return fmt.Errorf("write launch agent temp file: %w", err)
	}
	if err := os.Rename(tmp, m.plistPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install launch agent: %w", err)
	}
	return nil
}

func renderPlist(label string, programArgs []string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	b.WriteString("\t<key>Label</key>\n\t<string>")
	_ = xml.EscapeText(&b, []byte(label))
	b.WriteString("</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, a := range programArgs {
		b.WriteString("\t\t<string>")
		_ = xml.EscapeText(&b, []byte(a))
		b.WriteString("</string>\n")
	}
	b.WriteString("\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<false/>\n")
	b.WriteString("\t<key>ProcessType</key>\n\t<string>Interactive</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}
