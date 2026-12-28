package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// maxViewBytes caps how much of a file the viewer loads into memory.
// Larger files are read up to this limit via io.LimitReader (never
// loading multi-GB files into RAM) and the editor refuses to modify
// or save truncated files.
const maxViewBytes = 1 << 20 // 1 MiB

// viewer is the modal full-screen file state behind F3 (view) and F4
// (edit). A nil *viewer on the model means the viewer is closed.
type viewer struct {
	fs             fileSystem         // hostFS or *remoteFS (nil for read-only archive members)
	path           string             // filesystem path on fs
	displayPath    string             // path shown in the top info bar
	fileMode       os.FileMode        // original permission bits, preserved on save
	fileSize       int64              // original file size
	lines          []string           // file content split into lines
	cursor         int                // line index of the cursor
	offset         int                // first visible line
	colOffset      int                // horizontal scroll offset (in runes)
	rw             bool               // false = read-only view (F3), true = editor (F4)
	trunc          bool               // content was truncated at maxViewBytes
	dirty          bool               // editor has unsaved changes
	confirm        bool               // showing the "Save changes?" DN dialog
	confirmSel     int                // 0=Yes, 1=No (discard), 2=Cancel
	helpOpen       bool               // showing F1 viewer/editor key reference dialog
	search         viewerSearchDialog // modal F7 / '/' Search dialog state
	searchQuery    string             // active search query (empty = no active search)
	searchCase     bool               // active search case sensitivity
	searchBackward bool               // active search default direction
	matches        []viewerMatch      // all non-overlapping matches in lines
	matchIdx       int                // active match index in matches (-1 = none)
}

func (v *viewer) baseName() string {
	if v.fs != nil {
		return v.fs.Base(v.path)
	}
	return filepath.Base(v.path)
}

func (v *viewer) saveConfirmPopup() *popup {
	return &popup{
		kind:    popButtons,
		title:   "Save Changes",
		body:    []string{fmt.Sprintf("Save changes to %q?", v.baseName())},
		buttons: []string{"Yes", "No", "Cancel"},
		sel:     v.confirmSel,
	}
}

func (v *viewer) titlePath() string {
	if v.displayPath != "" {
		return v.displayPath
	}
	return v.path
}

// viewerContentHeight returns how many file lines fit in the viewer:
// screen height minus top info bar (1) and bottom F-key bar (1).
func (m *model) viewerContentHeight() int {
	h := m.screenHeight() - 2
	if h < 1 {
		h = 1
	}
	return h
}

// openViewer loads up to maxViewBytes of the file under the cursor
// into the viewer. rw selects read-only view (F3) vs editor (F4).
func (m *model) openViewer(rw bool) (tea.Model, tea.Cmd) {
	e, ok := m.currentTarget()
	if !ok {
		m.message = "nothing to view"
		return m, nil
	}
	if e.isDir {
		m.message = "is a directory: " + e.name
		return m, nil
	}
	p := m.panels[m.active]
	if p.isVirtualBrowser() {
		if p.netBrowse {
			m.message = "press Enter to connect via SMB"
		} else {
			m.message = "select a share first"
		}
		return m, nil
	}
	if p.inArchive() {
		if rw {
			m.message = "archive is read-only (F3 to view, F5 to extract)"
			return m, nil
		}
		innerPath := joinInner(p.archDir, e.name)
		if m.effectiveExternalViewer() != "" {
			return m.openExternalToolForArchive(p.archive, innerPath, e.size, e.mode, 0, nil, "", false)
		}
		if err := m.openViewerArchiveEntry(p.archive, innerPath, e.size, e.mode, 0); err != nil {
			if isArchivePasswordError(err) {
				m.promptArchiveViewPassword(p.archive, innerPath, e.size, e.mode, 0, nil, "", false, errors.Is(err, errArchiveWrongPassword))
				return m, nil
			}
			m.message = "view: " + err.Error()
			return m, nil
		}
		return m, nil
	}

	fsys := p.fs()
	filePath := fsys.Join(p.path, e.name)
	if m.effectiveExternalTool(rw) != "" {
		return m.openExternalToolForFS(fsys, p.remotePrefix(), filePath, p.localWorkDir(), e.size, e.mode, rw, 0)
	}
	if err := m.openViewerFSFile(fsys, p.remotePrefix(), filePath, rw, 0); err != nil {
		m.message = "view: " + err.Error()
		if p.isSMB() {
			m.openErrorPopup("SMB Error", "view: "+err.Error())
		} else if p.isFTP() {
			m.openErrorPopup("FTP Error", "view: "+err.Error())
		}
		return m, nil
	}
	return m, nil
}

