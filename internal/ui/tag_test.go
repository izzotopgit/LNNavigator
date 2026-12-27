package ui

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func setupTagPanels(t *testing.T) (*model, string, string) {
	t.Helper()
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"alpha.txt":                        "alpha-data",
		"beta.txt":                         "beta-data",
		"gamma.go":                         "package main\n",
		"notes.md":                         "# notes\n",
		filepath.Join("sub", "nested.txt"): "nested-data",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(srcDir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	return m, srcDir, dstDir
}

func TestTagInsertCtrlTRightClickSortAndNav(t *testing.T) {
	m, _, _ := setupTagPanels(t)
	p := m.panels[0]

	// Cursor starts on "..": Insert must not tag ".." and advances to row 1.
	p.cursor = 0
	if !p.entries[0].isParent {
		t.Fatalf("expected entry 0 to be '..', got %q", p.entries[0].name)
	}
	drive(m, keyType(tea.KeyInsert))
	if p.isTagged("..") {
		t.Fatal(".. must never be tagged")
	}
	if p.cursor != 1 {
		t.Fatalf("cursor after Insert on '..' = %d, want 1", p.cursor)
	}

	// Row 1 is "sub" directory; Insert tags directories too and advances.
	if p.entries[1].name != "sub" {
		t.Fatalf("entry 1 = %q, want sub", p.entries[1].name)
	}
	drive(m, keyType(tea.KeyInsert))
	if !p.isTagged("sub") {
		t.Fatal("expected directory 'sub' to be tagged")
	}
	if p.cursor != 2 {
		t.Fatalf("cursor after Insert on row 1 = %d, want 2", p.cursor)
	}

	// Ctrl+T aliases Insert and tags alpha.txt.
	selectEntry(t, m, "alpha.txt")
	drive(m, keyType(tea.KeyCtrlT))
	if !p.isTagged("alpha.txt") {
		t.Fatal("expected alpha.txt to be tagged via Ctrl+T")
	}

	// Re-sorting preserves tags by entry name.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if !p.isTagged("sub") || !p.isTagged("alpha.txt") {
		t.Fatalf("tags lost after sort: %+v", p.tagged)
	}

	// Right-click on beta.txt toggles its tag on and then off.
	selectEntry(t, m, "beta.txt")
	betaRow := 3 + (p.cursor - p.offset)
	drive(m, tea.MouseMsg{X: 5, Y: betaRow, Action: tea.MouseActionPress, Button: tea.MouseButtonRight})
	if !p.isTagged("beta.txt") {
		t.Fatal("right-click did not tag beta.txt")
	}
	drive(m, tea.MouseMsg{X: 5, Y: betaRow, Action: tea.MouseActionPress, Button: tea.MouseButtonRight})
	if p.isTagged("beta.txt") {
		t.Fatal("second right-click did not untag beta.txt")
	}

	// Entering a subdirectory clears tags.
	selectEntry(t, m, "sub")
	drive(m, keyType(tea.KeyEnter))
	if cnt, _, _ := p.tagStats(); cnt != 0 {
		t.Fatalf("tags not cleared after chdir: %d", cnt)
	}
}

