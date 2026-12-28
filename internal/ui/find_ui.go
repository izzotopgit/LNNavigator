package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Messages emitted by the background file search goroutine.
type findUpdateMsg struct {
	id       uint64
	results  []findResult
	progress findProgress
}

type findDoneMsg struct {
	id    uint64
	stats findStats
	err   error
}

// Phases of the Find File dialog.
const (
	findPhaseForm = iota
	findPhaseResults
)

// Focus targets inside the Find File form phase.
const (
	findFocusMask = iota
	findFocusContent
	findFocusRecursive
	findFocusCase
	findFocusButtons
	findFocusCount
)

// Action buttons in the Find Results phase.
const (
	findResBtnJump = iota
	findResBtnView
	findResBtnNew
	findResBtnStopClose
)

// findHistory remembers the last search criteria during the session.
type findHistory struct {
	mask          string
	content       string
	recursive     bool
	caseSensitive bool
	initialized   bool
}

// findDialogState holds both the criteria form and live streaming
// results for the Alt+F7 Find File dialog.
type findDialogState struct {
	phase int

	// Snapshot of the active panel target where search started.
	panelIdx     int
	fs           fileSystem
	archive      *archiveFS
	rootDir      string
	rootDisplay  string
	remotePrefix string

	// Form state.
	focus                int
	maskBuf              []rune
	maskReplaceOnType    bool
	contentBuf           []rune
	contentReplaceOnType bool
	recursive            bool
	caseSensitive        bool
	errMsg               string

	// Live results & background scan state.
	searchID  uint64
	running   bool
	stopped   bool
	truncated bool
	errCount  int
	progress  findProgress
	results   []findResult
	cursor    int
	offset    int
	ch        chan tea.Msg
	cancel    context.CancelFunc
	statusMsg string // transient inline notice (e.g. cannot view directory)

	// Double-click tracking inside the results list.
	lastClickTime time.Time
	lastClickIdx  int
}

// findHitLayout records box-relative geometry of the Find Results
// dialog so mouse hit-testing matches rendering exactly.
type findHitLayout struct {
	innerW     int
	outerW     int
	outerH     int
	listTopRow int
	listH      int
	btnRow     int
}

// stop cancels any active search goroutine owned by this dialog.
func (f *findDialogState) stop() {
	if f == nil {
		return
	}
	if f.cancel != nil {
		f.cancel()
		f.cancel = nil
	}
	f.ch = nil
	if f.running {
		f.running = false
		f.stopped = true
	}
}

func (f *findDialogState) ensureVisible(listH int) {
	if len(f.results) == 0 {
		f.cursor = 0
		f.offset = 0
		return
	}
	if f.cursor < 0 {
		f.cursor = 0
	}
	if f.cursor >= len(f.results) {
		f.cursor = len(f.results) - 1
	}
	if listH <= 0 {
		return
	}
	if f.cursor < f.offset {
		f.offset = f.cursor
	}
	if f.cursor >= f.offset+listH {
		f.offset = f.cursor - listH + 1
	}
	if f.offset < 0 {
		f.offset = 0
	}
}

// cloneFindSnapshot copies a completed/stopped findDialogState so it
// can be restored later without aliasing mutable buffers or channels.
func cloneFindSnapshot(f *findDialogState) *findDialogState {
	if f == nil {
		return nil
	}
	cp := *f
	cp.phase = findPhaseResults
	cp.running = false
	cp.ch = nil
	cp.cancel = nil
	cp.statusMsg = ""
	cp.errMsg = ""
	cp.lastClickTime = time.Time{}
	cp.maskBuf = append([]rune(nil), f.maskBuf...)
	cp.contentBuf = append([]rune(nil), f.contentBuf...)
	cp.results = append([]findResult(nil), f.results...)
	return &cp
}

// saveFindResults persists non-empty search results in memory so the
// next Alt+F7 reopens them right where the user left off.
func (m *model) saveFindResults(f *findDialogState) {
	if f == nil || f.phase != findPhaseResults || len(f.results) == 0 {
		return
	}
	m.savedFind = cloneFindSnapshot(f)
}

// canReuseSavedFind reports whether m.savedFind has results whose
// backing filesystem is still reachable in the current session.
func (m *model) canReuseSavedFind() bool {
	sf := m.savedFind
	if sf == nil || len(sf.results) == 0 {
		return false
	}
	if sf.archive != nil {
		if !sf.archive.tempFile {
			return true
		}
		for _, p := range m.panels {
			if p != nil && p.archive == sf.archive {
				return true
			}
		}
		m.savedFind = nil
		return false
	}
	if sf.fs == nil || sf.fs.ID() == hostFS.ID() {
		return true
	}
	for _, p := range m.panels {
		if p != nil && !p.isVirtualBrowser() && p.fs().ID() == sf.fs.ID() {
			return true
		}
	}
	// Remote session was disconnected; drop stale results.
	m.savedFind = nil
	return false
}

