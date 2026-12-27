package ui

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	yzip "github.com/yeka/zip"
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

// writeEncryptedTestZip writes a .zip archive encrypted with either
// yzip.AES256Encryption or yzip.StandardEncryption (ZipCrypto).
func writeEncryptedTestZip(t *testing.T, zipPath, password string, method yzip.EncryptionMethod, files []testArchiveFile) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := yzip.NewWriter(f)
	for _, item := range files {
		w, err := zw.Encrypt(item.name, password, method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

// Self-contained .7z fixtures containing hello.txt ("hello 7z\n") and
// sub/secret.txt ("deep secret\n"), password "secret7z" for encrypted variants.
const (
	testPlain7zB64    = "N3q8ryccAASA/mdthgAAAAAAAAAhAAAAAAAAAB5RgdEBABRoZWxsbyA3egpkZWVwIHNlY3JldAoAAACBMweuD8+SbmAP6+qcvzY9/nHKUfIBtqg9yPLP+44a0fBboAG2kHY+b8kdr0c4p5oWviccsJIcYv8P0w//1aPe73VHWAB/oxAhUSPPN/6/lK7/GV4DelwH+unfRITuGZzPdRh97RezAAAAABcGGQEJbQAHCwEAASMDAQEFXQAQAAAMgIYKAeOYDAUAAA=="
	testEncFiles7zB64 = "N3q8ryccAAR8+vLsqQAAAAAAAAAiAAAAAAAAAFsB1Np9outNJFcQDPt2E2E8kbKGaZwuWJ5R1Jf/EcDlMo0plwAAgTMHrg/QDrA8nzkQnJ+m1TPasi6xAeYgxBooSCWy8u5j4WbZA6lncUfduvtUjlgaQn3UqaUSaHQZCmtSPkZLdArI3zbn5+jdx7nDp5T4Pxn75jJcPVrYbhOsEIls7e/97URUDh5j0oQ7kLGLqErbAvz+Si1DUzCzUqNsC+WpkRbFVBpAAAAAFwYgAQmAiQAHCwEAASMDAQEFXQAQAAAMgKYKASs9ERkAAA=="
	testEncHdr7zB64   = "N3q8ryccAASvnBsQsAAAAAAAAAA+AAAAAAAAAJonxfvYD0Zr6UawtOrBRUrIU/0DieE81vfP3SC6okHpxdGS3JIX0mEhoBPrzpZptSnZ0spoTCBcPBYw8cmHDDai4s//hbWvsDy9PBBrN35fu8/5WSCHXwFeXgGk+MFV7MGWnAulEUXenLXfOT0FOMi3moEln0qCLyEW9kg6gkU4eXTRdjhxLKJXZmBj3O9PAkyvVxmuG+FQR20rRhQdyMrhNluObhoq81O6QYu1ahXq/c+CoBcGIAEJgJAABwsBAAIkBvEHARJTDyeATA+bOnn4+hpQYSi0SrQjAwEBBV0AEAAAAQAMgImApgoB9mwJFQAA"
)

func writeBase64Fixture(t *testing.T, dst, b64 string) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// RAR5 pure-Go minimal test writer (stored files, optional file or
// header AES-256-CBC encryption) so RAR tests run offline with zero
// external rar binaries.
func rar5CalcKeys(pass, salt []byte, kdfLog2 int) (aesKey, pwCheck []byte) {
	kdfCount := 1 << uint(kdfLog2)
	prf := hmac.New(sha256.New, pass)
	_, _ = prf.Write(salt)
	_, _ = prf.Write([]byte{0, 0, 0, 1})
	t := prf.Sum(nil)
	u := append([]byte(nil), t...)
	kdfCount--
	var keys [3][]byte
	for i, iter := range []int{kdfCount, 16, 16} {
		for iter > 0 {
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range u {
				t[j] ^= u[j]
			}
			iter--
		}
		keys[i] = append([]byte(nil), t...)
	}
	pw := keys[2]
	for i, v := range pw[8:] {
		pw[i&7] ^= v
	}
	pw = pw[:8]
	sum := sha256.Sum256(pw)
	pw = append(pw, sum[:4]...)
	return keys[0], pw
}

func rar5AppendVint(b []byte, v uint64) []byte {
	var tmp [10]byte
	n := binary.PutUvarint(tmp[:], v)
	return append(b, tmp[:n]...)
}

func rar5WrapBlock(body []byte) []byte {
	var sizeAndBody []byte
	sizeAndBody = rar5AppendVint(sizeAndBody, uint64(len(body)))
	sizeAndBody = append(sizeAndBody, body...)
	crc := crc32.ChecksumIEEE(sizeAndBody)
	out := make([]byte, 4+len(sizeAndBody))
	binary.LittleEndian.PutUint32(out[:4], crc)
	copy(out[4:], sizeAndBody)
	return out
}

func rar5EncryptCBC(key, iv, plain []byte) []byte {
	pad := (16 - len(plain)%16) % 16
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	blk, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(out, padded)
	return out
}

func writeTestRar5(t *testing.T, rarPath, password string, encryptHeaders bool, files []testArchiveFile) {
	t.Helper()
	var buf bytes.Buffer
	// RAR5 signature.
	buf.Write([]byte{'R', 'a', 'r', '!', 0x1a, 0x07, 0x01, 0x00})

	const kdfLog2 = 1 // 2 iterations: fast in unit tests
	salt := []byte("0123456789abcdef")
	iv := []byte("fedcba9876543210")

	var hdrKey []byte
	writeBlock := func(rawBlock []byte) {
		if hdrKey == nil {
			buf.Write(rawBlock)
			return
		}
		buf.Write(iv)
		buf.Write(rar5EncryptCBC(hdrKey, iv, rawBlock))
	}

	if encryptHeaders && password != "" {
		key, pwCheck := rar5CalcKeys([]byte(password), salt, kdfLog2)
		var eb []byte
		eb = rar5AppendVint(eb, 4) // block5Encrypt
		eb = rar5AppendVint(eb, 0) // block flags
		eb = rar5AppendVint(eb, 0) // enc version 0
		eb = rar5AppendVint(eb, 1) // enc5CheckPresent
		eb = append(eb, byte(kdfLog2))
		eb = append(eb, salt...)
		eb = append(eb, pwCheck...)
		buf.Write(rar5WrapBlock(eb))
		hdrKey = key
	}

	// Main archive header (type 1).
	var mainBlk []byte
	mainBlk = rar5AppendVint(mainBlk, 1) // block5Arc
	mainBlk = rar5AppendVint(mainBlk, 0) // block flags
	mainBlk = rar5AppendVint(mainBlk, 0) // archive flags
	writeBlock(rar5WrapBlock(mainBlk))

	// File blocks (type 2).
	for _, item := range files {
		plain := []byte(item.body)
		payload := plain
		var extra []byte
		if password != "" && !item.isDir {
			fkey, pwCheck := rar5CalcKeys([]byte(password), salt, kdfLog2)
			payload = rar5EncryptCBC(fkey, iv, plain)
			var rec []byte
			rec = rar5AppendVint(rec, 1) // file5ExtraCrypt
			rec = rar5AppendVint(rec, 0) // version 0
			rec = rar5AppendVint(rec, 1) // file5ExtraCryptCheckPresent
			rec = append(rec, byte(kdfLog2))
			rec = append(rec, salt...)
			rec = append(rec, iv...)
			rec = append(rec, pwCheck...)
			extra = rar5AppendVint(extra, uint64(len(rec)))
			extra = append(extra, rec...)
		}

		var bflags uint64
		if len(extra) > 0 {
			bflags |= 0x0001 // block5HasExtra
		}
		if !item.isDir && len(payload) > 0 {
			bflags |= 0x0002 // block5HasData
		}

		var fb []byte
		fb = rar5AppendVint(fb, 2) // block5File
		fb = rar5AppendVint(fb, bflags)
		if len(extra) > 0 {
			fb = rar5AppendVint(fb, uint64(len(extra)))
		}
		if bflags&0x0002 != 0 {
			fb = rar5AppendVint(fb, uint64(len(payload)))
		}
		var fflags uint64 = 0x0004 // file5HasCRC32
		if item.isDir {
			fflags = 0x0001 // file5IsDir
		}
		fb = rar5AppendVint(fb, fflags)
		fb = rar5AppendVint(fb, uint64(len(plain)))
		mode := item.mode
		if mode == 0 {
			mode = 0o644
		}
		fb = rar5AppendVint(fb, uint64(mode.Perm()))
		if fflags&0x0004 != 0 {
			var crcBuf [4]byte
			binary.LittleEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(plain))
			fb = append(fb, crcBuf[:]...)
		}
		fb = rar5AppendVint(fb, 0) // compression info: store (method 0)
		fb = rar5AppendVint(fb, 1) // host OS: Unix
		fb = rar5AppendVint(fb, uint64(len(item.name)))
		fb = append(fb, item.name...)
		fb = append(fb, extra...)

		writeBlock(rar5WrapBlock(fb))
		if bflags&0x0002 != 0 {
			buf.Write(payload)
		}
	}

	// End of archive block (type 5).
	var endBlk []byte
	endBlk = rar5AppendVint(endBlk, 5) // block5End
	endBlk = rar5AppendVint(endBlk, 0) // block flags
	endBlk = rar5AppendVint(endBlk, 0) // end flags
	writeBlock(rar5WrapBlock(endBlk))

	if err := os.WriteFile(rarPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptedZipAESAndZipCryptoViewAndExtract(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	aesZip := filepath.Join(srcDir, "aes.zip")
	writeEncryptedTestZip(t, aesZip, "open-sesame", yzip.AES256Encryption, []testArchiveFile{
		{name: "notes.txt", body: "aes secret content\n"},
		{name: "second.txt", body: "second secret\n"},
	})
	legacyZip := filepath.Join(srcDir, "legacy.zip")
	writeEncryptedTestZip(t, legacyZip, "zippass", yzip.StandardEncryption, []testArchiveFile{
		{name: "secret.txt", body: strings.Repeat("zipcrypto payload line\n", 4)},
	})

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 1. AES-256 ZIP: browsing succeeds immediately without password prompt.
	selectEntry(t, m, "aes.zip")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() || m.pop != nil {
		t.Fatalf("aes.zip should browse without prompt: inArchive=%v pop=%+v msg=%q", m.panels[0].inArchive(), m.pop, m.message)
	}

	// F3 on notes.txt triggers Archive Password popup.
	selectEntry(t, m, "notes.txt")
	drive(m, keyType(tea.KeyF3))
	if m.pop == nil || m.pop.kind != popPassword || m.pop.title != "Archive Password" {
		t.Fatalf("expected Archive Password popup on F3, got pop=%+v", m.pop)
	}
	// Wrong password re-prompts with "Incorrect password".
	typeString(m, "wrong")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.viewer != nil || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password re-prompt, pop=%+v viewer=%v", m.pop, m.viewer)
	}
	// Esc cancels cleanly.
	drive(m, keyType(tea.KeyEsc))
	if m.pop != nil || m.viewer != nil {
		t.Fatalf("Esc should dismiss password prompt")
	}
	// F3 again -> right password opens viewer and caches password for F5.
	drive(m, keyType(tea.KeyF3))
	typeString(m, "open-sesame")
	drive(m, keyType(tea.KeyEnter))
	if m.viewer == nil || len(m.viewer.lines) == 0 || m.viewer.lines[0] != "aes secret content" {
		t.Fatalf("viewer after right password = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))

	// F5 extract second.txt uses cached session password with zero extra prompt.
	selectEntry(t, m, "second.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if m.pop != nil || m.busy {
		t.Fatalf("expected cached password extract without extra prompt, pop=%+v busy=%v", m.pop, m.busy)
	}
	if data, err := os.ReadFile(filepath.Join(dstDir, "second.txt")); err != nil || string(data) != "second secret\n" {
		t.Fatalf("extracted second.txt = %q, err %v", data, err)
	}
	drive(m, keyType(tea.KeyBackspace))

	// 2. ZipCrypto ZIP: F5 extract prompts interactively, rejects wrong pass, extracts on right pass.
	selectEntry(t, m, "legacy.zip")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "secret.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter)) // starts async extract -> pauses on Archive Password
	if m.pop == nil || m.pending.kind != "archivepass" {
		t.Fatalf("expected archivepass prompt during ZipCrypto extract, pop=%+v pend=%+v", m.pop, m.pending)
	}
	// Wrong password re-prompts without leaving partial destination file.
	typeString(m, "badpass")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "archivepass" || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password re-prompt during ZipCrypto extract, pop=%+v msg=%q", m.pop, m.message)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "secret.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrong password should not leave extracted file behind (err=%v)", err)
	}
	// Esc at password prompt cancels extraction cleanly.
	drive(m, keyType(tea.KeyEsc))
	if m.busy || m.message != "cancelled" {
		t.Fatalf("after Esc at extract password prompt: busy=%v msg=%q", m.busy, m.message)
	}
	// Retry F5 with correct password.
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	typeString(m, "zippass")
	drive(m, keyType(tea.KeyEnter))
	if m.busy || m.pop != nil {
		t.Fatalf("extract should finish cleanly: busy=%v pop=%+v msg=%q", m.busy, m.pop, m.message)
	}
	if data, err := os.ReadFile(filepath.Join(dstDir, "secret.txt")); err != nil || string(data) != strings.Repeat("zipcrypto payload line\n", 4) {
		t.Fatalf("extracted ZipCrypto secret.txt = %q, err %v", data, err)
	}
}

func TestSevenZipPlainEncryptedAndRemoteSFTP(t *testing.T) {
	base := t.TempDir()
	localDir := filepath.Join(base, "local")
	dstDir := filepath.Join(base, "dst")
	remoteRoot := filepath.Join(base, "remote")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)
	_ = os.MkdirAll(remoteRoot, 0o755)

	writeBase64Fixture(t, filepath.Join(localDir, "plain.7z"), testPlain7zB64)
	writeBase64Fixture(t, filepath.Join(localDir, "enc_files.7z"), testEncFiles7zB64)
	writeBase64Fixture(t, filepath.Join(remoteRoot, "enc_hdr.7z"), testEncHdr7zB64)

	m := NewModelWithDirs(localDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 1. Plain local .7z: browse, view sub/secret.txt, extract sub/.
	selectEntry(t, m, "plain.7z")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatalf("failed to enter plain.7z: msg=%q", m.message)
	}
	selectEntry(t, m, "sub")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "secret.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.lines[0] != "deep secret" {
		t.Fatalf("7z viewer = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyType(tea.KeyBackspace))
	selectEntry(t, m, "sub")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if data, err := os.ReadFile(filepath.Join(dstDir, "sub", "secret.txt")); err != nil || string(data) != "deep secret\n" {
		t.Fatalf("extracted 7z sub/secret.txt = %q, err %v", data, err)
	}
	drive(m, keyType(tea.KeyBackspace))

	// 2. File-encrypted .7z: browse immediately, prompt on F3, reuse cached password on F5.
	selectEntry(t, m, "enc_files.7z")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() || m.pop != nil {
		t.Fatalf("enc_files.7z should browse headers without prompt, pop=%+v msg=%q", m.pop, m.message)
	}
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF3))
	if m.pop == nil || m.pop.kind != popPassword {
		t.Fatalf("expected password prompt on F3 in enc_files.7z, pop=%+v", m.pop)
	}
	typeString(m, "wrong7z")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password prompt on enc_files.7z, pop=%+v", m.pop)
	}
	typeString(m, "secret7z")
	drive(m, keyType(tea.KeyEnter))
	if m.viewer == nil || m.viewer.lines[0] != "hello 7z" {
		t.Fatalf("enc_files.7z viewer = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))
	// Extract hello.txt with cached password.
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if data, err := os.ReadFile(filepath.Join(dstDir, "hello.txt")); err != nil || string(data) != "hello 7z\n" {
		t.Fatalf("extracted enc_files.7z hello.txt = %q, err %v", data, err)
	}
	drive(m, keyType(tea.KeyBackspace))

	// 3. Header-encrypted .7z (-mhe=on) over live SFTP: prompts on Enter, retries locally, caches password.
	connectPanelToTestSFTP(t, m, remoteRoot)
	selectEntry(t, m, "enc_hdr.7z")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "archivepass" {
		t.Fatalf("expected archivepass prompt opening enc_hdr.7z over SFTP, pop=%+v pend=%+v msg=%q", m.pop, m.pending, m.message)
	}
	typeString(m, "nope")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password retry on enc_hdr.7z, pop=%+v", m.pop)
	}
	typeString(m, "secret7z")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() || !m.panels[0].isRemote() {
		t.Fatalf("expected remote panel inside enc_hdr.7z, inArchive=%v isRemote=%v msg=%q", m.panels[0].inArchive(), m.panels[0].isRemote(), m.message)
	}
	// F3 inside already-unlocked header-encrypted .7z needs no second prompt.
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.lines[0] != "hello 7z" {
		t.Fatalf("enc_hdr.7z F3 viewer = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))
}

func TestRar5PlainEncryptedFilesAndEncryptedHeaders(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)

	writeTestRar5(t, filepath.Join(srcDir, "plain.rar"), "", false, []testArchiveFile{
		{name: "docs/readme.txt", body: "hello rar5\n", mode: 0o644},
	})
	writeTestRar5(t, filepath.Join(srcDir, "enc_files.rar"), "rarpass", false, []testArchiveFile{
		{name: "secret.txt", body: "rar file secret\n", mode: 0o644},
	})
	writeTestRar5(t, filepath.Join(srcDir, "enc_hdr.rar"), "hdrpass", true, []testArchiveFile{
		{name: "top.txt", body: "rar header secret\n", mode: 0o644},
	})

	// Multi-volume detection check.
	if !isMultiVolumeArchiveName("backup.part1.rar") || !isMultiVolumeArchiveName("archive.7z.001") {
		t.Error("expected multi-volume archive names to be detected")
	}
	if isMultiVolumeArchiveName("plain.rar") || isMultiVolumeArchiveName("plain.7z") {
		t.Error("single-volume archives misclassified as multi-volume")
	}

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 1. Plain RAR5: browse, view, extract.
	selectEntry(t, m, "plain.rar")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatalf("failed to open plain.rar: msg=%q", m.message)
	}
	selectEntry(t, m, "docs")
	drive(m, keyType(tea.KeyEnter))
	selectEntry(t, m, "readme.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.lines[0] != "hello rar5" {
		t.Fatalf("plain.rar viewer = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if data, err := os.ReadFile(filepath.Join(dstDir, "readme.txt")); err != nil || string(data) != "hello rar5\n" {
		t.Fatalf("extracted plain.rar readme.txt = %q, err %v", data, err)
	}
	drive(m, keyType(tea.KeyBackspace))
	drive(m, keyType(tea.KeyBackspace))

	// 2. File-encrypted RAR5: browse immediately, prompt on F5, reject wrong pass, extract on right pass.
	selectEntry(t, m, "enc_files.rar")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() || m.pop != nil {
		t.Fatalf("enc_files.rar should browse without prompt, pop=%+v msg=%q", m.pop, m.message)
	}
	selectEntry(t, m, "secret.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "archivepass" {
		t.Fatalf("expected archivepass prompt extracting enc_files.rar, pop=%+v pend=%+v", m.pop, m.pending)
	}
	typeString(m, "wrongrar")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password prompt on enc_files.rar, pop=%+v", m.pop)
	}
	typeString(m, "rarpass")
	drive(m, keyType(tea.KeyEnter))
	if data, err := os.ReadFile(filepath.Join(dstDir, "secret.txt")); err != nil || string(data) != "rar file secret\n" {
		t.Fatalf("extracted enc_files.rar secret.txt = %q, err %v", data, err)
	}
	drive(m, keyType(tea.KeyBackspace))

	// 3. Header-encrypted RAR5: prompt on Enter, retry wrong pass, then browse & view cleanly.
	selectEntry(t, m, "enc_hdr.rar")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pending.kind != "archivepass" {
		t.Fatalf("expected archivepass prompt opening enc_hdr.rar, pop=%+v pend=%+v msg=%q", m.pop, m.pending, m.message)
	}
	typeString(m, "badhdr")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !strings.Contains(strings.Join(m.pop.body, " "), "Incorrect password") {
		t.Fatalf("expected Incorrect password prompt on enc_hdr.rar, pop=%+v", m.pop)
	}
	typeString(m, "hdrpass")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].inArchive() {
		t.Fatalf("failed to enter enc_hdr.rar after right password, msg=%q", m.message)
	}
	selectEntry(t, m, "top.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.lines[0] != "rar header secret" {
		t.Fatalf("enc_hdr.rar viewer = %+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))
}