func TestMaskSelectUnselectInvertAndMenu(t *testing.T) {
	m, _, _ := setupTagPanels(t)
	p := m.panels[0]

	// '+' opens Select popup prefilled with "*"; typing replaces "*" cleanly.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	if m.pop == nil || m.pop.title != "Select" {
		t.Fatalf("expected Select popup, got %+v", m.pop)
	}
	if string(m.pop.buf) != "*" {
		t.Fatalf("prefill = %q, want *", string(m.pop.buf))
	}
	typeString(m, "*.txt")
	if string(m.pop.buf) != "*.txt" {
		t.Fatalf("buf after typing = %q, want *.txt", string(m.pop.buf))
	}
	confirmYes(m)
	if !p.isTagged("alpha.txt") || !p.isTagged("beta.txt") || p.isTagged("gamma.go") || p.isTagged("sub") {
		t.Fatalf("unexpected tags after + *.txt: %+v", p.tagged)
	}

	// Semicolon-separated multi-mask adds .go and .md files.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	typeString(m, "*.go; *.md")
	confirmYes(m)
	if !p.isTagged("gamma.go") || !p.isTagged("notes.md") {
		t.Fatalf("expected gamma.go and notes.md tagged: %+v", p.tagged)
	}

	// '-' unselects matching items.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'-'}})
	typeString(m, "*.txt")
	confirmYes(m)
	if p.isTagged("alpha.txt") || p.isTagged("beta.txt") {
		t.Fatalf("*.txt should be unselected: %+v", p.tagged)
	}
	if !p.isTagged("gamma.go") || !p.isTagged("notes.md") {
		t.Fatalf("gamma.go and notes.md should remain tagged: %+v", p.tagged)
	}

	// '*' inverts files only (never tags directories or "..").
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'*'}})
	if !p.isTagged("alpha.txt") || !p.isTagged("beta.txt") || p.isTagged("gamma.go") || p.isTagged("notes.md") || p.isTagged("sub") || p.isTagged("..") {
		t.Fatalf("unexpected tags after invert: %+v", p.tagged)
	}

	// '+' with Include directories checkbox (Tab + Space) selects sub/ too.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	typeString(m, "*")
	drive(m, keyType(tea.KeyTab))
	drive(m, keyType(tea.KeySpace))
	confirmYes(m)
	if !p.isTagged("sub") || !p.isTagged("gamma.go") || p.isTagged("..") {
		t.Fatalf("expected sub and all files tagged (not ..): %+v", p.tagged)
	}

	// '-' with "*" unselects files AND tagged directories.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'-'}})
	confirmYes(m) // remembered mask is "*"
	if cnt, _, _ := p.tagStats(); cnt != 0 {
		t.Fatalf("expected all tags cleared, got %+v", p.tagged)
	}

	// Invalid glob reports an error cleanly.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	typeString(m, "[bad")
	confirmYes(m)
	if !strings.Contains(m.message, "invalid mask") {
		t.Fatalf("expected invalid mask message, got %q", m.message)
	}

	// F9 -> Ops -> Invert selection ('i') and Unselect all ('n').
	drive(m, keyType(tea.KeyF9))
	drive(m, keyType(tea.KeyRight)) // Panel
	drive(m, keyType(tea.KeyRight)) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	if cnt, _, _ := p.tagStats(); cnt != 4 {
		t.Fatalf("Ops->Invert tagged %d files, want 4", cnt)
	}
	drive(m, keyType(tea.KeyF9))
	drive(m, keyType(tea.KeyRight)) // Panel
	drive(m, keyType(tea.KeyRight)) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if cnt, _, _ := p.tagStats(); cnt != 0 {
		t.Fatalf("Ops->Unselect all left %d tags", cnt)
	}
}

