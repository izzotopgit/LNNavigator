package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/term"
	"github.com/mattn/go-runewidth"
)

const maxCmdHistory = 200

// cmdLineState holds the bottom command prompt's editing buffer, cursor,
// session history, and previous directory for built-in "cd -".
// Zero value is ready to use.
type cmdLineState struct {
	focused    bool
	buf        []rune
	cursor     int      // rune index in buf (0..len(buf))
	history    []string // oldest..newest executed commands
	histActive bool     // true while stepping through history with Up/Down
	histIdx    int      // index into history when histActive is true
	draft      []rune   // live buffer saved when entering history browsing
	prevDir    string   // previous directory for built-in "cd -"
}

// shellExecKind identifies how the terminal is handed off via tea.Exec.
type shellExecKind int

const (
	shellExecCommand      shellExecKind = iota // bottom prompt command: $SHELL -c <cmd>
	shellExecOutput                            // Ctrl+O output toggle (optionally chaining to subshell)
	shellExecSubshell                          // direct interactive $SHELL subshell
	shellExecBinary                            // direct local executable binary/script
	shellExecExternalTool                      // external F3 viewer or F4 editor
)

// shellExecRequest describes a foreground terminal handoff.
type shellExecRequest struct {
	kind        shellExecKind
	command     string
	argv        []string // direct argv for shellExecExternalTool
	execPath    string   // full path for shellExecBinary
	workDir     string
	env         []string
	cleanupDir  string           // optional temp directory deleted when foreground app exits
	toolKind    string           // "viewer" or "editor" for shellExecExternalTool
	toolName    string           // display name for status/error messages
	reloadAssoc bool             // reload associations.json after external editor exits
	remoteEdit  *remoteEditState // non-nil when editing a staged remote file
}

// shellExecDoneMsg is delivered to model.Update after tea.Exec restores
// the Bubble Tea terminal.
type shellExecDoneMsg struct {
	kind        shellExecKind
	command     string
	exitCode    int
	ranShell    bool // true when Ctrl+O output view chained into an interactive subshell
	cleanupDir  string
	toolKind    string
	toolName    string
	reloadAssoc bool
	remoteEdit  *remoteEditState
	err         error
}

// localWorkDir returns the host filesystem directory where local shell
// commands should run for panel p.
func (p *panel) localWorkDir() string {
	if !p.isRemote() && !p.isVirtualBrowser() && p.path != "" {
		return p.path
	}
	if p.localPath != "" {
		return p.localPath
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return "."
}

// resolveUserShell returns the user's preferred interactive shell,
// falling back to /bin/sh.
func resolveUserShell() string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		return sh
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		return sh
	}
	return "/bin/sh"
}

// buildShellEnv returns os.Environ() augmented with LN Navigator context
// variables so shell commands and scripts can inspect both panels.
func (m *model) buildShellEnv(workDir string) []string {
	env := os.Environ()
	env = append(env,
		"LNN_LEFT_DIR="+m.panels[0].localWorkDir(),
		"LNN_RIGHT_DIR="+m.panels[1].localWorkDir(),
		"LNN_ACTIVE_DIR="+workDir,
	)
	if e, ok := m.currentTarget(); ok {
		env = append(env, "LNN_CURRENT_FILE="+e.name)
	}
	return env
}

// focusCmdLine activates the bottom command prompt.
func (m *model) focusCmdLine() {
	m.cmd.focused = true
	m.cmd.histActive = false
	m.cmd.cursor = len(m.cmd.buf)
	m.message = ""
}

// cancelCmdLine clears the command buffer and returns focus to panels.
func (m *model) cancelCmdLine() {
	m.cmd.focused = false
	m.cmd.buf = nil
	m.cmd.cursor = 0
	m.cmd.histActive = false
	m.cmd.draft = nil
}

// insertCmdText inserts s at the command cursor and advances the cursor.
func (m *model) insertCmdText(s string) {
	if s == "" {
		return
	}
	m.cmd.histActive = false
	ins := []rune(s)
	pos := m.cmd.cursor
	if pos < 0 {
		pos = 0
	}
	if pos > len(m.cmd.buf) {
		pos = len(m.cmd.buf)
	}
	next := make([]rune, 0, len(m.cmd.buf)+len(ins))
	next = append(next, m.cmd.buf[:pos]...)
	next = append(next, ins...)
	next = append(next, m.cmd.buf[pos:]...)
	m.cmd.buf = next
	m.cmd.cursor = pos + len(ins)
}

