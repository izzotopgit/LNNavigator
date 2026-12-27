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

func keyAltF7() tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyF7, Alt: true}
}

func makeFindFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string][]byte{
		"README.md":               []byte("# Project\nWelcome to lnn\n"),
		"notes.txt":               []byte("plain text file\n"),
		"src/main.go":             []byte("package main\n\nfunc main() {\n\t// TODO: wire needle here\n}\n"),
		"src/sub/helper.go":       []byte("package sub\n\nconst Greeting = \"Hello NEEDLE World\"\n"),
		"src/sub/Config.JSON":     []byte("{\"key\": \"value\"}\n"),
		"src/sub/deep/secret.txt": []byte("line1\nline2\nline3\nfound needle on line 4\nline5\n"),
		"src/sub/deep/binary.dat": {0x7f, 'E', 'L', 'F', 0x00, 'n', 'e', 'e', 'd', 'l', 'e', 0x00},
		"empty_dir/.keep":         []byte(""),
		"docs/guide.md":           []byte("Guide without match\n"),
		"src/sub/longline.txt":    []byte(strings.Repeat("a", 200) + "NEEDLE_CENTER" + strings.Repeat("b", 200) + "\n"),
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink cycle pointing back to root must never cause infinite recursion.
	_ = os.Symlink(root, filepath.Join(root, "src", "loop_to_root"))
	return root
}

func TestRunFindFSNameGlobsAndSubstrings(t *testing.T) {
	root := makeFindFixture(t)

	// Multi-glob mask (*.go;*.md), case-insensitive, recursive.
	var got []string
	stats, err := runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:  "*.go;*.md",
		Recursive: true,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			got = append(got, res.relPath)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runFindFS error: %v", err)
	}
	if stats.truncated {
		t.Fatal("unexpected truncation")
	}
	want := []string{"README.md", "docs/guide.md", "src/main.go", "src/sub/helper.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("matches = %v, want %v", got, want)
	}

	// Plain substring without wildcards matches case-insensitively by default.
	got = nil
	_, err = runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:  "config",
		Recursive: true,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			got = append(got, res.relPath)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runFindFS substring error: %v", err)
	}
	if len(got) != 1 || got[0] != "src/sub/Config.JSON" {
		t.Fatalf("substring matches = %v, want [src/sub/Config.JSON]", got)
	}

	// Case-sensitive search must distinguish Config.JSON vs config.
	got = nil
	_, err = runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:      "config",
		Recursive:     true,
		CaseSensitive: true,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			got = append(got, res.relPath)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runFindFS case-sensitive error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("case-sensitive matches = %v, want none", got)
	}

	// Non-recursive only searches top-level entries.
	got = nil
	_, err = runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:  "*.md",
		Recursive: false,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			got = append(got, res.relPath)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runFindFS non-recursive error: %v", err)
	}
	if len(got) != 1 || got[0] != "README.md" {
		t.Fatalf("non-recursive matches = %v, want [README.md]", got)
	}

	// Invalid glob syntax returns a clear error.
	if _, err := compileFindMatcher("[unclosed", false); err == nil {
		t.Fatal("expected error for malformed glob pattern")
	}
}