func TestBatchCopyWithOverwriteAllAcrossBatch(t *testing.T) {
	m, _, dstDir := setupTagPanels(t)

	// Pre-create two colliding destination files to verify Overwrite All
	// persists from the first conflict to the second.
	if err := os.WriteFile(filepath.Join(dstDir, "alpha.txt"), []byte("old-alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "beta.txt"), []byte("old-beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.panels[1].reload()

	// Tag alpha.txt, beta.txt, and sub/ directory.
	for _, name := range []string{"alpha.txt", "beta.txt", "sub"} {
		selectEntry(t, m, name)
		drive(m, keyType(tea.KeyInsert))
	}

	// F5 opens batch Copy dialog.
	drive(m, keyType(tea.KeyF5))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "3 selected items") {
		t.Fatalf("expected batch copy dialog, got %+v", m.pop)
	}

	// Confirm dialog -> pauses on first conflict (alpha.txt).
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "conflict" {
		t.Fatalf("expected conflict popup on first collision, got pop=%+v pend=%+v", m.pop, m.pending)
	}
	// Press 'a' (Overwrite All) -> both alpha.txt and beta.txt overwritten without a second prompt.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if m.pop != nil || m.busy {
		t.Fatalf("expected op finished cleanly after All, pop=%v busy=%v", m.pop, m.busy)
	}

	for rel, want := range map[string]string{
		"alpha.txt":                        "alpha-data",
		"beta.txt":                         "beta-data",
		filepath.Join("sub", "nested.txt"): "nested-data",
	} {
		got, err := os.ReadFile(filepath.Join(dstDir, rel))
		if err != nil {
			t.Fatalf("copied %s missing: %v", rel, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dstDir, "gamma.go")); !os.IsNotExist(err) {
		t.Errorf("untagged gamma.go should not be copied")
	}
	// Tags clear after successful batch copy.
	if cnt, _, _ := m.panels[0].tagStats(); cnt != 0 {
		t.Errorf("expected source tags cleared after batch copy, got %d", cnt)
	}
}

func TestBatchCopyRejectsNonDirDestination(t *testing.T) {
	m, _, dstDir := setupTagPanels(t)
	fileDst := filepath.Join(dstDir, "plainfile")
	if err := os.WriteFile(fileDst, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	selectEntry(t, m, "alpha.txt")
	drive(m, keyType(tea.KeyInsert))
	selectEntry(t, m, "beta.txt")
	drive(m, keyType(tea.KeyInsert))

	drive(m, keyType(tea.KeyF5))
	m.pop.buf = []rune(fileDst)
	confirmYes(m)
	if !strings.Contains(m.message, "destination must be a directory") {
		t.Fatalf("expected non-dir error, got %q", m.message)
	}
}

func TestSingleTaggedItemOverridesCursorOnCopy(t *testing.T) {
	m, _, dstDir := setupTagPanels(t)
	selectEntry(t, m, "alpha.txt")
	drive(m, keyType(tea.KeyInsert))
	// Move cursor onto gamma.go (untagged).
	selectEntry(t, m, "gamma.go")

	drive(m, keyType(tea.KeyF5))
	confirmYes(m)

	if _, err := os.Stat(filepath.Join(dstDir, "alpha.txt")); err != nil {
		t.Fatalf("tagged alpha.txt should have been copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "gamma.go")); !os.IsNotExist(err) {
		t.Fatalf("untagged cursor entry gamma.go should not have been copied")
	}
	if cnt, _, _ := m.panels[0].tagStats(); cnt != 0 {
		t.Errorf("single tag should clear after successful copy")
	}
}

func TestBatchMoveWithSkipAllPreservesSkippedSourcesAndTags(t *testing.T) {
	m, srcDir, dstDir := setupTagPanels(t)

	if err := os.WriteFile(filepath.Join(dstDir, "alpha.txt"), []byte("keep-alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "beta.txt"), []byte("keep-beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.panels[1].reload()

	for _, name := range []string{"alpha.txt", "beta.txt", "gamma.go"} {
		selectEntry(t, m, name)
		drive(m, keyType(tea.KeyInsert))
	}

	drive(m, keyType(tea.KeyF6))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "3 selected items") {
		t.Fatalf("expected batch move dialog, got %+v", m.pop)
	}
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "conflict" {
		t.Fatalf("expected conflict dialog on alpha.txt")
	}
	// Press 'k' (Skip all): alpha.txt & beta.txt skipped, gamma.go moved.
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})

	// Moved file gone from src, present in dst.
	if _, err := os.Stat(filepath.Join(srcDir, "gamma.go")); !os.IsNotExist(err) {
		t.Errorf("gamma.go should be removed from src after move")
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "gamma.go")); err != nil || string(got) != "package main\n" {
		t.Errorf("gamma.go missing or wrong in dst: %q, %v", got, err)
	}
	// Skipped files preserved in src AND untouched in dst AND remain tagged in src.
	for name, wantDst := range map[string]string{"alpha.txt": "keep-alpha", "beta.txt": "keep-beta"} {
		if _, err := os.Stat(filepath.Join(srcDir, name)); err != nil {
			t.Errorf("skipped source %s should remain: %v", name, err)
		}
		if got, err := os.ReadFile(filepath.Join(dstDir, name)); err != nil || string(got) != wantDst {
			t.Errorf("dst %s = %q, want %q", name, got, wantDst)
		}
		if !m.panels[0].isTagged(name) {
			t.Errorf("skipped %s should remain tagged in source panel", name)
		}
	}
	if m.panels[0].isTagged("gamma.go") {
		t.Errorf("moved gamma.go must be pruned from tags")
	}
}

func TestBatchDeleteConfirmDefaultNoAndExecute(t *testing.T) {
	m, srcDir, _ := setupTagPanels(t)

	for _, name := range []string{"alpha.txt", "beta.txt", "sub"} {
		selectEntry(t, m, name)
		drive(m, keyType(tea.KeyInsert))
	}

	// F8 opens red danger dialog defaulting to No (sel=1).
	drive(m, keyType(tea.KeyF8))
	if m.pop == nil || !m.pop.danger || m.pop.sel != 1 {
		t.Fatalf("expected danger delete dialog with default No, got %+v", m.pop)
	}
	if !strings.Contains(strings.Join(m.pop.body, " "), "3 selected items") {
		t.Fatalf("unexpected delete prompt: %+v", m.pop.body)
	}
	// Enter accepts safe default No -> nothing deleted.
	confirmYes(m)
	for _, name := range []string{"alpha.txt", "beta.txt", "sub"} {
		if _, err := os.Stat(filepath.Join(srcDir, name)); err != nil {
			t.Fatalf("%s should not be deleted when No chosen", name)
		}
	}

	// F8 -> 'y' deletes all 3 tagged entries.
	drive(m, keyType(tea.KeyF8))
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})

	for _, name := range []string{"alpha.txt", "beta.txt", "sub"} {
		if _, err := os.Stat(filepath.Join(srcDir, name)); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(srcDir, "gamma.go")); err != nil {
		t.Errorf("untagged gamma.go should remain: %v", err)
	}
	if cnt, _, _ := m.panels[0].tagStats(); cnt != 0 {
		t.Errorf("tags should be empty after batch delete, got %d", cnt)
	}
	if m.message != "deleted: 3 items" {
		t.Errorf("message = %q, want %q", m.message, "deleted: 3 items")
	}
}