// insertFocusedEntryName pastes the active panel's focused entry name
// (shell-quoted if needed, with trailing space) into the command line.
func (m *model) insertFocusedEntryName() {
	e, ok := m.currentTarget()
	if !ok {
		return
	}
	m.cmd.focused = true
	m.insertCmdText(shellQuote(e.name) + " ")
}

// insertTaggedOrFocusedNames pastes all tagged entry names (or the
// focused entry if none are tagged) into the command line.
func (m *model) insertTaggedOrFocusedNames() {
	targets, _ := m.activeOpTargets()
	if len(targets) == 0 {
		return
	}
	parts := make([]string, 0, len(targets))
	for _, e := range targets {
		parts = append(parts, shellQuote(e.name))
	}
	m.cmd.focused = true
	m.insertCmdText(strings.Join(parts, " ") + " ")
}

// insertPanelDirPath pastes panel idx's working directory path into the
// command line.
func (m *model) insertPanelDirPath(idx int) {
	if idx < 0 || idx > 1 {
		return
	}
	p := m.panels[idx]
	dir := p.localWorkDir()
	if p.isRemote() {
		dir = p.path
	}
	m.cmd.focused = true
	m.insertCmdText(shellQuote(dir) + " ")
}

// pushCmdHistory records a non-empty command in session history,
// skipping duplicate consecutive entries and capping at maxCmdHistory.
func (m *model) pushCmdHistory(cmd string) {
	if cmd == "" {
		return
	}
	h := m.cmd.history
	if len(h) > 0 && h[len(h)-1] == cmd {
		return
	}
	h = append(h, cmd)
	if len(h) > maxCmdHistory {
		h = h[len(h)-maxCmdHistory:]
	}
	m.cmd.history = h
}

// historyPrev steps backward through session command history.
func (m *model) historyPrev() {
	if len(m.cmd.history) == 0 {
		return
	}
	if !m.cmd.histActive {
		m.cmd.draft = append([]rune(nil), m.cmd.buf...)
		m.cmd.histActive = true
		m.cmd.histIdx = len(m.cmd.history) - 1
	} else if m.cmd.histIdx > 0 {
		m.cmd.histIdx--
	}
	m.cmd.buf = []rune(m.cmd.history[m.cmd.histIdx])
	m.cmd.cursor = len(m.cmd.buf)
}

// historyNext steps forward through session command history, restoring
// the live draft when stepping past the newest entry.
func (m *model) historyNext() {
	if !m.cmd.histActive {
		return
	}
	if m.cmd.histIdx < len(m.cmd.history)-1 {
		m.cmd.histIdx++
		m.cmd.buf = []rune(m.cmd.history[m.cmd.histIdx])
		m.cmd.cursor = len(m.cmd.buf)
		return
	}
	m.cmd.histActive = false
	m.cmd.buf = append([]rune(nil), m.cmd.draft...)
	m.cmd.cursor = len(m.cmd.buf)
}

