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

func TestFindViewerMatchesAndNavigation(t *testing.T) {
	lines := []string{
		"alpha Beta ALPHA",
		"aaaaa",
		"Привет мир привет",
	}

	// Case-insensitive UTF-8 + non-overlapping matching.
	got := findViewerMatches(lines, "alpha", false)
	if len(got) != 2 || got[0] != (viewerMatch{0, 0, 5}) || got[1] != (viewerMatch{0, 11, 5}) {
		t.Fatalf("case-insensitive alpha matches = %+v", got)
	}
	got = findViewerMatches(lines, "ALPHA", true)
	if len(got) != 1 || got[0] != (viewerMatch{0, 11, 5}) {
		t.Fatalf("case-sensitive ALPHA matches = %+v", got)
	}
	got = findViewerMatches(lines, "aa", false)
	if len(got) != 2 || got[0] != (viewerMatch{1, 0, 2}) || got[1] != (viewerMatch{1, 2, 2}) {
		t.Fatalf("non-overlapping aa matches = %+v", got)
	}
	got = findViewerMatches(lines, "привет", false)
	if len(got) != 2 || got[0] != (viewerMatch{2, 0, 6}) || got[1] != (viewerMatch{2, 11, 6}) {
		t.Fatalf("UTF-8 case-insensitive matches = %+v", got)
	}

	// nextViewerMatchIndex stepping & wrap-around.
	ms := []viewerMatch{{0, 0, 3}, {0, 10, 3}, {3, 2, 3}}
	idx, wrapped := nextViewerMatchIndex(ms, 0, 0, 0, true, true, false)
	if idx != 1 || wrapped {
		t.Fatalf("next from 0 = (%d, %v), want (1, false)", idx, wrapped)
	}
	idx, wrapped = nextViewerMatchIndex(ms, 2, 3, 2, true, true, false)
	if idx != 0 || !wrapped {
		t.Fatalf("wrap forward from 2 = (%d, %v), want (0, true)", idx, wrapped)
	}
	idx, wrapped = nextViewerMatchIndex(ms, 0, 0, 0, true, false, false)
	if idx != 2 || !wrapped {
		t.Fatalf("wrap backward from 0 = (%d, %v), want (2, true)", idx, wrapped)
	}
	// Manual cursor move mid-file picks the first match at/after cursor.
	idx, wrapped = nextViewerMatchIndex(ms, 0, 2, 0, false, true, false)
	if idx != 2 || wrapped {
		t.Fatalf("next from line 2 = (%d, %v), want (2, false)", idx, wrapped)
	}
}

