package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

const associationsFileName = "associations.json"

// associationRule maps one or more file extensions to an external command.
type associationRule struct {
	Extensions  []string `json:"extensions"`
	Command     string   `json:"command"`
	Terminal    bool     `json:"terminal,omitempty"`
	Description string   `json:"description,omitempty"`
}

// associationsFile is the on-disk JSON schema for ~/.config/lnn/associations.json.
type associationsFile struct {
	Associations []associationRule `json:"associations"`
}

// assocLaunchRequest describes a detached background launch (GUI app or OS opener).
type assocLaunchRequest struct {
	command  string
	filePath string
	workDir  string
	env      []string
	label    string
	readOnly bool
}

// remoteOpenReadyMsg is delivered to model.Update when an async remote/archive
// download to a read-only local temp file finishes.
type remoteOpenReadyMsg struct {
	rule       associationRule
	tmpPath    string
	cleanupDir string
	name       string
	err        error
}

// normalizeAssocExt normalizes an extension pattern from associations.json:
// trims whitespace, lowercases, preserves "*", and ensures a leading dot.
func normalizeAssocExt(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if s == "*" {
		return "*"
	}
	if !strings.HasPrefix(s, ".") {
		s = "." + s
	}
	if s == "." {
		return ""
	}
	return s
}

func normalizeAssociationRules(rules []associationRule) []associationRule {
	out := make([]associationRule, 0, len(rules))
	for _, r := range rules {
		cmd := strings.TrimSpace(r.Command)
		if cmd == "" {
			continue
		}
		exts := make([]string, 0, len(r.Extensions))
		seen := make(map[string]bool, len(r.Extensions))
		for _, raw := range r.Extensions {
			ext := normalizeAssocExt(raw)
			if ext == "" || seen[ext] {
				continue
			}
			seen[ext] = true
			exts = append(exts, ext)
		}
		if len(exts) == 0 {
			continue
		}
		out = append(out, associationRule{
			Extensions:  exts,
			Command:     cmd,
			Terminal:    r.Terminal,
			Description: strings.TrimSpace(r.Description),
		})
	}
	return out
}

