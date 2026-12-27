package ui

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func typeCmdString(m *model, s string) {
	for _, r := range s {
		if r == ' ' {
			m.Update(tea.KeyMsg{Type: tea.KeySpace})
		} else {
			m.Update(keyRune(r))
		}
	}
}

func TestCmdLineEditingAndFocus(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// ':' focuses the bottom command line.
	m.Update(keyRune(':'))
	if !m.cmd.focused {
		t.Fatal("expected ':' to focus command line")
	}

	// Typing normal panel shortcut letters (q, j, k, s, v, a) must type
	// into the command buffer instead of quitting or changing panel state.
	typeCmdString(m, "echo qjksva")
	if m.quitting {
		t.Fatal("typing 'q' in command line should not quit")
	}
	if got := string(m.cmd.buf); got != "echo qjksva" {
		t.Fatalf("buf = %q, want %q", got, "echo qjksva")
	}

	// Home / Right / Delete / End / Backspace / Ctrl+W / Ctrl+K / Ctrl+U.
	m.Update(tea.KeyMsg{Type: tea.KeyHome})
	if m.cmd.cursor != 0 {
		t.Fatalf("cursor after Home = %d, want 0", m.cmd.cursor)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m.Update(tea.KeyMsg{Type: tea.KeyDelete}) // removes 'c' -> "eho qjksva"
	if got := string(m.cmd.buf); got != "eho qjksva" {
		t.Fatalf("after Delete buf = %q, want %q", got, "eho qjksva")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace}) // "eho qjksv"
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlW})     // deletes "qjksv" -> "eho "
	if got := string(m.cmd.buf); got != "eho " {
		t.Fatalf("after Ctrl+W buf = %q, want %q", got, "eho ")
	}
	typeCmdString(m, "one two")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlK}) // keeps "eho"
	if got := string(m.cmd.buf); got != "eho" {
		t.Fatalf("after Ctrl+K buf = %q, want %q", got, "eho")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU}) // clears before cursor -> ""
	if got := string(m.cmd.buf); got != "" {
		t.Fatalf("after Ctrl+U buf = %q, want empty", got)
	}

	// Backspace on empty command line must NOT navigate to parent dir.
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if m.panels[0].path != dir {
		t.Fatalf("backspace on empty cmd line changed path to %q", m.panels[0].path)
	}

	// Ctrl+C cancels command line instead of quitting lnn.
	typeCmdString(m, "rm -rf nope")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if m.quitting || m.cmd.focused || len(m.cmd.buf) != 0 {
		t.Fatalf("after Ctrl+C quitting=%v focused=%v buf=%q", m.quitting, m.cmd.focused, string(m.cmd.buf))
	}

	// '!' and mouse click on row h-2 focus command line; clicking panel cancels it.
	m.Update(keyRune('!'))
	if !m.cmd.focused {
		t.Fatal("expected '!' to focus command line")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.cmd.focused || m.quitting {
		t.Fatalf("after Esc focused=%v quitting=%v", m.cmd.focused, m.quitting)
	}

	drive(m, mouseClick(10, 22))
	if !m.cmd.focused {
		t.Fatal("clicking row h-2 should focus command line")
	}
	drive(m, mouseClick(10, 4))
	if m.cmd.focused {
		t.Fatal("clicking panel should unfocus command line")
	}
}

