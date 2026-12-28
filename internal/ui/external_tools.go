package ui

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

// remoteEditState tracks a remote file staged locally for editing in an
// external editor so changes are uploaded back after the editor exits.
type remoteEditState struct {
	fs         fileSystem
	remotePath string
	displayDst string
	name       string
	fileMode   os.FileMode
	tmpPath    string
	cleanupDir string
	origHash   [32]byte
}

// remoteToolReadyMsg is delivered when an async remote file download finishes
// for an external viewer (rw=false) or external editor (rw=true).
type remoteToolReadyMsg struct {
	rw         bool
	fs         fileSystem
	remotePath string
	displaySrc string
	name       string
	fileMode   os.FileMode
	jumpLine   int
	tmpPath    string
	cleanupDir string
	origHash   [32]byte
	err        error
}

// remoteEditUploadDoneMsg is delivered when uploading a modified temp file
// back to a remote filesystem completes.
type remoteEditUploadDoneMsg struct {
	name       string
	cleanupDir string
	err        error
}

func (m *model) effectiveExternalViewer() string {
	if !m.useExternalViewer {
		return ""
	}
	return strings.TrimSpace(m.externalViewer)
}

func (m *model) effectiveExternalEditor() string {
	if !m.useExternalEditor {
		return ""
	}
	return strings.TrimSpace(m.externalEditor)
}

func (m *model) effectiveExternalTool(rw bool) string {
	if rw {
		return m.effectiveExternalEditor()
	}
	return m.effectiveExternalViewer()
}

func externalToolKind(rw bool) string {
	if rw {
		return "editor"
	}
	return "viewer"
}

