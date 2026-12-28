package ui

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestAssociationMatchingAndExpansion(t *testing.T) {
	rules := normalizeAssociationRules([]associationRule{
		{Extensions: []string{"zst"}, Command: "unzstd %f"},
		{Extensions: []string{".tar.zst"}, Command: "tar --zstd -tvf %f", Terminal: true},
		{Extensions: []string{".PDF", "pdf"}, Command: "zathura %f"},
		{Extensions: []string{"*"}, Command: "fallback %f"},
	})

	// Multi-part longest suffix wins over shorter suffix.
	r, ok := matchAssociation(rules, "backup.tar.zst")
	if !ok || r.Command != "tar --zstd -tvf %f" || !r.Terminal {
		t.Fatalf("match(backup.tar.zst) = (%+v, %v)", r, ok)
	}

	// Case-insensitive match.
	r, ok = matchAssociation(rules, "Report.PDF")
	if !ok || r.Command != "zathura %f" {
		t.Fatalf("match(Report.PDF) = (%+v, %v)", r, ok)
	}

	// Dotfile equal to extension does not match specific suffix; falls through to "*".
	r, ok = matchAssociation(rules, ".pdf")
	if !ok || r.Command != "fallback %f" {
		t.Fatalf("match(.pdf) = (%+v, %v), want wildcard fallback", r, ok)
	}

	// Safe command expansion with spaces, quotes, and shell metacharacters.
	evil := `/tmp/my dir/a'b $(rm -rf /);file.pdf`
	got := expandAssocCommand(`zathura "%f"`, evil)
	want := "zathura " + shellQuote(evil)
	if got != want {
		t.Errorf("expandAssocCommand quoted = %q, want %q", got, want)
	}

	// Auto-appends %f when omitted, expands %n, %d, and %%.
	if got := expandAssocCommand("mpv --fs", "/a/b c.mp4"); got != "mpv --fs '/a/b c.mp4'" {
		t.Errorf("expandAssocCommand auto-append = %q", got)
	}
	if got := expandAssocCommand("echo %% %d %n", "/tmp/dir/hello world.txt"); got != "echo % /tmp/dir 'hello world.txt'" {
		t.Errorf("expandAssocCommand placeholders = %q", got)
	}

	// Simple commands split cleanly into direct argv; shell features defer to shell.
	argv, ok := splitSimpleAssocCommand(`zathura --mode "fit width" %f`, "/tmp/a b.pdf")
	if !ok || len(argv) != 4 || argv[0] != "zathura" || argv[2] != "fit width" || argv[3] != "/tmp/a b.pdf" {
		t.Fatalf("splitSimpleAssocCommand = (%q, %v)", argv, ok)
	}
	if _, ok := splitSimpleAssocCommand(`${EDITOR:-vi} %f`, "/tmp/a.txt"); ok {
		t.Error("expected ${EDITOR:-vi} to defer to shell")
	}
}

