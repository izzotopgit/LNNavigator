package ui

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

// connectPanelToTestSFTP connects panel 0 of m to a fresh loopback
// SFTP server rooted at remoteRoot, trusting the host key automatically.
func connectPanelToTestSFTP(t *testing.T, m *model, remoteRoot string) {
	t.Helper()
	sshDir := t.TempDir()
	keyPath, pubKey := generateTestKeyPair(t, sshDir, "id_ed25519", "")
	srv := startTestSFTPServer(t, remoteRoot, "testuser", "testpass", pubKey)

	cfgText := fmt.Sprintf("Host archbox\n    HostName %s\n    User testuser\n    Port %d\n    IdentityFile %s\n    IdentitiesOnly yes\n",
		srv.host, srv.port, keyPath)
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	m.sshDir = sshDir
	t.Cleanup(func() { m.closeAllRemotes() })

	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	drive(m, keyType(tea.KeyEnter))          // SSH submenu
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // archbox
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "sshhostkey" {
		t.Fatalf("expected host key prompt, got pop=%+v msg=%q", m.pop, m.message)
	}
	drive(m, keyRune('t'))
	if m.panels[0].remote == nil {
		t.Fatalf("failed to connect test SFTP panel: msg=%q", m.message)
	}
}

func TestRemoteArchiveBrowseViewExtractFindAndTempCleanup(t *testing.T) {
	localDst := t.TempDir()
	remoteRoot := t.TempDir()
	subDir := filepath.Join(remoteRoot, "releases")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tgzPath := filepath.Join(subDir, "service.tar.gz")
	writeTestTar(t, tgzPath, true, []testArchiveFile{
		{name: "etc/app.conf", body: "port=8080\nmode=prod\n", mode: 0o644},
		{name: "bin/start.sh", body: "#!/bin/sh\necho start\n", mode: 0o755},
	})
	badZip := filepath.Join(subDir, "corrupt.zip")
	if err := os.WriteFile(badZip, []byte("definitely not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(localDst, localDst).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	connectPanelToTestSFTP(t, m, remoteRoot)

	// Enter releases/ on remote SFTP panel (creates remote history entry).
	selectEntry(t, m, "releases")
	drive(m, keyType(tea.KeyEnter))
	p0 := m.panels[0]
	if p0.path != subDir {
		t.Fatalf("remote path = %q, want %q", p0.path, subDir)
	}

	// Corrupt remote archive surfaces Archive Error popup and stays on remote dir.
	selectEntry(t, m, "corrupt.zip")
	drive(m, keyType(tea.KeyEnter))
	if p0.inArchive() {
		t.Fatalf("corrupt remote zip should not enter archive")
	}
	if m.pop == nil || m.pop.title != "Archive Error" {
		t.Fatalf("expected Archive Error popup, got pop=%+v msg=%q", m.pop, m.message)
	}
	drive(m, keyType(tea.KeyEsc))

	// Valid remote .tar.gz below 16 MiB threshold opens directly asynchronously.
	selectEntry(t, m, "service.tar.gz")
	drive(m, keyType(tea.KeyEnter))
	if !p0.inArchive() || !p0.isRemote() {
		t.Fatalf("expected remote panel inside archive, inArchive=%v isRemote=%v msg=%q", p0.inArchive(), p0.isRemote(), m.message)
	}
	if !p0.archive.tempFile {
		t.Fatalf("expected temp cache backing remote archive")
	}
	tmpPath := p0.archive.filePath
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("expected temp cache file %q to exist while open: %v", tmpPath, err)
	}
	wantDisplay := "sftp://archbox:" + tgzPath + ":/"
	if got := p0.displayPath(); got != wantDisplay {
		t.Errorf("displayPath = %q, want %q", got, wantDisplay)
	}
	// Render check at 80x24 inside remote archive.
	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != 24 {
		t.Fatalf("view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("remote archive row %d width = %d, want 80", i, vw)
		}
	}

	// Descend into etc/, verify F3 viewer shows remote display path (not /tmp).
	selectEntry(t, m, "etc")
	drive(m, keyType(tea.KeyEnter))
	if p0.archDir != "etc" {
		t.Fatalf("archDir = %q, want etc", p0.archDir)
	}
	selectEntry(t, m, "app.conf")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil {
		t.Fatalf("F3 inside remote archive failed: %q", m.message)
	}
	if !strings.HasPrefix(m.viewer.path, "sftp://archbox:") || !strings.HasSuffix(m.viewer.path, "service.tar.gz:/etc/app.conf") {
		t.Errorf("viewer.path = %q, want sftp://archbox:...service.tar.gz:/etc/app.conf", m.viewer.path)
	}
	drive(m, keyType(tea.KeyEsc))

	// Extract app.conf from remote archive to local opposite panel via F5.
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if data, err := os.ReadFile(filepath.Join(localDst, "app.conf")); err != nil || string(data) != "port=8080\nmode=prod\n" {
		t.Fatalf("extracted app.conf = %q, err %v", data, err)
	}

	// Directory history '[' inside remote archive goes back from etc -> root without closing temp file.
	drive(m, keyRune('['))
	if !p0.inArchive() || p0.archDir != "" {
		t.Fatalf("after '[' inside remote archive: inArchive=%v archDir=%q", p0.inArchive(), p0.archDir)
	}
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("temp cache should stay alive while navigating inside remote archive: %v", err)
	}

	// Alt+F7 Find File inside remote archive finds and jumps to bin/start.sh.
	drive(m, tea.KeyMsg{Type: tea.KeyF7, Alt: true})
	if m.pop == nil || m.pop.kind != popFind {
		t.Fatalf("expected Find File dialog inside remote archive")
	}
	typeString(m, "*.sh")
	drive(m, keyType(tea.KeyEnter))
	if len(m.pop.find.results) != 1 || m.pop.find.results[0].name != "start.sh" {
		t.Fatalf("find results inside remote archive = %+v", m.pop.find.results)
	}
	drive(m, keyType(tea.KeyEnter)) // Jump
	if !p0.inArchive() || p0.archDir != "bin" || p0.entries[p0.cursor].name != "start.sh" {
		t.Fatalf("after Find Jump in remote archive: inArchive=%v archDir=%q cursor=%q",
			p0.inArchive(), p0.archDir, p0.entries[p0.cursor].name)
	}

	// Exit bin -> archive root -> remote releases/ dir; verify temp file is removed
	// and cursor lands on service.tar.gz while staying connected to SFTP.
	drive(m, keyType(tea.KeyBackspace))
	drive(m, keyType(tea.KeyBackspace))
	if p0.inArchive() {
		t.Fatalf("expected to exit remote archive")
	}
	if !p0.isRemote() || p0.path != subDir {
		t.Fatalf("after exiting remote archive: isRemote=%v path=%q, want %q", p0.isRemote(), p0.path, subDir)
	}
	if p0.entries[p0.cursor].name != "service.tar.gz" {
		t.Errorf("cursor after exit = %q, want service.tar.gz", p0.entries[p0.cursor].name)
	}
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp cache %q was not deleted on exit (err=%v)", tmpPath, err)
	}

	// History '[' from releases/ skips the closed remote archive and returns to remoteRoot.
	drive(m, keyRune('['))
	if p0.inArchive() || p0.path != remoteRoot {
		t.Fatalf("after '[' past closed remote archive: inArchive=%v path=%q, want %q", p0.inArchive(), p0.path, remoteRoot)
	}

	// Re-enter releases/ -> service.tar.gz and verify closeAllRemotes cleans up temp cache on quit.
	selectEntry(t, m, "releases")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "service.tar.gz")
	drive(m, keyType(tea.KeyEnter))
	if !p0.inArchive() {
		t.Fatalf("failed to re-enter remote archive")
	}
	tmpPath2 := p0.archive.filePath
	m.closeAllRemotes()
	if _, err := os.Stat(tmpPath2); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp cache %q was not deleted by closeAllRemotes (err=%v)", tmpPath2, err)
	}
}