// openViewerArchiveEntry loads an archive member read-only into the
// viewer, optionally scrolling directly to 1-based jumpLine.
func (m *model) openViewerArchiveEntry(afs *archiveFS, innerPath string, size int64, mode os.FileMode, jumpLine int) error {
	data, trunc, err := afs.readEntry(innerPath, maxViewBytes)
	if err != nil {
		return err
	}
	v := &viewer{
		path:     afs.displayPath(innerPath),
		fileMode: mode.Perm(),
		fileSize: size,
		rw:       false,
		trunc:    trunc,
		matchIdx: -1,
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	v.lines = strings.Split(text, "\n")
	if v.trunc {
		v.lines = append(v.lines, "... truncated at 1 MiB ...")
	}
	m.viewer = v
	m.cursorCol = 0
	m.message = ""
	if jumpLine > 1 {
		m.moveViewer(jumpLine - 1)
	}
	return nil
}

// promptArchiveViewPassword asks for a password before opening an
// encrypted archive member in the F3 viewer, preserving any underlying
// Find Results popup so it remains intact underneath.
func (m *model) promptArchiveViewPassword(
	afs *archiveFS,
	innerPath string,
	size int64,
	mode os.FileMode,
	jumpLine int,
	savedPop *popup,
	findQuery string,
	findCase bool,
	wrongPass bool,
) {
	prompt := fmt.Sprintf("Password for %s:", afs.baseName())
	if wrongPass {
		prompt = fmt.Sprintf("Incorrect password for %s:", afs.baseName())
	}
	m.openArchivePasswordPopup("Archive Password", prompt, "archiveviewpass")
	m.pending = pendingOp{
		kind:          "archiveviewpass",
		archive:       afs,
		archInner:     innerPath,
		archSize:      size,
		archMode:      mode,
		archJumpLine:  jumpLine,
		archFindQuery: findQuery,
		archFindCase:  findCase,
		savedPop:      savedPop,
		name:          afs.baseName(),
	}
}

func (m *model) commitArchiveViewPassword(pw string, pend pendingOp) (tea.Model, tea.Cmd) {
	restoreSaved := func() {
		if pend.savedPop != nil {
			m.pop = pend.savedPop
			if pend.savedPop.find != nil {
				m.pending = pendingOp{kind: "find"}
			}
		}
	}
	if pend.archive == nil {
		restoreSaved()
		return m, nil
	}
	pend.archive.setPassword(pw)
	if m.effectiveExternalViewer() != "" {
		resM, cmd := m.openExternalToolForArchive(
			pend.archive,
			pend.archInner,
			pend.archSize,
			pend.archMode,
			pend.archJumpLine,
			pend.savedPop,
			pend.archFindQuery,
			pend.archFindCase,
		)
		if m.pop == nil {
			restoreSaved()
		}
		return resM, cmd
	}
	err := m.openViewerArchiveEntry(pend.archive, pend.archInner, pend.archSize, pend.archMode, pend.archJumpLine)
	if err != nil {
		if isArchivePasswordError(err) {
			m.promptArchiveViewPassword(
				pend.archive,
				pend.archInner,
				pend.archSize,
				pend.archMode,
				pend.archJumpLine,
				pend.savedPop,
				pend.archFindQuery,
				pend.archFindCase,
				true,
			)
			return m, nil
		}
		restoreSaved()
		m.message = "view: " + err.Error()
		return m, nil
	}
	restoreSaved()
	if pend.archJumpLine > 0 && pend.archFindQuery != "" {
		m.viewerSeedFindMatch(pend.archFindQuery, pend.archFindCase, pend.archJumpLine)
	}
	if pend.savedPop != nil && pend.savedPop.find != nil {
		pend.savedPop.find.statusMsg = ""
	}
	return m, nil
}

// openViewerFSFile loads up to maxViewBytes of filePath from fsys into
// the viewer/editor, optionally positioning the cursor at 1-based jumpLine.
func (m *model) openViewerFSFile(fsys fileSystem, remotePrefix, filePath string, rw bool, jumpLine int) error {
	if fsys == nil {
		fsys = hostFS
	}
	f, err := fsys.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	mode := os.FileMode(0o644)
	var fsize int64
	if info, err := fsys.Stat(filePath); err == nil {
		mode = info.Mode().Perm()
		fsize = info.Size()
	}

	// Read at most maxViewBytes+1 so huge files never exhaust memory.
	data, err := io.ReadAll(io.LimitReader(f, maxViewBytes+1))
	if err != nil {
		return err
	}

	disp := filePath
	if remotePrefix != "" {
		disp = remotePrefix + ":" + filePath
	}
	v := &viewer{
		fs:          fsys,
		path:        filePath,
		displayPath: disp,
		fileMode:    mode,
		fileSize:    fsize,
		rw:          rw,
		matchIdx:    -1,
	}
	if int64(len(data)) > maxViewBytes {
		data = data[:maxViewBytes]
		v.trunc = true
	}
	// Normalise CRLF so files edited on other systems round-trip cleanly.
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	v.lines = strings.Split(text, "\n")
	if v.trunc {
		v.lines = append(v.lines, "... truncated at 1 MiB ...")
	}
	m.viewer = v
	m.cursorCol = 0
	m.message = ""
	if jumpLine > 1 {
		m.moveViewer(jumpLine - 1)
	}
	return nil
}

// closeViewer drops the viewer state entirely.
func (m *model) closeViewer() {
	m.viewer = nil
	m.cursorCol = 0
}

// viewerEsc closes the viewer, or raises the 3-way Save Changes dialog
// when the editor holds unsaved changes.
func (m *model) viewerEsc() (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil {
		return m, nil
	}
	if v.rw && v.dirty {
		v.confirm = true
		v.confirmSel = 0 // default to Yes
		return m, nil
	}
	m.closeViewer()
	m.message = ""
	return m, nil
}

// saveViewer writes the editor buffer back to disk or remote SFTP
// preserving original permissions and refreshes both panels.
func (m *model) saveViewer() (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil || !v.rw {
		return m, nil
	}
	if v.trunc {
		m.message = "refusing to save truncated file"
		return m, nil
	}
	mode := v.fileMode
	if mode == 0 {
		mode = 0o644
	}
	content := strings.Join(v.lines, "\n")
	if v.fs == nil || v.fs.ID() == hostFS.ID() {
		if err := os.WriteFile(v.path, []byte(content), mode); err != nil {
			m.message = "save: " + err.Error()
			return m, nil
		}
	} else {
		f, err := v.fs.OpenFile(v.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			m.message = "save: " + err.Error()
			return m, nil
		}
		if _, err := io.WriteString(f, content); err != nil {
			_ = f.Close()
			m.message = "save: " + err.Error()
			return m, nil
		}
		if err := f.Close(); err != nil {
			m.message = "save: " + err.Error()
			return m, nil
		}
	}
	v.dirty = false
	v.fileSize = int64(len(content))
	m.message = "saved " + v.baseName()
	if (v.fs == nil || v.fs.ID() == hostFS.ID()) && m.isAssociationsFile(v.path) {
		m.reloadAssociations(true)
	}
	for _, p := range m.panels {
		p.reload()
		p.ensureVisible(m.listHeight())
	}
	return m, nil
}

// moveViewer moves the line cursor by delta lines and keeps it visible.
func (m *model) moveViewer(delta int) {
	v := m.viewer
	if v == nil {
		return
	}
	v.cursor += delta
	if v.cursor < 0 {
		v.cursor = 0
	}
	if v.cursor >= len(v.lines) {
		v.cursor = len(v.lines) - 1
	}
	n := utf8.RuneCountInString(v.lines[v.cursor])
	if m.cursorCol > n {
		m.cursorCol = n
	}
	if v.rw {
		m.ensureViewerColVisible()
	} else if delta != 0 {
		v.colOffset = 0
	}

	h := m.viewerContentHeight()
	if v.cursor < v.offset {
		v.offset = v.cursor
	}
	if h > 0 && v.cursor >= v.offset+h {
		v.offset = v.cursor - h + 1
	}
}

// moveViewerCol moves the cursor column within the current line.
func (m *model) moveViewerCol(delta int) {
	v := m.viewer
	if v == nil || !v.rw {
		return
	}
	n := utf8.RuneCountInString(v.lines[v.cursor])
	c := m.cursorCol + delta
	if c < 0 {
		c = 0
	}
	if c > n {
		c = n
	}
	m.cursorCol = c
	m.ensureViewerColVisible()
}

func (m *model) ensureViewerColVisible() {
	v := m.viewer
	if v == nil {
		return
	}
	w := m.screenWidth()
	if m.cursorCol < v.colOffset {
		v.colOffset = m.cursorCol
	}
	if w > 1 && m.cursorCol >= v.colOffset+w-1 {
		v.colOffset = m.cursorCol - (w - 2)
	}
	if v.colOffset < 0 {
		v.colOffset = 0
	}
}

// viewerConfirmKey handles the 3-way Save Changes popup:
// Yes (save & close), No (discard & close), Cancel (return to editor).
func (m *model) viewerConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.viewer
	s := msg.String()
	switch s {
	case "esc":
		v.confirm = false
		return m, nil
	case "left", "h":
		if v.confirmSel > 0 {
			v.confirmSel--
		}
		return m, nil
	case "right", "l":
		if v.confirmSel < 2 {
			v.confirmSel++
		}
		return m, nil
	case "tab":
		v.confirmSel = (v.confirmSel + 1) % 3
		return m, nil
	case "shift+tab":
		v.confirmSel = (v.confirmSel + 2) % 3
		return m, nil
	case "enter":
		return m.commitViewerConfirm(v.confirmSel)
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		switch unicode.ToLower(msg.Runes[0]) {
		case 'y':
			return m.commitViewerConfirm(0)
		case 'n':
			return m.commitViewerConfirm(1)
		case 'c':
			return m.commitViewerConfirm(2)
		}
	}
	return m, nil
}

