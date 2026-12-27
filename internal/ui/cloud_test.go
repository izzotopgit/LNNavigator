package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/pkg/sftp"
)

// stdioReadWriteCloser binds os.Stdin and os.Stdout into one
// io.ReadWriteCloser for pkg/sftp.NewServer inside the test helper
// subprocess.
type stdioReadWriteCloser struct {
	r io.ReadCloser
	w io.WriteCloser
}

func (s stdioReadWriteCloser) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s stdioReadWriteCloser) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s stdioReadWriteCloser) Close() error {
	_ = s.w.Close()
	return s.r.Close()
}

// TestRcloneHelperProcess is invoked as a subprocess by
// TestCloudEndToEndStdioSFTPAndFileOps via a tiny wrapper script to
// emulate "rclone listremotes --long" and "rclone serve sftp --stdio"
// using a real pkg/sftp server over stdin/stdout without requiring
// rclone to be installed on the test host.
func TestRcloneHelperProcess(t *testing.T) {
	if os.Getenv("LNN_TEST_RCLONE_HELPER") != "1" {
		return
	}
	// Arguments after "--" are the emulated rclone arguments.
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "listremotes":
		_, _ = io.WriteString(os.Stdout, "gdrive:          drive\nicloud:          iclouddrive\nexpired:         drive\n")
		os.Exit(0)
	case "serve":
		// Expected: serve sftp --stdio --vfs-cache-mode writes <remote>:
		target := args[len(args)-1]
		if target == "expired:" {
			_, _ = io.WriteString(os.Stderr, "2026/12/27 23:30:00 ERROR : couldn't fetch token: invalid_grant: Token has been expired or revoked\n")
			os.Exit(1)
		}
		rootDir := os.Getenv("LNN_TEST_RCLONE_ROOT")
		if rootDir == "" {
			_, _ = io.WriteString(os.Stderr, "missing LNN_TEST_RCLONE_ROOT\n")
			os.Exit(1)
		}
		srv, err := sftp.NewServer(
			stdioReadWriteCloser{r: os.Stdin, w: os.Stdout},
			sftp.WithServerWorkingDirectory(rootDir),
		)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "sftp server init: %v\n", err)
			os.Exit(1)
		}
		if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
			_, _ = fmt.Fprintf(os.Stderr, "sftp serve: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected helper command: %v\n", args)
		os.Exit(2)
	}
}

// writeFakeRcloneBin creates a small executable wrapper script that
// re-invokes the current go test binary at TestRcloneHelperProcess.
func writeFakeRcloneBin(t *testing.T, rootDir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	scriptPath := filepath.Join(t.TempDir(), "rclone")
	script := fmt.Sprintf(
		"#!/bin/sh\nLNN_TEST_RCLONE_HELPER=1 LNN_TEST_RCLONE_ROOT=%s exec %s -test.run=^TestRcloneHelperProcess$ -- \"$@\"\n",
		shellQuote(rootDir),
		shellQuote(exe),
	)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake rclone wrapper: %v", err)
	}
	return scriptPath
}