func TestArchiveSizeThresholdPromptSafeDefaultCancel(t *testing.T) {
	localDir := t.TempDir()
	remoteRoot := t.TempDir()
	writeTestZip(t, filepath.Join(localDir, "local.zip"), []testArchiveFile{
		{name: "a.txt", body: "zip"},
	})
	writeTestTar(t, filepath.Join(localDir, "local.tar.gz"), true, []testArchiveFile{
		{name: "b.txt", body: "tar"},
	})
	writeTestTar(t, filepath.Join(remoteRoot, "big.tar.gz"), true, []testArchiveFile{
		{name: "r.txt", body: "remote"},
	})

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Check threshold math defaults: 16 MiB remote, 128 MiB local tar, never local zip.
	if m.archiveNeedsConfirm("a.tar.gz", 15<<20, true) {
		t.Error("15 MiB remote archive should not prompt under 16 MiB default")
	}
	if !m.archiveNeedsConfirm("a.tar.gz", 16<<20, true) {
		t.Error("16 MiB remote archive should prompt under 16 MiB default")
	}
	if !m.archiveNeedsConfirm("a.tar.gz", -1, true) {
		t.Error("unknown-size remote archive should prompt")
	}
	if m.archiveNeedsConfirm("huge.zip", 500<<20, false) {
		t.Error("local .zip should never prompt regardless of size")
	}
	if m.archiveNeedsConfirm("a.tar.gz", 127<<20, false) {
		t.Error("127 MiB local .tar.gz should not prompt under 128 MiB default")
	}
	if !m.archiveNeedsConfirm("a.tar.gz", 128<<20, false) {
		t.Error("128 MiB local .tar.gz should prompt under 128 MiB default")
	}

	// Set thresholds to 0 MiB (always prompt) to exercise UI dialogs without writing multi-MB test fixtures.
	m.localTarPromptMB = intPtr(0)
	m.remoteArchivePromptMB = intPtr(0)

	// Local .zip STILL opens directly with zero prompt even when localTarPromptMB=0.
	selectEntry(t, m, "local.zip")
	drive(m, keyType(tea.KeyEnter))
	if m.pop != nil || !m.panels[0].inArchive() {
		t.Fatalf("local.zip should open directly, pop=%+v inArchive=%v", m.pop, m.panels[0].inArchive())
	}
	drive(m, keyType(tea.KeyBackspace))

	// Local .tar.gz prompts with safe default [ Cancel ].
	selectEntry(t, m, "local.tar.gz")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pop.title != "Open Large Archive" || m.pop.sel != 1 {
		t.Fatalf("expected Open Large Archive popup defaulting to Cancel (sel=1), got pop=%+v", m.pop)
	}
	// Accidental double-Enter hits Cancel and does NOT open.
	drive(m, keyType(tea.KeyEnter))
	if m.panels[0].inArchive() || m.pop != nil {
		t.Fatalf("default Enter on large archive prompt should cancel")
	}
	// Open via hotkey 'o'.
	drive(m, keyType(tea.KeyEnter))
	drive(m, keyRune('o'))
	if !m.panels[0].inArchive() {
		t.Fatalf("hotkey 'o' should open local tar archive, msg=%q", m.message)
	}
	drive(m, keyType(tea.KeyBackspace))

	// Remote archive prompts with "Open Remote Archive" defaulting to [ Cancel ].
	connectPanelToTestSFTP(t, m, remoteRoot)
	selectEntry(t, m, "big.tar.gz")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pop.title != "Open Remote Archive" || m.pop.sel != 1 {
		t.Fatalf("expected Open Remote Archive popup defaulting to Cancel (sel=1), got pop=%+v", m.pop)
	}
	// Verify 80x24 popup rendering geometry.
	view := m.View()
	for i, ln := range strings.Split(view, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("confirm popup row %d width = %d, want 80", i, vw)
		}
	}
	if !strings.Contains(stripSGR(view), "Open Remote Archive") || !strings.Contains(stripSGR(view), "Cancel") {
		t.Errorf("confirm popup missing expected text:\n%s", stripSGR(view))
	}
	// Accidental Enter cancels safely.
	drive(m, keyType(tea.KeyEnter))
	if m.panels[0].inArchive() {
		t.Fatalf("default Enter on remote archive prompt should cancel")
	}
	// Re-open prompt and confirm with hotkey 'd' (Download).
	drive(m, keyType(tea.KeyEnter))
	drive(m, keyRune('d'))
	if !m.panels[0].inArchive() {
		t.Fatalf("hotkey 'd' should download and open remote archive, msg=%q", m.message)
	}
}

