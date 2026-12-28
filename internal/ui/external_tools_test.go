package ui

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestBuildExternalToolExec(t *testing.T) {
	dir := t.TempDir()
	// Literal executable path containing a space.
	spacedDir := filepath.Join(dir, "My Tools")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spacedBin := filepath.Join(spacedDir, "my-viewer")
	if err := os.WriteFile(spacedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(dir, "my notes.txt")

	cases := []struct {
		name      string
		tmpl      string
		jumpLine  int
		wantArgv  []string
		wantShell string
		wantOK    bool
	}{
		{
			name:   "empty",
			tmpl:   "   ",
			wantOK: false,
		},
		{
			name:     "bare binary",
			tmpl:     "less",
			wantArgv: []string{"less", target},
			wantOK:   true,
		},
		{
			name:     "binary with flags appends file",
			tmpl:     "bat --paging=always -p",
			wantArgv: []string{"bat", "--paging=always", "-p", target},
			wantOK:   true,
		},
		{
			name:     "placeholders with jumpLine",
			tmpl:     "nvim +%l %f",
			jumpLine: 42,
			wantArgv: []string{"nvim", "+42", target},
			wantOK:   true,
		},
		{
			name:     "default line is 1 when jumpLine is 0",
			tmpl:     "vim +%l -- %n %%",
			jumpLine: 0,
			wantArgv: []string{"vim", "+1", "--", "my notes.txt", "%"},
			wantOK:   true,
		},
		{
			name:     "unquoted literal path with spaces",
			tmpl:     spacedBin,
			wantArgv: []string{spacedBin, target},
			wantOK:   true,
		},
		{
			name:      "shell metacharacters fall back to shell command",
			tmpl:      "${PAGER:-less} +%l %f",
			jumpLine:  7,
			wantShell: "${PAGER:-less} +7 " + shellQuote(target),
			wantOK:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv, shellCmd, ok := buildExternalToolExec(tc.tmpl, target, tc.jumpLine)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !reflect.DeepEqual(argv, tc.wantArgv) {
				t.Errorf("argv = %#v, want %#v", argv, tc.wantArgv)
			}
			if shellCmd != tc.wantShell {
				t.Errorf("shellCmd = %q, want %q", shellCmd, tc.wantShell)
			}
		})
	}
}

