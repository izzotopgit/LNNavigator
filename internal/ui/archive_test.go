package ui

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type testArchiveFile struct {
	name    string
	body    string
	mode    os.FileMode
	modTime time.Time
	isDir   bool
}

func writeTestZip(t *testing.T, zipPath string, files []testArchiveFile) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, item := range files {
		hdr := &zip.FileHeader{
			Name:     item.name,
			Method:   zip.Deflate,
			Modified: item.modTime,
		}
		if item.isDir {
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
			hdr.SetMode(os.ModeDir | 0o755)
		} else {
			mode := item.mode
			if mode == 0 {
				mode = 0o644
			}
			hdr.SetMode(mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if !item.isDir {
			if _, err := w.Write([]byte(item.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTestTar(t *testing.T, tarPath string, gzipped bool, files []testArchiveFile) {
	t.Helper()
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var tw *tar.Writer
	var gz *gzip.Writer
	if gzipped {
		gz = gzip.NewWriter(f)
		tw = tar.NewWriter(gz)
	} else {
		tw = tar.NewWriter(f)
	}

	for _, item := range files {
		mod := item.modTime
		if mod.IsZero() {
			mod = time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
		}
		if item.isDir {
			hdr := &tar.Header{
				Name:     item.name,
				Mode:     0o755,
				Typeflag: tar.TypeDir,
				ModTime:  mod,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			continue
		}
		mode := item.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name:     item.name,
			Mode:     int64(mode.Perm()),
			Size:     int64(len(item.body)),
			Typeflag: tar.TypeReg,
			ModTime:  mod,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArchiveBrowseNavigationAndHistoryZip(t *testing.T) {
	base := t.TempDir()
	zipPath := filepath.Join(base, "pack.zip")
	ts := time.Date(2026, 12, 20, 14, 30, 0, 0, time.UTC)
	writeTestZip(t, zipPath, []testArchiveFile{
		// Implicit nested directories (no explicit "src/" or "src/sub/" headers).
		{name: "src/sub/main.go", body: "package main\n", mode: 0o644, modTime: ts},
		{name: "readme.txt", body: "hello archive\n", mode: 0o644, modTime: ts},
		{name: "nested.zip", body: "not really a zip", mode: 0o644, modTime: ts},
		// Zip-Slip path must be ignored.
		{name: "../evil.txt", body: "nope", mode: 0o644, modTime: ts},
	})

	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "pack.zip")

	// Enter into pack.zip.
	drive(m, keyType(tea.KeyEnter))
	p := m.panels[0]
	if !p.inArchive() || p.archDir != "" {
		t.Fatalf("after Enter on zip: inArchive=%v archDir=%q msg=%q", p.inArchive(), p.archDir, m.message)
	}
	if got := p.displayPath(); got != zipPath+":/" {
		t.Errorf("displayPath = %q, want %q", got, zipPath+":/")
	}
	// Verify Zip-Slip entry was dropped and implicit "src" dir was synthesized.
	var names []string
	for _, e := range p.entries {
		names = append(names, e.name)
	}
	wantNames := []string{"..", "src", "nested.zip", "readme.txt"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("archive root entries = %v, want %v", names, wantNames)
	}

	// Entering nested archive inside archive should report clear message.
	selectEntry(t, m, "nested.zip")
	drive(m, keyType(tea.KeyEnter))
	if !strings.Contains(m.message, "nested archives") {
		t.Errorf("nested archive msg = %q, want nested archives notice", m.message)
	}

	// Descend into src -> sub.
	selectEntry(t, m, "src")
	drive(m, keyType(tea.KeyEnter))
	if p.archDir != "src" {
		t.Fatalf("archDir = %q, want src", p.archDir)
	}
	selectEntry(t, m, "sub")
	drive(m, keyType(tea.KeyEnter))
	if p.archDir != "src/sub" {
		t.Fatalf("archDir = %q, want src/sub", p.archDir)
	}

	// Verify 80x24 rendering inside archive keeps exact width & shows ":/src/sub".
	view := stripSGR(m.View())
	if !strings.Contains(view, "pack.zip:/src/sub") {
		t.Errorf("view missing archive path badge:\n%s", view)
	}
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("archive view row %d width = %d, want 80", i, vw)
		}
	}

	// Backspace up: src/sub -> src (cursor on "sub") -> root (cursor on "src") -> host dir (cursor on "pack.zip").
	drive(m, keyType(tea.KeyBackspace))
	if p.archDir != "src" || p.entries[p.cursor].name != "sub" {
		t.Fatalf("after 1st BS: archDir=%q cursor=%q", p.archDir, p.entries[p.cursor].name)
	}
	drive(m, keyType(tea.KeyBackspace))
	if p.archDir != "" || p.entries[p.cursor].name != "src" {
		t.Fatalf("after 2nd BS: archDir=%q cursor=%q", p.archDir, p.entries[p.cursor].name)
	}
	// Enter on ".." exits archive back to host dir with cursor on pack.zip.
	p.cursor = 0
	drive(m, keyType(tea.KeyEnter))
	if p.inArchive() {
		t.Fatalf("still in archive after Enter on ..")
	}
	if p.entries[p.cursor].name != "pack.zip" {
		t.Errorf("cursor after exiting archive = %q, want pack.zip", p.entries[p.cursor].name)
	}

	// Directory history '[' jumps right back into the archive root!
	press(m, '[')
	if !p.inArchive() || p.archDir != "" {
		t.Fatalf("after '[' history back: inArchive=%v archDir=%q", p.inArchive(), p.archDir)
	}
	press(m, ']')
	if p.inArchive() {
		t.Fatalf("after ']' history fwd: expected host dir")
	}
}

func TestArchiveViewAndReadOnlyGuards(t *testing.T) {
	base := t.TempDir()
	tgzPath := filepath.Join(base, "bundle.tar.gz")
	writeTestTar(t, tgzPath, true, []testArchiveFile{
		{name: "docs/notes.txt", body: "line one\r\nline two\n", mode: 0o644},
	})

	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "bundle.tar.gz")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "docs")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "notes.txt")

	// F3 opens read-only viewer on archive member.
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil {
		t.Fatalf("F3 inside archive did not open viewer (msg=%q)", m.message)
	}
	if m.viewer.rw {
		t.Error("archive viewer must be read-only")
	}
	if len(m.viewer.lines) < 2 || m.viewer.lines[0] != "line one" || m.viewer.lines[1] != "line two" {
		t.Fatalf("viewer lines = %q", m.viewer.lines)
	}
	if !strings.Contains(m.viewer.path, "bundle.tar.gz:/docs/notes.txt") {
		t.Errorf("viewer path = %q", m.viewer.path)
	}
	drive(m, keyType(tea.KeyEsc))

	// F4, F6, F7, F8 inside archive all refuse cleanly as read-only.
	for _, tc := range []struct {
		name string
		key  tea.KeyType
	}{
		{"F4", tea.KeyF4},
		{"F6", tea.KeyF6},
		{"F7", tea.KeyF7},
		{"F8", tea.KeyF8},
	} {
		drive(m, keyType(tc.key))
		if m.pop != nil || m.viewer != nil {
			t.Errorf("%s inside archive should not open popup/viewer", tc.name)
		}
		if !strings.Contains(m.message, "read-only") {
			t.Errorf("%s inside archive message = %q, want read-only notice", tc.name, m.message)
		}
	}
}

func TestArchiveExtractFileAndDirWithOverwrite(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	newer := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	older := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)

	zipPath := filepath.Join(srcDir, "release.zip")
	writeTestZip(t, zipPath, []testArchiveFile{
		{name: "app/run.sh", body: "#!/bin/sh\necho hi\n", mode: 0o755, modTime: newer},
		{name: "app/sub/cfg.ini", body: "key=val\n", mode: 0o644, modTime: newer},
		{name: "notes.txt", body: "archive-new", mode: 0o644, modTime: newer},
	})

	// Pre-populate conflicting notes.txt in dstDir.
	dstNotes := filepath.Join(dstDir, "notes.txt")
	_ = os.WriteFile(dstNotes, []byte("host-old"), 0o644)
	_ = os.Chtimes(dstNotes, older, older)

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "release.zip")
	drive(m, keyType(tea.KeyEnter))

	// 1. Extract single file with interactive overwrite conflict (Append via 'p', then Overwrite via 'o').
	selectEntry(t, m, "notes.txt")
	drive(m, keyType(tea.KeyF5))
	if m.pop == nil || m.pop.kind != popCopyMove || m.pop.title != "Extract" {
		t.Fatalf("F5 in archive pop = %+v, want Extract dialog", m.pop)
	}
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "conflict" {
		t.Fatalf("expected File Exists conflict popup on notes.txt, got pop=%+v pending=%+v", m.pop, m.pending)
	}
	press(m, 'p')
	if data, err := os.ReadFile(dstNotes); err != nil || string(data) != "host-oldarchive-new" {
		t.Fatalf("after extract+append: %q, err %v", data, err)
	}

	// Re-extract with Alt+o (Overwrite all) -> no second prompt.
	drive(m, keyType(tea.KeyF5))
	pressAlt(m, 'o')
	drive(m, keyType(tea.KeyEnter))
	if m.pop != nil || m.busy {
		t.Fatalf("expected direct overwrite extraction with Alt+o")
	}
	if data, err := os.ReadFile(dstNotes); err != nil || string(data) != "archive-new" {
		t.Fatalf("after extract+overwrite: %q, err %v", data, err)
	}

	// 2. Extract entire subdirectory "app" from zip.
	selectEntry(t, m, "app")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if m.message != "extracted: app" {
		t.Errorf("dir extract message = %q, want extracted: app", m.message)
	}
	runPath := filepath.Join(dstDir, "app", "run.sh")
	if data, err := os.ReadFile(runPath); err != nil || string(data) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("extracted run.sh = %q, err %v", data, err)
	}
	if info, err := os.Stat(runPath); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Errorf("extracted run.sh should preserve exec bit, mode=%v err=%v", info.Mode(), err)
	}
	if data, err := os.ReadFile(filepath.Join(dstDir, "app", "sub", "cfg.ini")); err != nil || string(data) != "key=val\n" {
		t.Fatalf("extracted cfg.ini = %q, err %v", data, err)
	}

	// 3. Switching to dst panel and trying to copy INTO the archive panel must be refused.
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "notes.txt")
	drive(m, keyType(tea.KeyF5))
	if m.pop != nil || !strings.Contains(m.message, "read-only") {
		t.Errorf("copy into archive panel: pop=%+v msg=%q, want read-only refusal", m.pop, m.message)
	}
}

