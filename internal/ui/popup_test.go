package ui

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func press(m *model, r rune) {
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
}

func pressKey(t tea.KeyType, m *model) {
	drive(m, tea.KeyMsg{Type: t})
}

func pressAlt(m *model, r rune) {
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}, Alt: true})
}

func TestOverwriteConflictPopup(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	for _, d := range []string{srcDir, dstDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(srcDir, "f.txt")
	dst := filepath.Join(dstDir, "f.txt")
	if err := os.WriteFile(src, []byte("new content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old content"), 0o644); err != nil {
		t.Fatal(err)
	}
	older := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 12, 20, 15, 30, 0, 0, time.UTC)
	_ = os.Chtimes(dst, older, older)
	_ = os.Chtimes(src, newer, newer)

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "f.txt")

	// 1. F5 opens DN Copy dialog (with destination + File exists radio options).
	pressKey(tea.KeyF5, m)
	if m.pop == nil || m.pop.kind != popCopyMove {
		t.Fatalf("pop = %+v, want popCopyMove dialog", m.pop)
	}
	// Default mode is Ask -> Enter triggers the File Exists conflict popup.
	pressKey(tea.KeyEnter, m)
	if m.pop == nil || m.pop.kind != popButtons || m.pending.kind != "conflict" {
		t.Fatalf("pop = %+v, pending = %+v, want conflict popup", m.pop, m.pending)
	}
	if len(m.pop.buttons) != 7 || m.pop.buttons[0] != "Overwrite" || m.pop.buttons[1] != "All" || m.pop.buttons[2] != "Skip" {
		t.Fatalf("buttons = %v", m.pop.buttons)
	}
	view := stripSGR(m.View())
	for _, want := range []string{"File already exists: f.txt", "New:", "Existing:", "(newer)"} {
		if !strings.Contains(view, want) {
			t.Errorf("conflict popup missing %q:\n%s", want, view)
		}
	}

	// 'o' overwrites.
	press(m, 'o')
	if m.busy || m.pop != nil {
		t.Fatalf("op should finish cleanly after overwrite: busy=%v pop=%+v", m.busy, m.pop)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new content" {
		t.Fatalf("after overwrite: %q, err %v", data, err)
	}

	// 2. 's' skips and preserves existing content.
	if err := os.WriteFile(dst, []byte("old content"), 0o644); err != nil {
		t.Fatal(err)
	}
	pressKey(tea.KeyF5, m)
	pressKey(tea.KeyEnter, m)
	press(m, 's')
	if data, err := os.ReadFile(dst); err != nil || string(data) != "old content" {
		t.Fatalf("after skip: %q, err %v", data, err)
	}
	if m.message != "skipped: f.txt" {
		t.Errorf("message after skip = %q, want %q", m.message, "skipped: f.txt")
	}

	// 3. 'p' appends source bytes onto existing destination.
	pressKey(tea.KeyF5, m)
	pressKey(tea.KeyEnter, m)
	press(m, 'p')
	if data, err := os.ReadFile(dst); err != nil || string(data) != "old contentnew content" {
		t.Fatalf("after append: %q, err %v", data, err)
	}
	if m.message != "appended: f.txt" {
		t.Errorf("message after append = %q, want %q", m.message, "appended: f.txt")
	}

	// 4. Esc cancels the conflict popup AND aborts the waiting operation cleanly.
	pressKey(tea.KeyF5, m)
	pressKey(tea.KeyEnter, m)
	if m.pop == nil || m.pending.kind != "conflict" {
		t.Fatalf("expected conflict popup before Esc")
	}
	pressKey(tea.KeyEsc, m)
	if m.pop != nil || m.busy {
		t.Fatalf("after Esc on conflict: pop=%+v busy=%v, want nil/false", m.pop, m.busy)
	}
	if m.message != "cancelled" {
		t.Errorf("message after Esc = %q, want cancelled", m.message)
	}
}