// slowArchiveFS wraps localFS but makes Open() emit one chunk and then
// block until Close() is called, simulating a stalled remote download.
type slowArchiveFS struct {
	localFS
	fileSize int64
	started  chan struct{}
	closed   atomic.Bool
}

func (s *slowArchiveFS) ID() string            { return "slow:1" }
func (s *slowArchiveFS) displayPrefix() string { return "sftp://slowbox" }

func (s *slowArchiveFS) Open(p string) (io.ReadCloser, error) {
	return &blockingReader{
		started: s.started,
		closed:  &s.closed,
		unblock: make(chan struct{}),
	}, nil
}

type blockingReader struct {
	mu      sync.Mutex
	sentOne bool
	started chan struct{}
	once    sync.Once
	closed  *atomic.Bool
	unblock chan struct{}
}

func (b *blockingReader) Read(p []byte) (int, error) {
	b.mu.Lock()
	first := !b.sentOne
	b.sentOne = true
	b.mu.Unlock()
	if first {
		n := copy(p, make([]byte, min(len(p), 1024)))
		b.once.Do(func() { close(b.started) })
		return n, nil
	}
	<-b.unblock
	return 0, errors.New("connection closed")
}

func (b *blockingReader) Close() error {
	if b.closed.CompareAndSwap(false, true) {
		close(b.unblock)
	}
	return nil
}