// bindFindTarget updates f's search root from panel idx when it points
// to a searchable filesystem or archive.
func (m *model) bindFindTarget(f *findDialogState, idx int) bool {
	if idx < 0 || idx >= len(m.panels) {
		return false
	}
	p := m.panels[idx]
	if p.isVirtualBrowser() {
		return false
	}
	f.panelIdx = idx
	f.rootDisplay = p.displayPath()
	f.remotePrefix = p.remotePrefix()
	if p.inArchive() {
		f.archive = p.archive
		f.rootDir = p.archDir
		f.fs = nil
	} else {
		f.archive = nil
		f.fs = p.fs()
		f.rootDir = p.path
	}
	return true
}

// openFindDialog opens the Alt+F7 Turbo Vision Find File dialog. If
// previous search results exist in this session, it reopens them
// directly (press Alt+F7 again or 'n' for a new search).
func (m *model) openFindDialog() {
	if m.canReuseSavedFind() {
		fs := cloneFindSnapshot(m.savedFind)
		fs.ensureVisible(m.findResultsListHeight())
		m.pop = &popup{
			kind:       popFind,
			title:      "Find File",
			buttons:    []string{"Jump", "View", "New search", "Close"},
			btnHotkeys: []rune{'j', 'v', 'n', 'c'},
			sel:        findResBtnJump,
			find:       fs,
		}
		m.pending = pendingOp{kind: "find"}
		m.message = ""
		return
	}

	p := m.panels[m.active]
	if p.isVirtualBrowser() {
		if p.netBrowse {
			m.message = "enter an SMB share before searching"
		} else {
			m.message = "select a share before searching"
		}
		return
	}

	hist := m.lastFind
	if !hist.initialized {
		hist = findHistory{
			mask:        "*",
			recursive:   true,
			initialized: true,
		}
	}
	mask := hist.mask
	if mask == "" {
		mask = "*"
	}

	fs := &findDialogState{
		phase:                findPhaseForm,
		focus:                findFocusMask,
		maskBuf:              []rune(mask),
		maskReplaceOnType:    true,
		contentBuf:           []rune(hist.content),
		contentReplaceOnType: hist.content != "",
		recursive:            hist.recursive,
		caseSensitive:        hist.caseSensitive,
	}
	m.bindFindTarget(fs, m.active)

	m.pop = &popup{
		kind:       popFind,
		title:      "Find File",
		buttons:    []string{"Search", "Cancel"},
		btnHotkeys: []rune{'s', 'c'},
		sel:        0,
		find:       fs,
	}
	m.pending = pendingOp{kind: "find"}
	m.message = ""
}