// deletePrevWord implements readline Ctrl+W (unix-word-rubout).
func (m *model) deletePrevWord() {
	pos := m.cmd.cursor
	if pos <= 0 || pos > len(m.cmd.buf) {
		return
	}
	i := pos
	for i > 0 && unicode.IsSpace(m.cmd.buf[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(m.cmd.buf[i-1]) {
		i--
	}
	m.cmd.buf = append(m.cmd.buf[:i], m.cmd.buf[pos:]...)
	m.cmd.cursor = i
	m.cmd.histActive = false
}

// cmdLineKey handles all keyboard input while the bottom command line
// is focused.
func (m *model) cmdLineKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := msg.String()

	// Alt shortcuts for pasting filenames and panel paths into the prompt.
	if msg.Alt {
		switch s {
		case "alt+enter":
			m.insertFocusedEntryName()
			return m, nil
		case "alt+p":
			m.insertPanelDirPath(m.active)
			return m, nil
		case "alt+o":
			m.insertPanelDirPath(1 - m.active)
			return m, nil
		case "alt+t":
			m.insertTaggedOrFocusedNames()
			return m, nil
		}
		return m, nil
	}

	switch s {
	case "esc", "ctrl+c":
		m.cancelCmdLine()
		return m, nil

	case "ctrl+o":
		return m, m.openOutputScreen()

	case "ctrl+j":
		m.insertFocusedEntryName()
		return m, nil

	case "enter":
		raw := strings.TrimSpace(string(m.cmd.buf))
		m.cancelCmdLine()
		if raw == "" {
			return m, nil
		}
		return m.submitCommand(raw)

	case "left", "ctrl+b":
		if m.cmd.cursor > 0 {
			m.cmd.cursor--
		}
		return m, nil

	case "right", "ctrl+f":
		if m.cmd.cursor < len(m.cmd.buf) {
			m.cmd.cursor++
		}
		return m, nil

	case "home", "ctrl+a":
		m.cmd.cursor = 0
		return m, nil

	case "end", "ctrl+e":
		m.cmd.cursor = len(m.cmd.buf)
		return m, nil

	case "up", "ctrl+p":
		m.historyPrev()
		return m, nil

	case "down", "ctrl+n":
		m.historyNext()
		return m, nil

	case "backspace":
		if m.cmd.cursor > 0 {
			m.cmd.buf = append(m.cmd.buf[:m.cmd.cursor-1], m.cmd.buf[m.cmd.cursor:]...)
			m.cmd.cursor--
			m.cmd.histActive = false
		}
		return m, nil

	case "delete", "ctrl+d":
		if m.cmd.cursor < len(m.cmd.buf) {
			m.cmd.buf = append(m.cmd.buf[:m.cmd.cursor], m.cmd.buf[m.cmd.cursor+1:]...)
			m.cmd.histActive = false
		}
		return m, nil

	case "ctrl+u":
		if m.cmd.cursor > 0 {
			m.cmd.buf = append([]rune(nil), m.cmd.buf[m.cmd.cursor:]...)
			m.cmd.cursor = 0
			m.cmd.histActive = false
		}
		return m, nil

	case "ctrl+k":
		if m.cmd.cursor < len(m.cmd.buf) {
			m.cmd.buf = append([]rune(nil), m.cmd.buf[:m.cmd.cursor]...)
			m.cmd.histActive = false
		}
		return m, nil

	case "ctrl+w":
		m.deletePrevWord()
		return m, nil

	case "tab":
		m.completeCmdToken()
		return m, nil
	}

	switch msg.Type {
	case tea.KeyRunes:
		var clean []rune
		for _, r := range msg.Runes {
			if r >= 0x20 {
				clean = append(clean, r)
			}
		}
		if len(clean) > 0 {
			m.insertCmdText(string(clean))
		}
	case tea.KeySpace:
		m.insertCmdText(" ")
	}
	return m, nil
}

// submitCommand records raw in history and runs it either as a built-in
// (standalone cd) or via the foreground shell runner.
func (m *model) submitCommand(raw string) (tea.Model, tea.Cmd) {
	m.pushCmdHistory(raw)

	if target, hasArg, isCD := parseCDCommand(raw); isCD {
		m.executeBuiltinCD(target, hasArg)
		return m, nil
	}

	workDir := m.panels[m.active].localWorkDir()
	req := shellExecRequest{
		kind:    shellExecCommand,
		command: raw,
		workDir: workDir,
		env:     m.buildShellEnv(workDir),
	}
	return m, m.execShell(req)
}

// openOutputScreen handles Ctrl+O: temporarily leaves the alternate
// screen to reveal the terminal's primary output buffer (and optionally
// launch an interactive subshell on 's').
func (m *model) openOutputScreen() tea.Cmd {
	workDir := m.panels[m.active].localWorkDir()
	req := shellExecRequest{
		kind:    shellExecOutput,
		workDir: workDir,
		env:     m.buildShellEnv(workDir),
	}
	return m.execShell(req)
}

// openSubshell launches an interactive user shell ($SHELL) in the active
// panel's working directory via tea.Exec.
func (m *model) openSubshell() tea.Cmd {
	workDir := m.panels[m.active].localWorkDir()
	req := shellExecRequest{
		kind:    shellExecSubshell,
		workDir: workDir,
		env:     m.buildShellEnv(workDir),
	}
	return m.execShell(req)
}

// execShell dispatches a foreground terminal handoff through the test
// override if installed, or Bubble Tea's tea.Exec in production.
func (m *model) execShell(req shellExecRequest) tea.Cmd {
	if m.shellExec != nil {
		return m.shellExec(req)
	}
	if req.kind == shellExecOutput {
		runner := &outputToggleRunner{req: req}
		return tea.Exec(runner, func(err error) tea.Msg {
			return shellExecDoneMsg{
				kind:     req.kind,
				exitCode: runner.exitCode,
				ranShell: runner.ranShell,
				err:      err,
			}
		})
	}
	runner := &shellCommandRunner{req: req}
	return tea.Exec(runner, func(err error) tea.Msg {
		return shellExecDoneMsg{
			kind:        req.kind,
			command:     req.command,
			exitCode:    runner.exitCode,
			cleanupDir:  req.cleanupDir,
			toolKind:    req.toolKind,
			toolName:    req.toolName,
			reloadAssoc: req.reloadAssoc,
			remoteEdit:  req.remoteEdit,
			err:         err,
		}
	})
}

// finishShellExec refreshes panels and restores mouse tracking after a
// shell command, external viewer/editor, Ctrl+O output toggle, or
// interactive subshell returns.
func (m *model) finishShellExec(msg shellExecDoneMsg) (tea.Model, tea.Cmd) {
	if msg.cleanupDir != "" {
		removeReadOnlyTree(msg.cleanupDir)
	}

	if msg.kind == shellExecExternalTool {
		m.lastTitle = ""
		label := msg.toolKind
		if label == "" {
			label = "viewer"
		}
		if msg.err != nil {
			if msg.remoteEdit != nil && msg.remoteEdit.cleanupDir != "" {
				removeReadOnlyTree(msg.remoteEdit.cleanupDir)
			}
			title := "External Viewer Error"
			if label == "editor" {
				title = "External Editor Error"
			}
			m.message = fmt.Sprintf("external %s failed: %s", label, msg.err.Error())
			m.openErrorPopup(title, fmt.Sprintf("Failed to run external %s:\n%s\n\nCheck File -> Settings -> Edit settings...", label, msg.err.Error()))
			return m, tea.EnableMouseCellMotion
		}
		if msg.remoteEdit != nil {
			re := msg.remoteEdit
			newHash, newSize, herr := hashLocalFile(re.tmpPath)
			if herr != nil {
				removeReadOnlyTree(re.cleanupDir)
				m.message = "save failed: " + herr.Error()
				m.openErrorPopup("Upload Error", fmt.Sprintf("Failed to read edited file %q:\n%s", re.name, herr.Error()))
				return m, tea.EnableMouseCellMotion
			}
			if newHash != re.origHash {
				uploadCmd := m.startRemoteEditUpload(re, newSize)
				return m, tea.Batch(tea.EnableMouseCellMotion, uploadCmd)
			}
			removeReadOnlyTree(re.cleanupDir)
			for _, p := range m.panels {
				p.reload()
				p.ensureVisible(m.listHeight())
			}
			m.message = "no changes to " + re.name
			return m, tea.EnableMouseCellMotion
		}
		for _, p := range m.panels {
			p.reload()
			p.ensureVisible(m.listHeight())
		}
		if msg.reloadAssoc {
			m.reloadAssociations(true)
		} else if msg.exitCode != 0 {
			m.message = fmt.Sprintf("external %s exited (%d)", label, msg.exitCode)
		} else {
			m.message = ""
		}
		return m, tea.EnableMouseCellMotion
	}

	if msg.kind != shellExecOutput || msg.ranShell {
		for _, p := range m.panels {
			p.reload()
			p.ensureVisible(m.listHeight())
		}
	}

	switch {
	case msg.err != nil:
		m.message = "shell error: " + msg.err.Error()
	case msg.kind == shellExecCommand || msg.kind == shellExecBinary:
		label := msg.command
		if runewidth.StringWidth(label) > 28 {
			label = strings.TrimRight(fit(label, 28), " ")
		}
		m.message = fmt.Sprintf("%s (exit %d) — Ctrl+O: output", label, msg.exitCode)
	case msg.kind == shellExecSubshell || msg.ranShell:
		m.message = fmt.Sprintf("subshell exited (%d)", msg.exitCode)
	}

	// Clear lastTitle so the active path title is re-asserted if the
	// foreground command or subshell overwrote the terminal title.
	m.lastTitle = ""

	// Bubble Tea's ReleaseTerminal disables mouse reporting and
	// RestoreTerminal does not re-enable it, so restore cell motion here.
	return m, tea.EnableMouseCellMotion
}

// executeBuiltinCD changes the active panel's directory directly for a
// standalone "cd" command entered at the bottom prompt.
func (m *model) executeBuiltinCD(target string, hasArg bool) {
	p := m.panels[m.active]
	if p.isVirtualBrowser() {
		m.message = "cd: exit network/share browser first"
		return
	}

	// Remote SFTP / mounted SMB panel navigation.
	if p.isRemote() {
		fs := p.fs()
		var dest string
		switch {
		case !hasArg || target == "~":
			dest = "/"
		case target == "-":
			if m.cmd.prevDir == "" {
				m.message = "cd: no previous directory"
				return
			}
			dest = m.cmd.prevDir
		case fs.IsAbs(target):
			dest = fs.Clean(target)
		default:
			dest = fs.Clean(fs.Join(p.path, target))
		}
		info, err := fs.Stat(dest)
		if err != nil {
			m.message = "cd: " + err.Error()
			return
		}
		if !info.IsDir() {
			m.message = "cd: not a directory: " + target
			return
		}
		prevPath := p.path
		prevArch := p.archive
		prevArchDir := p.archDir
		p.archive = nil
		p.archDir = ""
		p.path = dest
		p.reloadFresh()
		if p.lastErr != nil {
			readErr := p.lastErr
			p.path = prevPath
			p.archive = prevArch
			p.archDir = prevArchDir
			p.reload()
			m.message = "cd: " + readErr.Error()
			return
		}
		if prevArch != nil {
			_ = prevArch.Close()
		}
		m.cmd.prevDir = prevPath
		p.pushHistory(p.currentLoc())
		m.message = "cd: " + dest
		return
	}

	// Local panel (also works from inside an archive, exiting back to local FS).
	curDir := p.localWorkDir()
	var dest string
	switch {
	case !hasArg || target == "~":
		home, err := os.UserHomeDir()
		if err != nil {
			m.message = "cd: " + err.Error()
			return
		}
		dest = home
	case strings.HasPrefix(target, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			m.message = "cd: " + err.Error()
			return
		}
		dest = filepath.Join(home, target[2:])
	case target == "-":
		if m.cmd.prevDir == "" {
			m.message = "cd: no previous directory"
			return
		}
		dest = m.cmd.prevDir
	case filepath.IsAbs(target):
		dest = filepath.Clean(target)
	default:
		dest = filepath.Clean(filepath.Join(curDir, target))
	}

	info, err := os.Stat(dest)
	if err != nil {
		m.message = "cd: " + err.Error()
		return
	}
	if !info.IsDir() {
		m.message = "cd: not a directory: " + target
		return
	}

	prevPath := p.path
	prevLocal := p.localPath
	prevArch := p.archive
	prevArchDir := p.archDir

	p.archive = nil
	p.archDir = ""
	p.path = dest
	p.localPath = dest
	p.reloadFresh()
	if p.lastErr != nil {
		readErr := p.lastErr
		p.path = prevPath
		p.localPath = prevLocal
		p.archive = prevArch
		p.archDir = prevArchDir
		p.reload()
		m.message = "cd: " + readErr.Error()
		return
	}
	if prevArch != nil {
		_ = prevArch.Close()
	}
	m.cmd.prevDir = curDir
	p.pushHistory(p.currentLoc())
	m.message = "cd: " + dest
}

// shellQuote returns s safe for POSIX sh parsing, leaving simple
// filenames and paths unquoted for readability.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !isSafeShellRune(r) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isSafeShellRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case '.', '_', '-', '/', '@', '%', '+', '=', ':', ',':
		return true
	}
	return false
}

