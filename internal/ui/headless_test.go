package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func keyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

// keyAlt builds the message a terminal produces for Alt+<char>.
func keyAlt(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}, Alt: true}
}

// TestHeadlessDrive exercises the whole UI state machine without a terminal:
// keys in, state and rendered output checked.
func TestHeadlessDrive(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "alphadir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "betaz.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	view := stripSGR(m.View())
	if !strings.Contains(view, "alphadir") {
		t.Errorf("view missing dir entry:\n%q", view)
	}
	if strings.Contains(view, "alphadir/") {
		t.Errorf("dir entry should not render trailing slash:\n%q", view)
	}
	if !strings.Contains(view, "betaz.txt") {
		t.Errorf("view missing file entry:\n%q", view)
	}
	// Verify detailed+ext and brief views plus panel footer also omit trailing "/".
	m.Update(keyRune('j')) // focus alphadir so footer renders it too
	for _, mode := range []int{viewDetailed, viewDetailedExt, viewBrief} {
		m.panels[0].viewMode = mode
		v := stripSGR(m.View())
		if !strings.Contains(v, "alphadir") {
			t.Errorf("view mode %d missing dir entry:\n%s", mode, v)
		}
		if strings.Contains(v, "alphadir/") {
			t.Errorf("view mode %d should not render trailing slash on dir:\n%s", mode, v)
		}
	}
	m.panels[0].viewMode = viewDetailed
	m.Update(keyRune('k')) // restore cursor to ".."
	if !strings.Contains(view, "Quit") {
		t.Errorf("view missing F-key bar:\n%q", view)
	}

	// Row 0 is "..", row 1 is "alphadir", row 2 is "betaz.txt".
	m.Update(keyRune('j')) // alphadir
	m.Update(keyRune('j')) // betaz.txt
	if got := m.panels[0].entries[m.panels[0].cursor].name; got != "betaz.txt" {
		t.Errorf("after j j cursor = %q, want betaz.txt", got)
	}

	// Back up onto alphadir and enter it.
	m.Update(keyRune('k'))
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if want := filepath.Join(dir, "alphadir"); m.panels[0].path != want {
		t.Errorf("after enter path = %q, want %q", m.panels[0].path, want)
	}

	// Backspace returns to parent and lands cursor on alphadir.
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if m.panels[0].path != dir {
		t.Errorf("after backspace path = %q, want %q", m.panels[0].path, dir)
	}
	if got := m.panels[0].entries[m.panels[0].cursor].name; got != "alphadir" {
		t.Errorf("after backspace cursor = %q, want alphadir", got)
	}

	// Tab switches the active panel.
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.active != 1 {
		t.Errorf("after tab active = %d, want 1", m.active)
	}

	// q quits: returns a cmd and empties the view.
	_, cmd := m.Update(keyRune('q'))
	if cmd == nil {
		t.Error("q did not produce a quit cmd")
	}
	if !m.quitting {
		t.Error("quitting not set")
	}
	if m.View() != "" {
		t.Error("view should be empty after quit")
	}
}