// startFindSearch validates the form inputs, transitions the dialog to
// the live Results phase, and launches the background search goroutine.
func (m *model) startFindSearch(p *popup) (tea.Model, tea.Cmd) {
	f := p.find
	if f == nil {
		m.closePopup()
		return m, nil
	}

	mask := strings.TrimSpace(string(f.maskBuf))
	if mask == "" {
		mask = "*"
		f.maskBuf = []rune(mask)
	}
	content := string(f.contentBuf)

	if _, err := compileFindMatcher(mask, f.caseSensitive); err != nil {
		f.errMsg = err.Error()
		f.focus = findFocusMask
		return m, nil
	}
	f.errMsg = ""

	// Remember criteria for the next Alt+F7 in this session and replace
	// any previously cached search results with this new run.
	m.lastFind = findHistory{
		mask:          mask,
		content:       content,
		recursive:     f.recursive,
		caseSensitive: f.caseSensitive,
		initialized:   true,
	}
	m.savedFind = nil

	f.stop()
	m.findSeq++
	searchID := m.findSeq

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 16)

	f.phase = findPhaseResults
	f.searchID = searchID
	f.running = true
	f.stopped = false
	f.truncated = false
	f.errCount = 0
	f.progress = findProgress{currentDir: "."}
	f.results = nil
	f.cursor = 0
	f.offset = 0
	f.statusMsg = ""
	f.ch = ch
	f.cancel = cancel
	f.lastClickTime = time.Time{}

	p.buttons = []string{"Jump", "View", "New search", "Stop"}
	p.btnHotkeys = []rune{'j', 'v', 'n', 's'}
	p.sel = findResBtnJump

	params := findParams{
		NameMask:      mask,
		Content:       content,
		Recursive:     f.recursive,
		CaseSensitive: f.caseSensitive,
	}
	fsys := f.fs
	afs := f.archive
	rootDir := f.rootDir

	go func() {
		defer close(ch)
		var pending []findResult
		lastFlush := time.Now()
		var lastProg findProgress

		flush := func(force bool) error {
			if !force && len(pending) < 32 && time.Since(lastFlush) < 50*time.Millisecond {
				return ctx.Err()
			}
			if len(pending) == 0 && !force {
				return ctx.Err()
			}
			batch := pending
			pending = nil
			lastFlush = time.Now()
			select {
			case ch <- findUpdateMsg{id: searchID, results: batch, progress: lastProg}:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		cb := findCallbacks{
			onMatch: func(res findResult) error {
				pending = append(pending, res)
				return flush(false)
			},
			onProgress: func(prog findProgress) error {
				lastProg = prog
				if time.Since(lastFlush) >= 50*time.Millisecond {
					return flush(true)
				}
				return ctx.Err()
			},
		}

		var (
			stats findStats
			err   error
		)
		if afs != nil {
			stats, err = runFindArchive(ctx, afs, rootDir, params, cb)
		} else {
			stats, err = runFindFS(ctx, fsys, rootDir, params, cb)
		}

		if len(pending) > 0 && ctx.Err() == nil {
			lastProg = stats.progress
			_ = flush(true)
		}

		select {
		case ch <- findDoneMsg{id: searchID, stats: stats, err: err}:
		case <-ctx.Done():
		}
	}()

	return m, waitFind(ch)
}

func waitFind(ch <-chan tea.Msg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

// handleFindUpdate appends a live batch of matches and progress stats.
func (m *model) handleFindUpdate(msg findUpdateMsg) (tea.Model, tea.Cmd) {
	if m.pop == nil || m.pop.kind != popFind || m.pop.find == nil {
		return m, nil
	}
	f := m.pop.find
	if f.phase != findPhaseResults || f.searchID != msg.id || !f.running {
		return m, nil
	}
	if len(msg.results) > 0 {
		f.results = append(f.results, msg.results...)
	}
	f.progress = msg.progress
	return m, waitFind(f.ch)
}

// handleFindDone marks the background search finished and updates the
// Stop button to Close.
func (m *model) handleFindDone(msg findDoneMsg) (tea.Model, tea.Cmd) {
	if m.pop == nil || m.pop.kind != popFind || m.pop.find == nil {
		return m, nil
	}
	f := m.pop.find
	if f.phase != findPhaseResults || f.searchID != msg.id {
		return m, nil
	}
	f.running = false
	f.cancel = nil
	f.ch = nil
	f.progress = msg.stats.progress
	f.truncated = msg.stats.truncated
	f.errCount = msg.stats.errCount
	if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
		f.statusMsg = "error: " + msg.err.Error()
	}
	if len(m.pop.buttons) > findResBtnStopClose {
		m.pop.buttons[findResBtnStopClose] = "Close"
		m.pop.btnHotkeys[findResBtnStopClose] = 'c'
	}
	m.saveFindResults(f)
	return m, nil
}

// findKey routes keys for the Find File popup (both Form and Results phases).
func (m *model) findKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	if p == nil || p.find == nil {
		m.closePopup()
		return m, nil
	}
	if p.find.phase == findPhaseResults {
		return m.findResultsKey(msg, p)
	}
	return m.findFormKey(msg, p)
}