func TestRunFindFSContentBinarySkipAndCap(t *testing.T) {
	root := makeFindFixture(t)

	// Case-insensitive content search skips binary.dat and reports line numbers + snippets.
	var results []findResult
	_, err := runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:  "*",
		Content:   "needle",
		Recursive: true,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			results = append(results, res)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("content search error: %v", err)
	}

	byRel := make(map[string]findResult, len(results))
	for _, r := range results {
		byRel[r.relPath] = r
	}
	if _, binaryMatched := byRel["src/sub/deep/binary.dat"]; binaryMatched {
		t.Fatal("binary file containing NUL bytes should be skipped")
	}
	if r, ok := byRel["src/sub/deep/secret.txt"]; !ok || r.matchLine != 4 || !strings.Contains(r.matchText, "found needle on line 4") {
		t.Fatalf("secret.txt match = %+v (ok=%v), want line 4 snippet", r, ok)
	}
	if r, ok := byRel["src/sub/helper.go"]; !ok || r.matchLine != 3 {
		t.Fatalf("helper.go match = %+v (ok=%v), want line 3", r, ok)
	}
	if r, ok := byRel["src/sub/longline.txt"]; !ok || !strings.Contains(r.matchText, "NEEDLE_CENTER") {
		t.Fatalf("longline.txt snippet should keep matched center visible, got %+v", r)
	}

	// Case-sensitive content search excludes lowercase "needle" files.
	results = nil
	_, err = runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:      "*",
		Content:       "NEEDLE",
		Recursive:     true,
		CaseSensitive: true,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			results = append(results, res)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("case-sensitive content search error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("case-sensitive NEEDLE matches = %d (%+v), want 2", len(results), results)
	}

	// MaxResults cap truncates cleanly.
	var capped int
	stats, err := runFindFS(context.Background(), hostFS, root, findParams{
		NameMask:   "*",
		Recursive:  true,
		MaxResults: 3,
	}, findCallbacks{
		onMatch: func(res findResult) error {
			capped++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("capped search error: %v", err)
	}
	if capped != 3 || !stats.truncated {
		t.Fatalf("capped=%d truncated=%v, want 3 and true", capped, stats.truncated)
	}

	// Cancelled context stops immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = runFindFS(ctx, hostFS, root, findParams{NameMask: "*", Recursive: true}, findCallbacks{})
	if err != context.Canceled {
		t.Fatalf("cancelled err = %v, want context.Canceled", err)
	}
}

func TestFindUIAltF7SearchJumpAndHistory(t *testing.T) {
	root := makeFindFixture(t)
	m := NewModel(root).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Alt+F7 opens Find File form.
	drive(m, keyAltF7())
	if m.pop == nil || m.pop.kind != popFind || m.pop.find == nil {
		t.Fatalf("expected popFind after Alt+F7, got %+v", m.pop)
	}
	if m.pop.find.phase != findPhaseForm {
		t.Fatalf("phase = %d, want findPhaseForm", m.pop.find.phase)
	}

	// Verify form renders cleanly at 80x24 with drop shadow.
	formLines := strings.Split(m.View(), "\n")
	if len(formLines) != 24 {
		t.Fatalf("form view height = %d, want 24", len(formLines))
	}
	for i, ln := range formLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("form row %d width = %d, want 80: %q", i, vw, stripSGR(ln))
		}
	}

	// Typing replaces default "*" mask, then Enter runs the search.
	typeString(m, "*.go")
	if got := string(m.pop.find.maskBuf); got != "*.go" {
		t.Fatalf("maskBuf = %q, want *.go", got)
	}
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pop.find == nil || m.pop.find.phase != findPhaseResults {
		t.Fatalf("expected findPhaseResults after Enter, got pop=%+v", m.pop)
	}
	if m.pop.find.running {
		t.Fatal("search should have finished via drive()")
	}
	if len(m.pop.find.results) != 2 {
		t.Fatalf("results = %+v, want 2 .go files", m.pop.find.results)
	}

	// Verify results dialog renders cleanly at 80x24.
	resLines := strings.Split(m.View(), "\n")
	if len(resLines) != 24 {
		t.Fatalf("results view height = %d, want 24", len(resLines))
	}
	for i, ln := range resLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("results row %d width = %d, want 80: %q", i, vw, stripSGR(ln))
		}
	}

	// Move down to src/sub/helper.go and press Enter to jump.
	drive(m, keyType(tea.KeyDown))
	if got := m.pop.find.results[m.pop.find.cursor].relPath; got != "src/sub/helper.go" {
		t.Fatalf("selected result = %q, want src/sub/helper.go", got)
	}
	drive(m, keyType(tea.KeyEnter))

	if m.pop != nil {
		t.Fatal("Find dialog should close after jumping to result")
	}
	p := m.panels[m.active]
	wantDir := filepath.Join(root, "src", "sub")
	if p.path != wantDir {
		t.Fatalf("panel path after jump = %q, want %q", p.path, wantDir)
	}
	if p.entries[p.cursor].name != "helper.go" {
		t.Fatalf("cursor entry after jump = %q, want helper.go", p.entries[p.cursor].name)
	}

	// Directory history '[' jumps right back to the original root directory.
	drive(m, keyRune('['))
	if p.path != root {
		t.Fatalf("panel path after '[' history back = %q, want %q", p.path, root)
	}

	// Reopening via Alt+F7 opens the previous search results directly with
	// the cursor preserved on src/sub/helper.go.
	drive(m, keyAltF7())
	if m.pop == nil || m.pop.find == nil {
		t.Fatal("expected popFind on second Alt+F7")
	}
	if m.pop.find.phase != findPhaseResults {
		t.Fatalf("phase on reopen = %d, want findPhaseResults", m.pop.find.phase)
	}
	if len(m.pop.find.results) != 2 || m.pop.find.cursor != 1 {
		t.Fatalf("reopened results=%d cursor=%d, want 2 and 1", len(m.pop.find.results), m.pop.find.cursor)
	}
	if got := m.pop.find.results[m.pop.find.cursor].relPath; got != "src/sub/helper.go" {
		t.Fatalf("reopened cursor result = %q, want src/sub/helper.go", got)
	}

	// Pressing Alt+F7 again from Results switches to New Search with the
	// remembered mask "*.go" and root refreshed to the current active dir.
	drive(m, keyAltF7())
	if m.pop.find.phase != findPhaseForm || string(m.pop.find.maskBuf) != "*.go" {
		t.Fatalf("expected findPhaseForm with mask *.go, phase=%d mask=%q", m.pop.find.phase, string(m.pop.find.maskBuf))
	}
	if m.pop.find.rootDir != root {
		t.Fatalf("refreshed rootDir = %q, want %q", m.pop.find.rootDir, root)
	}

	// Esc from form without running a new search preserves previous results.
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyType(tea.KeyCtrlF))
	if m.pop == nil || m.pop.find == nil || m.pop.find.phase != findPhaseResults || len(m.pop.find.results) != 2 {
		t.Fatalf("expected previous results preserved after form Esc, got %+v", m.pop)
	}

	// Running a new search with zero matches clears saved results so the
	// next Alt+F7 opens the form instead of an empty results dialog.
	drive(m, keyRune('n'))
	typeString(m, "*.doesnotexist")
	drive(m, keyType(tea.KeyEnter))
	if len(m.pop.find.results) != 0 {
		t.Fatalf("expected 0 results for nonexistent mask, got %d", len(m.pop.find.results))
	}
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyAltF7())
	if m.pop == nil || m.pop.find == nil || m.pop.find.phase != findPhaseForm {
		t.Fatalf("expected findPhaseForm after empty search, got %+v", m.pop)
	}
}