// parseCDCommand checks whether raw is a standalone "cd" or "cd <dir>"
// command without shell operators (so compound commands like
// "cd foo && make" still run in the shell).
func parseCDCommand(raw string) (target string, hasArg bool, isCD bool) {
	tokens, ok := splitSimpleShellWords(raw)
	if !ok || len(tokens) == 0 || tokens[0] != "cd" {
		return "", false, false
	}
	if len(tokens) == 1 {
		return "", false, true
	}
	if len(tokens) == 2 {
		return tokens[1], true, true
	}
	return "", false, false
}

// splitSimpleShellWords tokenizes a simple shell command respecting
// single quotes, double quotes, and backslash escapes. Returns ok=false
// if unquoted shell operators or unterminated quotes are present.
func splitSimpleShellWords(s string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			inToken = true
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			inToken = true
			continue
		}
		if inDouble {
			switch ch {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			case '`', '$':
				// Command/variable expansion: let the real shell handle it.
				return nil, false
			default:
				cur.WriteByte(ch)
			}
			inToken = true
			continue
		}
		switch ch {
		case ' ', '\t':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'':
			inSingle = true
			inToken = true
		case '"':
			inDouble = true
			inToken = true
		case '\\':
			escaped = true
			inToken = true
		case ';', '|', '&', '>', '<', '`', '$', '\n', '\r', '(', ')':
			return nil, false
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	if inSingle || inDouble || escaped {
		return nil, false
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

// completeCmdToken performs Tab filename/directory completion for the
// token immediately before m.cmd.cursor inside the active panel's local
// working directory.
func (m *model) completeCmdToken() {
	pos := m.cmd.cursor
	if pos < 0 || pos > len(m.cmd.buf) {
		return
	}

	// Find start of current whitespace-delimited token.
	start := pos
	for start > 0 && !unicode.IsSpace(m.cmd.buf[start-1]) {
		start--
	}
	tok := string(m.cmd.buf[start:pos])
	// Do not attempt to rewrite tokens already containing quotes.
	if strings.ContainsAny(tok, `'"`) {
		return
	}

	workDir := m.panels[m.active].localWorkDir()
	var dirDisplay, lookupDir, prefix string
	if idx := strings.LastIndex(tok, "/"); idx >= 0 {
		dirDisplay = tok[:idx+1]
		prefix = tok[idx+1:]
		switch {
		case strings.HasPrefix(dirDisplay, "~/"):
			home, err := os.UserHomeDir()
			if err != nil {
				return
			}
			lookupDir = filepath.Join(home, dirDisplay[2:])
		case filepath.IsAbs(dirDisplay):
			lookupDir = dirDisplay
		default:
			lookupDir = filepath.Join(workDir, dirDisplay)
		}
	} else {
		lookupDir = workDir
		prefix = tok
	}

	entries, err := os.ReadDir(lookupDir)
	if err != nil {
		return
	}

	type cand struct {
		name  string
		isDir bool
	}
	var matches []cand
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if prefix == "" && strings.HasPrefix(name, ".") {
			continue
		}
		isDir := de.IsDir()
		if de.Type()&os.ModeSymlink != 0 {
			if fi, err := os.Stat(filepath.Join(lookupDir, name)); err == nil && fi.IsDir() {
				isDir = true
			}
		}
		matches = append(matches, cand{name: name, isDir: isDir})
	}
	if len(matches) == 0 {
		return
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].name < matches[j].name })

	var replacement string
	if len(matches) == 1 {
		full := dirDisplay + matches[0].name
		if matches[0].isDir {
			replacement = shellQuote(full + "/")
		} else {
			replacement = shellQuote(full)
			if pos == len(m.cmd.buf) {
				replacement += " "
			}
		}
	} else {
		lcp := matches[0].name
		for _, c := range matches[1:] {
			lcp = commonPrefix(lcp, c.name)
			if lcp == "" {
				break
			}
		}
		if len(lcp) <= len(prefix) {
			return
		}
		replacement = dirDisplay + lcp
	}

	repRunes := []rune(replacement)
	next := make([]rune, 0, start+len(repRunes)+len(m.cmd.buf)-pos)
	next = append(next, m.cmd.buf[:start]...)
	next = append(next, repRunes...)
	next = append(next, m.cmd.buf[pos:]...)
	m.cmd.buf = next
	m.cmd.cursor = start + len(repRunes)
	m.cmd.histActive = false
}