func (m *model) findFormKey(msg tea.KeyMsg, p *popup) (tea.Model, tea.Cmd) {
	f := p.find
	s := msg.String()

	switch s {
	case "esc":
		m.closePopup()
		return m, nil
	case "tab":
		f.focus = (f.focus + 1) % findFocusCount
		f.maskReplaceOnType = false
		f.contentReplaceOnType = false
		return m, nil
	case "shift+tab":
		f.focus = (f.focus + findFocusCount - 1) % findFocusCount
		f.maskReplaceOnType = false
		f.contentReplaceOnType = false
		return m, nil
	case "down":
		f.focus = (f.focus + 1) % findFocusCount
		f.maskReplaceOnType = false
		f.contentReplaceOnType = false
		return m, nil
	case "up":
		f.focus = (f.focus + findFocusCount - 1) % findFocusCount
		f.maskReplaceOnType = false
		f.contentReplaceOnType = false
		return m, nil
	}

	switch f.focus {
	case findFocusMask, findFocusContent:
		buf := &f.maskBuf
		rep := &f.maskReplaceOnType
		if f.focus == findFocusContent {
			buf = &f.contentBuf
			rep = &f.contentReplaceOnType
		}
		switch msg.Type {
		case tea.KeyRunes:
			if *rep {
				*buf = nil
				*rep = false
			}
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
				}
			}
			f.errMsg = ""
		case tea.KeySpace:
			if *rep {
				*buf = nil
				*rep = false
			}
			*buf = append(*buf, ' ')
			f.errMsg = ""
		case tea.KeyBackspace:
			*rep = false
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
			}
			f.errMsg = ""
		case tea.KeyEnter:
			p.sel = 0
			return m.startFindSearch(p)
		}

	case findFocusRecursive:
		switch s {
		case " ":
			f.recursive = !f.recursive
		case "enter":
			p.sel = 0
			return m.startFindSearch(p)
		}

	case findFocusCase:
		switch s {
		case " ":
			f.caseSensitive = !f.caseSensitive
		case "enter":
			p.sel = 0
			return m.startFindSearch(p)
		}

	case findFocusButtons:
		switch s {
		case "left", "h":
			if p.sel > 0 {
				p.sel--
			}
		case "right", "l":
			if p.sel < len(p.buttons)-1 {
				p.sel++
			}
		case "enter", " ":
			if p.sel == 0 {
				return m.startFindSearch(p)
			}
			m.closePopup()
			return m, nil
		}
	}
	return m, nil
}

func (m *model) findResultsListHeight() int {
	h := m.screenHeight() - 12
	if h < 5 {
		h = 5
	}
	if h > 18 {
		h = 18
	}
	return h
}

func (m *model) findResultsKey(msg tea.KeyMsg, p *popup) (tea.Model, tea.Cmd) {
	f := p.find
	s := msg.String()
	listH := m.findResultsListHeight()

	switch s {
	case "esc":
		if f.running {
			f.stop()
			if len(p.buttons) > findResBtnStopClose {
				p.buttons[findResBtnStopClose] = "Close"
				p.btnHotkeys[findResBtnStopClose] = 'c'
			}
			return m, nil
		}
		m.closePopup()
		return m, nil

	case "up", "k":
		f.statusMsg = ""
		if len(f.results) > 0 {
			f.cursor--
			f.ensureVisible(listH)
		}
		return m, nil

	case "down", "j":
		f.statusMsg = ""
		if len(f.results) > 0 {
			f.cursor++
			f.ensureVisible(listH)
		}
		return m, nil

	case "pgup":
		f.statusMsg = ""
		if len(f.results) > 0 {
			f.cursor -= listH
			f.ensureVisible(listH)
		}
		return m, nil

	case "pgdown", " ":
		f.statusMsg = ""
		if len(f.results) > 0 {
			f.cursor += listH
			f.ensureVisible(listH)
		}
		return m, nil

	case "home", "g":
		f.statusMsg = ""
		f.cursor = 0
		f.offset = 0
		return m, nil

	case "end", "G":
		f.statusMsg = ""
		if len(f.results) > 0 {
			f.cursor = len(f.results) - 1
			f.ensureVisible(listH)
		}
		return m, nil

	case "left":
		if p.sel > 0 {
			p.sel--
		}
		return m, nil

	case "right":
		if p.sel < len(p.buttons)-1 {
			p.sel++
		}
		return m, nil

	case "tab":
		p.sel = (p.sel + 1) % len(p.buttons)
		return m, nil

	case "shift+tab":
		p.sel = (p.sel + len(p.buttons) - 1) % len(p.buttons)
		return m, nil

	case "f3":
		return m.viewSelectedFindResult(f, false)

	case "f4":
		return m.viewSelectedFindResult(f, true)

	case "alt+f7", "ctrl+f", "n", "backspace":
		m.returnToFindForm(p)
		return m, nil

	case "enter":
		return m.activateFindResultButton(p, p.sel)
	}
	return m, nil
}

func (m *model) returnToFindForm(p *popup) {
	f := p.find
	if f == nil {
		return
	}
	f.stop()
	m.saveFindResults(f)
	// Refresh search root to the currently active panel so a new search
	// starts from wherever the user navigated since the previous run.
	m.bindFindTarget(f, m.active)
	f.phase = findPhaseForm
	f.focus = findFocusMask
	f.maskReplaceOnType = true
	f.contentReplaceOnType = len(f.contentBuf) > 0
	f.errMsg = ""
	f.statusMsg = ""
	p.buttons = []string{"Search", "Cancel"}
	p.btnHotkeys = []rune{'s', 'c'}
	p.sel = 0
}