func TestRemoteArchiveEscCancelUnblocksImmediately(t *testing.T) {
	dir := t.TempDir()
	sfs := &slowArchiveFS{
		fileSize: 64 << 20,
		started:  make(chan struct{}),
	}

	// 1. Direct openRemoteArchive cancellation unblocks promptly and cleans up temp cache.
	ctx, cancel := context.WithCancel(context.Background())
	var progCount atomic.Int32
	errCh := make(chan error, 1)
	go func() {
		_, err := openRemoteArchive(ctx, sfs, "/var/backups/huge.tar.gz", "sftp://slowbox:/var/backups/huge.tar.gz", sfs.fileSize, func(pr opProgress) error {
			progCount.Add(1)
			return nil
		})
		errCh <- err
	}()

	select {
	case <-sfs.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow remote read to start")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("openRemoteArchive err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("openRemoteArchive did not unblock promptly on cancel")
	}
	if !sfs.closed.Load() {
		t.Error("expected remote reader to be closed on cancel")
	}
	if progCount.Load() == 0 {
		t.Error("expected at least one progress callback before cancel")
	}

	// 2. UI-level Esc cancel during startOpenArchive renders progress box cleanly and cancels.
	sfs2 := &slowArchiveFS{
		fileSize: 64 << 20,
		started:  make(chan struct{}),
	}
	m := NewModelWithDirs(dir, dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	cmd := m.startOpenArchive(0, sfs2, "/var/backups/huge.tar.gz", "sftp://slowbox:/var/backups/huge.tar.gz", sfs2.fileSize, true)
	if !m.busy || cmd == nil {
		t.Fatalf("expected busy=true and wait cmd")
	}
	select {
	case <-sfs2.started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UI slow archive download to start")
	}

	// Render progress box at 80x24 while downloading.
	view := m.View()
	plain := stripSGR(view)
	for i, ln := range strings.Split(view, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("progress box row %d width = %d, want 80", i, vw)
		}
	}
	if !strings.Contains(plain, "Open Archive") || !strings.Contains(plain, "Downloading remote archive") || !strings.Contains(plain, "Cancel") {
		t.Errorf("progress box missing expected text:\n%s", plain)
	}

	// Press Esc and drain pending waitOp messages to completion.
	m.Update(keyType(tea.KeyEsc))
	drainCmd(m, cmd)
	if m.busy {
		t.Fatal("model still busy after Esc cancel")
	}
	if m.panels[0].inArchive() {
		t.Fatal("panel should not enter archive after Esc cancel")
	}
	if m.message != "cancelled" {
		t.Errorf("message after Esc cancel = %q, want cancelled", m.message)
	}
	if !sfs2.closed.Load() {
		t.Error("expected UI Esc cancel to close remote reader")
	}
}