func commonPrefix(a, b string) string {
	ar, br := []rune(a), []rune(b)
	n := min(len(ar), len(br))
	i := 0
	for i < n && ar[i] == br[i] {
		i++
	}
	return string(ar[:i])
}

// renderCmdLineRow renders row h-2 while the bottom command line has
// keyboard focus, keeping the cursor visible inside a horizontally
// scrolling viewport that fills exactly w columns.
func (m *model) renderCmdLineRow(w int) string {
	t := m.theme
	if w <= 0 {
		return ""
	}
	p := m.panels[m.active]
	dirLabel := p.localWorkDir()
	if p.isRemote() || p.isVirtualBrowser() {
		dirLabel = "[local:" + dirLabel + "]"
	}

	// Reserve at most ~1/3 of the row for the directory prompt so long
	// commands always have generous typing space.
	maxPromptW := max(4, min(w/3, 30))
	promptText := dirLabel
	if runewidth.StringWidth(promptText) > maxPromptW {
		promptText = strings.TrimRight(fitLeft(promptText, maxPromptW), " ")
	}
	prompt := " " + promptText + "> "
	promptW := runewidth.StringWidth(prompt)
	if promptW >= w-2 {
		prompt = "> "
		promptW = 2
	}
	inputW := w - promptW
	if inputW < 1 {
		return t.StatusBar + fit(prompt, w) + sgrReset
	}

	buf := m.cmd.buf
	cur := m.cmd.cursor
	if cur < 0 {
		cur = 0
	}
	if cur > len(buf) {
		cur = len(buf)
	}

	// Build rune widths and choose a start index that keeps the cursor
	// cell (width 1 when at end-of-line) inside inputW columns.
	widths := make([]int, len(buf))
	for i, r := range buf {
		rw := runewidth.RuneWidth(r)
		if rw <= 0 {
			rw = 1
		}
		widths[i] = rw
	}
	curCellW := 1
	if cur < len(buf) {
		curCellW = widths[cur]
	}

	start := 0
	for start < cur {
		need := curCellW
		for i := start; i < cur; i++ {
			need += widths[i]
		}
		if need <= inputW {
			break
		}
		start++
	}

	var b strings.Builder
	b.WriteString(t.StatusBar)
	b.WriteString(prompt)

	used := 0
	for i := start; i < len(buf); i++ {
		rw := widths[i]
		if used+rw > inputW {
			break
		}
		if i == cur {
			b.WriteString(t.ViewerCurCell)
			b.WriteRune(buf[i])
			b.WriteString(t.StatusBar)
		} else {
			b.WriteRune(buf[i])
		}
		used += rw
	}
	if cur == len(buf) && used < inputW {
		b.WriteString(t.ViewerCurCell)
		b.WriteByte(' ')
		b.WriteString(t.StatusBar)
		used++
	}
	if used < inputW {
		b.WriteString(strings.Repeat(" ", inputW-used))
	}
	b.WriteString(sgrReset)
	return b.String()
}