// loadAssociations reads <configDir>/associations.json. A missing file
// returns (nil, false, nil) rather than an error.
func loadAssociations(configDir string) ([]associationRule, bool, error) {
	if configDir == "" {
		return nil, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(configDir, associationsFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var af associationsFile
	if err := json.Unmarshal(raw, &af); err != nil {
		return nil, false, err
	}
	return normalizeAssociationRules(af.Associations), true, nil
}

// defaultStarterAssociations returns a clean OS-appropriate starter set
// written only when the user opens File -> Settings -> Edit associations
// and no associations.json exists yet.
func defaultStarterAssociations(goOS string) associationsFile {
	guiOpen := "xdg-open %f"
	switch goOS {
	case "darwin":
		guiOpen = "open %f"
	case "windows":
		guiOpen = `cmd /c start "" %f`
	}
	editorCmd := "${EDITOR:-vi} %f"
	if goOS == "windows" {
		editorCmd = "notepad %f"
	}
	return associationsFile{
		Associations: []associationRule{
			{
				Extensions:  []string{".pdf"},
				Command:     guiOpen,
				Terminal:    false,
				Description: "PDF viewer",
			},
			{
				Extensions:  []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg"},
				Command:     guiOpen,
				Terminal:    false,
				Description: "Image viewer",
			},
			{
				Extensions:  []string{".mp4", ".mkv", ".webm", ".avi", ".mov", ".mp3", ".flac", ".ogg"},
				Command:     guiOpen,
				Terminal:    false,
				Description: "Media player",
			},
			{
				Extensions:  []string{".html", ".htm"},
				Command:     guiOpen,
				Terminal:    false,
				Description: "Web browser",
			},
			{
				Extensions:  []string{".txt", ".md", ".json", ".yaml", ".yml", ".toml", ".go"},
				Command:     editorCmd,
				Terminal:    goOS != "windows",
				Description: "Text editor",
			},
		},
	}
}

// ensureAssociationsFile returns <configDir>/associations.json, writing a
// starter template (mode 0600) if the file does not yet exist.
func ensureAssociationsFile(configDir string) (string, bool, error) {
	if configDir == "" {
		return "", false, errors.New("config directory is empty")
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return "", false, err
	}
	target := filepath.Join(configDir, associationsFileName)
	if _, err := os.Stat(target); err == nil {
		return target, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	data, err := json.MarshalIndent(defaultStarterAssociations(runtime.GOOS), "", "  ")
	if err != nil {
		return "", false, err
	}
	data = append(data, '\n')
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return "", false, err
	}
	return target, true, nil
}

// matchAssociation finds the best matching rule for filename. Specific
// extension suffixes are checked case-insensitively with longest-suffix
// precedence (ties broken by rule order) so multi-part suffixes like
// ".tar.zst" win over ".zst". Dotfiles equal to the suffix (e.g. ".pdf")
// do not match. A "*" rule acts as an explicit catch-all.
func matchAssociation(rules []associationRule, filename string) (associationRule, bool) {
	lower := strings.ToLower(strings.TrimSpace(filename))
	if lower == "" {
		return associationRule{}, false
	}
	var (
		best    associationRule
		bestLen int
		found   bool
		wild    associationRule
		hasWild bool
	)
	for _, r := range rules {
		for _, ext := range r.Extensions {
			if ext == "*" {
				if !hasWild {
					wild = r
					hasWild = true
				}
				continue
			}
			if len(lower) > len(ext) && strings.HasSuffix(lower, ext) {
				if len(ext) > bestLen {
					best = r
					bestLen = len(ext)
					found = true
				}
			}
		}
	}
	if found {
		return best, true
	}
	if hasWild {
		return wild, true
	}
	return associationRule{}, false
}

// osOpenRule returns the platform's default desktop opener rule.
func osOpenRule(goOS string) associationRule {
	switch goOS {
	case "darwin":
		return associationRule{Command: "open %f", Terminal: false, Description: "macOS open"}
	case "windows":
		return associationRule{Command: `cmd /c start "" %f`, Terminal: false, Description: "Windows start"}
	default:
		return associationRule{Command: "xdg-open %f", Terminal: false, Description: "xdg-open"}
	}
}

// expandAssocCommand substitutes %f (full path), %n (basename), %d (dir),
// and %% (literal %) into tmpl using POSIX shell quoting so arbitrary
// filenames with spaces, quotes, or metacharacters are safe. Both bare
// %f and quoted "%f" / '%f' are handled without double-quoting. If tmpl
// contains neither %f nor %n, the quoted full path is appended.
func expandAssocCommand(tmpl, filePath string) string {
	base := filepath.Base(filePath)
	dir := filepath.Dir(filePath)
	var b strings.Builder
	usedFile := false

	for i := 0; i < len(tmpl); {
		// Collapse "%f" / '%f' (and %n, %d) into a single safely quoted token.
		if (tmpl[i] == '"' || tmpl[i] == '\'') && i+3 < len(tmpl) && tmpl[i+1] == '%' && tmpl[i+3] == tmpl[i] {
			switch tmpl[i+2] {
			case 'f':
				b.WriteString(shellQuote(filePath))
				usedFile = true
				i += 4
				continue
			case 'n':
				b.WriteString(shellQuote(base))
				usedFile = true
				i += 4
				continue
			case 'd':
				b.WriteString(shellQuote(dir))
				i += 4
				continue
			}
		}
		if tmpl[i] == '%' && i+1 < len(tmpl) {
			switch tmpl[i+1] {
			case '%':
				b.WriteByte('%')
				i += 2
				continue
			case 'f':
				b.WriteString(shellQuote(filePath))
				usedFile = true
				i += 2
				continue
			case 'n':
				b.WriteString(shellQuote(base))
				usedFile = true
				i += 2
				continue
			case 'd':
				b.WriteString(shellQuote(dir))
				i += 2
				continue
			}
		}
		b.WriteByte(tmpl[i])
		i++
	}
	if !usedFile {
		b.WriteByte(' ')
		b.WriteString(shellQuote(filePath))
	}
	return strings.TrimSpace(b.String())
}

// hasShellMeta reports whether tmpl uses shell features that require
// execution through $SHELL -c rather than direct exec.Command.
func hasShellMeta(tmpl string) bool {
	return strings.ContainsAny(tmpl, "$`|&;<>()*?~\n")
}

// splitSimpleAssocCommand parses a shell-free command template directly into
// argv with %f/%n/%d/%% expanded raw (no shell quotes needed since argv is
// passed straight to exec.Command).
func splitSimpleAssocCommand(tmpl, filePath string) ([]string, bool) {
	if hasShellMeta(tmpl) {
		return nil, false
	}
	base := filepath.Base(filePath)
	dir := filepath.Dir(filePath)
	var (
		args     []string
		cur      strings.Builder
		inTok    bool
		quote    byte
		usedFile bool
	)
	flush := func() {
		if inTok {
			args = append(args, cur.String())
			cur.Reset()
			inTok = false
		}
	}
	for i := 0; i < len(tmpl); i++ {
		c := tmpl[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && i+1 < len(tmpl) {
				i++
				cur.WriteByte(tmpl[i])
				continue
			}
		} else {
			if c == '\'' || c == '"' {
				quote = c
				inTok = true
				continue
			}
			if c == '\\' && i+1 < len(tmpl) {
				i++
				cur.WriteByte(tmpl[i])
				inTok = true
				continue
			}
			if unicode.IsSpace(rune(c)) {
				flush()
				continue
			}
		}
		if c == '%' && i+1 < len(tmpl) {
			switch tmpl[i+1] {
			case '%':
				cur.WriteByte('%')
				inTok = true
				i++
				continue
			case 'f':
				cur.WriteString(filePath)
				usedFile = true
				inTok = true
				i++
				continue
			case 'n':
				cur.WriteString(base)
				usedFile = true
				inTok = true
				i++
				continue
			case 'd':
				cur.WriteString(dir)
				inTok = true
				i++
				continue
			}
		}
		cur.WriteByte(c)
		inTok = true
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	if len(args) == 0 {
		return nil, false
	}
	if !usedFile {
		args = append(args, filePath)
	}
	return args, true
}

// launchDetachedCommand starts a GUI / background association detached from
// the terminal (stdio -> /dev/null, own session on Unix) and reaps it in a
// goroutine to avoid zombies.
func launchDetachedCommand(req assocLaunchRequest) error {
	var cmd *exec.Cmd
	if argv, ok := splitSimpleAssocCommand(req.command, req.filePath); ok {
		cmd = exec.Command(argv[0], argv[1:]...)
	} else {
		expanded := expandAssocCommand(req.command, req.filePath)
		if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd", "/c", expanded)
		} else {
			cmd = exec.Command(resolveUserShell(), "-c", expanded)
		}
	}
	if req.workDir != "" {
		cmd.Dir = req.workDir
	}
	if len(req.env) > 0 {
		cmd.Env = req.env
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err == nil {
		cmd.Stdin = devNull
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}
	setDetachedProcAttr(cmd)

	startErr := cmd.Start()
	if devNull != nil {
		_ = devNull.Close()
	}
	if startErr != nil {
		return startErr
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

// isLocalExecutable reports whether fullPath is a regular local executable
// binary or script (follows symlinks via os.Stat). On Unix any execute bit
// (0111) counts; on Windows standard executable extensions are checked.
func isLocalExecutable(fullPath, goOS string) bool {
	info, err := os.Stat(fullPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if goOS == "windows" {
		switch strings.ToLower(filepath.Ext(fullPath)) {
		case ".exe", ".bat", ".cmd", ".com":
			return true
		}
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

// sanitizeTempBase ensures the staged temp filename stays a single safe path
// segment while preserving its extension for external apps.
func sanitizeTempBase(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return "file"
	}
	return base
}

func (m *model) associationsFilePath() string {
	return filepath.Join(m.configDirPath(), associationsFileName)
}

func (m *model) isAssociationsFile(path string) bool {
	if path == "" || m.configDir == "" {
		return false
	}
	a, err1 := filepath.Abs(path)
	b, err2 := filepath.Abs(m.associationsFilePath())
	if err1 != nil || err2 != nil {
		return filepath.Clean(path) == filepath.Clean(m.associationsFilePath())
	}
	return a == b
}

// reloadAssociations reads <configDir>/associations.json into m.associations.
func (m *model) reloadAssociations(announce bool) {
	if m.configDir == "" {
		return
	}
	rules, ok, err := loadAssociations(m.configDir)
	if err != nil {
		m.message = "associations error: " + err.Error()
		if announce {
			m.openErrorPopup("Associations Error", "Failed to parse associations.json:\n"+err.Error())
		}
		return
	}
	if !ok {
		m.associations = nil
		if announce {
			m.message = "no associations.json found"
		}
		return
	}
	m.associations = rules
	if announce {
		m.message = fmt.Sprintf("associations reloaded (%d rules)", len(rules))
	}
}

// editAssociations ensures <configDir>/associations.json exists (creating a
// starter file on first open) and opens it in the built-in F4 editor.
func (m *model) editAssociations() (tea.Model, tea.Cmd) {
	cfgDir := m.configDirPath()
	if m.configDir == "" {
		m.configDir = cfgDir
	}
	target, created, err := ensureAssociationsFile(cfgDir)
	if err != nil {
		m.message = "associations: " + err.Error()
		m.openErrorPopup("Associations Error", "Failed to open associations.json:\n"+err.Error())
		return m, nil
	}
	if created {
		m.reloadAssociations(false)
	}
	if m.effectiveExternalEditor() != "" {
		return m.launchExternalTool(true, target, cfgDir, associationsFileName, 0, "", true, nil)
	}
	if err := m.openViewerFSFile(hostFS, "", target, true, 0); err != nil {
		m.message = "associations: " + err.Error()
		m.openErrorPopup("Associations Error", "Failed to open associations.json:\n"+err.Error())
		return m, nil
	}
	if created {
		m.message = "created starter associations.json — Ctrl+S to save & reload"
	} else {
		m.message = "editing associations.json — Ctrl+S to save & reload"
	}
	return m, nil
}

// ensureOpenTempDir lazily creates a session temp directory for read-only
// remote/archive files opened with external apps.
func (m *model) ensureOpenTempDir() (string, error) {
	if m.openTempDir != "" {
		if info, err := os.Stat(m.openTempDir); err == nil && info.IsDir() {
			return m.openTempDir, nil
		}
	}
	dir, err := os.MkdirTemp("", "lnn-open-*")
	if err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	m.openTempDir = dir
	return dir, nil
}

// cleanupOpenTempFiles removes any read-only staged temp files on quit.
func (m *model) cleanupOpenTempFiles() {
	if m.openTempDir == "" {
		return
	}
	removeReadOnlyTree(m.openTempDir)
	m.openTempDir = ""
}

// removeReadOnlyTree makes files inside dir writable before removing dir so
// 0400 read-only staged files are cleanly deleted on every platform.
func removeReadOnlyTree(dir string) {
	if dir == "" {
		return
	}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

// lookupAssociationForFile finds an explicit association rule or, if enabled,
// the OS fallback opener for filename.
func (m *model) lookupAssociationForFile(filename string) (associationRule, bool) {
	if rule, ok := matchAssociation(m.associations, filename); ok {
		return rule, true
	}
	if m.fallbackOSOpen {
		return osOpenRule(runtime.GOOS), true
	}
	return associationRule{}, false
}

// activateRegularFile handles Enter / l / double-click on a regular non-archive
// file:
//  1. Explicit extension association (local directly; remote/archive via read-only temp)
//  2. Local executable file (when runExecutables is enabled; never remote/archive)
//  3. OS opener fallback (when fallbackOSOpen is enabled)
//  4. Mouse double-click fallback to F3 viewer (when openFileInViewer is true)
func (m *model) activateRegularFile(p *panel, e entry, openFileInViewer bool) (tea.Model, tea.Cmd) {
	// 1) Explicit association rule (takes precedence over +x so files on
	// FAT/NTFS/SMB-mounted volumes with 0755 bits open with their app).
	if rule, ok := matchAssociation(m.associations, e.name); ok {
		return m.openEntryWithRule(p, e, rule)
	}

	// 2) Local executable binary / script.
	if m.runExecutables && !p.isRemote() && !p.inArchive() {
		fullPath := filepath.Join(p.path, e.name)
		if isLocalExecutable(fullPath, runtime.GOOS) {
			return m.launchLocalExecutable(p.path, fullPath, e.name)
		}
	}

	// 3) Optional OS default opener fallback (xdg-open / open).
	if m.fallbackOSOpen {
		return m.openEntryWithRule(p, e, osOpenRule(runtime.GOOS))
	}

	// 4) Mouse double-click preserves fallback to F3 viewer.
	if openFileInViewer {
		return m.openViewer(false)
	}
	m.message = "not a directory: " + e.name
	return m, nil
}

func (m *model) launchLocalExecutable(workDir, fullPath, name string) (tea.Model, tea.Cmd) {
	req := shellExecRequest{
		kind:     shellExecBinary,
		command:  name,
		execPath: fullPath,
		workDir:  workDir,
		env:      m.buildShellEnv(workDir),
	}
	return m, m.execShell(req)
}

func (m *model) openEntryWithRule(p *panel, e entry, rule associationRule) (tea.Model, tea.Cmd) {
	// Local non-archive file: open directly in place.
	if !p.isRemote() && !p.inArchive() {
		fullPath := filepath.Join(p.path, e.name)
		return m.launchAssociatedFile(rule, fullPath, p.path, e.name, "", false)
	}

	// Archive member: stage read-only into local temp dir.
	if p.inArchive() {
		return m.openArchiveMemberWithRule(p.archive, joinInner(p.archDir, e.name), e.name, rule)
	}

	// Remote panel file (SFTP, SMB, FTP, S3, Cloud): async download to read-only temp file.
	return m.startRemoteOpenFile(p, e, rule)
}

func (m *model) launchAssociatedFile(rule associationRule, filePath, workDir, displayName, cleanupDir string, readOnly bool) (tea.Model, tea.Cmd) {
	if workDir == "" {
		workDir = m.panels[m.active].localWorkDir()
	}
	env := m.buildShellEnv(workDir)
	if rule.Terminal {
		expanded := expandAssocCommand(rule.Command, filePath)
		req := shellExecRequest{
			kind:       shellExecCommand,
			command:    expanded,
			workDir:    workDir,
			env:        env,
			cleanupDir: cleanupDir,
		}
		return m, m.execShell(req)
	}

	req := assocLaunchRequest{
		command:  rule.Command,
		filePath: filePath,
		workDir:  workDir,
		env:      env,
		label:    displayName,
		readOnly: readOnly,
	}
	launcher := launchDetachedCommand
	if m.assocLaunch != nil {
		launcher = m.assocLaunch
	}
	if err := launcher(req); err != nil {
		if cleanupDir != "" {
			removeReadOnlyTree(cleanupDir)
		}
		m.message = "open failed: " + err.Error()
		m.openErrorPopup("Open Error", fmt.Sprintf("Failed to open %q:\n%s", displayName, err.Error()))
		return m, nil
	}
	if readOnly {
		m.message = fmt.Sprintf("opened %s (read-only temp)", displayName)
	} else {
		m.message = fmt.Sprintf("opened %s", displayName)
	}
	return m, nil
}

// stageTempSubdir allocates a fresh subdirectory inside the session's
// openTempDir and returns (subDir, targetFilePath, error).
func (m *model) stageTempSubdir(name string) (string, string, error) {
	root, err := m.ensureOpenTempDir()
	if err != nil {
		return "", "", err
	}
	m.openTempSeq++
	subDir := filepath.Join(root, fmt.Sprintf("%d", m.openTempSeq))
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		return "", "", err
	}
	return subDir, filepath.Join(subDir, sanitizeTempBase(name)), nil
}

// openArchiveMemberWithRule extracts a single archive member to a read-only
// (0400) local temp file and opens it with rule.
func (m *model) openArchiveMemberWithRule(afs *archiveFS, innerPath, name string, rule associationRule) (tea.Model, tea.Cmd) {
	subDir, tmpPath, err := m.stageTempSubdir(name)
	if err != nil {
		m.message = "open temp: " + err.Error()
		m.openErrorPopup("Open Error", err.Error())
		return m, nil
	}
	if _, err := extractArchiveToFS(context.Background(), afs, innerPath, hostFS, tmpPath, copyOpts{mode: owOverwrite}); err != nil {
		removeReadOnlyTree(subDir)
		if isArchivePasswordError(err) {
			m.message = "archive member is encrypted (use F3 or F5 to unlock first)"
			m.openErrorPopup("Encrypted Archive", fmt.Sprintf("%q is encrypted.\nView with F3 or extract with F5 first.", name))
			return m, nil
		}
		m.message = "extract temp: " + err.Error()
		m.openErrorPopup("Open Error", err.Error())
		return m, nil
	}
	_ = os.Chmod(tmpPath, 0o400)
	return m.launchAssociatedFile(rule, tmpPath, subDir, name, subDir, true)
}

// startRemoteOpenFile asynchronously downloads a remote file to a read-only
// (0400) local temp file with DN progress & Esc cancel, then launches rule.
func (m *model) startRemoteOpenFile(p *panel, e entry, rule associationRule) (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	fsys := p.fs()
	remotePath := fsys.Join(p.path, e.name)
	displaySrc := remotePath
	if pref := p.remotePrefix(); pref != "" {
		displaySrc = pref + ":" + remotePath
	}
	subDir, tmpPath, err := m.stageTempSubdir(e.name)
	if err != nil {
		m.message = "open temp: " + err.Error()
		m.openErrorPopup("Open Error", err.Error())
		return m, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = "downloading"
	m.opSubj = e.name
	m.resetOpProgress()
	m.opCurSrc = displaySrc
	m.opCurDst = tmpPath
	if e.size > 0 {
		m.opTotalN = e.size
		m.opFileTotal = e.size
	}
	m.opFilesTotal = 1
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel

	go func() {
		err := downloadRemoteToReadOnlyTemp(ctx, fsys, remotePath, displaySrc, tmpPath, e.size, func(pr opProgress) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			select {
			case ch <- opProgressMsg{progress: pr}:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			default:
				return ctx.Err()
			}
		})
		if err != nil {
			removeReadOnlyTree(subDir)
		}
		ch <- remoteOpenReadyMsg{
			rule:       rule,
			tmpPath:    tmpPath,
			cleanupDir: subDir,
			name:       e.name,
			err:        err,
		}
		close(ch)
	}()

	return m, m.waitOp()
}

func downloadRemoteToReadOnlyTemp(ctx context.Context, fsys fileSystem, remotePath, displaySrc, tmpPath string, totalSize int64, prog progressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := fsys.Open(remotePath)
	if err != nil {
		return err
	}
	// Close src immediately if ctx is cancelled so stalled network reads unblock.
	stopClose := context.AfterFunc(ctx, func() {
		_ = src.Close()
	})
	defer func() {
		stopClose()
		_ = src.Close()
	}()

	dst, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var done int64
	cw := &progressWriter{
		w: dst,
		onWrite: func(n int64) error {
			done += n
			if prog == nil {
				return ctx.Err()
			}
			return prog(opProgress{
				label:      "downloading",
				curSrc:     displaySrc,
				curDst:     tmpPath,
				fileDone:   done,
				fileTotal:  totalSize,
				done:       done,
				total:      totalSize,
				filesDone:  0,
				filesTotal: 1,
			})
		},
	}
	if _, err := io.Copy(cw, src); err != nil {
		_ = dst.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return os.Chmod(tmpPath, 0o400)
}

func (m *model) finishRemoteOpen(msg remoteOpenReadyMsg) (tea.Model, tea.Cmd) {
	m.busy = false
	if m.opCancel != nil {
		m.opCancel()
		m.opCancel = nil
	}
	m.opCh = nil
	m.resetOpProgress()

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.message = "open canceled"
			return m, nil
		}
		m.message = "open failed: " + msg.err.Error()
		m.openErrorPopup("Open Error", fmt.Sprintf("Failed to download %q:\n%s", msg.name, msg.err.Error()))
		return m, nil
	}
	return m.launchAssociatedFile(msg.rule, msg.tmpPath, msg.cleanupDir, msg.name, msg.cleanupDir, true)
}

type progressWriter struct {
	w       io.Writer
	onWrite func(int64) error
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	if n > 0 && pw.onWrite != nil {
		if perr := pw.onWrite(int64(n)); perr != nil {
			return n, perr
		}
	}
	return n, err
}