func (m *model) commitViewerConfirm(sel int) (tea.Model, tea.Cmd) {
	v := m.viewer
	switch sel {
	case 0: // Yes: save & close
		m.saveViewer()
		if !v.dirty {
			m.closeViewer()
			m.message = ""
		} else {
			v.confirm = false // save failed; stay open and show m.message
		}
	case 1: // No: discard changes & close
		m.closeViewer()
		m.message = ""
	default: // Cancel: stay in editor
		v.confirm = false
	}
	return m, nil
}

// viewerKey handles every key while the viewer/editor is open.
func (m *model) viewerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil {
		return m, nil
	}
	if v.confirm {
		return m.viewerConfirmKey(msg)
	}
	if v.search.open {
		return m.viewerSearchKey(msg)
	}
	if v.helpOpen {
		switch msg.String() {
		case "esc", "enter", " ", "f1", "q":
			v.helpOpen = false
		}
		return m, nil
	}

	s := msg.String()

	// Mode-independent navigation & command keys.
	switch s {
	case "esc", "f3", "f10":
		return m.viewerEsc()
	case "f1":
		v.helpOpen = true
		return m, nil
	case "f2", "ctrl+s":
		if v.rw {
			return m.saveViewer()
		}
		return m, nil
	case "f7", "ctrl+f":
		m.openViewerSearch(false, false)
		return m, nil
	case "f8", "ctrl+n", "alt+n":
		m.viewerStepMatch(true)
		return m, nil
	case "f6", "ctrl+p", "alt+p":
		m.viewerStepMatch(false)
		return m, nil
	case "f19": // Shift+F7 in xterm/vt terminfo ("search again")
		m.viewerRepeatMatch(false)
		return m, nil
	case "up":
		m.message = ""
		m.moveViewer(-1)
		return m, nil
	case "down":
		m.message = ""
		m.moveViewer(1)
		return m, nil
	case "pgup":
		m.message = ""
		m.moveViewer(-m.viewerContentHeight())
		return m, nil
	case "pgdown":
		m.message = ""
		m.moveViewer(m.viewerContentHeight())
		return m, nil
	case "left":
		m.message = ""
		m.moveViewerCol(-1)
		return m, nil
	case "right":
		m.message = ""
		m.moveViewerCol(1)
		return m, nil
	case "home":
		m.message = ""
		if v.rw {
			m.cursorCol = 0
			m.ensureViewerColVisible()
		} else {
			m.moveViewer(-len(v.lines))
		}
		return m, nil
	case "end":
		m.message = ""
		if v.rw {
			m.cursorCol = utf8.RuneCountInString(v.lines[v.cursor])
			m.ensureViewerColVisible()
		} else {
			m.moveViewer(len(v.lines))
		}
		return m, nil
	}

	// Read-only viewer shortcuts (j/k/g/G/space/q + vim/less search /, ?, n, N).
	if !v.rw {
		switch s {
		case "q":
			return m.viewerEsc()
		case "/":
			m.openViewerSearch(true, false)
		case "?":
			m.openViewerSearch(true, true)
		case "n":
			m.viewerRepeatMatch(false)
		case "N":
			m.viewerRepeatMatch(true)
		case " ":
			m.message = ""
			m.moveViewer(m.viewerContentHeight())
		case "j":
			m.message = ""
			m.moveViewer(1)
		case "k":
			m.message = ""
			m.moveViewer(-1)
		case "g":
			m.message = ""
			m.moveViewer(-len(v.lines))
		case "G":
			m.message = ""
			m.moveViewer(len(v.lines))
		}
		return m, nil
	}

	// Editor keys: refuse edits on truncated files so partial files
	// can never be modified or written back.
	if v.trunc {
		m.message = "read-only: file was truncated at 1 MiB"
		return m, nil
	}
	m.message = ""
	edited := false
	switch msg.Type {
	case tea.KeyRunes:
		if msg.Alt {
			return m, nil
		}
		for _, r := range msg.Runes {
			if r >= 0x20 {
				m.insertRune(r)
				edited = true
			}
		}
	case tea.KeySpace:
		m.insertRune(' ')
		edited = true
	case tea.KeyTab:
		for range 4 {
			m.insertRune(' ')
		}
		edited = true
	case tea.KeyBackspace:
		if m.backspaceRune() {
			edited = true
		}
	case tea.KeyDelete:
		if m.deleteRune() {
			edited = true
		}
	case tea.KeyEnter:
		m.splitLine()
		edited = true
	}
	if edited {
		v.dirty = true
		v.refreshMatches()
	}
	return m, nil
}