func TestCopyDialogOverwriteRadioModes(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	for _, d := range []string{srcDir, dstDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(srcDir, "f.txt")
	dst := filepath.Join(dstDir, "f.txt")
	if err := os.WriteFile(src, []byte("SRC"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("DST"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "f.txt")

	// Alt+s inside Copy dialog picks "Skip all" without prompting.
	pressKey(tea.KeyF5, m)
	pressAlt(m, 's')
	if m.pop.radio != int(owSkip) {
		t.Fatalf("radio after Alt+s = %d, want %d (owSkip)", m.pop.radio, owSkip)
	}
	pressKey(tea.KeyEnter, m)
	if m.pop != nil || m.busy {
		t.Fatalf("expected no conflict prompt in owSkip mode: pop=%+v busy=%v", m.pop, m.busy)
	}
	if data, _ := os.ReadFile(dst); string(data) != "DST" {
		t.Fatalf("owSkip modified dst: %q", data)
	}

	// Tab to radio group, press 'p' (Append all), Enter.
	pressKey(tea.KeyF5, m)
	pressKey(tea.KeyTab, m)
	if m.pop.focus != focusRadio {
		t.Fatalf("focus after Tab = %d, want focusRadio", m.pop.focus)
	}
	press(m, 'p')
	if m.pop.radio != int(owAppend) {
		t.Fatalf("radio after 'p' = %d, want owAppend", m.pop.radio)
	}
	pressKey(tea.KeyEnter, m)
	if data, _ := os.ReadFile(dst); string(data) != "DSTSRC" {
		t.Fatalf("owAppend dst = %q, want DSTSRC", data)
	}

	// Refresh old: when dst is newer than src, skip; when src is newer, overwrite.
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	_ = os.WriteFile(dst, []byte("NEWER_DST"), 0o644)
	_ = os.Chtimes(src, older, older)
	_ = os.Chtimes(dst, newer, newer)

	pressKey(tea.KeyF5, m)
	pressAlt(m, 'r')
	pressKey(tea.KeyEnter, m)
	if data, _ := os.ReadFile(dst); string(data) != "NEWER_DST" {
		t.Fatalf("owRefresh overwrote newer dst: %q", data)
	}

	_ = os.Chtimes(src, newer, newer)
	_ = os.Chtimes(dst, older, older)
	pressKey(tea.KeyF5, m)
	pressAlt(m, 'r')
	pressKey(tea.KeyEnter, m)
	if data, _ := os.ReadFile(dst); string(data) != "SRC" {
		t.Fatalf("owRefresh failed to overwrite older dst: %q", data)
	}

	// Overwrite all: replaces immediately with no second popup.
	_ = os.WriteFile(dst, []byte("OLD"), 0o644)
	pressKey(tea.KeyF5, m)
	pressAlt(m, 'o')
	pressKey(tea.KeyEnter, m)
	if m.pop != nil || m.busy {
		t.Fatalf("owOverwrite should finish without prompting")
	}
	if data, _ := os.ReadFile(dst); string(data) != "SRC" {
		t.Fatalf("owOverwrite dst = %q, want SRC", data)
	}
}

func TestDirTreeCopyConflictAllAndSkipAll(t *testing.T) {
	setup := func(t *testing.T) (*model, string, string) {
		t.Helper()
		base := t.TempDir()
		srcDir := filepath.Join(base, "src")
		dstDir := filepath.Join(base, "dst")
		for _, p := range []string{filepath.Join(srcDir, "tree"), filepath.Join(dstDir, "tree")} {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.WriteFile(filepath.Join(srcDir, "tree", "1.txt"), []byte("new1"), 0o644)
		_ = os.WriteFile(filepath.Join(srcDir, "tree", "2.txt"), []byte("new2"), 0o644)
		_ = os.WriteFile(filepath.Join(srcDir, "tree", "3.txt"), []byte("new3"), 0o644)
		_ = os.WriteFile(filepath.Join(dstDir, "tree", "1.txt"), []byte("old1"), 0o644)
		_ = os.WriteFile(filepath.Join(dstDir, "tree", "2.txt"), []byte("old2"), 0o644)

		m := NewModelWithDirs(srcDir, dstDir).(*model)
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		selectEntry(t, m, "tree")
		return m, srcDir, dstDir
	}

	t.Run("OverwriteAll", func(t *testing.T) {
		m, _, dstDir := setup(t)
		pressKey(tea.KeyF5, m)
		pressKey(tea.KeyEnter, m)
		if m.pop == nil || m.pending.kind != "conflict" {
			t.Fatalf("expected conflict on 1.txt")
		}
		// Press 'a' (All) on 1.txt -> overwrites 1.txt and 2.txt without prompting again!
		press(m, 'a')
		if m.pop != nil || m.busy {
			t.Fatalf("expected no further conflict prompts after All: pop=%+v busy=%v", m.pop, m.busy)
		}
		for _, tc := range []struct{ f, want string }{
			{"1.txt", "new1"}, {"2.txt", "new2"}, {"3.txt", "new3"},
		} {
			got, err := os.ReadFile(filepath.Join(dstDir, "tree", tc.f))
			if err != nil || string(got) != tc.want {
				t.Errorf("%s = %q (err %v), want %q", tc.f, got, err, tc.want)
			}
		}
	})

	t.Run("SkipThenOverwrite", func(t *testing.T) {
		m, _, dstDir := setup(t)
		pressKey(tea.KeyF5, m)
		pressKey(tea.KeyEnter, m)
		// Skip 1.txt -> should prompt again on 2.txt.
		press(m, 's')
		if m.pop == nil || m.pending.kind != "conflict" || m.pending.name != "2.txt" {
			t.Fatalf("expected second conflict on 2.txt, got pop=%+v pending=%+v", m.pop, m.pending)
		}
		press(m, 'o')
		if m.pop != nil || m.busy {
			t.Fatalf("expected op finished after 2nd prompt")
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "1.txt")); string(got) != "old1" {
			t.Errorf("1.txt = %q, want old1 (skipped)", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "2.txt")); string(got) != "new2" {
			t.Errorf("2.txt = %q, want new2 (overwritten)", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "3.txt")); string(got) != "new3" {
			t.Errorf("3.txt = %q, want new3 (new file)", got)
		}
	})

	t.Run("SkipAll", func(t *testing.T) {
		m, _, dstDir := setup(t)
		pressKey(tea.KeyF5, m)
		pressKey(tea.KeyEnter, m)
		// Press 'k' (Skip all) on 1.txt -> skips 1.txt and 2.txt, still copies 3.txt!
		press(m, 'k')
		if m.pop != nil || m.busy {
			t.Fatalf("expected no further conflict prompts after Skip all")
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "1.txt")); string(got) != "old1" {
			t.Errorf("1.txt = %q, want old1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "2.txt")); string(got) != "old2" {
			t.Errorf("2.txt = %q, want old2", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "3.txt")); string(got) != "new3" {
			t.Errorf("3.txt = %q, want new3", got)
		}
	})

	t.Run("MoveDirMergePreservesSkippedSource", func(t *testing.T) {
		m, srcDir, dstDir := setup(t)
		pressKey(tea.KeyF6, m)
		pressKey(tea.KeyEnter, m)
		// Skip 1.txt, Overwrite 2.txt (3.txt moves cleanly).
		press(m, 's')
		press(m, 'o')
		if m.pop != nil || m.busy {
			t.Fatalf("expected move merge to complete")
		}
		// 1.txt must remain in src/tree because it was skipped!
		if got, err := os.ReadFile(filepath.Join(srcDir, "tree", "1.txt")); err != nil || string(got) != "new1" {
			t.Errorf("skipped src/tree/1.txt must survive move: %q, err %v", got, err)
		}
		// 2.txt and 3.txt were moved and must be gone from src/tree.
		for _, gone := range []string{"2.txt", "3.txt"} {
			if _, err := os.Stat(filepath.Join(srcDir, "tree", gone)); !os.IsNotExist(err) {
				t.Errorf("moved src/tree/%s should be removed, stat err = %v", gone, err)
			}
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "1.txt")); string(got) != "old1" {
			t.Errorf("dst/tree/1.txt = %q, want old1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "2.txt")); string(got) != "new2" {
			t.Errorf("dst/tree/2.txt = %q, want new2", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "3.txt")); string(got) != "new3" {
			t.Errorf("dst/tree/3.txt = %q, want new3", got)
		}
	})

	t.Run("RefreshActionAcrossTree", func(t *testing.T) {
		m, srcDir, dstDir := setup(t)
		older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		newer := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		// 1.txt: src is newer -> overwrite; 2.txt: dst is newer -> skip.
		_ = os.Chtimes(filepath.Join(srcDir, "tree", "1.txt"), newer, newer)
		_ = os.Chtimes(filepath.Join(dstDir, "tree", "1.txt"), older, older)
		_ = os.Chtimes(filepath.Join(srcDir, "tree", "2.txt"), older, older)
		_ = os.Chtimes(filepath.Join(dstDir, "tree", "2.txt"), newer, newer)

		pressKey(tea.KeyF5, m)
		pressKey(tea.KeyEnter, m)
		// Press 'r' (Refresh) on 1.txt -> refreshes 1.txt and all remaining conflicts without re-prompting.
		press(m, 'r')
		if m.pop != nil || m.busy {
			t.Fatalf("expected Refresh to handle remaining conflicts automatically")
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "1.txt")); string(got) != "new1" {
			t.Errorf("1.txt (src newer) = %q, want new1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "2.txt")); string(got) != "old2" {
			t.Errorf("2.txt (dst newer) = %q, want old2", got)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "tree", "3.txt")); string(got) != "new3" {
			t.Errorf("3.txt = %q, want new3", got)
		}
	})

	t.Run("MoveFileAppendRemovesSource", func(t *testing.T) {
		base := t.TempDir()
		srcDir := filepath.Join(base, "src")
		dstDir := filepath.Join(base, "dst")
		_ = os.MkdirAll(srcDir, 0o755)
		_ = os.MkdirAll(dstDir, 0o755)
		_ = os.WriteFile(filepath.Join(srcDir, "log.txt"), []byte("+part2"), 0o644)
		_ = os.WriteFile(filepath.Join(dstDir, "log.txt"), []byte("part1"), 0o644)

		m := NewModelWithDirs(srcDir, dstDir).(*model)
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		selectEntry(t, m, "log.txt")

		pressKey(tea.KeyF6, m)
		pressKey(tea.KeyEnter, m)
		press(m, 'p')
		if _, err := os.Stat(filepath.Join(srcDir, "log.txt")); !os.IsNotExist(err) {
			t.Errorf("source log.txt should be removed after Move+Append, err=%v", err)
		}
		if got, _ := os.ReadFile(filepath.Join(dstDir, "log.txt")); string(got) != "part1+part2" {
			t.Errorf("dst log.txt = %q, want part1+part2", got)
		}
	})
}

func TestDeletePopupDefaultsToNo(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "doomed.txt")
	if err := os.WriteFile(target, []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "doomed.txt")

	pressKey(tea.KeyF8, m)
	if m.pop == nil || m.pop.sel != 1 || !m.pop.danger {
		t.Fatalf("pop = %+v, want danger popup with sel=1 (No) default", m.pop)
	}
	view := m.View()
	if !strings.Contains(view, m.theme.DangerBase) {
		t.Error("delete popup missing DN red danger palette")
	}
	// Selected button ([ No ]) must use the bright active highlight (matching
	// Cursor), never the dim color while unselected Yes looks brighter.
	if !strings.Contains(m.theme.DialogBtnSel, "48;5;37m") {
		t.Errorf("DialogBtnSel = %q, want bright teal active highlight (48;5;37m)", m.theme.DialogBtnSel)
	}
	if strings.Contains(m.theme.DialogBtn, "48;5;37m") {
		t.Errorf("DialogBtn = %q, unselected button must not use active cursor bright teal", m.theme.DialogBtn)
	}
	pressKey(tea.KeyEnter, m)
	if _, err := os.Stat(target); err != nil {
		t.Errorf("Enter on default-No popup must not delete: %v", err)
	}
}

// TestDeletePopupArrowClamping guards against pressing Right/l on the
// F8 Delete popup wrapping around from No (rightmost) onto Yes and
// deleting the file when the user meant to refuse.
func TestDeletePopupArrowClamping(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "keep.txt")
	if err := os.WriteFile(target, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "keep.txt")

	// F8 -> Right -> Enter must stay on No and NOT delete.
	pressKey(tea.KeyF8, m)
	pressKey(tea.KeyRight, m)
	if m.pop == nil || m.pop.sel != 1 {
		t.Fatalf("after Right on No, sel = %v, want 1 (clamped on No)", m.pop)
	}
	pressKey(tea.KeyEnter, m)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("F8 -> Right -> Enter deleted file: %v", err)
	}

	// F8 -> 'l' -> Enter must also stay on No and NOT delete.
	pressKey(tea.KeyF8, m)
	press(m, 'l')
	if m.pop == nil || m.pop.sel != 1 {
		t.Fatalf("after 'l' on No, sel = %v, want 1 (clamped on No)", m.pop)
	}
	pressKey(tea.KeyEnter, m)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("F8 -> l -> Enter deleted file: %v", err)
	}

	// F8 -> Left -> Left clamps on Yes (0), then Right moves back to No (1) -> Enter does NOT delete.
	pressKey(tea.KeyF8, m)
	pressKey(tea.KeyLeft, m)
	pressKey(tea.KeyLeft, m)
	if m.pop == nil || m.pop.sel != 0 {
		t.Fatalf("after Left x2, sel = %v, want 0 (clamped on Yes)", m.pop)
	}
	pressKey(tea.KeyRight, m)
	pressKey(tea.KeyRight, m)
	if m.pop == nil || m.pop.sel != 1 {
		t.Fatalf("after Right x2, sel = %v, want 1 (clamped on No)", m.pop)
	}
	pressKey(tea.KeyEnter, m)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("F8 -> Left -> Right -> Enter deleted file: %v", err)
	}

	// Tab still cycles between No (1) and Yes (0).
	pressKey(tea.KeyF8, m)
	pressKey(tea.KeyTab, m)
	if m.pop == nil || m.pop.sel != 0 {
		t.Fatalf("after Tab from No, sel = %v, want 0 (Yes)", m.pop)
	}
	pressKey(tea.KeyTab, m)
	if m.pop == nil || m.pop.sel != 1 {
		t.Fatalf("after second Tab, sel = %v, want 1 (No)", m.pop)
	}
	pressKey(tea.KeyEsc, m)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("file vanished after Esc: %v", err)
	}
}