// expandLeadingTilde expands a leading "~" or "~/" path using the current
// user's home directory.
func expandLeadingTilde(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// buildExternalToolExec resolves a user-configured viewer or editor command
// template against filePath (and optional 1-based jumpLine).
//
// Resolution order:
//  1. Literal existing file path (allows unquoted paths containing spaces).
//  2. Direct argv tokenization for shell-free commands with %f/%n/%d/%l/%%.
//  3. Shell command string fallback when shell features ($VAR, pipes, etc.) are used.
func buildExternalToolExec(tmpl, filePath string, jumpLine int) (argv []string, shellCmd string, ok bool) {
	trimmed := strings.TrimSpace(tmpl)
	if trimmed == "" {
		return nil, "", false
	}

	// 1) Literal path to an executable file (even if it contains spaces).
	expandedLiteral := expandLeadingTilde(trimmed)
	if info, err := os.Stat(expandedLiteral); err == nil && !info.IsDir() {
		return []string{expandedLiteral, filePath}, "", true
	}

	// 2) Direct argv parsing when no shell metacharacters are present.
	if args, direct := splitExternalToolCommand(trimmed, filePath, jumpLine); direct {
		return args, "", true
	}

	// 3) Shell command expansion fallback ($EDITOR, pipelines, etc.).
	return nil, expandExternalToolShellCommand(trimmed, filePath, jumpLine), true
}

func splitExternalToolCommand(tmpl, filePath string, jumpLine int) ([]string, bool) {
	// Expand leading ~/ before checking shell meta so "~/bin/nvim" runs directly.
	check := tmpl
	if strings.HasPrefix(check, "~/") {
		check = check[2:]
	}
	if hasShellMeta(check) {
		return nil, false
	}
	lineStr := strconv.Itoa(max(1, jumpLine))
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
			case 'l':
				cur.WriteString(lineStr)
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
	args[0] = expandLeadingTilde(args[0])
	if !usedFile {
		args = append(args, filePath)
	}
	return args, true
}

func expandExternalToolShellCommand(tmpl, filePath string, jumpLine int) string {
	lineStr := strconv.Itoa(max(1, jumpLine))
	base := filepath.Base(filePath)
	dir := filepath.Dir(filePath)
	var b strings.Builder
	usedFile := false

	for i := 0; i < len(tmpl); {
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
			case 'l':
				b.WriteString(lineStr)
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
			case 'l':
				b.WriteString(lineStr)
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

// launchExternalTool runs the configured external viewer or editor on a local
// file path via foreground tea.Exec.
func (m *model) launchExternalTool(rw bool, filePath, workDir, displayName string, jumpLine int, cleanupDir string, reloadAssoc bool, remoteEdit *remoteEditState) (tea.Model, tea.Cmd) {
	tmpl := m.effectiveExternalTool(rw)
	argv, shellCmd, ok := buildExternalToolExec(tmpl, filePath, jumpLine)
	if !ok {
		if cleanupDir != "" {
			removeReadOnlyTree(cleanupDir)
		}
		if remoteEdit != nil && remoteEdit.cleanupDir != "" {
			removeReadOnlyTree(remoteEdit.cleanupDir)
		}
		m.message = "external " + externalToolKind(rw) + " command is empty"
		return m, nil
	}
	if workDir == "" {
		workDir = m.panels[m.active].localWorkDir()
	}
	req := shellExecRequest{
		kind:        shellExecExternalTool,
		command:     shellCmd,
		argv:        argv,
		workDir:     workDir,
		env:         m.buildShellEnv(workDir),
		cleanupDir:  cleanupDir,
		toolKind:    externalToolKind(rw),
		toolName:    displayName,
		reloadAssoc: reloadAssoc,
		remoteEdit:  remoteEdit,
	}
	return m, m.execShell(req)
}

// openExternalToolForFS opens filePath on fsys in the configured external
// viewer (rw=false) or external editor (rw=true). Local files launch in place;
// remote files download asynchronously to a temp file (read-only for view,
// writable with post-edit sync-back for edit).
func (m *model) openExternalToolForFS(fsys fileSystem, remotePrefix, filePath, workDir string, fileSize int64, fileMode os.FileMode, rw bool, jumpLine int) (tea.Model, tea.Cmd) {
	if fsys == nil || fsys.ID() == hostFS.ID() {
		dir := workDir
		if dir == "" {
			dir = filepath.Dir(filePath)
		}
		return m.launchExternalTool(rw, filePath, dir, filepath.Base(filePath), jumpLine, "", m.isAssociationsFile(filePath) && rw, nil)
	}
	return m.startRemoteToolDownload(fsys, remotePrefix, filePath, fileSize, fileMode, rw, jumpLine)
}

// openExternalToolForArchive extracts an archive member to a read-only (0400)
// temp file and launches the configured external viewer on it.
func (m *model) openExternalToolForArchive(afs *archiveFS, innerPath string, size int64, mode os.FileMode, jumpLine int, savedPop *popup, findQuery string, findCase bool) (tea.Model, tea.Cmd) {
	name := pathBase(innerPath)
	subDir, tmpPath, err := m.stageTempSubdir(name)
	if err != nil {
		m.message = "view temp: " + err.Error()
		m.openErrorPopup("External Viewer Error", err.Error())
		return m, nil
	}
	if _, err := extractArchiveToFS(context.Background(), afs, innerPath, hostFS, tmpPath, copyOpts{mode: owOverwrite}); err != nil {
		removeReadOnlyTree(subDir)
		if isArchivePasswordError(err) {
			m.promptArchiveViewPassword(afs, innerPath, size, mode, jumpLine, savedPop, findQuery, findCase, errors.Is(err, errArchiveWrongPassword))
			return m, nil
		}
		m.message = "view: " + err.Error()
		m.openErrorPopup("External Viewer Error", err.Error())
		return m, nil
	}
	_ = os.Chmod(tmpPath, 0o400)
	return m.launchExternalTool(false, tmpPath, subDir, name, jumpLine, subDir, false, nil)
}

func pathBase(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx >= 0 && idx+1 < len(p) {
		return p[idx+1:]
	}
	return p
}

// startRemoteToolDownload asynchronously downloads a remote file to a local
// temp directory before launching the external viewer or editor.
func (m *model) startRemoteToolDownload(fsys fileSystem, remotePrefix, remotePath string, fileSize int64, fileMode os.FileMode, rw bool, jumpLine int) (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	name := fsys.Base(remotePath)
	displaySrc := remotePath
	if remotePrefix != "" {
		displaySrc = remotePrefix + ":" + remotePath
	}
	subDir, tmpPath, err := m.stageTempSubdir(name)
	if err != nil {
		m.message = "temp dir: " + err.Error()
		m.openErrorPopup("Temp File Error", err.Error())
		return m, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = "downloading"
	m.opSubj = name
	m.resetOpProgress()
	m.opCurSrc = displaySrc
	m.opCurDst = tmpPath
	if fileSize > 0 {
		m.opTotalN = fileSize
		m.opFileTotal = fileSize
	}
	m.opFilesTotal = 1
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel

	go func() {
		perm := os.FileMode(0o400)
		if rw {
			perm = 0o600
		}
		mode := fileMode.Perm()
		if mode == 0 {
			if info, serr := fsys.Stat(remotePath); serr == nil {
				mode = info.Mode().Perm()
				if fileSize <= 0 {
					fileSize = info.Size()
				}
			}
		}
		if mode == 0 {
			mode = 0o644
		}
		hash, dlErr := downloadRemoteToTempWithHash(ctx, fsys, remotePath, displaySrc, tmpPath, fileSize, perm, func(pr opProgress) error {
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
		if dlErr != nil {
			removeReadOnlyTree(subDir)
		}
		ch <- remoteToolReadyMsg{
			rw:         rw,
			fs:         fsys,
			remotePath: remotePath,
			displaySrc: displaySrc,
			name:       name,
			fileMode:   mode,
			jumpLine:   jumpLine,
			tmpPath:    tmpPath,
			cleanupDir: subDir,
			origHash:   hash,
			err:        dlErr,
		}
		close(ch)
	}()

	return m, m.waitOp()
}

func downloadRemoteToTempWithHash(ctx context.Context, fsys fileSystem, remotePath, displaySrc, tmpPath string, totalSize int64, finalPerm os.FileMode, prog progressFunc) ([32]byte, error) {
	var zero [32]byte
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	src, err := fsys.Open(remotePath)
	if err != nil {
		return zero, err
	}
	stopClose := context.AfterFunc(ctx, func() {
		_ = src.Close()
	})
	defer func() {
		stopClose()
		_ = src.Close()
	}()

	dst, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return zero, err
	}
	hasher := sha256.New()
	var done int64
	cw := &progressWriter{
		w: io.MultiWriter(dst, hasher),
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
			return zero, ctx.Err()
		}
		return zero, err
	}
	if err := dst.Close(); err != nil {
		return zero, err
	}
	if err := os.Chmod(tmpPath, finalPerm); err != nil {
		return zero, err
	}
	var sum [32]byte
	copy(sum[:], hasher.Sum(nil))
	return sum, nil
}

func hashLocalFile(path string) ([32]byte, int64, error) {
	var sum [32]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return sum, 0, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, n, nil
}

func (m *model) finishRemoteToolDownload(msg remoteToolReadyMsg) (tea.Model, tea.Cmd) {
	m.busy = false
	if m.opCancel != nil {
		m.opCancel()
		m.opCancel = nil
	}
	m.opCh = nil
	m.resetOpProgress()

	label := externalToolKind(msg.rw)
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.message = label + " canceled"
			return m, nil
		}
		title := "External Viewer Error"
		if msg.rw {
			title = "External Editor Error"
		}
		m.message = label + " failed: " + msg.err.Error()
		m.openErrorPopup(title, fmt.Sprintf("Failed to download %q:\n%s", msg.name, msg.err.Error()))
		return m, nil
	}

	if msg.rw {
		re := &remoteEditState{
			fs:         msg.fs,
			remotePath: msg.remotePath,
			displayDst: msg.displaySrc,
			name:       msg.name,
			fileMode:   msg.fileMode,
			tmpPath:    msg.tmpPath,
			cleanupDir: msg.cleanupDir,
			origHash:   msg.origHash,
		}
		return m.launchExternalTool(true, msg.tmpPath, msg.cleanupDir, msg.name, msg.jumpLine, "", false, re)
	}
	return m.launchExternalTool(false, msg.tmpPath, msg.cleanupDir, msg.name, msg.jumpLine, msg.cleanupDir, false, nil)
}

// startRemoteEditUpload asynchronously uploads a modified local temp file
// back to its remote filesystem with DN progress and Esc cancellation.
func (m *model) startRemoteEditUpload(re *remoteEditState, fileSize int64) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = "uploading"
	m.opSubj = re.name
	m.resetOpProgress()
	m.opCurSrc = re.tmpPath
	m.opCurDst = re.displayDst
	if fileSize > 0 {
		m.opTotalN = fileSize
		m.opFileTotal = fileSize
	}
	m.opFilesTotal = 1
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel

	go func() {
		err := uploadTempToRemote(ctx, re, fileSize, func(pr opProgress) error {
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
		ch <- remoteEditUploadDoneMsg{
			name:       re.name,
			cleanupDir: re.cleanupDir,
			err:        err,
		}
		close(ch)
	}()

	return m.waitOp()
}

func uploadTempToRemote(ctx context.Context, re *remoteEditState, totalSize int64, prog progressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := os.Open(re.tmpPath)
	if err != nil {
		return err
	}
	defer src.Close()

	mode := re.fileMode
	if mode == 0 {
		mode = 0o644
	}
	dst, err := re.fs.OpenFile(re.remotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() {
		_ = dst.Close()
	})
	defer stopClose()

	var done int64
	cw := &progressWriter{
		w: dst,
		onWrite: func(n int64) error {
			done += n
			if prog == nil {
				return ctx.Err()
			}
			return prog(opProgress{
				label:      "uploading",
				curSrc:     re.tmpPath,
				curDst:     re.displayDst,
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

func (m *model) finishRemoteEditUpload(msg remoteEditUploadDoneMsg) (tea.Model, tea.Cmd) {
	m.busy = false
	if m.opCancel != nil {
		m.opCancel()
		m.opCancel = nil
	}
	m.opCh = nil
	m.resetOpProgress()

	if msg.cleanupDir != "" {
		removeReadOnlyTree(msg.cleanupDir)
	}
	for _, p := range m.panels {
		p.reload()
		p.ensureVisible(m.listHeight())
	}

	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.message = "upload canceled"
			return m, nil
		}
		m.message = "upload failed: " + msg.err.Error()
		m.openErrorPopup("Upload Error", fmt.Sprintf("Failed to save %q to remote:\n%s", msg.name, msg.err.Error()))
		return m, nil
	}
	m.message = "saved " + msg.name
	return m, nil
}