func TestParseRcloneRemotes(t *testing.T) {
	raw := `
work_s3:         s3
gdrive:          drive
My iCloud:       iclouddrive
dropbox:         dropbox
gdrive:          drive
plain_remote:
malformed line without colon
onedrive:        onedrive
`
	got := parseRcloneRemotes(raw)
	want := []cloudRemote{
		{Name: "dropbox", Type: "dropbox"},
		{Name: "gdrive", Type: "drive"},
		{Name: "My iCloud", Type: "iclouddrive"},
		{Name: "onedrive", Type: "onedrive"},
		{Name: "plain_remote", Type: ""},
		{Name: "work_s3", Type: "s3"},
	}
	if len(got) != len(want) {
		t.Fatalf("parseRcloneRemotes len = %d (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("remote[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestFormatRcloneErrorAndBoundedBuffer(t *testing.T) {
	buf := newBoundedBuffer(16)
	_, _ = buf.Write([]byte("0123456789"))
	_, _ = buf.Write([]byte("abcdefghij"))
	if got := buf.String(); got != "456789abcdefghij" {
		t.Fatalf("boundedBuffer = %q, want %q", got, "456789abcdefghij")
	}

	stderr := "2026/12/27 23:30:00 NOTICE: using config\n2026/12/27 23:30:01 ERROR : oauth2: token expired and refresh failed\n"
	err := formatRcloneError("gdrive", errors.New("EOF"), stderr)
	msg := err.Error()
	if !strings.Contains(msg, "gdrive:") {
		t.Errorf("missing remote name in error: %q", msg)
	}
	if !strings.Contains(msg, "oauth2: token expired") {
		t.Errorf("missing stripped stderr detail: %q", msg)
	}
	if strings.Contains(msg, "2026/12/27") {
		t.Errorf("expected timestamp prefix stripped: %q", msg)
	}
	if !strings.Contains(msg, "rclone config reconnect gdrive:") {
		t.Errorf("missing reconnect tip for auth error: %q", msg)
	}

	plainErr := formatRcloneError("s3", errors.New("connection refused"), "")
	if strings.Contains(plainErr.Error(), "reconnect") {
		t.Errorf("unexpected auth tip on non-auth error: %q", plainErr.Error())
	}
}

func TestCloudMenuMissingRcloneAndHelpGuide(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.cloudLookPath = func() (string, error) {
		return "", exec.ErrNotFound
	}

	// 1) F9 -> Connections -> hotkey 'c' opens Cloud (rclone) cascading submenu.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	if menuGroups[m.menu.barIdx].title != "Connections" {
		t.Fatalf("barIdx = %d (%s), want Connections", m.menu.barIdx, menuGroups[m.menu.barIdx].title)
	}
	drive(m, keyRune('c'))
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("Cloud (rclone) cascading submenu did not open")
	}

	subView := m.View()
	subLines := strings.Split(subView, "\n")
	if len(subLines) != 24 {
		t.Fatalf("submenu height = %d, want 24", len(subLines))
	}
	for i, ln := range subLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Cloud submenu row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	plainSub := stripSGR(subView)
	for _, want := range []string{"Configure remotes...", "Setup guide / Help...", "(rclone not installed)"} {
		if !strings.Contains(plainSub, want) {
			t.Errorf("Cloud submenu missing %q:\n%s", want, plainSub)
		}
	}

	// 2) Hotkey 'h' opens the Cloud (rclone) Setup Guide popup inside 80x24.
	drive(m, keyRune('h'))
	if m.menu != nil {
		t.Fatal("menu should close when opening Setup Guide")
	}
	if m.pop == nil || m.pop.kind != popInfo || !strings.Contains(m.pop.title, "Setup Guide") {
		t.Fatalf("pop = %+v, want Setup Guide info popup", m.pop)
	}
	helpView := m.View()
	helpLines := strings.Split(helpView, "\n")
	if len(helpLines) != 24 {
		t.Fatalf("Setup Guide view height = %d, want 24", len(helpLines))
	}
	for i, ln := range helpLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Setup Guide row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	plainHelp := stripSGR(helpView)
	for _, want := range []string{
		"Cloud (rclone) — Setup Guide",
		"Google Drive, iCloud, Dropbox, OneDrive, S3",
		"sudo pacman -S rclone",
		"sudo apt install rclone",
		"brew install rclone",
		"rclone config",
		"rclone config reconnect",
	} {
		if !strings.Contains(plainHelp, want) {
			t.Errorf("Setup Guide missing %q:\n%s", want, plainHelp)
		}
	}
	drive(m, keyType(tea.KeyEsc))
	if m.pop != nil {
		t.Fatal("Esc did not close Setup Guide popup")
	}

	// 3) Choosing Configure remotes... when rclone is missing shows Setup Guide with PATH notice.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('c'))
	drive(m, keyRune('c'))
	if m.pop == nil || m.pop.kind != popInfo {
		t.Fatalf("expected Setup Guide popup when rclone missing, got %+v", m.pop)
	}
	if !strings.Contains(stripSGR(m.View()), "rclone was not found in PATH") {
		t.Errorf("expected PATH warning in Setup Guide:\n%s", stripSGR(m.View()))
	}
	drive(m, keyType(tea.KeyEnter))
	if m.pop != nil {
		t.Fatal("Enter on OK did not close Setup Guide")
	}
}

func TestCloudSubmenuEmptyAndListError(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.cloudLookPath = func() (string, error) { return "/usr/bin/rclone", nil }
	m.cloudList = func(ctx context.Context, bin string) ([]cloudRemote, error) { return nil, nil }

	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('c'))
	if !strings.Contains(stripSGR(m.View()), "(no remotes — Configure...)") {
		t.Fatalf("expected empty-remotes hint:\n%s", stripSGR(m.View()))
	}
	drive(m, keyType(tea.KeyEsc))
	drive(m, keyType(tea.KeyEsc))

	// Error listing remotes shows clickable error item that raises DN Error dialog.
	m.cloudList = func(ctx context.Context, bin string) ([]cloudRemote, error) {
		return nil, errors.New("config file unreadable")
	}
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('c'))
	if !strings.Contains(stripSGR(m.View()), "(rclone error — view)") {
		t.Fatalf("expected list-error entry:\n%s", stripSGR(m.View()))
	}
	// Move down to "(rclone error — view)" and press Enter.
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Setup guide
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // error item (skips sep)
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !m.pop.danger || !strings.Contains(stripSGR(m.View()), "config file unreadable") {
		t.Fatalf("expected danger error popup with error text:\n%s", stripSGR(m.View()))
	}
}