// insertRune inserts r at the cursor column of the current line.
func (m *model) insertRune(r rune) {
	v := m.viewer
	line := []rune(v.lines[v.cursor])
	col := m.cursorCol
	if col > len(line) {
		col = len(line)
	}
	out := make([]rune, 0, len(line)+1)
	out = append(out, line[:col]...)
	out = append(out, r)
	out = append(out, line[col:]...)
	v.lines[v.cursor] = string(out)
	m.cursorCol = col + 1
	m.ensureViewerColVisible()
}

// backspaceRune deletes the rune before the cursor column; at column 0
// it merges the current line into the previous one.
func (m *model) backspaceRune() bool {
	v := m.viewer
	line := []rune(v.lines[v.cursor])
	if m.cursorCol > 0 {
		out := make([]rune, 0, len(line))
		out = append(out, line[:m.cursorCol-1]...)
		out = append(out, line[m.cursorCol:]...)
		v.lines[v.cursor] = string(out)
		m.cursorCol--
		m.ensureViewerColVisible()
		return true
	}
	if v.cursor > 0 {
		prev := []rune(v.lines[v.cursor-1])
		merged := make([]rune, 0, len(prev)+len(line))
		merged = append(merged, prev...)
		merged = append(merged, line...)
		v.lines[v.cursor-1] = string(merged)
		v.lines = append(v.lines[:v.cursor], v.lines[v.cursor+1:]...)
		v.cursor--
		m.cursorCol = len(prev)
		m.moveViewer(0)
		return true
	}
	return false
}

