package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// viewerFixture builds a model whose active panel lists one directory
// containing files, with the cursor placed on the first real entry
// (skipping synthetic "..").
func viewerFixture(t *testing.T, files map[string]string) (*model, string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	if len(m.panels[0].entries) > 1 && m.panels[0].entries[0].isParent {
		m.panels[0].cursor = 1
	}
	return m, dir
}

func TestViewerOpenReadOnly(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{"a.txt": "line one\nline two\nline three\n"})

	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.rw {
		t.Fatal("F3 must open read-only viewer")
	}
	view := stripSGR(m.View())
	for _, want := range []string{"a.txt", "[view]", "line one", "line two", "line three", "Close"} {
		if !strings.Contains(view, want) {
			t.Fatalf("viewer view missing %q:\n%s", want, view)
		}
	}
	lines := strings.Split(m.View(), "\n")
	if len(lines) != 10 {
		t.Fatalf("viewer height = %d, want 10", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("viewer row %d width = %d, want 80", i, vw)
		}
	}

	drive(m, keyType(tea.KeyEsc))
	if m.viewer != nil {
		t.Fatal("esc did not close the viewer")
	}
	if !strings.Contains(stripSGR(m.View()), "Copy") {
		t.Fatal("panel screen did not come back after closing viewer")
	}
}

func TestViewerViewNavigation(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.WriteString("row ")
		sb.WriteString(strings.Repeat("x", i%3))
		sb.WriteString("\n")
	}
	m, _ := viewerFixture(t, map[string]string{"big.txt": sb.String()})

	drive(m, keyType(tea.KeyF3))
	drive(m, keyRune('j'))
	if m.viewer.cursor != 1 {
		t.Fatalf("cursor = %d after j, want 1", m.viewer.cursor)
	}
	drive(m, keyRune('G'))
	if m.viewer.cursor != 100 {
		t.Fatalf("cursor = %d after G, want 100", m.viewer.cursor)
	}
	// Viewport offset must align with viewerContentHeight (10-2 = 8).
	if m.viewer.offset != 100-m.viewerContentHeight()+1 {
		t.Fatalf("offset = %d, want %d", m.viewer.offset, 100-m.viewerContentHeight()+1)
	}
	drive(m, keyRune('g'))
	if m.viewer.cursor != 0 {
		t.Fatalf("cursor = %d after g, want 0", m.viewer.cursor)
	}
	drive(m, keyRune('z'))
	if m.viewer.dirty {
		t.Fatal("read-only viewer became dirty")
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestViewerEditorTypesAndSaves(t *testing.T) {
	m, dir := viewerFixture(t, map[string]string{"edit.txt": "hello\n"})

	drive(m, keyType(tea.KeyF4))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatal("F4 did not open the editor")
	}

	typeString(m, "jkg")
	if got := m.viewer.lines[0]; got != "jkghello" {
		t.Fatalf("line 0 = %q, want %q", got, "jkghello")
	}
	if !m.viewer.dirty {
		t.Fatal("editor not dirty after typing")
	}
	if !strings.Contains(stripSGR(m.View()), "*") {
		t.Fatal("dirty marker missing from viewer title")
	}
	// Block cursor cell must be rendered in edit mode.
	if !strings.Contains(m.View(), m.theme.ViewerCurCell) {
		t.Fatal("editor missing block cursor cell")
	}

	drive(m, keyType(tea.KeyEnter))
	if len(m.viewer.lines) != 3 || m.viewer.lines[0] != "jkg" || m.viewer.lines[1] != "hello" {
		t.Fatalf("after enter lines = %q", m.viewer.lines)
	}
	drive(m, keyType(tea.KeyBackspace))
	if len(m.viewer.lines) != 2 || m.viewer.lines[0] != "jkghello" {
		t.Fatalf("after backspace-merge lines = %q", m.viewer.lines)
	}

	drive(m, keyType(tea.KeyCtrlS))
	if m.viewer.dirty {
		t.Fatal("still dirty after save")
	}
	data, err := os.ReadFile(filepath.Join(dir, "edit.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "jkghello\n" {
		t.Fatalf("saved file = %q, want %q", string(data), "jkghello\n")
	}

	drive(m, keyType(tea.KeyEsc))
	if m.viewer != nil {
		t.Fatal("editor did not close after clean esc")
	}
}

// TestViewerEditorPgDownDoesNotTypeSpace guards the bug where PgDown
// inserted a literal space in edit mode.
func TestViewerEditorPgDownDoesNotTypeSpace(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{"pg.txt": "line1\nline2\nline3\n"})
	drive(m, keyType(tea.KeyF4))
	drive(m, keyType(tea.KeyPgDown))
	if m.viewer.dirty {
		t.Fatal("PgDown in editor dirtied buffer")
	}
	if m.viewer.lines[0] != "line1" {
		t.Fatalf("line 0 mutated by PgDown: %q", m.viewer.lines[0])
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestViewerDirtyEscConfirm(t *testing.T) {
	m, dir := viewerFixture(t, map[string]string{"c.txt": "orig\n"})

	// 1) Esc cancels the Save Changes dialog and stays in editor.
	drive(m, keyType(tea.KeyF4))
	typeString(m, "X")
	drive(m, keyType(tea.KeyEsc))
	if m.viewer == nil || !m.viewer.confirm {
		t.Fatal("dirty esc did not raise confirm dialog")
	}
	view := m.View()
	if !strings.Contains(stripSGR(view), "Save Changes") {
		t.Fatalf("confirm dialog title missing:\n%s", stripSGR(view))
	}
	for i, ln := range strings.Split(view, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("confirm dialog row %d width = %d, want 80", i, vw)
		}
	}
	drive(m, keyType(tea.KeyEsc))
	if m.viewer == nil || m.viewer.confirm || !m.viewer.dirty {
		t.Fatal("esc should dismiss confirm dialog and keep dirty editor open")
	}

	// 2) 'n' discards unsaved changes and closes editor.
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyRune('n'))
	if m.viewer != nil {
		t.Fatal("n should discard changes and close editor")
	}
	data, err := os.ReadFile(filepath.Join(dir, "c.txt"))
	if err != nil || string(data) != "orig\n" {
		t.Fatalf("after discard file = %q, err %v", string(data), err)
	}

	// 3) 'y' saves changes and closes editor.
	drive(m, keyType(tea.KeyF4))
	typeString(m, "Y")
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyRune('y'))
	if m.viewer != nil {
		t.Fatal("y should save and close editor")
	}
	data, err = os.ReadFile(filepath.Join(dir, "c.txt"))
	if err != nil || string(data) != "Yorig\n" {
		t.Fatalf("after save file = %q, err %v", string(data), err)
	}
}