// shellCommandRunner implements tea.ExecCommand to run either a single
// shell command ($SHELL -c <cmd>) or an interactive subshell ($SHELL)
// directly on the terminal after Bubble Tea leaves the alternate screen.
type shellCommandRunner struct {
	req      shellExecRequest
	shell    string
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	exitCode int
}

func (c *shellCommandRunner) SetStdin(r io.Reader)  { c.stdin = r }
func (c *shellCommandRunner) SetStdout(w io.Writer) { c.stdout = w }
func (c *shellCommandRunner) SetStderr(w io.Writer) { c.stderr = w }

func (c *shellCommandRunner) Run() error {
	sh := c.shell
	if sh == "" {
		sh = resolveUserShell()
	}
	out := c.stdout
	if out == nil {
		out = os.Stdout
	}
	errOut := c.stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	in := c.stdin
	if in == nil {
		in = os.Stdin
	}

	var cmd *exec.Cmd
	switch c.req.kind {
	case shellExecSubshell:
		_, _ = fmt.Fprintf(out, "\n\x1b[1;36m[lnn subshell: %s — type 'exit' or Ctrl+D to return]\x1b[0m\n", c.req.workDir)
		cmd = exec.Command(sh)
		cmd.Env = append(append([]string(nil), c.req.env...), "LNN_SUBSHELL=1")
	case shellExecBinary:
		_, _ = fmt.Fprintf(out, "\n\x1b[1;36m%s\x1b[0m$ %s\n", c.req.workDir, c.req.command)
		cmd = exec.Command(c.req.execPath)
		cmd.Env = c.req.env
	case shellExecExternalTool:
		if len(c.req.argv) > 0 {
			cmd = exec.Command(c.req.argv[0], c.req.argv[1:]...)
		} else if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd", "/c", c.req.command)
		} else {
			cmd = exec.Command(sh, "-c", c.req.command)
		}
		cmd.Env = c.req.env
	default:
		_, _ = fmt.Fprintf(out, "\n\x1b[1;36m%s\x1b[0m$ %s\n", c.req.workDir, c.req.command)
		cmd = exec.Command(sh, "-c", c.req.command)
		cmd.Env = c.req.env
	}
	cmd.Dir = c.req.workDir
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			c.exitCode = exitErr.ExitCode()
			return nil
		}
		c.exitCode = 1
		return err
	}
	c.exitCode = 0
	return nil
}