// deleteRune deletes the rune under the cursor column; at end of line
// it merges the next line into the current one.
func (m *model) deleteRune() bool {
	v := m.viewer
	line := []rune(v.lines[v.cursor])
	if m.cursorCol >= len(line) {
		if v.cursor < len(v.lines)-1 {
			next := []rune(v.lines[v.cursor+1])
			merged := make([]rune, 0, len(line)+len(next))
			merged = append(merged, line...)
			merged = append(merged, next...)
			v.lines[v.cursor] = string(merged)
			v.lines = append(v.lines[:v.cursor+1], v.lines[v.cursor+2:]...)
			return true
		}
		return false
	}
	out := make([]rune, 0, len(line))
	out = append(out, line[:m.cursorCol]...)
	out = append(out, line[m.cursorCol+1:]...)
	v.lines[v.cursor] = string(out)
	return true
}

// splitLine breaks the current line at the cursor column, moving the
// cursor to column 0 of the new line below.
func (m *model) splitLine() {
	v := m.viewer
	line := []rune(v.lines[v.cursor])
	col := m.cursorCol
	if col > len(line) {
		col = len(line)
	}
	head := string(line[:col])
	tail := string(line[col:])
	v.lines[v.cursor] = head
	next := make([]string, 0, len(v.lines)+1)
	next = append(next, v.lines[:v.cursor+1]...)
	next = append(next, tail)
	next = append(next, v.lines[v.cursor+1:]...)
	v.lines = next
	m.cursorCol = 0
	v.colOffset = 0
	m.moveViewer(1)
}