func TestViewerPreservesPermissionsOnSave(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	selectEntry(t, m, "run.sh")

	drive(m, keyType(tea.KeyF4))
	typeString(m, "# ")
	drive(m, keyType(tea.KeyCtrlS))
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("saved mode = %o, want 0755", info.Mode().Perm())
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestViewerRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	selectEntry(t, m, "sub")

	drive(m, keyType(tea.KeyF3))
	if m.viewer != nil {
		t.Fatal("viewer opened on a directory")
	}
	if !strings.Contains(m.message, "directory") {
		t.Fatalf("message = %q, want directory complaint", m.message)
	}
}

func TestViewerTruncatedRefusesEditSave(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{"t.txt": "data\n"})

	drive(m, keyType(tea.KeyF4))
	m.viewer.trunc = true

	// None of j, k, g, G, space, or normal runes may dirty a truncated file.
	for _, r := range []rune{'j', 'k', 'g', 'G', ' ', 'Z'} {
		drive(m, keyRune(r))
		if m.viewer.dirty {
			t.Fatalf("truncated file accepted edit rune %q", r)
		}
	}
	drive(m, keyType(tea.KeyCtrlS))
	if !strings.Contains(m.message, "truncated") {
		t.Fatalf("message = %q, want truncation refusal", m.message)
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestViewerDeleteMergesNextLine(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{"d.txt": "ab\ncd\n"})

	drive(m, keyType(tea.KeyF4))
	drive(m, keyType(tea.KeyDelete))
	if len(m.viewer.lines) != 3 || m.viewer.lines[0] != "b" {
		t.Fatalf("after delete-at-col-0 lines = %q", m.viewer.lines)
	}
	drive(m, keyType(tea.KeyEnd))
	drive(m, keyType(tea.KeyDelete))
	if len(m.viewer.lines) != 2 || m.viewer.lines[0] != "bcd" {
		t.Fatalf("after end-of-line delete-merge lines = %q", m.viewer.lines)
	}
	drive(m, keyType(tea.KeyCtrlS))
	if m.viewer.dirty {
		t.Fatal("dirty after save")
	}
	drive(m, keyType(tea.KeyEsc))
}