func TestLocalAssociationsExecutablesAndFallback(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()

	pdfPath := filepath.Join(dir, "doc.pdf")
	mdPath := filepath.Join(dir, "notes.md")
	binPath := filepath.Join(dir, "tool")
	execPDF := filepath.Join(dir, "fatdrive.pdf")
	unknownPath := filepath.Join(dir, "plain.xyz")

	for _, f := range []struct {
		p    string
		mode os.FileMode
	}{
		{pdfPath, 0o644},
		{mdPath, 0o644},
		{binPath, 0o755},
		{execPDF, 0o755}, // simulates FAT/NTFS mount where every file has +x
		{unknownPath, 0o644},
	} {
		if err := os.WriteFile(f.p, []byte("#!/bin/sh\necho hi\n"), f.mode); err != nil {
			t.Fatal(err)
		}
	}

	assocJSON := `{
  "associations": [
    {"extensions": [".pdf"], "command": "zathura %f", "terminal": false},
    {"extensions": [".md"], "command": "nvim %f", "terminal": true}
  ]
}`
	if err := os.WriteFile(filepath.Join(cfgDir, associationsFileName), []byte(assocJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})

	var detached []assocLaunchRequest
	var fg []shellExecRequest
	m.assocLaunch = func(req assocLaunchRequest) error {
		detached = append(detached, req)
		return nil
	}
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		fg = append(fg, req)
		return func() tea.Msg {
			return shellExecDoneMsg{kind: req.kind, command: req.command, cleanupDir: req.cleanupDir}
		}
	}

	// 1) Enter on .pdf launches detached GUI app.
	selectEntry(t, m, "doc.pdf")
	drive(m, keyType(tea.KeyEnter))
	if len(detached) != 1 || detached[0].command != "zathura %f" || detached[0].filePath != pdfPath || detached[0].readOnly {
		t.Fatalf("detached after Enter on doc.pdf = %+v", detached)
	}

	// 2) 'l' does the same as Enter: terminal:true launches via tea.Exec.
	selectEntry(t, m, "notes.md")
	drive(m, keyRune('l'))
	if len(fg) != 1 || fg[0].kind != shellExecCommand || !strings.Contains(fg[0].command, "nvim") || !strings.Contains(fg[0].command, "notes.md") {
		t.Fatalf("fg after 'l' on notes.md = %+v", fg)
	}

	// 3) Extension association wins over +x bit (e.g. FAT/NTFS 0755 PDF).
	selectEntry(t, m, "fatdrive.pdf")
	drive(m, keyType(tea.KeyEnter))
	if len(detached) != 2 || detached[1].filePath != execPDF {
		t.Fatalf("expected association to beat +x for fatdrive.pdf, detached=%+v fg=%+v", detached, fg)
	}

	// 4) Unassociated local executable runs directly via shellExecBinary on Enter and 'l'.
	selectEntry(t, m, "tool")
	drive(m, keyType(tea.KeyEnter))
	if len(fg) != 2 || fg[1].kind != shellExecBinary || fg[1].execPath != binPath {
		t.Fatalf("fg after Enter on executable tool = %+v", fg)
	}
	drive(m, keyRune('l'))
	if len(fg) != 3 || fg[2].kind != shellExecBinary || fg[2].execPath != binPath {
		t.Fatalf("fg after 'l' on executable tool = %+v", fg)
	}

	// Disabling runExecutables stops running +x files on Enter.
	m.runExecutables = false
	drive(m, keyType(tea.KeyEnter))
	if len(fg) != 3 {
		t.Fatalf("executable ran despite runExecutables=false: %+v", fg)
	}

	// 5) Unmatched file does nothing by default, and uses OS opener when fallbackOSOpen=true.
	selectEntry(t, m, "plain.xyz")
	drive(m, keyType(tea.KeyEnter))
	if len(detached) != 2 {
		t.Fatalf("unexpected launch without fallbackOSOpen: %+v", detached)
	}
	m.fallbackOSOpen = true
	drive(m, keyType(tea.KeyEnter))
	if len(detached) != 3 || detached[2].filePath != unknownPath {
		t.Fatalf("expected OS opener fallback, detached=%+v", detached)
	}
}