// sanitizeDisplayRune converts non-printable control characters into
// a visible placeholder so binary files cannot corrupt the terminal.
func sanitizeDisplayRune(r rune) rune {
	if r < 0x20 || r == 0x7f {
		return '·'
	}
	return r
}

// renderViewerLine renders one line of the viewer/editor at full width
// w, applying horizontal scroll, search match highlighting, and the
// block cursor cell in edit mode.
func (m *model) renderViewerLine(lineIdx int, raw string, w int, isCurLine, showCursor bool, col int) string {
	t := m.theme
	v := m.viewer
	runes := []rune(raw)
	start := 0
	if isCurLine {
		start = v.colOffset
	}
	if start > len(runes) {
		start = len(runes)
	}

	rowStyle := t.ViewerBase
	if isCurLine {
		rowStyle = t.ViewerCurLine
	}

	mStart, mEnd := viewerLineMatchRange(v.matches, lineIdx)
	mPtr := mStart
	matchStyleAt := func(runeIdx int) string {
		for mPtr < mEnd && v.matches[mPtr].col+v.matches[mPtr].len <= runeIdx {
			mPtr++
		}
		if mPtr < mEnd && runeIdx >= v.matches[mPtr].col && runeIdx < v.matches[mPtr].col+v.matches[mPtr].len {
			if mPtr == v.matchIdx {
				return t.ViewerCurMatch
			}
			return t.ViewerMatch
		}
		return rowStyle
	}

	var b strings.Builder
	curStyle := rowStyle
	b.WriteString(curStyle)
	setStyle := func(st string) {
		if st != curStyle {
			b.WriteString(st)
			curStyle = st
		}
	}

	vis := 0
	for i := start; i < len(runes) && vis < w; i++ {
		r := runes[i]
		isCell := isCurLine && showCursor && i == col
		cellMatchStyle := matchStyleAt(i)
		if r == '\t' {
			// Render tab as up to 4 spaces (highlight first cell if cursor is on it).
			spaces := 4
			if vis+spaces > w {
				spaces = w - vis
			}
			if isCell {
				setStyle(t.ViewerCurCell)
				b.WriteByte(' ')
				if spaces > 1 {
					setStyle(cellMatchStyle)
					b.WriteString(strings.Repeat(" ", spaces-1))
				}
			} else {
				setStyle(cellMatchStyle)
				b.WriteString(strings.Repeat(" ", spaces))
			}
			vis += spaces
			continue
		}
		dr := sanitizeDisplayRune(r)
		rw := runewidth.RuneWidth(dr)
		if rw == 0 {
			rw = 1
		}
		if vis+rw > w {
			break
		}
		if isCell {
			setStyle(t.ViewerCurCell)
		} else {
			setStyle(cellMatchStyle)
		}
		b.WriteRune(dr)
		vis += rw
	}
	// Cursor at end-of-line: draw a highlighted space block.
	if isCurLine && showCursor && col >= len(runes) && vis < w {
		setStyle(t.ViewerCurCell)
		b.WriteByte(' ')
		vis++
	}
	if vis < w {
		setStyle(rowStyle)
		b.WriteString(strings.Repeat(" ", w-vis))
	}
	b.WriteString(sgrReset)
	return b.String()
}