func (m *model) activateFindResultButton(p *popup, btnIdx int) (tea.Model, tea.Cmd) {
	f := p.find
	if f == nil {
		m.closePopup()
		return m, nil
	}
	switch btnIdx {
	case findResBtnJump:
		return m.jumpToSelectedFindResult(f)
	case findResBtnView:
		return m.viewSelectedFindResult(f, false)
	case findResBtnNew:
		m.returnToFindForm(p)
		return m, nil
	case findResBtnStopClose:
		if f.running {
			f.stop()
			if len(p.buttons) > findResBtnStopClose {
				p.buttons[findResBtnStopClose] = "Close"
				p.btnHotkeys[findResBtnStopClose] = 'c'
			}
			return m, nil
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

// jumpToSelectedFindResult closes the Find dialog and navigates the
// panel where the search started directly to the selected result's
// directory with the cursor resting on that entry.
func (m *model) jumpToSelectedFindResult(f *findDialogState) (tea.Model, tea.Cmd) {
	if len(f.results) == 0 || f.cursor < 0 || f.cursor >= len(f.results) {
		f.statusMsg = "no result selected"
		return m, nil
	}
	res := f.results[f.cursor]
	f.stop()
	m.saveFindResults(f)

	// Prefer the currently active panel if it shares the search filesystem
	// (or is local for local/archive results); otherwise fall back to the
	// panel where the search originated or the sibling panel.
	idx := -1
	candidates := []int{m.active, f.panelIdx, 1 - m.active}
	for _, ci := range candidates {
		if ci < 0 || ci >= len(m.panels) {
			continue
		}
		cand := m.panels[ci]
		if cand.isVirtualBrowser() {
			continue
		}
		if f.archive != nil {
			if cand.archive == f.archive || (!f.archive.tempFile && !cand.isRemote()) {
				idx = ci
				break
			}
		} else if f.fs != nil && cand.fs().ID() == f.fs.ID() {
			idx = ci
			break
		}
	}
	if idx < 0 {
		m.closePopup()
		m.message = "panel disconnected from search filesystem"
		return m, nil
	}
	p := m.panels[idx]
	m.active = idx

	var err error
	if f.archive != nil {
		err = p.jumpToArchiveSelect(f.archive, res.parentDir, res.name, m.listHeight())
	} else {
		err = p.jumpToDirSelect(res.parentDir, res.name, m.listHeight())
	}

	m.closePopup()
	if err != nil {
		m.message = "jump: " + err.Error()
		m.openErrorPopup("Jump Error", err.Error())
		return m, nil
	}
	m.message = "found: " + res.relPath
	return m, nil
}

// viewSelectedFindResult opens the highlighted search match directly in
// the F3 viewer or F4 editor while keeping Find Results open underneath.
func (m *model) viewSelectedFindResult(f *findDialogState, rw bool) (tea.Model, tea.Cmd) {
	if len(f.results) == 0 || f.cursor < 0 || f.cursor >= len(f.results) {
		f.statusMsg = "no result selected"
		return m, nil
	}
	res := f.results[f.cursor]
	if res.isDir {
		f.statusMsg = "is a directory: " + res.name
		return m, nil
	}
	if f.archive != nil {
		if rw {
			f.statusMsg = "archive is read-only (F3 to view)"
			return m, nil
		}
		if m.effectiveExternalViewer() != "" {
			f.statusMsg = ""
			return m.openExternalToolForArchive(
				f.archive,
				res.fullPath,
				res.size,
				res.mode,
				res.matchLine,
				m.pop,
				string(f.contentBuf),
				f.caseSensitive,
			)
		}
		if err := m.openViewerArchiveEntry(f.archive, res.fullPath, res.size, res.mode, res.matchLine); err != nil {
			if isArchivePasswordError(err) {
				m.promptArchiveViewPassword(
					f.archive,
					res.fullPath,
					res.size,
					res.mode,
					res.matchLine,
					m.pop,
					string(f.contentBuf),
					f.caseSensitive,
					errors.Is(err, errArchiveWrongPassword),
				)
				return m, nil
			}
			f.statusMsg = "view: " + err.Error()
			return m, nil
		}
		if res.matchLine > 0 && len(f.contentBuf) > 0 {
			m.viewerSeedFindMatch(string(f.contentBuf), f.caseSensitive, res.matchLine)
		}
		f.statusMsg = ""
		return m, nil
	}
	if m.effectiveExternalTool(rw) != "" {
		f.statusMsg = ""
		return m.openExternalToolForFS(f.fs, f.remotePrefix, res.fullPath, "", res.size, res.mode, rw, res.matchLine)
	}
	if err := m.openViewerFSFile(f.fs, f.remotePrefix, res.fullPath, rw, res.matchLine); err != nil {
		f.statusMsg = "view: " + err.Error()
		return m, nil
	}
	if res.matchLine > 0 && len(f.contentBuf) > 0 {
		m.viewerSeedFindMatch(string(f.contentBuf), f.caseSensitive, res.matchLine)
	}
	f.statusMsg = ""
	return m, nil
}

// buildFindBox dispatches rendering to the active Find File dialog phase.
func (m *model) buildFindBox(p *popup, maxScreenW int) ([]string, int) {
	if p.find == nil {
		return nil, 0
	}
	if p.find.phase == findPhaseResults {
		box, outerW, _ := m.buildFindResultsBoxLayout(p, maxScreenW)
		return box, outerW
	}
	box, outerW, _ := m.buildFindFormBoxLayout(p, maxScreenW)
	return box, outerW
}

// buildFindFormBoxLayout renders Phase 1 (search criteria form) and
// returns its box rows, outer width, and hit-test geometry.
func (m *model) buildFindFormBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	f := p.find
	t := m.theme
	base := t.DialogBase
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6
	if maxInner < 28 {
		maxInner = max(16, maxScreenW-2)
	}
	innerW := 56
	if innerW > maxInner {
		innerW = maxInner
	}

	const labelW = 13
	fieldW := innerW - 4 - labelW
	if fieldW < 10 {
		fieldW = max(6, innerW-4)
	}

	var lines []string
	lines = append(lines, "")

	// Search root summary row.
	rootRoom := max(8, innerW-4-labelW)
	rootText := strings.TrimRight(fitLeft(f.rootDisplay, rootRoom), " ")
	lines = append(lines, "  "+fit("Search in:", labelW)+t.DialogTitle+fit(rootText, rootRoom)+base+"  ")
	lines = append(lines, "")

	// File mask input row.
	maskVal := string(f.maskBuf)
	if f.focus == findFocusMask {
		maskVal += "_"
	}
	hit.formRows = append(hit.formRows, formRowHit{boxRow: 1 + len(lines), focus: findFocusMask})
	lines = append(lines, "  "+fit("File mask:", labelW)+t.DialogInput+fitLeft(maskVal, fieldW)+base+"  ")

	// Containing text input row.
	contVal := string(f.contentBuf)
	if f.focus == findFocusContent {
		contVal += "_"
	}
	hit.formRows = append(hit.formRows, formRowHit{boxRow: 1 + len(lines), focus: findFocusContent})
	lines = append(lines, "  "+fit("Containing:", labelW)+t.DialogInput+fitLeft(contVal, fieldW)+base+"  ")
	lines = append(lines, "")

	// Checkboxes.
	renderCheck := func(checked, focused bool, label string) string {
		box := "[ ]"
		if checked {
			box = "[×]"
		}
		txt := " " + box + " " + label + " "
		if focused {
			return t.DialogBtnSel + fit(txt, min(runewidth.StringWidth(txt), max(4, innerW-4))) + base
		}
		return txt
	}
	hit.formRows = append(hit.formRows, formRowHit{boxRow: 1 + len(lines), focus: findFocusRecursive})
	lines = append(lines, "  "+renderCheck(f.recursive, f.focus == findFocusRecursive, "Search subdirectories"))

	hit.formRows = append(hit.formRows, formRowHit{boxRow: 1 + len(lines), focus: findFocusCase})
	lines = append(lines, "  "+renderCheck(f.caseSensitive, f.focus == findFocusCase, "Case sensitive"))

	if f.errMsg != "" {
		lines = append(lines, "")
		lines = append(lines, "  "+t.MenuKey+fit(f.errMsg, max(4, innerW-4))+base+"  ")
	}

	lines = append(lines, "")
	btnFocus := -1
	if f.focus == findFocusButtons {
		btnFocus = p.sel
	}
	btnRows := m.renderButtonsRows(p, btnFocus, base)
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next   Enter: Search   Esc: Cancel", innerW))
	lines = append(lines, "")

	box := m.renderDialogBox("Find File", lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// buildFindResultsBoxLayout renders Phase 2 (live streaming search
// results) and returns its box rows, outer width, and hit-test layout.
func (m *model) buildFindResultsBoxLayout(p *popup, maxScreenW int) ([]string, int, findHitLayout) {
	f := p.find
	t := m.theme
	normal := "\x1b[22m" + t.DialogBase
	ruleStyle := "\x1b[22m" + t.ProgressTrack
	if t.ProgressTrack == "" {
		ruleStyle = normal
	}

	maxInner := maxScreenW - 6
	if maxInner < 36 {
		maxInner = max(20, maxScreenW-2)
	}
	innerW := min(90, max(54, maxInner))
	if innerW > maxInner {
		innerW = maxInner
	}
	contentW := max(16, innerW-4)
	listH := m.findResultsListHeight()
	f.ensureVisible(listH)

	// Dialog title with mask/content summary and match counter.
	maskLabel := strings.TrimSpace(string(f.maskBuf))
	if maskLabel == "" {
		maskLabel = "*"
	}
	queryLabel := maskLabel
	if cont := strings.TrimSpace(string(f.contentBuf)); cont != "" {
		if len([]rune(cont)) > 20 {
			cont = string([]rune(cont)[:19]) + "…"
		}
		queryLabel = fmt.Sprintf("%s / %q", maskLabel, cont)
	}
	countSuffix := fmt.Sprintf("%d found", len(f.results))
	if f.truncated {
		countSuffix = fmt.Sprintf("%d+ limit", len(f.results))
	}
	title := fmt.Sprintf("Find Results: %s (%s)", queryLabel, countSuffix)

	// Top status / progress row.
	var statusLine string
	if f.running {
		dirDisp := f.progress.currentDir
		if dirDisp == "" {
			dirDisp = "."
		}
		counters := fmt.Sprintf(" (%d dirs, %d files)", f.progress.dirsScanned, f.progress.filesScanned)
		prefix := "Searching: "
		dirRoom := max(6, contentW-runewidth.StringWidth(prefix)-runewidth.StringWidth(counters))
		statusLine = prefix + strings.TrimRight(fitLeft(dirDisp, dirRoom), " ") + counters
	} else {
		stateWord := "Done"
		if f.stopped {
			stateWord = "Stopped"
		}
		statusLine = fmt.Sprintf("%s — %d dirs, %d files scanned", stateWord, f.progress.dirsScanned, f.progress.filesScanned)
		if f.errCount > 0 {
			statusLine += fmt.Sprintf(" (%d skipped)", f.errCount)
		}
	}

	var lines []string
	lines = append(lines, normal+"  "+fit(statusLine, contentW)+"  ")
	lines = append(lines, normal+"  "+ruleStyle+strings.Repeat(boxSingleH, contentW)+normal+"  ")

	listTopRow := 1 + len(lines)
	hasScroll := len(f.results) > listH
	rowInnerW := contentW
	if hasScroll {
		rowInnerW = max(10, contentW-2)
	}

	thumbRow := -1
	if hasScroll && listH > 1 {
		thumbRow = f.cursor * (listH - 1) / (len(f.results) - 1)
		if thumbRow < 0 {
			thumbRow = 0
		}
		if thumbRow >= listH {
			thumbRow = listH - 1
		}
	}

	hasContent := len(f.contentBuf) > 0
	for r := 0; r < listH; r++ {
		idx := f.offset + r
		var rowStr string
		if idx >= len(f.results) {
			if idx == 0 && len(f.results) == 0 {
				emptyMsg := "(no matches found)"
				if f.running {
					emptyMsg = "Searching…"
				}
				rowStr = normal + fit(emptyMsg, rowInnerW)
			} else {
				rowStr = normal + strings.Repeat(" ", rowInnerW)
			}
		} else {
			res := f.results[idx]
			rowStr = m.renderFindResultRow(res, idx == f.cursor, rowInnerW, hasContent)
		}
		scrollCell := ""
		if hasScroll {
			if r == thumbRow {
				scrollCell = " " + t.DialogTitle + scrollThumbGlyph + normal
			} else {
				scrollCell = " " + ruleStyle + scrollTrackGlyph + normal
			}
		}
		lines = append(lines, normal+"  "+rowStr+scrollCell+normal+"  ")
	}

	lines = append(lines, normal+"  "+ruleStyle+strings.Repeat(boxSingleH, contentW)+normal+"  ")

	// Footer detail row: inline error notice, content match snippet, or full entry info.
	detail := ""
	switch {
	case f.statusMsg != "":
		detail = f.statusMsg
	case len(f.results) > 0 && f.cursor >= 0 && f.cursor < len(f.results):
		res := f.results[f.cursor]
		if res.matchLine > 0 && res.matchText != "" {
			detail = fmt.Sprintf("Line %d: %s", res.matchLine, res.matchText)
		} else {
			meta := "<DIR>"
			if !res.isDir {
				meta = humanSize(res.size)
			}
			if !res.modTime.IsZero() {
				meta += "  " + res.modTime.Format(dateColFmt)
			}
			metaW := runewidth.StringWidth(meta)
			if metaW+4 < contentW {
				detail = fitLeft(res.relPath, contentW-metaW-2) + "  " + meta
			} else {
				detail = fitLeft(res.relPath, contentW)
			}
		}
	default:
		detail = "Root: " + f.rootDisplay
	}
	if f.statusMsg != "" {
		lines = append(lines, normal+"  "+t.MenuKey+fit(detail, contentW)+normal+"  ")
	} else {
		lines = append(lines, normal+"  "+fit(detail, contentW)+"  ")
	}

	btnRow := 1 + len(lines)
	btnRows := m.renderButtonsRows(p, p.sel, normal)
	for _, br := range btnRows {
		lines = append(lines, normal+centerVis(br, innerW))
	}

	hint := "Enter: Jump   F3: View   F4: Edit   n: New   Esc: Close"
	if f.running {
		hint = "Enter: Jump   F3: View   F4: Edit   Esc: Stop"
	}
	lines = append(lines, normal+centerVis(hint, innerW))

	box := m.renderDialogBox(title, lines, innerW, false)
	return box, innerW + 2, findHitLayout{
		innerW:     innerW,
		outerW:     innerW + 2,
		outerH:     len(box),
		listTopRow: listTopRow,
		listH:      listH,
		btnRow:     btnRow,
	}
}

func (m *model) renderFindResultRow(res findResult, selected bool, width int, hasContent bool) string {
	t := m.theme
	normal := "\x1b[22m" + t.DialogBase

	var meta string
	if res.isDir {
		meta = fmt.Sprintf("%7s", "<DIR>")
	} else if hasContent && res.matchLine > 0 {
		lineTag := fmt.Sprintf(":%d", res.matchLine)
		if len(lineTag) > 7 {
			lineTag = lineTag[:7]
		}
		meta = fmt.Sprintf("%7s %7s", lineTag, humanSize(res.size))
	} else {
		meta = fmt.Sprintf("%7s", humanSize(res.size))
	}
	metaW := runewidth.StringWidth(meta)

	var text string
	if width > metaW+8 {
		pathW := width - metaW - 1
		text = fitLeft(res.relPath, pathW) + " " + meta
	} else {
		text = fitLeft(res.relPath, width)
	}

	if selected {
		return t.Cursor + text + normal
	}
	if res.isDir {
		return t.DialogTitle + text + normal
	}
	return normal + text
}

// findMouse handles clicks and wheel scrolling in both phases of the
// Find File dialog.
func (m *model) findMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	f := p.find
	if f == nil {
		return m, nil
	}
	if f.phase == findPhaseResults {
		return m.findResultsMouse(msg, p, w, h)
	}
	return m.findFormMouse(msg, p, w, h)
}

func (m *model) findFormMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	f := p.find
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildFindFormBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				f.focus = fr.focus
				f.maskReplaceOnType = false
				f.contentReplaceOnType = false
				switch fr.focus {
				case findFocusRecursive:
					f.recursive = !f.recursive
				case findFocusCase:
					f.caseSensitive = !f.caseSensitive
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		f.focus = findFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.startFindSearch(p)
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

func (m *model) findResultsMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	f := p.find
	_, _, hit := m.buildFindResultsBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)

	if msg.Button == tea.MouseButtonWheelUp {
		if len(f.results) > 0 {
			f.cursor -= mouseWheelStep
			f.ensureVisible(hit.listH)
		}
		return m, nil
	}
	if msg.Button == tea.MouseButtonWheelDown {
		if len(f.results) > 0 {
			f.cursor += mouseWheelStep
			f.ensureVisible(hit.listH)
		}
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	// Click inside the results list selects (and double-click jumps).
	if inInnerX && boxRow >= hit.listTopRow && boxRow < hit.listTopRow+hit.listH {
		idx := f.offset + (boxRow - hit.listTopRow)
		if idx >= 0 && idx < len(f.results) {
			now := m.nowTime()
			isDouble := !f.lastClickTime.IsZero() &&
				f.lastClickIdx == idx &&
				now.Sub(f.lastClickTime) >= 0 &&
				now.Sub(f.lastClickTime) <= doubleClickWindow
			f.cursor = idx
			f.ensureVisible(hit.listH)
			f.statusMsg = ""
			if isDouble {
				f.lastClickTime = time.Time{}
				return m.jumpToSelectedFindResult(f)
			}
			f.lastClickTime = now
			f.lastClickIdx = idx
		}
		return m, nil
	}

	// Click on the bottom action buttons.
	if boxRow == hit.btnRow {
		if btnIdx := buttonRowHit(p.buttons, 0, len(p.buttons), left, hit.innerW, msg.X); btnIdx >= 0 {
			p.sel = btnIdx
			return m.activateFindResultButton(p, btnIdx)
		}
	}
	return m, nil
}