func TestRenameOverwritePopup(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "a.txt"), []byte("from-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "b.txt"), []byte("from-b"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "a.txt")

	pressKey(tea.KeyF6, m)
	if m.pop == nil || m.pop.kind != popCopyMove {
		t.Fatalf("pop = %+v, want popCopyMove dialog", m.pop)
	}
	for range "a.txt" {
		drive(m, tea.KeyMsg{Type: tea.KeyBackspace})
	}
	typeString(m, "b.txt")
	pressKey(tea.KeyEnter, m)
	if m.pop == nil || m.pop.kind != popButtons || m.pending.kind != "conflict" {
		t.Fatalf("pop = %+v, pending = %+v, want conflict buttons popup", m.pop, m.pending)
	}
	press(m, 'o')
	if _, err := os.Stat(filepath.Join(base, "a.txt")); !os.IsNotExist(err) {
		t.Errorf("old name should be gone after overwrite rename, stat err = %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(base, "b.txt")); err != nil || string(data) != "from-a" {
		t.Errorf("b.txt = %q, err %v", data, err)
	}
	if got := m.panels[0].entries[m.panels[0].cursor].name; got != "b.txt" {
		t.Errorf("cursor after overwrite rename = %q, want b.txt", got)
	}
}

func TestProgressPopupRenders(t *testing.T) {
	now := time.Date(2026, 12, 27, 16, 0, 4, 0, time.UTC)
	m := NewModel(t.TempDir()).(*model)
	m.now = func() time.Time { return now }
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 1. Single-file copy shows title, source/dest paths, single bar, bytes, speed, elapsed, and [ Cancel ].
	m.busy = true
	m.opLabel = "copying"
	m.opSubj = "big.bin"
	m.opCurSrc = "/src/project/big.bin"
	m.opCurDst = "/dst/backup/big.bin"
	m.opFileDone, m.opFileTotal = 2*1024*1024, 4*1024*1024
	m.opDoneN, m.opTotalN = 2*1024*1024, 4*1024*1024
	m.opFilesDone, m.opFilesTotal = 0, 1
	m.opStart = now.Add(-4 * time.Second)

	rawView := m.View()
	plainView := stripSGR(rawView)
	for _, want := range []string{
		"Copy",
		"Copying the file",
		"/src/project/big.bin",
		"/dst/backup/big.bin",
		"█", "░", "50.0%",
		"2.0M / 4.0M",
		"512.0K/s",
		"Elapsed: 00:04",
		"ETA: 00:04",
		"[ Cancel ]",
	} {
		if !strings.Contains(plainView, want) {
			t.Errorf("single-file progress popup missing %q:\n%s", want, plainView)
		}
	}
	if !strings.Contains(rawView, m.theme.ProgressFill) || !strings.Contains(rawView, m.theme.ProgressTrack) {
		t.Error("progress popup missing theme ProgressFill/ProgressTrack colors")
	}
	if strings.Contains(plainView, "Total") {
		t.Errorf("single-file copy should not render a redundant Total bar:\n%s", plainView)
	}
	lines := strings.Split(rawView, "\n")
	if len(lines) != 24 {
		t.Fatalf("progress view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("progress view row %d width = %d, want 80", i, vw)
		}
		if i >= 2 && i <= 20 {
			pl := stripSGR(ln)
			if !strings.HasPrefix(pl, "║") && !strings.HasPrefix(pl, "╟") {
				t.Errorf("progress view row %d lost left panel border: %q", i, pl)
			}
			if !strings.HasSuffix(pl, "║") && !strings.HasSuffix(pl, "╢") {
				t.Errorf("progress view row %d lost right panel border: %q", i, pl)
			}
		}
	}

	// 2. Multi-file copy shows both File and Total bars plus file counter and left-truncated long paths.
	m.opSubj = "5 items"
	m.opCurSrc = "/very/deep/nested/source/directory/structure/that/exceeds/width/report_final.pdf"
	m.opCurDst = "/very/deep/nested/destination/directory/structure/that/exceeds/width/report_final.pdf"
	m.opFileDone, m.opFileTotal = 250, 1000
	m.opDoneN, m.opTotalN = 6000, 10000
	m.opFilesDone, m.opFilesTotal = 2, 5

	multiView := stripSGR(m.View())
	for _, want := range []string{
		"Copying the file",
		"report_final.pdf",
		"File", "25.0%",
		"Total", "60.0%",
		"Files: 2 / 5",
		"Elapsed: 00:04",
		"ETA: 00:03",
		"[ Cancel ]",
	} {
		if !strings.Contains(multiView, want) {
			t.Errorf("multi-file progress popup missing %q:\n%s", want, multiView)
		}
	}
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("multi-file progress row %d width = %d, want 80", i, vw)
		}
	}

	// 3. Delete progress shows Delete title, active entry path, item counter, elapsed + ETA, and no "to" row.
	m.opLabel = "deleting"
	m.opSubj = "old_tree"
	m.opCurSrc = "/tmp/old_tree/sub/stale.log"
	m.opCurDst = ""
	m.opDoneN, m.opTotalN = 3, 10
	m.opFilesDone, m.opFilesTotal = 3, 10

	delView := stripSGR(m.View())
	for _, want := range []string{"Delete", "Deleting", "/tmp/old_tree/sub/stale.log", "30.0%", "Items: 3 / 10", "Elapsed: 00:04", "ETA: 00:10", "[ Cancel ]"} {
		if !strings.Contains(delView, want) {
			t.Errorf("delete progress popup missing %q:\n%s", want, delView)
		}
	}

	// 3b. Network scan and indeterminate connect windows also show Elapsed + ETA.
	m.opLabel = "scanning"
	m.opSubj = "local /24 SMB"
	m.opCurSrc = ""
	m.opDoneN, m.opTotalN = 64, 254
	m.opStart = now.Add(-3 * time.Second)
	scanView := stripSGR(m.View())
	for _, want := range []string{"Network Scan", "Hosts: 64 / 254", "Elapsed: 00:03", "ETA: 00:09"} {
		if !strings.Contains(scanView, want) {
			t.Errorf("scan progress popup missing %q:\n%s", want, scanView)
		}
	}

	m.opLabel = "connecting"
	m.opSubj = "prod-web"
	m.opDoneN, m.opTotalN = 0, 0
	m.opStart = now.Add(-2 * time.Second)
	connView := stripSGR(m.View())
	for _, want := range []string{"SSH Connect", "prod-web", "Working…", "Elapsed: 00:02", "ETA: --:--"} {
		if !strings.Contains(connView, want) {
			t.Errorf("connect progress popup missing %q:\n%s", want, connView)
		}
	}

	// 4. Clicking [ Cancel ] triggers cancelOp cleanly.
	cancelled := false
	m.opCancel = func() { cancelled = true }
	_, _, hit := m.buildProgressBoxLayout(80)
	top := (24 - hit.outerH) / 2
	left := (80 - hit.outerW) / 2
	m.Update(tea.MouseMsg{
		X:      left + hit.outerW/2,
		Y:      top + hit.cancelRow,
		Action: tea.MouseActionPress,
		Button: tea.MouseButtonLeft,
	})
	if !cancelled {
		t.Fatal("clicking [ Cancel ] in progress dialog did not invoke opCancel")
	}

	// 5. Narrow terminal (44x20) still renders with exact row widths.
	m.Update(tea.WindowSizeMsg{Width: 44, Height: 20})
	m.opLabel = "copying"
	m.opFilesDone, m.opFilesTotal = 1, 3
	m.opDoneN, m.opTotalN = 500, 1000
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 44 {
			t.Errorf("narrow progress row %d width = %d, want 44", i, vw)
		}
	}
}