// viewerView renders the full-screen DN viewer/editor:
// row 0 = DN top status bar, rows 1..h-2 = themed file content,
// row h-1 = DN F-key bar, plus any active composited dialog.
func (m *model) viewerView(w, h int) string {
	v := m.viewer
	if v == nil {
		return ""
	}
	t := m.theme
	ch := m.viewerContentHeight()
	rows := make([]string, 0, h)

	// Top info bar: path on left, mode/dirty/search/message/position on right.
	matchBadge := ""
	if v.searchQuery != "" {
		switch {
		case len(v.matches) == 0:
			matchBadge = "  [0/0]"
		case v.matchIdx >= 0 && v.matchIdx < len(v.matches):
			matchBadge = fmt.Sprintf("  [%d/%d]", v.matchIdx+1, len(v.matches))
		default:
			matchBadge = fmt.Sprintf("  [%d hits]", len(v.matches))
		}
	}

	var suffix string
	if m.message != "" {
		suffix = "  [" + m.message + "] "
	} else if v.rw {
		dirty := ""
		if v.dirty {
			dirty = " *"
		}
		suffix = fmt.Sprintf("  [Edit%s]%s  %s  Ln %d/%d Col %d ",
			dirty, matchBadge, humanSize(v.fileSize), v.cursor+1, len(v.lines), m.cursorCol+1)
	} else {
		pct := 100
		if len(v.lines) > 1 {
			pct = v.cursor * 100 / (len(v.lines) - 1)
		}
		suffix = fmt.Sprintf("  [view]%s  %s  Ln %d/%d (%d%%) ",
			matchBadge, humanSize(v.fileSize), v.cursor+1, len(v.lines), pct)
	}
	sufW := runewidth.StringWidth(suffix)
	tp := v.titlePath()
	var topText string
	if w > sufW+4 {
		topText = " " + fitLeft(tp, w-sufW-1) + suffix
	} else {
		topText = fit(tp+suffix, w)
	}
	rows = append(rows, t.ViewerBar+topText+sgrReset)

	// Content rows.
	for row := 0; row < ch; row++ {
		idx := v.offset + row
		if idx >= len(v.lines) {
			rows = append(rows, t.ViewerBase+strings.Repeat(" ", w)+sgrReset)
			continue
		}
		rows = append(rows, m.renderViewerLine(idx, v.lines[idx], w, idx == v.cursor, v.rw, m.cursorCol))
	}

	// Bottom DN F-key bar.
	slots := viewerKeyBarSlots
	if v.rw {
		slots = editorKeyBarSlots
	}
	rows = append(rows, m.keyBarRow(w, slots))

	// Composite any active viewer dialog (Save Changes, Search, or Help).
	switch {
	case v.confirm:
		savePop := v.saveConfirmPopup()
		box, outerW := m.buildDialogPopup(savePop, w)
		m.compositeBox(rows, box, outerW, w)
	case v.search.open:
		box, outerW, _ := m.buildViewerSearchDialogLayout(w)
		m.compositeBox(rows, box, outerW, w)
	case v.helpOpen:
		helpPop := v.helpPopup()
		box, outerW := m.buildDialogPopup(helpPop, w)
		m.compositeBox(rows, box, outerW, w)
	}

	return strings.Join(rows, "\n")
}