// outputToggleRunner implements tea.ExecCommand for Ctrl+O: while Bubble
// Tea has left the alternate screen, it reveals the primary terminal
// buffer intact and waits for Ctrl+O / Esc / Enter to snap back, or 's'
// to launch an interactive subshell right on the output screen.
type outputToggleRunner struct {
	req      shellExecRequest
	shell    string
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	ranShell bool
	exitCode int
}

func (c *outputToggleRunner) SetStdin(r io.Reader)  { c.stdin = r }
func (c *outputToggleRunner) SetStdout(w io.Writer) { c.stdout = w }
func (c *outputToggleRunner) SetStderr(w io.Writer) { c.stderr = w }

func (c *outputToggleRunner) Run() error {
	in := c.stdin
	if in == nil {
		in = os.Stdin
	}
	out := c.stdout
	if out == nil {
		out = os.Stdout
	}

	var (
		rawFd    uintptr
		oldState *term.State
	)
	if f, ok := in.(interface{ Fd() uintptr }); ok {
		fd := f.Fd()
		if term.IsTerminal(fd) {
			if st, err := term.MakeRaw(fd); err == nil {
				rawFd = fd
				oldState = st
			}
		}
	}
	restoreRaw := func() {
		if oldState != nil {
			_ = term.Restore(rawFd, oldState)
			oldState = nil
		}
	}
	defer restoreRaw()

	// Display a single reversible hint line that we erase before
	// returning so primary scrollback stays completely clean.
	_, _ = io.WriteString(out, "\r\x1b[7m [lnn output] Ctrl+O / Esc / Enter: panels  |  s: subshell \x1b[0m")

	var buf [32]byte
	for {
		n, err := in.Read(buf[:])
		if n > 0 {
			if n == 1 {
				switch buf[0] {
				case 0x0f, 0x1b, '\r', '\n', 'q', 'Q', 0x03, 0x04:
					_, _ = io.WriteString(out, "\r\x1b[2K")
					restoreRaw()
					return nil
				case 's', 'S', '!':
					_, _ = io.WriteString(out, "\r\x1b[2K")
					restoreRaw()
					c.ranShell = true
					sub := &shellCommandRunner{
						req: shellExecRequest{
							kind:    shellExecSubshell,
							workDir: c.req.workDir,
							env:     c.req.env,
						},
						shell:  c.shell,
						stdin:  in,
						stdout: out,
						stderr: c.stderr,
					}
					runErr := sub.Run()
					c.exitCode = sub.exitCode
					return runErr
				}
			}
		}
		if err != nil {
			_, _ = io.WriteString(out, "\r\x1b[2K")
			restoreRaw()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