func TestBatchExtractFromArchive(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(srcDir, "pack.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for name, body := range map[string]string{
		"one.txt":       "111",
		"two.txt":       "222",
		"dir/three.txt": "333",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	selectEntry(t, m, "pack.zip")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatal("failed to enter pack.zip")
	}

	selectEntry(t, m, "one.txt")
	drive(m, keyType(tea.KeyInsert))
	selectEntry(t, m, "dir")
	drive(m, keyType(tea.KeyInsert))

	drive(m, keyType(tea.KeyF5))
	if m.pop == nil || m.pop.title != "Extract" || !strings.Contains(strings.Join(m.pop.body, " "), "2 selected items") {
		t.Fatalf("expected batch Extract dialog, got %+v", m.pop)
	}
	confirmYes(m)

	if got, err := os.ReadFile(filepath.Join(dstDir, "one.txt")); err != nil || string(got) != "111" {
		t.Errorf("extracted one.txt = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "dir", "three.txt")); err != nil || string(got) != "333" {
		t.Errorf("extracted dir/three.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "two.txt")); !os.IsNotExist(err) {
		t.Errorf("untagged two.txt should not be extracted")
	}
	if cnt, _, _ := m.panels[0].tagStats(); cnt != 0 {
		t.Errorf("archive tags should clear after successful batch extract")
	}
}

func TestTaggedRenderAndCustomThemeColors(t *testing.T) {
	m, _, _ := setupTagPanels(t)

	selectEntry(t, m, "alpha.txt")
	drive(m, keyType(tea.KeyInsert))
	selectEntry(t, m, "beta.txt")
	drive(m, keyType(tea.KeyInsert))
	// Place cursor back on tagged alpha.txt to exercise CursorTagged too.
	selectEntry(t, m, "alpha.txt")

	view := m.View()
	if !strings.Contains(view, m.theme.TaggedFG) {
		t.Errorf("expected TaggedFG %q in View()", m.theme.TaggedFG)
	}
	if !strings.Contains(view, m.theme.CursorTagged) {
		t.Errorf("expected CursorTagged %q in View()", m.theme.CursorTagged)
	}
	if !strings.Contains(view, "2 selected,") {
		t.Errorf("expected bottom border selection summary in View()")
	}

	// Brief 3-col view also highlights tagged entries.
	m.setViewMode(viewBrief)
	briefView := m.View()
	if !strings.Contains(briefView, m.theme.TaggedFG) || !strings.Contains(briefView, m.theme.CursorTagged) {
		t.Errorf("brief view missing tagged highlight styles")
	}

	// Custom JSON theme can override tagged_fg and cursor_tagged.
	spec := themeFile{
		Name: "Custom Tag",
		Base: "Classic Blue",
		Colors: themeColors{
			TaggedFG:     colorStyle{FG: "#ffaa00", Bold: boolPtr(true)},
			CursorTagged: colorStyle{FG: "#ffaa00", BG: "#112233", Bold: boolPtr(true)},
		},
	}
	th, _, err := compileThemeFile(spec)
	if err != nil {
		t.Fatalf("compileThemeFile error: %v", err)
	}
	if !strings.Contains(th.TaggedFG, "38;2;255;170;0") {
		t.Errorf("custom TaggedFG = %q", th.TaggedFG)
	}
	if !strings.Contains(th.CursorTagged, "48;2;17;34;51") {
		t.Errorf("custom CursorTagged = %q", th.CursorTagged)
	}
}