func TestCloudEndToEndStdioSFTPAndFileOps(t *testing.T) {
	localDir := t.TempDir()
	cloudRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(cloudRoot, "notes.txt"), []byte("hello cloud\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cloudRoot, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "upload.txt"), []byte("from local"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := writeFakeRcloneBin(t, cloudRoot)

	// Verify real listRcloneRemotes against fake rclone subprocess.
	listed, err := listRcloneRemotes(context.Background(), fakeBin)
	if err != nil {
		t.Fatalf("listRcloneRemotes: %v", err)
	}
	if len(listed) != 3 || listed[0].Name != "expired" || listed[1].Name != "gdrive" || listed[2].Name != "icloud" {
		t.Fatalf("listed remotes = %+v, want [expired gdrive icloud]", listed)
	}

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.cloudLookPath = func() (string, error) { return fakeBin, nil }
	// Use a clean SSH config containing a host also named "gdrive" to
	// ensure SSH submenu checkmarks never collide with cloud://gdrive.
	sshDir := t.TempDir()
	m.sshDir = sshDir
	if err := saveSSHHost(sshDir, sshHostEntry{Name: "gdrive", HostName: "10.0.0.9"}); err != nil {
		t.Fatal(err)
	}

	var configCalls [][]string
	m.cloudConfigExec = func(bin string, args []string) tea.Cmd {
		cp := append([]string(nil), args...)
		configCalls = append(configCalls, cp)
		return func() tea.Msg {
			return cloudConfigDoneMsg{action: "rclone " + strings.Join(cp, " "), exitCode: 0}
		}
	}

	// 1) Open Connections -> Cloud (rclone) -> verify remote list & connect to "gdrive".
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	drive(m, keyRune('c'))                   // Cloud (rclone)
	plainSub := stripSGR(m.View())
	for _, want := range []string{"gdrive", "drive", "icloud", "iclouddrive", "expired"} {
		if !strings.Contains(plainSub, want) {
			t.Errorf("Cloud submenu missing %q:\n%s", want, plainSub)
		}
	}

	// Navigate to "gdrive": 0=Configure, 1=Setup guide, [2=sep], 3=expired, 4=gdrive.
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Setup guide
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // expired
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // gdrive
	drive(m, keyType(tea.KeyEnter))

	p0 := m.panels[0]
	if p0.remote == nil || !p0.remote.isCloud() || p0.remote.displayPrefix() != "cloud://gdrive" {
		t.Fatalf("panel 0 not connected to cloud://gdrive: remote=%+v msg=%q", p0.remote, m.message)
	}
	if !strings.HasPrefix(m.windowTitle(), "cloud://gdrive:") {
		t.Errorf("windowTitle() = %q, want prefix cloud://gdrive:", m.windowTitle())
	}
	if !strings.Contains(stripSGR(m.View()), "notes.txt") {
		t.Fatalf("cloud panel listing missing notes.txt:\n%s", stripSGR(m.View()))
	}

	// 2) Verify Cloud submenu shows checkmark on gdrive + Re-auth action, while SSH submenu does NOT check gdrive.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('s')) // SSH submenu
	if strings.Contains(stripSGR(m.View()), "• gdrive") {
		t.Errorf("SSH submenu falsely checked gdrive while cloud://gdrive is active:\n%s", stripSGR(m.View()))
	}
	drive(m, keyType(tea.KeyEsc)) // back to Connections
	drive(m, keyRune('c'))        // Cloud submenu
	cloudMenuPlain := stripSGR(m.View())
	if !strings.Contains(cloudMenuPlain, "• gdrive") {
		t.Errorf("Cloud submenu missing active checkmark on gdrive:\n%s", cloudMenuPlain)
	}
	if !strings.Contains(cloudMenuPlain, "Re-auth gdrive...") {
		t.Errorf("Cloud submenu missing Re-auth gdrive... item:\n%s", cloudMenuPlain)
	}

	// Trigger Re-auth gdrive... (hotkey 'a') and verify args.
	drive(m, keyRune('a'))
	if len(configCalls) != 1 || strings.Join(configCalls[0], " ") != "config reconnect gdrive:" {
		t.Fatalf("Re-auth calls = %v, want [[config reconnect gdrive:]]", configCalls)
	}

	// 3) F3 view & F4 edit+save on cloud://gdrive.
	selectEntry(t, m, "notes.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.rw || !strings.Contains(strings.Join(m.viewer.lines, "\n"), "hello cloud") {
		t.Fatalf("F3 on cloud file failed: viewer=%+v", m.viewer)
	}
	drive(m, keyType(tea.KeyEsc))

	drive(m, keyType(tea.KeyF4))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("F4 on cloud file failed: viewer=%+v", m.viewer)
	}
	drive(m, keyRune('!'))
	drive(m, keyType(tea.KeyCtrlS))
	drive(m, keyType(tea.KeyEsc))
	data, err := os.ReadFile(filepath.Join(cloudRoot, "notes.txt"))
	if err != nil || !strings.HasPrefix(string(data), "!hello cloud") {
		t.Fatalf("edited cloud file content = %q (err=%v), want prefix !hello cloud", string(data), err)
	}

	// 4) F5 Copy cloud -> local, then Tab and F5 Copy local -> cloud, plus F7 Mkdir & F8 Delete.
	selectEntry(t, m, "notes.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, err := os.ReadFile(filepath.Join(localDir, "notes.txt")); err != nil || !strings.HasPrefix(string(got), "!hello cloud") {
		t.Fatalf("cloud->local F5 copy failed: got=%q err=%v msg=%q", string(got), err, m.message)
	}

	drive(m, keyType(tea.KeyTab)) // panel 1 (localDir)
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, err := os.ReadFile(filepath.Join(cloudRoot, "upload.txt")); err != nil || string(got) != "from local" {
		t.Fatalf("local->cloud F5 copy failed: got=%q err=%v msg=%q", string(got), err, m.message)
	}

	drive(m, keyType(tea.KeyTab)) // back to panel 0 (cloud://gdrive)
	drive(m, keyType(tea.KeyF7))
	for _, r := range "cloud_sub" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyEnter))
	if fi, err := os.Stat(filepath.Join(cloudRoot, "cloud_sub")); err != nil || !fi.IsDir() {
		t.Fatalf("cloud F7 mkdir failed: err=%v msg=%q", err, m.message)
	}

	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF8))
	drive(m, keyRune('y'))
	if _, err := os.Stat(filepath.Join(cloudRoot, "upload.txt")); !os.IsNotExist(err) {
		t.Fatalf("cloud F8 delete failed: err=%v msg=%q", err, m.message)
	}

	// 5) Connecting to an expired-token remote shows DN red Error popup with reconnect tip.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('c'))
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Re-auth gdrive...
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Setup guide
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // expired
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !m.pop.danger {
		t.Fatalf("expected danger error popup for expired remote, got pop=%+v msg=%q", m.pop, m.message)
	}
	errView := stripSGR(m.View())
	if !strings.Contains(errView, "invalid_grant") || !strings.Contains(errView, "rclone config reconnect") {
		t.Errorf("expired-token popup missing stderr detail or reconnect tip:\n%s", errView)
	}
	drive(m, keyType(tea.KeyEsc))

	// 6) Disconnect cleanly closes the rclone child process and restores localDir.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('d'))
	if p0.isRemote() {
		t.Fatal("panel 0 still remote after Disconnect")
	}
	if p0.path != localDir {
		t.Fatalf("after Disconnect path = %q, want %q", p0.path, localDir)
	}
	if !strings.Contains(m.message, "disconnected: cloud://gdrive") {
		t.Errorf("disconnect message = %q, want disconnected: cloud://gdrive", m.message)
	}
}