func TestCmdLineRenderExactWidthAndScroll(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	m.Update(keyRune(':'))
	typeCmdString(m, "echo "+strings.Repeat("abcdefghij", 12))

	lines := strings.Split(m.View(), "\n")
	if len(lines) != 24 {
		t.Fatalf("view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("row %d visible width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	cmdRow := stripSGR(lines[22])
	if !strings.Contains(cmdRow, "> ") {
		t.Fatalf("command row missing prompt marker:\n%q", cmdRow)
	}
	if !strings.Contains(lines[22], m.theme.ViewerCurCell) {
		t.Fatalf("command row missing visible cursor highlight:\n%q", lines[22])
	}
}

func TestCmdLineHistoryAndDraftPreservation(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	var ran []string
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		ran = append(ran, req.command)
		return func() tea.Msg {
			return shellExecDoneMsg{kind: req.kind, command: req.command, exitCode: 0}
		}
	}

	for _, c := range []string{"ls -la", "git status", "git status"} {
		m.Update(keyRune(':'))
		typeCmdString(m, c)
		drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	}
	if len(ran) != 3 {
		t.Fatalf("ran = %v, want 3 commands", ran)
	}
	if len(m.cmd.history) != 2 {
		t.Fatalf("history = %v, want deduplicated len 2", m.cmd.history)
	}

	// Start typing a draft, step Up through history, then Down back to draft.
	m.Update(keyRune(':'))
	typeCmdString(m, "draft cmd")
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if got := string(m.cmd.buf); got != "git status" {
		t.Fatalf("Up #1 = %q, want %q", got, "git status")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if got := string(m.cmd.buf); got != "ls -la" {
		t.Fatalf("Up #2 = %q, want %q", got, "ls -la")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if got := string(m.cmd.buf); got != "git status" {
		t.Fatalf("Down #1 = %q, want %q", got, "git status")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if got := string(m.cmd.buf); got != "draft cmd" {
		t.Fatalf("Down #2 = %q, want restored draft %q", got, "draft cmd")
	}
}

func TestCmdLinePasteHelpersAndShellQuote(t *testing.T) {
	if got := shellQuote("plain-file_1.txt"); got != "plain-file_1.txt" {
		t.Fatalf("shellQuote plain = %q", got)
	}
	if got := shellQuote("my file.txt"); got != "'my file.txt'" {
		t.Fatalf("shellQuote space = %q", got)
	}
	if got := shellQuote("a'b"); got != `'a'\''b'` {
		t.Fatalf("shellQuote apostrophe = %q", got)
	}

	left := t.TempDir()
	right := t.TempDir()
	for _, name := range []string{"alpha.txt", "my report.txt"} {
		if err := os.WriteFile(filepath.Join(left, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModelWithDirs(left, right).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "my report.txt")

	// Alt+Enter from panel mode focuses command line and pastes quoted filename.
	m.Update(tea.KeyMsg{Type: tea.KeyEnter, Alt: true})
	if !m.cmd.focused {
		t.Fatal("Alt+Enter should focus command line")
	}
	if got := string(m.cmd.buf); got != "'my report.txt' " {
		t.Fatalf("after Alt+Enter buf = %q", got)
	}

	// Alt+P pastes active panel path, Alt+O pastes opposite panel path.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m.Update(keyAlt('p'))
	if got := string(m.cmd.buf); got != shellQuote(left)+" " {
		t.Fatalf("after Alt+P buf = %q, want %q", got, shellQuote(left)+" ")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m.Update(keyAlt('o'))
	if got := string(m.cmd.buf); got != shellQuote(right)+" " {
		t.Fatalf("after Alt+O buf = %q, want %q", got, shellQuote(right)+" ")
	}

	// Tag both files and press Alt+T in command line.
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	selectEntry(t, m, "alpha.txt")
	m.Update(tea.KeyMsg{Type: tea.KeyInsert})
	m.Update(tea.KeyMsg{Type: tea.KeyInsert})
	m.Update(keyRune(':'))
	typeCmdString(m, "cat ")
	m.Update(keyAlt('t'))
	if got := string(m.cmd.buf); got != "cat alpha.txt 'my report.txt' " {
		t.Fatalf("after Alt+T buf = %q", got)
	}
}

func TestCmdLineTabCompletion(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"foo_one.txt", "foo_two.txt", "unique file.md", "subdir/nested.go"} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// LCP completion across foo_one.txt / foo_two.txt.
	m.Update(keyRune(':'))
	typeCmdString(m, "cat f")
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if got := string(m.cmd.buf); got != "cat foo_" {
		t.Fatalf("LCP Tab completion = %q, want %q", got, "cat foo_")
	}

	// Single file match with space gets shell-quoted + trailing space.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	typeCmdString(m, "less uni")
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if got := string(m.cmd.buf); got != "less 'unique file.md' " {
		t.Fatalf("single quoted Tab completion = %q", got)
	}

	// Single directory match appends '/' and sub-path completes inside it.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	typeCmdString(m, "ls sub")
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if got := string(m.cmd.buf); got != "ls subdir/" {
		t.Fatalf("dir Tab completion = %q, want %q", got, "ls subdir/")
	}
	typeCmdString(m, "nes")
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if got := string(m.cmd.buf); got != "ls subdir/nested.go " {
		t.Fatalf("nested Tab completion = %q, want %q", got, "ls subdir/nested.go ")
	}
}

func TestBuiltinCDAndCompoundBypass(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "my sub")
	other := filepath.Join(root, "other")
	for _, d := range []string{sub, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModel(root).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	var shellCmds []string
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		shellCmds = append(shellCmds, req.command)
		return func() tea.Msg {
			return shellExecDoneMsg{kind: req.kind, command: req.command, exitCode: 0}
		}
	}

	// Quoted directory with spaces.
	m.Update(keyRune(':'))
	typeCmdString(m, `cd "my sub"`)
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.panels[0].path != sub {
		t.Fatalf("after cd quoted path = %q, want %q", m.panels[0].path, sub)
	}
	if len(shellCmds) != 0 {
		t.Fatalf("built-in cd should not invoke shell, got %v", shellCmds)
	}

	// cd - returns to root.
	m.Update(keyRune(':'))
	typeCmdString(m, "cd -")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.panels[0].path != root {
		t.Fatalf("after cd - path = %q, want %q", m.panels[0].path, root)
	}

	// cd to nonexistent dir reports error without moving.
	m.Update(keyRune(':'))
	typeCmdString(m, "cd does-not-exist")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.panels[0].path != root || !strings.HasPrefix(m.message, "cd: ") {
		t.Fatalf("bad cd: path=%q msg=%q", m.panels[0].path, m.message)
	}

	// Compound command with && must NOT be intercepted by built-in cd.
	m.Update(keyRune(':'))
	typeCmdString(m, "cd other && pwd")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if len(shellCmds) != 1 || shellCmds[0] != "cd other && pwd" {
		t.Fatalf("compound cd should go to shell, got %v", shellCmds)
	}
}

func TestShellCommandRunnerAndPanelReload(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer

	runner := &shellCommandRunner{
		req: shellExecRequest{
			kind:    shellExecCommand,
			command: "echo hello-from-lnn && touch created_by_shell.txt",
			workDir: dir,
			env:     append(os.Environ(), "LNN_ACTIVE_DIR="+dir),
		},
		shell: "/bin/sh",
	}
	runner.SetStdin(strings.NewReader(""))
	runner.SetStdout(&stdout)
	runner.SetStderr(&stderr)

	if err := runner.Run(); err != nil {
		t.Fatalf("runner.Run error: %v", err)
	}
	if runner.exitCode != 0 {
		t.Fatalf("exitCode = %d, want 0", runner.exitCode)
	}
	if !strings.Contains(stdout.String(), "hello-from-lnn") {
		t.Fatalf("stdout missing command output: %q", stdout.String())
	}

	// Non-zero exit code is recorded cleanly without returning a Bubble Tea error.
	failRunner := &shellCommandRunner{
		req: shellExecRequest{
			kind:    shellExecCommand,
			command: "exit 42",
			workDir: dir,
			env:     os.Environ(),
		},
		shell: "/bin/sh",
	}
	failRunner.SetStdin(strings.NewReader(""))
	failRunner.SetStdout(&bytes.Buffer{})
	failRunner.SetStderr(&bytes.Buffer{})
	if err := failRunner.Run(); err != nil {
		t.Fatalf("non-zero exit should not return Run error, got %v", err)
	}
	if failRunner.exitCode != 42 {
		t.Fatalf("exitCode = %d, want 42", failRunner.exitCode)
	}

	// finishShellExec reloads panels so created_by_shell.txt appears and
	// returns a Cmd to restore mouse cell motion.
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if err := os.WriteFile(filepath.Join(dir, "after_cmd.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, cmd := m.Update(shellExecDoneMsg{kind: shellExecCommand, command: "touch after_cmd.txt", exitCode: 0})
	if cmd == nil {
		t.Fatal("finishShellExec should return tea.EnableMouseCellMotion cmd")
	}
	found := false
	for _, e := range m.panels[0].entries {
		if e.name == "after_cmd.txt" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("panel was not reloaded after shellExecDoneMsg")
	}
	if !strings.Contains(m.message, "Ctrl+O") {
		t.Fatalf("status message missing Ctrl+O hint: %q", m.message)
	}
}

func TestCtrlOOutputToggleAndSubshell(t *testing.T) {
	dir := t.TempDir()
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	var gotReqs []shellExecRequest
	m.shellExec = func(req shellExecRequest) tea.Cmd {
		gotReqs = append(gotReqs, req)
		return func() tea.Msg {
			return shellExecDoneMsg{kind: req.kind}
		}
	}

	// Ctrl+O from panel mode triggers shellExecOutput.
	drive(m, tea.KeyMsg{Type: tea.KeyCtrlO})
	if len(gotReqs) != 1 || gotReqs[0].kind != shellExecOutput {
		t.Fatalf("Ctrl+O requests = %+v, want 1 shellExecOutput", gotReqs)
	}

	// Ctrl+O also works while command line is focused.
	m.Update(keyRune(':'))
	drive(m, tea.KeyMsg{Type: tea.KeyCtrlO})
	if len(gotReqs) != 2 || gotReqs[1].kind != shellExecOutput {
		t.Fatalf("Ctrl+O in cmd line requests = %+v", gotReqs)
	}

	// F9 -> File -> Subshell triggers shellExecSubshell.
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('s'))
	if len(gotReqs) != 3 || gotReqs[2].kind != shellExecSubshell {
		t.Fatalf("F9 -> File -> Subshell requests = %+v", gotReqs)
	}

	// outputToggleRunner: Ctrl+O byte (0x0f) returns cleanly after erasing hint line.
	var out bytes.Buffer
	ot := &outputToggleRunner{
		req: shellExecRequest{kind: shellExecOutput, workDir: dir, env: os.Environ()},
	}
	ot.SetStdin(strings.NewReader("\x0f"))
	ot.SetStdout(&out)
	ot.SetStderr(&bytes.Buffer{})
	if err := ot.Run(); err != nil {
		t.Fatalf("outputToggleRunner(Ctrl+O) error: %v", err)
	}
	if ot.ranShell {
		t.Fatal("expected ranShell=false on Ctrl+O")
	}
	if !strings.Contains(out.String(), "\r\x1b[2K") {
		t.Fatalf("outputToggleRunner did not erase hint line: %q", out.String())
	}

	// outputToggleRunner: pressing 's' chains into an interactive subshell with LNN_SUBSHELL=1.
	var subOut bytes.Buffer
	otSub := &outputToggleRunner{
		req:   shellExecRequest{kind: shellExecOutput, workDir: dir, env: os.Environ()},
		shell: "/bin/sh",
	}
	otSub.SetStdin(strings.NewReader("s"))
	otSub.SetStdout(&subOut)
	otSub.SetStderr(&bytes.Buffer{})
	if err := otSub.Run(); err != nil {
		t.Fatalf("outputToggleRunner('s') error: %v", err)
	}
	if !otSub.ranShell {
		t.Fatal("expected ranShell=true after pressing 's'")
	}
	if !strings.Contains(subOut.String(), "[lnn subshell:") {
		t.Fatalf("subshell banner missing: %q", subOut.String())
	}
}