func TestFindUIContentSearchAndViewerJump(t *testing.T) {
	root := makeFindFixture(t)
	m := NewModel(root).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 26})

	// Open via F9 -> File -> hotkey 'f' (Find file...).
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('f'))
	if m.pop == nil || m.pop.kind != popFind {
		t.Fatalf("expected popFind via F9 File menu, got %+v", m.pop)
	}

	// Leave mask as "*", Tab to Containing, type "line 4", Enter to search.
	drive(m, keyType(tea.KeyTab))
	typeString(m, "line 4")
	drive(m, keyType(tea.KeyEnter))

	if len(m.pop.find.results) != 1 {
		t.Fatalf("content results = %+v, want 1 match", m.pop.find.results)
	}
	res := m.pop.find.results[0]
	if res.relPath != "src/sub/deep/secret.txt" || res.matchLine != 4 {
		t.Fatalf("unexpected result: %+v", res)
	}

	// F3 opens the viewer positioned directly on line 4 (cursor index 3).
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil {
		t.Fatal("expected viewer open after F3 on search result")
	}
	if m.viewer.cursor != 3 {
		t.Fatalf("viewer cursor = %d, want 3 (line 4)", m.viewer.cursor)
	}

	// Esc closes viewer and returns directly to Find Results dialog.
	drive(m, keyType(tea.KeyEsc))
	if m.viewer != nil {
		t.Fatal("viewer should close on Esc")
	}
	if m.pop == nil || m.pop.kind != popFind || m.pop.find.phase != findPhaseResults {
		t.Fatalf("expected Find Results still open under viewer, got %+v", m.pop)
	}

	// 'n' returns to the criteria form for a new search.
	drive(m, keyRune('n'))
	if m.pop.find.phase != findPhaseForm {
		t.Fatalf("expected findPhaseForm after 'n', got %d", m.pop.find.phase)
	}

	// Invalid mask shows inline validation error and stays on form.
	typeString(m, "[bad")
	drive(m, keyType(tea.KeyEnter))
	if m.pop.find.phase != findPhaseForm || m.pop.find.errMsg == "" {
		t.Fatalf("expected inline mask error on form, phase=%d errMsg=%q", m.pop.find.phase, m.pop.find.errMsg)
	}

	// Esc closes form cleanly.
	drive(m, keyType(tea.KeyEsc))
	if m.pop != nil {
		t.Fatal("expected Esc to close Find form")
	}
}

func TestFindUIInsideArchiveAndMouse(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "bundle.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range map[string]string{
		"a/one.txt":       "alpha\nbeta\n",
		"a/b/target.conf": "port=8080\nfindme=yes\n",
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
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	m := NewModel(dir).(*model)
	m.now = func() time.Time { return now }
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Enter the zip archive.
	selectEntry(t, m, "bundle.zip")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatal("expected panel inside bundle.zip")
	}

	// Alt+F7 inside archive: search by content "findme".
	drive(m, keyAltF7())
	drive(m, keyType(tea.KeyTab))
	typeString(m, "findme")
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pop.find == nil || len(m.pop.find.results) != 1 {
		t.Fatalf("expected 1 archive search match, got %+v", m.pop)
	}
	if got := m.pop.find.results[0].relPath; got != "a/b/target.conf" {
		t.Fatalf("archive match = %q, want a/b/target.conf", got)
	}

	// Double-click the result row with the mouse to jump inside the archive.
	_, _, hit := m.buildFindResultsBoxLayout(m.pop, 80)
	top := max(0, (24-hit.outerH)/2)
	left := max(0, (80-hit.outerW)/2)
	rowY := top + hit.listTopRow
	clickX := left + 4

	drive(m, mouseClick(clickX, rowY))
	now = now.Add(150 * time.Millisecond)
	drive(m, mouseClick(clickX, rowY))

	if m.pop != nil {
		t.Fatal("double-clicking search result should jump and close dialog")
	}
	p := m.panels[0]
	if !p.inArchive() || p.archDir != "a/b" || p.entries[p.cursor].name != "target.conf" {
		t.Fatalf("after archive jump: inArchive=%v archDir=%q cursor=%q", p.inArchive(), p.archDir, p.entries[p.cursor].name)
	}
}