func TestFileOpsReportCurrentFileProgress(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "b.txt"), []byte("beta-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Copy directory tree reports each source and destination path plus file counts.
	var snaps []opProgress
	_, err := copyBetween(context.Background(), hostFS, srcDir, hostFS, filepath.Join(dstDir, "src"), copyOpts{
		mode: owOverwrite,
		onProgress: func(p opProgress) error {
			snaps = append(snaps, p)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("copyBetween failed: %v", err)
	}
	seenA, seenB := false, false
	for _, s := range snaps {
		if strings.HasSuffix(s.curSrc, "a.txt") && strings.HasSuffix(s.curDst, "a.txt") {
			seenA = true
		}
		if strings.HasSuffix(s.curSrc, filepath.Join("sub", "b.txt")) && strings.HasSuffix(s.curDst, filepath.Join("sub", "b.txt")) {
			seenB = true
		}
	}
	if !seenA || !seenB {
		t.Fatalf("copyBetween progress missed source/dst files (seenA=%v seenB=%v)", seenA, seenB)
	}
	last := snaps[len(snaps)-1]
	if last.filesDone != 2 || last.filesTotal != 2 || last.done != 15 || last.total != 15 {
		t.Fatalf("final copy snapshot = %+v, want files 2/2 bytes 15/15", last)
	}

	// Remove directory tree reports every deleted file and dir path with exact item totals.
	var delSnaps []opProgress
	if err := removeBetweenWithProgress(context.Background(), hostFS, filepath.Join(dstDir, "src"), func(p opProgress) error {
		delSnaps = append(delSnaps, p)
		return nil
	}); err != nil {
		t.Fatalf("removeBetweenWithProgress failed: %v", err)
	}
	if len(delSnaps) == 0 {
		t.Fatal("expected progress callbacks from removeBetweenWithProgress")
	}
	delLast := delSnaps[len(delSnaps)-1]
	// Entries: a.txt, sub/b.txt, sub, src -> 4 entries.
	if delLast.done != 4 || delLast.total != 4 {
		t.Fatalf("final delete snapshot = %+v, want 4/4", delLast)
	}
	sawDeletedFile := false
	for _, s := range delSnaps {
		if strings.HasSuffix(s.curSrc, "b.txt") {
			sawDeletedFile = true
		}
	}
	if !sawDeletedFile {
		t.Fatalf("delete progress never reported b.txt: %+v", delSnaps)
	}

	// Archive extraction reports archive member path and destination path.
	zipPath := filepath.Join(base, "pack.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w1, _ := zw.Create("dir/hello.txt")
	_, _ = w1.Write([]byte("from-zip"))
	_ = zw.Close()
	_ = zf.Close()

	afs, err := openArchive(zipPath)
	if err != nil {
		t.Fatalf("openArchive failed: %v", err)
	}
	var extSnaps []opProgress
	_, err = extractArchiveToFS(context.Background(), afs, "dir", hostFS, filepath.Join(dstDir, "out"), copyOpts{
		mode: owOverwrite,
		onProgress: func(p opProgress) error {
			extSnaps = append(extSnaps, p)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("extractArchiveToFS failed: %v", err)
	}
	sawMember := false
	for _, s := range extSnaps {
		if s.curSrc == "pack.zip:/dir/hello.txt" && strings.HasSuffix(s.curDst, "hello.txt") {
			sawMember = true
		}
	}
	if !sawMember {
		t.Fatalf("extract progress missed archive member path: %+v", extSnaps)
	}
}

// TestCompositedPopupsPreserveWidthAndFrame checks that every popup
// kind (including DN Copy/Move and 2-row File Exists conflict popups)
// composites cleanly over the 80x24 panel screen without breaking any
// row's visible width or erasing the outer panel ║ walls.
func TestCompositedPopupsPreserveWidthAndFrame(t *testing.T) {
	const w, h = 80, 24
	m := NewModel(t.TempDir()).(*model)
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})

	conflictLabels := make([]string, len(conflictButtons))
	conflictHotkeys := make([]rune, len(conflictButtons))
	for i, b := range conflictButtons {
		conflictLabels[i] = b.label
		conflictHotkeys[i] = b.hotkey
	}

	cases := []*popup{
		{kind: popInput, title: "Make Directory", body: []string{"Create directory:"}, buf: []rune("test")},
		{kind: popButtons, title: "Delete", body: []string{"Delete x?"}, buttons: []string{"Yes", "No"}, sel: 1, danger: true},
		{
			kind: popCopyMove, title: "Copy", body: []string{`Copy "hello.txt" to:`},
			buf: []rune("/tmp/destination"), focus: focusRadio, radio: int(owOverwrite),
			buttons: []string{"OK", "Cancel"}, btnHotkeys: []rune{'o', 'c'}, sel: 0,
		},
		{
			kind: popButtons, title: "Warning", alignLeft: true,
			body: []string{
				"File already exists: sub/config.toml",
				"",
				"New:          1.2K  27.12.2026 12:15:00  (newer)",
				"Existing:     980B  25.12.2026 09:30:12",
			},
			buttons: conflictLabels, btnHotkeys: conflictHotkeys, btnRowBreak: conflictBtnRowBreak, sel: 0,
		},
	}
	for _, p := range cases {
		m.pop = p
		lines := strings.Split(m.View(), "\n")
		if len(lines) != h {
			t.Fatalf("popup %q view height = %d, want %d", p.title, len(lines), h)
		}
		for i, ln := range lines {
			if vw := visWidth(ln); vw != w {
				t.Errorf("popup %q row %d visible width = %d, want %d:\n%q", p.title, i, vw, w, stripSGR(ln))
			}
			// Panel rows (rows 2..20) must preserve outer ║ walls on both edges!
			if i >= 2 && i <= 20 {
				plain := stripSGR(ln)
				if !strings.HasPrefix(plain, "║") && !strings.HasPrefix(plain, "╟") {
					t.Errorf("popup %q row %d lost left panel border: %q", p.title, i, plain)
				}
				if !strings.HasSuffix(plain, "║") && !strings.HasSuffix(plain, "╢") {
					t.Errorf("popup %q row %d lost right panel border: %q", p.title, i, plain)
				}
			}
		}
		if !strings.Contains(m.View(), m.theme.Shadow) {
			t.Errorf("popup %q missing Turbo Vision drop shadow", p.title)
		}
	}
	// Also test F1 Help popup.
	m.pop = nil
	pressKey(tea.KeyF1, m)
	if m.pop == nil || m.pop.kind != popInfo {
		t.Fatalf("F1 did not open help popup")
	}
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != w {
			t.Errorf("help popup row %d width = %d, want %d", i, vw, w)
		}
	}
	pressKey(tea.KeyEnter, m)
	if m.pop != nil {
		t.Fatal("Enter did not close help popup")
	}
}

func TestEntryFGColors(t *testing.T) {
	th := ThemeClassicGray
	cases := []struct {
		name string
		e    entry
		want string
	}{
		{"symlink", entry{name: "lnk", isSymlink: true}, th.SymlinkFG},
		{"dir", entry{name: "sub", isDir: true}, th.DirFG},
		{"exec", entry{name: "run.sh", mode: 0o755}, th.ExecFG},
		{"archive", entry{name: "pack.zip"}, th.ArchiveFG},
		{"hidden", entry{name: ".secret"}, th.HiddenFG},
		{"plain", entry{name: "notes.txt"}, th.PlainFG},
	}
	for _, c := range cases {
		if got := entryFG(c.e); got != c.want {
			t.Errorf("entryFG(%s) = %q, want %q", c.name, got, c.want)
		}
	}
}