func TestArchiveTarAndCorruptArchiveHandling(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	tarPath := filepath.Join(srcDir, "plain.tar")
	writeTestTar(t, tarPath, false, []testArchiveFile{
		{name: "dir/a.txt", body: "tar-a"},
		{name: "dir/b.txt", body: "tar-b"},
	})
	badZip := filepath.Join(srcDir, "broken.zip")
	_ = os.WriteFile(badZip, []byte("not a valid zip"), 0o644)

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Broken zip surfaces error without entering broken state.
	selectEntry(t, m, "broken.zip")
	drive(m, keyType(tea.KeyEnter))
	if m.panels[0].inArchive() || !strings.HasPrefix(m.message, "archive: ") {
		t.Fatalf("broken zip: inArchive=%v msg=%q", m.panels[0].inArchive(), m.message)
	}

	// Uncompressed .tar browses and extracts subtree cleanly.
	selectEntry(t, m, "plain.tar")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatalf("failed to enter plain.tar: msg=%q", m.message)
	}
	selectEntry(t, m, "dir")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	for _, tc := range []struct{ rel, want string }{
		{"dir/a.txt", "tar-a"},
		{"dir/b.txt", "tar-b"},
	} {
		if got, err := os.ReadFile(filepath.Join(dstDir, tc.rel)); err != nil || string(got) != tc.want {
			t.Errorf("%s = %q (err %v), want %q", tc.rel, got, err, tc.want)
		}
	}
}