func TestSettingsDialogExternalViewerEditorValidationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Open Settings dialog via File -> Settings -> Edit settings...
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('t'))
	drive(m, keyRune('s'))
	if m.pop == nil || m.pop.kind != popSettings || m.pop.st == nil {
		t.Fatalf("expected Settings dialog, got %+v", m.pop)
	}

	// Verify exact 80x24 layout and labels.
	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != 24 {
		t.Fatalf("Settings view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Settings row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	plain := stripSGR(view)
	for _, want := range []string{"Viewer (F3):", "Viewer path/cmd:", "Editor (F4):", "Editor path/cmd:", "< Internal >"} {
		if !strings.Contains(plain, want) {
			t.Errorf("Settings dialog missing %q:\n%s", want, plain)
		}
	}

	// Move to Viewer (F3), switch to External, press Enter with empty command -> validation error.
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Viewer (F3)
	drive(m, keyRune(' '))                   // -> External
	drive(m, tea.KeyMsg{Type: tea.KeyEnter}) // Save with empty viewer cmd
	if m.pop == nil || m.pop.st == nil || m.pop.st.errMsg == "" {
		t.Fatalf("expected validation error for empty external viewer command")
	}
	if m.pop.st.focus != stFocusViewerCmd {
		t.Fatalf("expected focus on stFocusViewerCmd (%d), got %d", stFocusViewerCmd, m.pop.st.focus)
	}

	// Type viewer path, switch Editor to External, type editor path, Save.
	for _, r := range "/usr/bin/less -R" {
		if r == ' ' {
			drive(m, tea.KeyMsg{Type: tea.KeySpace})
		} else {
			drive(m, keyRune(r))
		}
	}
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Editor (F4)
	drive(m, keyRune(' '))                  // -> External
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Editor path/cmd
	for _, r := range "/usr/bin/nvim +%l %f" {
		if r == ' ' {
			drive(m, tea.KeyMsg{Type: tea.KeySpace})
		} else {
			drive(m, keyRune(r))
		}
	}
	drive(m, tea.KeyMsg{Type: tea.KeyEnter}) // Save!

	if m.pop != nil {
		t.Fatalf("Settings dialog should close after valid Save, err=%q", m.pop.st.errMsg)
	}
	if !m.useExternalViewer || m.externalViewer != "/usr/bin/less -R" {
		t.Fatalf("viewer settings = (%v, %q), want (true, %q)", m.useExternalViewer, m.externalViewer, "/usr/bin/less -R")
	}
	if !m.useExternalEditor || m.externalEditor != "/usr/bin/nvim +%l %f" {
		t.Fatalf("editor settings = (%v, %q), want (true, %q)", m.useExternalEditor, m.externalEditor, "/usr/bin/nvim +%l %f")
	}

	// Fresh launch restores both external viewer and editor settings.
	m2 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if !m2.useExternalViewer || m2.externalViewer != "/usr/bin/less -R" {
		t.Fatalf("restored viewer = (%v, %q)", m2.useExternalViewer, m2.externalViewer)
	}
	if !m2.useExternalEditor || m2.externalEditor != "/usr/bin/nvim +%l %f" {
		t.Fatalf("restored editor = (%v, %q)", m2.useExternalEditor, m2.externalEditor)
	}

	// Switching Viewer back to Internal keeps the saved path preserved for later re-enabling.
	m2.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m2.openSettingsDialog()
	drive(m2, tea.KeyMsg{Type: tea.KeyDown})  // Viewer (F3)
	drive(m2, keyRune(' '))                   // -> Internal
	drive(m2, tea.KeyMsg{Type: tea.KeyEnter}) // Save

	m3 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m3.useExternalViewer || m3.externalViewer != "/usr/bin/less -R" {
		t.Fatalf("after switching viewer back to Internal: (%v, %q), want (false, saved path)",
			m3.useExternalViewer, m3.externalViewer)
	}
	if m3.effectiveExternalViewer() != "" {
		t.Fatalf("effectiveExternalViewer should be empty when Internal is selected")
	}

	// Mouse click on inactive Viewer path/cmd row flips mode to External and focuses it.
	m3.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m3.openSettingsDialog()
	_, _, hit := m3.buildSettingsBoxLayout(m3.pop, 80)
	top := max(0, (24-hit.outerH)/2)
	left := max(0, (80-hit.outerW)/2)
	for _, fr := range hit.formRows {
		if fr.focus == stFocusViewerCmd {
			drive(m3, mouseClick(left+4, top+fr.boxRow))
			break
		}
	}
	if !m3.pop.st.useExternalViewer || m3.pop.st.focus != stFocusViewerCmd {
		t.Fatalf("clicking Viewer path row = (useExt=%v, focus=%d), want (true, stFocusViewerCmd)",
			m3.pop.st.useExternalViewer, m3.pop.st.focus)
	}
	drive(m3, keyType(tea.KeyEsc))

	// Minimal hand-edited config.json specifying only external_viewer activates it.
	handCfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(handCfgDir, appConfigFileName),
		[]byte(`{"external_viewer": "less"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mHand := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: handCfgDir}).(*model)
	if !mHand.useExternalViewer || mHand.effectiveExternalViewer() != "less" {
		t.Fatalf("hand-edited config viewer = (%v, %q), want (true, less)",
			mHand.useExternalViewer, mHand.effectiveExternalViewer())
	}
}

func TestExternalViewerAndEditorLocalArchiveAndFind(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	notePath := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(notePath, []byte("line1\nneedle here\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a small zip archive in dir.
	zipPath := filepath.Join(dir, "bundle.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("inside.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("zipped content\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.useExternalViewer = true
	m.externalViewer = "myview +%l %f"
	m.useExternalEditor = true
	m.externalEditor = "myedit +%l %f"

	var ran []shellExecRequest
	var failNext error
	var editAssocOnRun bool
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		ran = append(ran, req)
		if req.reloadAssoc && editAssocOnRun && len(req.argv) >= 3 {
			// Simulate external editor updating associations.json.
			_ = os.WriteFile(req.argv[2], []byte(`{"associations":[{"extensions":[".pdf"],"command":"zathura %f"}]}`), 0o600)
		}
		errToSend := failNext
		failNext = nil
		return func() tea.Msg {
			return shellExecDoneMsg{
				kind:        req.kind,
				command:     req.command,
				toolKind:    req.toolKind,
				toolName:    req.toolName,
				cleanupDir:  req.cleanupDir,
				reloadAssoc: req.reloadAssoc,
				remoteEdit:  req.remoteEdit,
				err:         errToSend,
			}
		}
	}

	// 1) Local F3 launches external viewer (internal m.viewer stays nil).
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer != nil {
		t.Fatal("internal viewer should not open when external viewer is enabled")
	}
	if len(ran) != 1 || ran[0].kind != shellExecExternalTool || ran[0].toolKind != "viewer" {
		t.Fatalf("unexpected F3 exec: %+v", ran)
	}
	if !reflect.DeepEqual(ran[0].argv, []string{"myview", "+1", notePath}) {
		t.Fatalf("F3 argv = %#v, want [myview +1 %s]", ran[0].argv, notePath)
	}

	// 2) Local F4 launches external editor.
	drive(m, keyType(tea.KeyF4))
	if len(ran) != 2 || ran[1].toolKind != "editor" {
		t.Fatalf("unexpected F4 exec: %+v", ran)
	}
	if !reflect.DeepEqual(ran[1].argv, []string{"myedit", "+1", notePath}) {
		t.Fatalf("F4 argv = %#v, want [myedit +1 %s]", ran[1].argv, notePath)
	}

	// 3) Launch failure surfaces a DN Error popup.
	failNext = errors.New("executable file not found in $PATH")
	drive(m, keyType(tea.KeyF3))
	if m.pop == nil || m.pop.kind != popInfo || !m.pop.danger || m.pop.title != "External Viewer Error" {
		t.Fatalf("expected External Viewer Error popup, got %+v", m.pop)
	}
	drive(m, keyType(tea.KeyEnter)) // dismiss error popup

	// 4) Archive member F3 extracts read-only temp file, runs external viewer, and cleans up temp dir.
	selectEntry(t, m, "bundle.zip")
	drive(m, keyType(tea.KeyEnter)) // open archive
	if !m.panels[m.active].inArchive() {
		t.Fatal("expected panel to enter bundle.zip")
	}
	selectEntry(t, m, "inside.txt")
	var stagedMode os.FileMode
	var stagedDir string
	prevExec := m.shellExec
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		if len(req.argv) >= 3 {
			if info, err := os.Stat(req.argv[2]); err == nil {
				stagedMode = info.Mode().Perm()
			}
		}
		stagedDir = req.cleanupDir
		return prevExec(req)
	}
	drive(m, keyType(tea.KeyF3))
	if stagedMode != 0o400 {
		t.Errorf("archive staged temp mode = %o, want 0400", stagedMode)
	}
	if stagedDir == "" {
		t.Fatal("expected cleanupDir to be set for archive external view")
	}
	if _, err := os.Stat(stagedDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("archive temp dir %q was not cleaned up after viewer exit", stagedDir)
	}
	// F4 inside archive is still refused as read-only.
	beforeCount := len(ran)
	drive(m, keyType(tea.KeyF4))
	if len(ran) != beforeCount || !strings.Contains(m.message, "read-only") {
		t.Fatalf("F4 inside archive should refuse read-only, msg=%q", m.message)
	}
	m.shellExec = prevExec
	drive(m, keyType(tea.KeyBackspace)) // exit archive

	// 5) File -> Settings -> Edit associations... uses external editor and reloads rules on return.
	editAssocOnRun = true
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('t'))
	drive(m, keyRune('a'))
	if len(m.associations) != 1 || m.associations[0].Command != "zathura %f" {
		t.Fatalf("associations not reloaded after external editor exit: %+v", m.associations)
	}

	// 6) Alt+F7 Find Results F4 passes matched line number (%l) to external editor and keeps Find Results open.
	drive(m, keyType(tea.KeyCtrlF)) // open Find dialog
	drive(m, tea.KeyMsg{Type: tea.KeyDown})
	typeString(m, "needle")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter}) // start search
	if m.pop == nil || m.pop.kind != popFind || m.pop.find.phase != findPhaseResults || len(m.pop.find.results) == 0 {
		t.Fatalf("expected Find results for needle, got %+v", m.pop)
	}
	beforeFind := len(ran)
	drive(m, keyType(tea.KeyF4))
	if len(ran) != beforeFind+1 {
		t.Fatalf("expected Find F4 to invoke external editor")
	}
	last := ran[len(ran)-1]
	if !reflect.DeepEqual(last.argv, []string{"myedit", "+2", notePath}) {
		t.Fatalf("Find F4 argv = %#v, want [myedit +2 %s]", last.argv, notePath)
	}
	if m.pop == nil || m.pop.kind != popFind {
		t.Fatal("Find Results popup should remain open after external editor exits")
	}
}

func TestExternalViewerAndEditorRemoteSFTPSyncBack(t *testing.T) {
	localDir := t.TempDir()
	remoteDir := t.TempDir()
	remoteFile := filepath.Join(remoteDir, "remote.txt")
	if err := os.WriteFile(remoteFile, []byte("original remote\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	m := NewModel(localDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	connectPanelToTestSFTP(t, m, remoteDir)
	m.useExternalViewer = true
	m.externalViewer = "myview %f"
	m.useExternalEditor = true
	m.externalEditor = "myedit %f"

	var (
		capturedPerm os.FileMode
		capturedDir  string
		writeOnEdit  string
	)
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		var target string
		if len(req.argv) >= 2 {
			target = req.argv[len(req.argv)-1]
		}
		if info, err := os.Stat(target); err == nil {
			capturedPerm = info.Mode().Perm()
		}
		if req.remoteEdit != nil {
			capturedDir = req.remoteEdit.cleanupDir
			if writeOnEdit != "" {
				_ = os.WriteFile(target, []byte(writeOnEdit), 0o600)
			}
		} else {
			capturedDir = req.cleanupDir
		}
		return func() tea.Msg {
			return shellExecDoneMsg{
				kind:       req.kind,
				toolKind:   req.toolKind,
				toolName:   req.toolName,
				cleanupDir: req.cleanupDir,
				remoteEdit: req.remoteEdit,
			}
		}
	}

	// 1) F3 on remote SFTP file downloads read-only (0400) temp file, launches viewer, and cleans up.
	selectEntry(t, m, "remote.txt")
	drive(m, keyType(tea.KeyF3))
	if capturedPerm != 0o400 {
		t.Errorf("remote view temp perm = %o, want 0400", capturedPerm)
	}
	if _, err := os.Stat(capturedDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remote view temp dir %q not cleaned up", capturedDir)
	}

	// 2) F4 on remote SFTP file with no edits skips upload and cleans up temp dir.
	writeOnEdit = ""
	drive(m, keyType(tea.KeyF4))
	if capturedPerm != 0o600 {
		t.Errorf("remote edit temp perm = %o, want 0600", capturedPerm)
	}
	if !strings.Contains(m.message, "no changes") {
		t.Errorf("unchanged remote edit message = %q, want 'no changes'", m.message)
	}
	if _, err := os.Stat(capturedDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unchanged remote edit temp dir %q not cleaned up", capturedDir)
	}

	// 3) F4 on remote SFTP file with edits uploads updated contents back to SFTP server and cleans up.
	writeOnEdit = "edited over sftp\n"
	drive(m, keyType(tea.KeyF4))
	if !strings.Contains(m.message, "saved remote.txt") {
		t.Errorf("modified remote edit message = %q, want 'saved remote.txt'", m.message)
	}
	gotBytes, err := os.ReadFile(remoteFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != "edited over sftp\n" {
		t.Errorf("remote file after upload = %q, want %q", string(gotBytes), "edited over sftp\n")
	}
	if _, err := os.Stat(capturedDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("uploaded remote edit temp dir %q not cleaned up", capturedDir)
	}
}