func TestViewerSearchSlashF7AndNextPrev(t *testing.T) {
	longLine := strings.Repeat("x", 110) + "TargetEnd"
	content := strings.Join([]string{
		"first needle here and NEEDLE again",
		"middle line without hits",
		"third line has Needle once",
		longLine,
	}, "\n") + "\n"
	m, _ := viewerFixture(t, map[string]string{
		"a.txt": content,
		"b.txt": "another file with needle inside\n",
	})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 12})

	drive(m, keyType(tea.KeyF3))

	// '/' opens Search dialog in view mode.
	drive(m, keyRune('/'))
	if !m.viewer.search.open {
		t.Fatal("'/' did not open search dialog in viewer")
	}
	// Esc closes only the Search dialog, keeping viewer open.
	drive(m, keyType(tea.KeyEsc))
	if m.viewer == nil || m.viewer.search.open {
		t.Fatal("Esc from search dialog should close dialog and keep viewer open")
	}

	// Search case-insensitively for "needle" (3 matches: line 0 col 6, line 0 col 22, line 2 col 15).
	drive(m, keyRune('/'))
	typeString(m, "needle")
	drive(m, keyType(tea.KeyEnter))
	if m.viewer.search.open {
		t.Fatal("Enter should close search dialog")
	}
	if len(m.viewer.matches) != 3 || m.viewer.matchIdx != 0 || m.viewer.cursor != 0 {
		t.Fatalf("matches=%d idx=%d cursor=%d, want 3/0/0", len(m.viewer.matches), m.viewer.matchIdx, m.viewer.cursor)
	}
	rawView := m.View()
	plainView := stripSGR(rawView)
	if !strings.Contains(plainView, "[1/3]") {
		t.Fatalf("top bar missing [1/3] match badge:\n%s", plainView)
	}
	if !strings.Contains(rawView, m.theme.ViewerCurMatch) || !strings.Contains(rawView, m.theme.ViewerMatch) {
		t.Fatal("viewer must highlight active match with ViewerCurMatch and other matches with ViewerMatch")
	}

	// 'n' advances to second match on same line, then line 2, then wraps to match 0.
	drive(m, keyRune('n'))
	if m.viewer.matchIdx != 1 || m.viewer.cursor != 0 {
		t.Fatalf("after 1st n: idx=%d cursor=%d, want 1/0", m.viewer.matchIdx, m.viewer.cursor)
	}
	drive(m, keyRune('n'))
	if m.viewer.matchIdx != 2 || m.viewer.cursor != 2 {
		t.Fatalf("after 2nd n: idx=%d cursor=%d, want 2/2", m.viewer.matchIdx, m.viewer.cursor)
	}
	drive(m, keyRune('n'))
	if m.viewer.matchIdx != 0 || m.viewer.cursor != 0 || !strings.Contains(m.message, "wrapped") {
		t.Fatalf("after wrap n: idx=%d cursor=%d msg=%q", m.viewer.matchIdx, m.viewer.cursor, m.message)
	}

	// 'N' steps backward and wraps to last match.
	drive(m, keyRune('N'))
	if m.viewer.matchIdx != 2 || m.viewer.cursor != 2 || !strings.Contains(m.message, "wrapped") {
		t.Fatalf("after wrap N: idx=%d cursor=%d msg=%q", m.viewer.matchIdx, m.viewer.cursor, m.message)
	}

	// '?' searches backward; 'n' continues backward, 'N' goes forward.
	drive(m, keyRune('?'))
	if !m.viewer.search.open || !m.viewer.search.backward {
		t.Fatal("'?' should open search dialog in backward mode")
	}
	drive(m, keyType(tea.KeyEnter)) // prefilled "needle", backward from line 2
	if m.viewer.matchIdx != 2 {
		t.Fatalf("backward search from line 2: idx=%d, want 2", m.viewer.matchIdx)
	}
	drive(m, keyRune('n'))
	if m.viewer.matchIdx != 1 {
		t.Fatalf("n in backward search: idx=%d, want 1", m.viewer.matchIdx)
	}
	drive(m, keyRune('N'))
	if m.viewer.matchIdx != 2 {
		t.Fatalf("N in backward search: idx=%d, want 2", m.viewer.matchIdx)
	}

	// F7 reopens prefilled with replaceOnType; Alt+C toggles case-sensitive;
	// typing replaces the prefilled query.
	drive(m, keyType(tea.KeyF7))
	if string(m.viewer.search.buf) != "needle" || !m.viewer.search.replaceOnType {
		t.Fatalf("F7 prefill = %q replace=%v", string(m.viewer.search.buf), m.viewer.search.replaceOnType)
	}
	drive(m, keyAlt('c'))
	drive(m, keyAlt('b')) // back to forward
	typeString(m, "TargetEnd")
	drive(m, keyType(tea.KeyEnter))
	if len(m.viewer.matches) != 1 || m.viewer.cursor != 3 {
		t.Fatalf("case-sensitive TargetEnd: matches=%d cursor=%d", len(m.viewer.matches), m.viewer.cursor)
	}
	// Long line (>80 cols) must scroll horizontally so TargetEnd is visible.
	if m.viewer.colOffset == 0 {
		t.Fatal("expected horizontal colOffset > 0 for match at col 110")
	}
	if !strings.Contains(stripSGR(m.View()), "TargetEnd") {
		t.Fatalf("horizontally scrolled match TargetEnd missing from view:\n%s", stripSGR(m.View()))
	}
	// Moving vertically resets horizontal offset in view mode.
	drive(m, keyRune('k'))
	if m.viewer.colOffset != 0 {
		t.Fatalf("colOffset = %d after vertical move in view mode, want 0", m.viewer.colOffset)
	}

	// Missing query reports "not found".
	drive(m, keyType(tea.KeyF7))
	typeString(m, "does-not-exist")
	drive(m, keyType(tea.KeyEnter))
	if len(m.viewer.matches) != 0 || !strings.Contains(m.message, "not found") {
		t.Fatalf("missing query: matches=%d msg=%q", len(m.viewer.matches), m.message)
	}

	// Reopening another file reuses session's lastViewerSearch on 'n'.
	drive(m, keyRune('/'))
	drive(m, keyAlt('c')) // back to case-insensitive
	typeString(m, "needle")
	drive(m, keyType(tea.KeyEnter))
	drive(m, keyType(tea.KeyEsc)) // close a.txt

	selectEntry(t, m, "b.txt")
	drive(m, keyType(tea.KeyF3))
	drive(m, keyRune('n'))
	if len(m.viewer.matches) != 1 || m.viewer.matchIdx != 0 {
		t.Fatalf("reused session search in b.txt: matches=%d idx=%d", len(m.viewer.matches), m.viewer.matchIdx)
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestEditorSearchDoesNotHijackTyping(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{
		"ed.txt": "foo one\nbar foo two\nbaz foo three\n",
	})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 12})

	drive(m, keyType(tea.KeyF4))
	// Typing '/', '?', 'n', 'N' in editor inserts text rather than triggering search.
	typeString(m, "/?nN")
	if m.viewer.search.open {
		t.Fatal("'/' must type into editor instead of opening search")
	}
	if m.viewer.lines[0] != "/?nNfoo one" {
		t.Fatalf("line 0 = %q, want %q", m.viewer.lines[0], "/?nNfoo one")
	}
	m.viewer.dirty = false // reset so we can verify search nav does not dirty buffer

	// F7 opens search in editor and jumps cursorCol directly onto the match.
	drive(m, keyType(tea.KeyF7))
	typeString(m, "foo")
	drive(m, keyType(tea.KeyEnter))
	if m.viewer.dirty {
		t.Fatal("searching in editor should not dirty buffer")
	}
	if len(m.viewer.matches) != 3 || m.viewer.cursor != 0 || m.cursorCol != 4 {
		t.Fatalf("editor match 0: len=%d line=%d col=%d, want 3/0/4", len(m.viewer.matches), m.viewer.cursor, m.cursorCol)
	}
	// Block cursor cell and active match highlight both render cleanly.
	raw := m.View()
	if !strings.Contains(raw, m.theme.ViewerCurCell) || !strings.Contains(raw, m.theme.ViewerCurMatch) {
		t.Fatal("editor view missing ViewerCurCell or ViewerCurMatch")
	}

	// F8, Shift+F7 (KeyF19), Ctrl+N, Alt+N advance; F6, Ctrl+P, Alt+P step back.
	drive(m, keyType(tea.KeyF8))
	if m.viewer.cursor != 1 || m.cursorCol != 4 {
		t.Fatalf("after F8: line=%d col=%d, want 1/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyType(tea.KeyF19)) // Shift+F7
	if m.viewer.cursor != 2 || m.cursorCol != 4 {
		t.Fatalf("after Shift+F7 (F19): line=%d col=%d, want 2/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyType(tea.KeyF6))
	if m.viewer.cursor != 1 || m.cursorCol != 4 {
		t.Fatalf("after F6: line=%d col=%d, want 1/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyType(tea.KeyCtrlN))
	if m.viewer.cursor != 2 || m.cursorCol != 4 {
		t.Fatalf("after Ctrl+N: line=%d col=%d, want 2/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyType(tea.KeyCtrlP))
	if m.viewer.cursor != 1 || m.cursorCol != 4 {
		t.Fatalf("after Ctrl+P: line=%d col=%d, want 1/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyAlt('n'))
	if m.viewer.cursor != 2 || m.cursorCol != 4 {
		t.Fatalf("after Alt+N: line=%d col=%d, want 2/4", m.viewer.cursor, m.cursorCol)
	}
	drive(m, keyAlt('p'))
	if m.viewer.cursor != 1 || m.cursorCol != 4 {
		t.Fatalf("after Alt+P: line=%d col=%d, want 1/4", m.viewer.cursor, m.cursorCol)
	}
	if m.viewer.dirty {
		t.Fatal("search navigation keys dirtied editor buffer")
	}

	// Editing the matched word refreshes matches without panicking.
	drive(m, keyType(tea.KeyDelete))
	if len(m.viewer.matches) != 2 {
		t.Fatalf("matches after editing match = %d, want 2", len(m.viewer.matches))
	}

	// Discard and close.
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyRune('n'))
}

func TestViewerSearchMouseAndHelp(t *testing.T) {
	m, _ := viewerFixture(t, map[string]string{
		"m.txt": "alpha\nALPHA\nalpha\n",
	})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	drive(m, keyType(tea.KeyF3))

	// Click 7Search on bottom F-key bar (slot 6 -> x = 6*8 + 2 = 50, y = 23).
	drive(m, mouseClick(50, 23))
	if !m.viewer.search.open {
		t.Fatal("clicking 7Search should open Search dialog")
	}
	typeString(m, "ALPHA")

	// Toggle Case sensitive checkbox by clicking it.
	_, _, hit := m.buildViewerSearchDialogLayout(80)
	top := (24 - hit.outerH) / 2
	left := (80 - hit.outerW) / 2
	drive(m, mouseClick(left+hit.caseX0+2, top+hit.caseRow))
	if !m.viewer.search.caseSensitive {
		t.Fatal("clicking Case sensitive checkbox did not toggle it")
	}

	// Click [ Search ] button.
	rows := strings.Split(m.View(), "\n")
	searchX := findSubstringInRow(t, rows[top+hit.btnRow], "Search")
	drive(m, mouseClick(searchX, top+hit.btnRow))
	if m.viewer.search.open {
		t.Fatal("clicking Search button should close dialog")
	}
	if len(m.viewer.matches) != 1 || m.viewer.cursor != 1 {
		t.Fatalf("case-sensitive mouse search: matches=%d cursor=%d, want 1/1", len(m.viewer.matches), m.viewer.cursor)
	}

	// Search case-insensitively then click 8Next (slot 7 -> x=58) and 6Prev (slot 5 -> x=42).
	drive(m, keyType(tea.KeyF7))
	drive(m, keyAlt('c'))
	drive(m, keyType(tea.KeyEnter))
	if len(m.viewer.matches) != 3 || m.viewer.matchIdx != 1 {
		t.Fatalf("after case-insensitive re-search from line 1: len=%d idx=%d", len(m.viewer.matches), m.viewer.matchIdx)
	}
	drive(m, mouseClick(58, 23)) // 8Next
	if m.viewer.matchIdx != 2 {
		t.Fatalf("after clicking 8Next: idx=%d, want 2", m.viewer.matchIdx)
	}
	drive(m, mouseClick(42, 23)) // 6Prev
	if m.viewer.matchIdx != 1 {
		t.Fatalf("after clicking 6Prev: idx=%d, want 1", m.viewer.matchIdx)
	}

	// Click 1Help (slot 0 -> x=2) opens viewer help dialog; click OK closes it.
	drive(m, mouseClick(2, 23))
	if !m.viewer.helpOpen {
		t.Fatal("clicking 1Help should open viewer help dialog")
	}
	helpPop := m.viewer.helpPopup()
	_, _, hhit := m.buildDialogPopupLayout(helpPop, 80)
	hTop := (24 - hhit.outerH) / 2
	hLeft := (80 - hhit.outerW) / 2
	drive(m, mouseClick(hLeft+hhit.outerW/2, hTop+hhit.btnRows[0]))
	if m.viewer.helpOpen {
		t.Fatal("clicking OK should close viewer help dialog")
	}
}

func TestFindResultSeedsViewerSearch(t *testing.T) {
	dir := t.TempDir()
	doc := "line 1\nline 2 target here\nline 3\nline 4 target again\n"
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Alt+F7 -> Tab to content -> type "target" -> Enter.
	drive(m, keyAltF7())
	drive(m, keyType(tea.KeyTab))
	typeString(m, "target")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pop.find == nil || len(m.pop.find.results) != 1 {
		t.Fatalf("expected 1 find result, got pop=%+v", m.pop)
	}

	// Press F3 in Find Results: viewer opens on line 2 with "target" highlighted and 'n' jumps to line 4.
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil {
		t.Fatal("F3 in Find Results did not open viewer")
	}
	if m.viewer.searchQuery != "target" || len(m.viewer.matches) != 2 || m.viewer.cursor != 1 || m.viewer.matchIdx != 0 {
		t.Fatalf("seeded viewer search: query=%q matches=%d cursor=%d idx=%d",
			m.viewer.searchQuery, len(m.viewer.matches), m.viewer.cursor, m.viewer.matchIdx)
	}
	drive(m, keyRune('n'))
	if m.viewer.cursor != 3 || m.viewer.matchIdx != 1 {
		t.Fatalf("after n in seeded viewer: cursor=%d idx=%d, want 3/1", m.viewer.cursor, m.viewer.matchIdx)
	}
	// Closing viewer returns cleanly to Find Results popup underneath.
	drive(m, keyType(tea.KeyEsc))
	if m.viewer != nil || m.pop == nil || m.pop.kind != popFind {
		t.Fatalf("expected Find Results underneath after closing viewer, viewer=%v pop=%+v", m.viewer, m.pop)
	}
}