func TestRemoteAndArchiveReadOnlyTempOpen(t *testing.T) {
	remoteDir := t.TempDir()
	localDir := t.TempDir()
	cfgDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(remoteDir, "spec.pdf"), []byte("%PDF-1.7 remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "readme.md"), []byte("# remote md"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "remote-bin"), []byte("#!/bin/sh\necho nope\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Also build a local zip containing a .pdf to test read-only archive member open.
	zipPath := filepath.Join(localDir, "docs.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("manual.pdf")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("%PDF-1.7 zipped"))
	_ = zw.Close()
	_ = zf.Close()

	assocJSON := `{
  "associations": [
    {"extensions": [".pdf"], "command": "zathura %f", "terminal": false},
    {"extensions": [".md"], "command": "less %f", "terminal": true}
  ]
}`
	if err := os.WriteFile(filepath.Join(cfgDir, associationsFileName), []byte(assocJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(localDir, localDir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	connectPanelToTestSFTP(t, m, remoteDir)

	var detached []assocLaunchRequest
	var fg []shellExecRequest
	var fgTmpSnapshot string
	var fgTmpMode os.FileMode
	m.assocLaunch = func(req assocLaunchRequest) error {
		detached = append(detached, req)
		return nil
	}
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		fg = append(fg, req)
		// Inspect the staged temp file while the foreground app is "running".
		if req.cleanupDir != "" {
			entries, _ := os.ReadDir(req.cleanupDir)
			if len(entries) == 1 {
				fgTmpSnapshot = filepath.Join(req.cleanupDir, entries[0].Name())
				if info, err := os.Stat(fgTmpSnapshot); err == nil {
					fgTmpMode = info.Mode().Perm()
				}
			}
		}
		return func() tea.Msg {
			return shellExecDoneMsg{kind: req.kind, command: req.command, cleanupDir: req.cleanupDir}
		}
	}

	// 1) Remote .pdf downloads to a 0400 read-only local temp file with preserved name.
	selectEntry(t, m, "spec.pdf")
	drive(m, keyType(tea.KeyEnter))
	if len(detached) != 1 || !detached[0].readOnly {
		t.Fatalf("remote detached launch = %+v", detached)
	}
	tmpPDF := detached[0].filePath
	if filepath.Base(tmpPDF) != "spec.pdf" {
		t.Errorf("staged base = %q, want spec.pdf", filepath.Base(tmpPDF))
	}
	info, err := os.Stat(tmpPDF)
	if err != nil {
		t.Fatalf("staged temp pdf missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o400 {
		t.Errorf("staged temp pdf perm = %o, want 0400 (read-only)", perm)
	}
	data, _ := os.ReadFile(tmpPDF)
	if string(data) != "%PDF-1.7 remote" {
		t.Errorf("staged pdf content = %q", string(data))
	}

	// 2) Remote terminal association runs via tea.Exec on 0400 temp and cleans up after exit.
	selectEntry(t, m, "readme.md")
	drive(m, keyRune('l'))
	if len(fg) != 1 || fg[0].cleanupDir == "" {
		t.Fatalf("remote fg launch = %+v", fg)
	}
	if fgTmpMode != 0o400 {
		t.Errorf("remote fg temp perm during run = %o, want 0400", fgTmpMode)
	}
	if _, err := os.Stat(fgTmpSnapshot); !os.IsNotExist(err) {
		t.Errorf("foreground remote temp file %q was not cleaned up on exit (err=%v)", fgTmpSnapshot, err)
	}

	// 3) Remote +x binary must NEVER be executed locally.
	selectEntry(t, m, "remote-bin")
	drive(m, keyType(tea.KeyEnter))
	if len(fg) != 1 {
		t.Fatalf("remote executable should never run locally, fg=%+v", fg)
	}

	// 4) Archive member on panel 1 also stages read-only temp and launches association.
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "docs.zip")
	drive(m, keyType(tea.KeyEnter)) // open zip
	selectEntry(t, m, "manual.pdf")
	drive(m, keyType(tea.KeyEnter)) // open manual.pdf from archive
	if len(detached) != 2 || !detached[1].readOnly || filepath.Base(detached[1].filePath) != "manual.pdf" {
		t.Fatalf("archive member launch = %+v", detached)
	}
	if info, err := os.Stat(detached[1].filePath); err != nil || info.Mode().Perm() != 0o400 {
		t.Errorf("archive staged temp stat = (%v, %v), want 0400", info, err)
	}

	// 5) closeAllRemotes cleans up all remaining staged temp files.
	m.closeAllRemotes()
	if _, err := os.Stat(tmpPDF); !os.IsNotExist(err) {
		t.Errorf("staged temp pdf %q still exists after closeAllRemotes", tmpPDF)
	}
}

func TestEditAssociationsCreatesStarterAndReloadsOnSave(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "demo.custom"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// File -> Settings ('t') -> Edit associations... ('a')
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('t'))
	drive(m, keyRune('a'))

	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("expected F4 editor open on associations.json, got %+v", m.viewer)
	}
	assocPath := filepath.Join(cfgDir, associationsFileName)
	info, err := os.Stat(assocPath)
	if err != nil {
		t.Fatalf("starter associations.json not created: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("associations.json mode = %o, want 0600", info.Mode().Perm())
	}

	// Replace buffer with a custom rule and press Ctrl+S; should live-reload.
	m.viewer.lines = []string{
		`{"associations":[{"extensions":[".custom"],"command":"myviewer %f","terminal":false}]}`,
	}
	m.viewer.dirty = true
	drive(m, tea.KeyMsg{Type: tea.KeyCtrlS})

	if len(m.associations) != 1 || m.associations[0].Command != "myviewer %f" {
		t.Fatalf("associations after Ctrl+S reload = %+v", m.associations)
	}
}

func TestSettingsDialogPersistencePanelPathsAndRemoteExclusion(t *testing.T) {
	leftDir := t.TempDir()
	rightDir := t.TempDir()
	defaultDir := t.TempDir()
	cfgDir := t.TempDir()

	m := NewModelWithOptions(leftDir, rightDir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Open File -> Settings -> Edit settings...
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('t'))
	drive(m, keyRune('s'))
	if m.pop == nil || m.pop.kind != popSettings || m.pop.st == nil {
		t.Fatalf("expected Settings dialog, got %+v", m.pop)
	}

	// Verify exact 80x24 rendering of the Settings dialog.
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
	for _, want := range []string{"Settings", "Theme:", "Save panel state (paths, view, sort, attrs)", "Auto-save state on exit", "Run executable files", "Fallback to OS opener", "Save", "Cancel"} {
		if !strings.Contains(plain, want) {
			t.Errorf("Settings dialog missing %q:\n%s", want, plain)
		}
	}

	// Cycle theme to Classic Blue, keep Save panel state & Auto-save on exit true,
	// disable Run executables, enable Fallback to OS opener.
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Theme -> Classic Blue
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Viewer (F3) (keep Internal)
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Editor (F4) (keep Internal)
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Save panel state (keep true)
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Auto-save state on exit (keep true)
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Run executable files
	drive(m, keyRune(' '))                   // -> false
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // Fallback to OS opener
	drive(m, keyRune(' '))                   // -> true
	drive(m, tea.KeyMsg{Type: tea.KeyEnter}) // Save!

	if m.pop != nil {
		t.Fatalf("Settings dialog should close after Save")
	}
	if m.theme.Name != "Classic Blue" || !m.savePanelState || !m.autoSaveOnExit || m.runExecutables || !m.fallbackOSOpen {
		t.Fatalf("settings after Save = (theme=%q saveState=%v autoSave=%v runExec=%v osOpen=%v)",
			m.theme.Name, m.savePanelState, m.autoSaveOnExit, m.runExecutables, m.fallbackOSOpen)
	}

	// Fresh launch without CLI args restores saved left/right local paths and settings!
	m2 := NewModelWithOptions(defaultDir, defaultDir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m2.panels[0].path != leftDir || m2.panels[1].path != rightDir {
		t.Fatalf("restored panel paths = (%q, %q), want (%q, %q)",
			m2.panels[0].path, m2.panels[1].path, leftDir, rightDir)
	}
	if m2.runExecutables || !m2.fallbackOSOpen || !m2.savePanelState || !m2.autoSaveOnExit {
		t.Fatalf("restored flags = (runExec=%v osOpen=%v saveState=%v autoSave=%v)",
			m2.runExecutables, m2.fallbackOSOpen, m2.savePanelState, m2.autoSaveOnExit)
	}

	// Explicit CLI directory arguments override saved panel paths.
	cliDir := t.TempDir()
	mCLI := NewModelWithOptions(cliDir, cliDir, LaunchOptions{
		ConfigDir:        cfgDir,
		LeftDirExplicit:  true,
		RightDirExplicit: true,
	}).(*model)
	if mCLI.panels[0].path != cliDir || mCLI.panels[1].path != cliDir {
		t.Fatalf("CLI dirs overridden by saved paths: (%q, %q), want %q",
			mCLI.panels[0].path, mCLI.panels[1].path, cliDir)
	}

	// First-run auto-save on exit works out of the box (without manual Save settings).
	firstCfgDir := t.TempDir()
	mFirst := NewModelWithOptions(leftDir, rightDir, LaunchOptions{ConfigDir: firstCfgDir}).(*model)
	mFirst.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	mFirst.panels[0].viewMode = viewDetailedExt
	mFirst.panels[1].sortMode = sortBySize
	drive(mFirst, keyType(tea.KeyF10))
	mReopen := NewModelWithOptions(defaultDir, defaultDir, LaunchOptions{ConfigDir: firstCfgDir}).(*model)
	if mReopen.panels[0].path != leftDir || mReopen.panels[1].path != rightDir ||
		mReopen.panels[0].viewMode != viewDetailedExt || mReopen.panels[1].sortMode != sortBySize {
		t.Fatalf("first-run auto-save restore = (L:%q/%d R:%q/%d), want (%q/%d %q/%d)",
			mReopen.panels[0].path, mReopen.panels[0].viewMode,
			mReopen.panels[1].path, mReopen.panels[1].sortMode,
			leftDir, viewDetailedExt, rightDir, sortBySize)
	}

	// Remote panels must be excluded from saved panel paths on quit/save!
	remoteDir := t.TempDir()
	m2.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	connectPanelToTestSFTP(t, m2, remoteDir)
	// Panel 0 is now SFTP (remote); Panel 1 stays local rightDir with brief view.
	m2.panels[1].viewMode = viewBrief

	// Quit triggers prepareQuit() auto-save BEFORE disconnecting remotes.
	drive(m2, keyType(tea.KeyF10))

	// Next launch restores rightDir + brief view, while left panel (was SFTP) falls back to defaultDir!
	m3 := NewModelWithOptions(defaultDir, defaultDir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m3.panels[1].path != rightDir || m3.panels[1].viewMode != viewBrief {
		t.Fatalf("right after quit auto-save = (path=%q view=%d), want (%q, brief)",
			m3.panels[1].path, m3.panels[1].viewMode, rightDir)
	}
	if m3.panels[0].path != defaultDir {
		t.Fatalf("remote left panel path leaked into config: got %q, want default %q",
			m3.panels[0].path, defaultDir)
	}

	// Disabling Auto-save state on exit prevents F10 from overwriting saved state.
	otherDir := t.TempDir()
	m3.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m3.openSettingsDialog()
	drive(m3, tea.KeyMsg{Type: tea.KeyDown}) // Viewer
	drive(m3, tea.KeyMsg{Type: tea.KeyDown}) // Editor
	drive(m3, tea.KeyMsg{Type: tea.KeyDown}) // Save panel state
	drive(m3, tea.KeyMsg{Type: tea.KeyDown}) // Auto-save state on exit
	drive(m3, keyRune(' '))                  // -> false
	drive(m3, tea.KeyMsg{Type: tea.KeyEnter})
	if m3.autoSaveOnExit {
		t.Fatal("expected autoSaveOnExit to be false after toggling off in Settings")
	}
	m3.panels[1] = newPanel(otherDir)
	m3.panels[1].viewMode = viewDetailed
	drive(m3, keyType(tea.KeyF10)) // must NOT overwrite config.json!
	m4 := NewModelWithOptions(defaultDir, defaultDir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m4.panels[1].path != rightDir || m4.panels[1].viewMode != viewBrief {
		t.Fatalf("autoSaveOnExit=false still overwrote saved state: got (%q, %d), want (%q, brief)",
			m4.panels[1].path, m4.panels[1].viewMode, rightDir)
	}

	// Mouse click in Settings dialog toggles checkbox and closes cleanly on Esc.
	m4.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m4.openSettingsDialog()
	_, _, hit := m4.buildSettingsBoxLayout(m4.pop, 80)
	top := max(0, (24-hit.outerH)/2)
	left := max(0, (80-hit.outerW)/2)
	for _, fr := range hit.formRows {
		if fr.focus == stFocusRunExec {
			drive(m4, mouseClick(left+4, top+fr.boxRow))
			break
		}
	}
	if !m4.pop.st.runExecutables {
		t.Fatal("clicking Run executable files row did not toggle checkbox")
	}
	drive(m4, keyType(tea.KeyEsc))
	if m4.pop != nil {
		t.Fatal("Esc did not close Settings dialog")
	}
}
