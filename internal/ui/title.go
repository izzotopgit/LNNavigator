package ui

import (
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// shortenHomePath replaces a leading home directory prefix with "~"
// (including local archive paths like "/home/user/pack.zip:/sub"),
// leaving sibling paths ("/home/user2") and remote URIs untouched.
func shortenHomePath(p, home string) string {
	if home == "" {
		return p
	}
	cleanHome := filepath.Clean(home)
	if cleanHome == "" || cleanHome == string(filepath.Separator) || cleanHome == "." {
		return p
	}
	if p == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(p, prefix) {
		return "~" + p[len(cleanHome):]
	}
	return p
}

// sanitizeWindowTitle strips C0/C1 control characters so a filename
// containing ESC, BEL, or newlines cannot break out of an OSC 2 title.
func sanitizeWindowTitle(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

// windowTitle returns the terminal window title for the current UI state:
// the open viewer/editor path if active, otherwise the active panel path.
func (m *model) windowTitle() string {
	var raw string
	if m.viewer != nil {
		raw = m.viewer.titlePath()
	} else {
		raw = m.panels[m.active].displayPath()
	}
	return sanitizeWindowTitle(shortenHomePath(raw, m.homeDir))
}

// syncWindowTitle emits tea.SetWindowTitle whenever the active path
// changes, avoiding redundant OSC 2 writes on unrelated keystrokes.
func (m *model) syncWindowTitle(cmd tea.Cmd) tea.Cmd {
	if m.quitting {
		return cmd
	}
	title := m.windowTitle()
	if title == "" || title == m.lastTitle {
		return cmd
	}
	m.lastTitle = title
	titleCmd := tea.SetWindowTitle(title)
	if cmd == nil {
		return titleCmd
	}
	return tea.Batch(cmd, titleCmd)
}
