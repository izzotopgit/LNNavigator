package ui

import (
	"fmt"
	"sort"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Focus targets inside the viewer/editor Search dialog.
const (
	vsFocusInput = iota
	vsFocusCase
	vsFocusBack
	vsFocusButtons
	vsFocusCount
)

// viewerMatch identifies a single match span inside viewer.lines using
// 0-based rune indices so UTF-8 text aligns with cursorCol and rendering.
type viewerMatch struct {
	line int
	col  int
	len  int
}

// viewerSearchHistory persists the most recent viewer/editor search
// across files during the current session.
type viewerSearchHistory struct {
	query         string
	caseSensitive bool
	backward      bool
}

// viewerSearchDialog holds the modal Turbo Vision Search prompt state
// inside the viewer so it never clobbers an underlying panel popup
// (such as Alt+F7 Find Results).
type viewerSearchDialog struct {
	open          bool
	buf           []rune
	replaceOnType bool
	caseSensitive bool
	backward      bool
	focus         int
	btnSel        int // 0=Search, 1=Cancel
}

// viewerSearchHitLayout records exact box-relative coordinates of the
// viewer Search dialog so mouse clicks match rendered geometry.
type viewerSearchHitLayout struct {
	innerW   int
	outerW   int
	outerH   int
	inputRow int
	caseRow  int
	caseX0   int
	caseX1   int
	backRow  int
	backX0   int
	backX1   int
	btnRow   int
}

// findViewerMatches finds all non-overlapping occurrences of query in
// lines, returning matches ordered by (line, col) in rune offsets.
func findViewerMatches(lines []string, query string, caseSensitive bool) []viewerMatch {
	if query == "" || len(lines) == 0 {
		return nil
	}
	needle := []rune(query)
	if !caseSensitive {
		for i, r := range needle {
			needle[i] = unicode.ToLower(r)
		}
	}
	nLen := len(needle)
	var out []viewerMatch

	for lineIdx, raw := range lines {
		if len(raw) == 0 {
			continue
		}
		hay := []rune(raw)
		if len(hay) < nLen {
			continue
		}
		if !caseSensitive {
			for i, r := range hay {
				hay[i] = unicode.ToLower(r)
			}
		}
		for i := 0; i <= len(hay)-nLen; {
			matched := true
			for j := 0; j < nLen; j++ {
				if hay[i+j] != needle[j] {
					matched = false
					break
				}
			}
			if matched {
				out = append(out, viewerMatch{line: lineIdx, col: i, len: nLen})
				i += nLen
			} else {
				i++
			}
		}
	}
	return out
}

// viewerLineMatchRange returns the [start, end) index slice of matches
// located on line. matches must be sorted by (line, col).
func viewerLineMatchRange(matches []viewerMatch, line int) (int, int) {
	if len(matches) == 0 {
		return 0, 0
	}
	start := sort.Search(len(matches), func(i int) bool {
		return matches[i].line >= line
	})
	if start >= len(matches) || matches[start].line != line {
		return start, start
	}
	end := start + 1
	for end < len(matches) && matches[end].line == line {
		end++
	}
	return start, end
}

// nextViewerMatchIndex chooses the next (or previous) match index
// relative to the current cursor and active match, wrapping around the
// ends of the document when needed.
func nextViewerMatchIndex(matches []viewerMatch, curIdx, curLine, curCol int, hasCol, forward, inclusive bool) (idx int, wrapped bool) {
	n := len(matches)
	if n == 0 {
		return -1, false
	}
	if !inclusive && curIdx >= 0 && curIdx < n {
		cur := matches[curIdx]
		if cur.line == curLine && (!hasCol || cur.col == curCol) {
			if forward {
				if curIdx+1 < n {
					return curIdx + 1, false
				}
				return 0, true
			}
			if curIdx-1 >= 0 {
				return curIdx - 1, false
			}
			return n - 1, true
		}
	}

	if forward {
		for i, mt := range matches {
			if mt.line > curLine {
				return i, false
			}
			if mt.line == curLine {
				if !hasCol || (inclusive && mt.col >= curCol) || (!inclusive && mt.col > curCol) {
					return i, false
				}
			}
		}
		return 0, true
	}

	for i := n - 1; i >= 0; i-- {
		mt := matches[i]
		if mt.line < curLine {
			return i, false
		}
		if mt.line == curLine {
			if !hasCol || (inclusive && mt.col <= curCol) || (!inclusive && mt.col < curCol) {
				return i, false
			}
		}
	}
	return n - 1, true
}

// refreshMatches recomputes all matches after an editor buffer mutation.
func (v *viewer) refreshMatches() {
	if v == nil || v.searchQuery == "" {
		return
	}
	v.matches = findViewerMatches(v.lines, v.searchQuery, v.searchCase)
	if len(v.matches) == 0 {
		v.matchIdx = -1
		return
	}
	if v.matchIdx >= len(v.matches) {
		v.matchIdx = len(v.matches) - 1
	}
}

func (v *viewer) searchDialogButtonsPopup() *popup {
	return &popup{
		kind:       popButtons,
		buttons:    []string{"Search", "Cancel"},
		btnHotkeys: []rune{'s', 'c'},
		sel:        v.search.btnSel,
	}
}

func (v *viewer) helpPopup() *popup {
	return &popup{
		kind:      popInfo,
		title:     "Viewer / Editor Keys",
		alignLeft: true,
		body: []string{
			"Up/Dn, PgUp/PgDn   Scroll / move cursor",
			"Home / End         Start/End (view) or line ends (edit)",
			"g / G, Space, j/k  Navigate (view mode)",
			"F7, Ctrl+F, /      Search forward (? backward in view)",
			"n / N              Next / Prev match (view mode)",
			"F8 / F6, Shift+F7  Next / Prev match (view & edit)",
			"Ctrl+N / Ctrl+P    Next / Prev match (view & edit)",
			"F2, Ctrl+S         Save file (edit mode)",
			"F3, F10, Esc, q    Close viewer / editor",
		},
		buttons: []string{"OK"},
		sel:     0,
	}
}

// openViewerSearch opens the modal Search dialog inside the viewer/editor.
// When overrideDir is true, backward replaces the remembered direction
// (used by '/' and '?' in read-only view mode).
func (m *model) openViewerSearch(overrideDir, backward bool) {
	v := m.viewer
	if v == nil {
		return
	}
	query := v.searchQuery
	caseSens := v.searchCase
	back := v.searchBackward
	if query == "" {
		query = m.lastViewerSearch.query
		caseSens = m.lastViewerSearch.caseSensitive
		back = m.lastViewerSearch.backward
	}
	if overrideDir {
		back = backward
	}
	v.search = viewerSearchDialog{
		open:          true,
		buf:           []rune(query),
		replaceOnType: len(query) > 0,
		caseSensitive: caseSens,
		backward:      back,
		focus:         vsFocusInput,
		btnSel:        0,
	}
	m.message = ""
}

// viewerSearchKey handles keyboard input while the viewer Search dialog is open.
func (m *model) viewerSearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	v := m.viewer
	sd := &v.search
	s := msg.String()

	switch s {
	case "esc":
		sd.open = false
		return m, nil
	case "alt+c":
		sd.caseSensitive = !sd.caseSensitive
		return m, nil
	case "alt+b":
		sd.backward = !sd.backward
		return m, nil
	case "tab":
		sd.focus = (sd.focus + 1) % vsFocusCount
		sd.replaceOnType = false
		return m, nil
	case "shift+tab":
		sd.focus = (sd.focus + vsFocusCount - 1) % vsFocusCount
		sd.replaceOnType = false
		return m, nil
	case "down":
		sd.focus = (sd.focus + 1) % vsFocusCount
		sd.replaceOnType = false
		return m, nil
	case "up":
		sd.focus = (sd.focus + vsFocusCount - 1) % vsFocusCount
		sd.replaceOnType = false
		return m, nil
	}

	switch sd.focus {
	case vsFocusInput:
		switch s {
		case "ctrl+u":
			sd.buf = nil
			sd.replaceOnType = false
			return m, nil
		}
		switch msg.Type {
		case tea.KeyRunes:
			if msg.Alt {
				return m, nil
			}
			if sd.replaceOnType {
				sd.buf = nil
				sd.replaceOnType = false
			}
			for _, r := range msg.Runes {
				if r >= 0x20 {
					sd.buf = append(sd.buf, r)
				}
			}
		case tea.KeySpace:
			if sd.replaceOnType {
				sd.buf = nil
				sd.replaceOnType = false
			}
			sd.buf = append(sd.buf, ' ')
		case tea.KeyBackspace:
			sd.replaceOnType = false
			if len(sd.buf) > 0 {
				sd.buf = sd.buf[:len(sd.buf)-1]
			}
		case tea.KeyEnter:
			return m.commitViewerSearch()
		}

	case vsFocusCase:
		switch s {
		case " ":
			sd.caseSensitive = !sd.caseSensitive
		case "right", "l":
			sd.focus = vsFocusBack
		case "enter":
			return m.commitViewerSearch()
		}

	case vsFocusBack:
		switch s {
		case " ":
			sd.backward = !sd.backward
		case "left", "h":
			sd.focus = vsFocusCase
		case "enter":
			return m.commitViewerSearch()
		}

	case vsFocusButtons:
		switch s {
		case "left", "h":
			if sd.btnSel > 0 {
				sd.btnSel--
			}
		case "right", "l":
			if sd.btnSel < 1 {
				sd.btnSel++
			}
		case "enter":
			if sd.btnSel == 0 {
				return m.commitViewerSearch()
			}
			sd.open = false
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 && !msg.Alt {
				switch unicode.ToLower(msg.Runes[0]) {
				case 's':
					sd.btnSel = 0
					return m.commitViewerSearch()
				case 'c':
					sd.open = false
				}
			}
		}
	}
	return m, nil
}

func (m *model) commitViewerSearch() (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil {
		return m, nil
	}
	query := string(v.search.buf)
	caseSens := v.search.caseSensitive
	back := v.search.backward
	v.search.open = false
	m.runViewerSearch(query, caseSens, back)
	return m, nil
}

// runViewerSearch executes a new search in the active viewer/editor.
// An empty query clears active match highlights.
func (m *model) runViewerSearch(query string, caseSensitive, backward bool) {
	v := m.viewer
	if v == nil {
		return
	}
	if query == "" {
		v.searchQuery = ""
		v.matches = nil
		v.matchIdx = -1
		m.message = ""
		return
	}
	v.searchQuery = query
	v.searchCase = caseSensitive
	v.searchBackward = backward
	m.lastViewerSearch = viewerSearchHistory{
		query:         query,
		caseSensitive: caseSensitive,
		backward:      backward,
	}
	v.matches = findViewerMatches(v.lines, query, caseSensitive)
	if len(v.matches) == 0 {
		v.matchIdx = -1
		m.message = "not found: " + query
		return
	}
	idx, wrapped := nextViewerMatchIndex(v.matches, -1, v.cursor, m.cursorCol, v.rw, !backward, true)
	m.viewerJumpToMatch(idx, wrapped)
}

// viewerSeedFindMatch pre-populates viewer search highlights when a
// file is opened from an Alt+F7 content-search hit.
func (m *model) viewerSeedFindMatch(query string, caseSensitive bool, jumpLine int) {
	v := m.viewer
	if v == nil || query == "" {
		return
	}
	v.searchQuery = query
	v.searchCase = caseSensitive
	v.searchBackward = false
	v.matches = findViewerMatches(v.lines, query, caseSensitive)
	if len(v.matches) == 0 {
		v.matchIdx = -1
		return
	}
	targetLine := 0
	if jumpLine > 0 {
		targetLine = jumpLine - 1
	}
	idx, _ := nextViewerMatchIndex(v.matches, -1, targetLine, 0, false, true, true)
	m.viewerJumpToMatch(idx, false)
}

// viewerRepeatMatch repeats the active search in its own direction
// (reverse=false, e.g. 'n' / Shift+F7) or the opposite direction
// (reverse=true, e.g. 'N').
func (m *model) viewerRepeatMatch(reverse bool) {
	v := m.viewer
	if v == nil {
		return
	}
	back := v.searchBackward
	if v.searchQuery == "" && m.lastViewerSearch.query != "" {
		back = m.lastViewerSearch.backward
	}
	forward := !back
	if reverse {
		forward = !forward
	}
	m.viewerStepMatch(forward)
}

// viewerStepMatch jumps to the next (forward=true) or previous
// (forward=false) match, reusing the session's last search query if
// this viewer instance hasn't searched yet.
func (m *model) viewerStepMatch(forward bool) {
	v := m.viewer
	if v == nil {
		return
	}
	if v.searchQuery == "" {
		if m.lastViewerSearch.query == "" {
			m.message = "no search pattern (F7 or / to search)"
			return
		}
		v.searchQuery = m.lastViewerSearch.query
		v.searchCase = m.lastViewerSearch.caseSensitive
		v.searchBackward = m.lastViewerSearch.backward
		v.matches = findViewerMatches(v.lines, v.searchQuery, v.searchCase)
		v.matchIdx = -1
	}
	if len(v.matches) == 0 {
		v.matchIdx = -1
		m.message = "not found: " + v.searchQuery
		return
	}
	idx, wrapped := nextViewerMatchIndex(v.matches, v.matchIdx, v.cursor, m.cursorCol, v.rw, forward, false)
	m.viewerJumpToMatch(idx, wrapped)
}

// viewerJumpToMatch moves the viewer/editor cursor and viewport to
// matches[idx], keeping the match visible both vertically and horizontally.
func (m *model) viewerJumpToMatch(idx int, wrapped bool) {
	v := m.viewer
	if v == nil || idx < 0 || idx >= len(v.matches) {
		return
	}
	mt := v.matches[idx]
	v.matchIdx = idx
	v.cursor = mt.line
	if v.rw {
		m.cursorCol = mt.col
	}

	h := m.viewerContentHeight()
	if v.cursor < v.offset || v.cursor >= v.offset+h {
		v.offset = v.cursor - h/3
		if v.offset < 0 {
			v.offset = 0
		}
		if maxOff := len(v.lines) - h; maxOff >= 0 && v.offset > maxOff {
			v.offset = maxOff
		}
	}
	m.ensureViewerMatchVisible(mt)

	if wrapped {
		m.message = fmt.Sprintf("wrapped (%d/%d)", idx+1, len(v.matches))
	} else {
		m.message = ""
	}
}

// ensureViewerMatchVisible adjusts v.colOffset so the match span on the
// current line fits within the screen width.
func (m *model) ensureViewerMatchVisible(mt viewerMatch) {
	v := m.viewer
	if v == nil || mt.line < 0 || mt.line >= len(v.lines) {
		return
	}
	w := m.screenWidth()
	if w <= 1 {
		return
	}
	runes := []rune(v.lines[mt.line])
	if mt.col < v.colOffset {
		v.colOffset = mt.col
	}
	if v.colOffset < 0 {
		v.colOffset = 0
	}
	matchEnd := min(mt.col+mt.len, len(runes))

	spanWidth := func(start int) int {
		vis := 0
		for i := start; i < matchEnd; i++ {
			vis += viewerRuneCellWidth(runes[i])
		}
		return vis
	}

	limit := max(1, w-1)
	if spanWidth(v.colOffset) > limit {
		// Position the match near the left edge with a small context margin.
		target := max(0, mt.col-8)
		for target < mt.col && spanWidth(target) > limit {
			target++
		}
		v.colOffset = target
	}
}

func viewerRuneCellWidth(r rune) int {
	if r == '\t' {
		return 4
	}
	rw := runewidth.RuneWidth(sanitizeDisplayRune(r))
	if rw <= 0 {
		return 1
	}
	return rw
}

// buildViewerSearchDialogLayout renders the Turbo Vision Search dialog
// composited over the viewer/editor and returns its hit-test geometry.
func (m *model) buildViewerSearchDialogLayout(maxScreenW int) ([]string, int, viewerSearchHitLayout) {
	v := m.viewer
	sd := v.search
	t := m.theme
	base := t.DialogBase

	maxInner := maxScreenW - 6
	if maxInner < 20 {
		maxInner = max(8, maxScreenW-2)
	}
	innerW := 46
	if innerW > maxInner {
		innerW = maxInner
	}

	hit := viewerSearchHitLayout{
		innerW:   innerW,
		outerW:   innerW + 2,
		inputRow: -1,
		caseRow:  -1,
		backRow:  -1,
		btnRow:   -1,
	}

	var lines []string
	lines = append(lines, "") // top breathing room
	lines = append(lines, "  "+fit("Search for:", max(1, innerW-4))+"  ")

	fieldW := max(4, innerW-4)
	inputText := string(sd.buf)
	if sd.focus == vsFocusInput {
		inputText += "_"
	}
	field := t.DialogInput + fitLeft(inputText, fieldW) + base
	hit.inputRow = 1 + len(lines)
	lines = append(lines, centerVis(field, innerW))
	lines = append(lines, "")

	renderCheck := func(label string, checked, focused bool) (string, int) {
		box := "[ ]"
		if checked {
			box = "[×]"
		}
		txt := " " + box + " " + label + " "
		w := runewidth.StringWidth(txt)
		if focused {
			return t.DialogBtnSel + txt + base, w
		}
		return txt, w
	}

	caseStr, caseW := renderCheck("Case sensitive", sd.caseSensitive, sd.focus == vsFocusCase)
	backStr, backW := renderCheck("Backward", sd.backward, sd.focus == vsFocusBack)

	if innerW >= 2+caseW+2+backW+2 {
		hit.caseRow = 1 + len(lines)
		hit.caseX0 = 1 + 2
		hit.caseX1 = hit.caseX0 + caseW
		hit.backRow = hit.caseRow
		hit.backX0 = hit.caseX1 + 2
		hit.backX1 = hit.backX0 + backW
		lines = append(lines, "  "+caseStr+"  "+backStr)
	} else {
		hit.caseRow = 1 + len(lines)
		hit.caseX0 = 1 + 2
		hit.caseX1 = hit.caseX0 + caseW
		lines = append(lines, "  "+caseStr)
		hit.backRow = 1 + len(lines)
		hit.backX0 = 1 + 2
		hit.backX1 = hit.backX0 + backW
		lines = append(lines, "  "+backStr)
	}

	lines = append(lines, "")
	btnPop := v.searchDialogButtonsPopup()
	focusBtn := -1
	if sd.focus == vsFocusButtons {
		focusBtn = sd.btnSel
	}
	btnRow := m.renderButtonsRange(btnPop, 0, len(btnPop.buttons), focusBtn, base)
	hit.btnRow = 1 + len(lines)
	lines = append(lines, centerVis(btnRow, innerW))
	lines = append(lines, "") // bottom breathing room

	box := m.renderDialogBox("Search", lines, innerW, false)
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// viewerSearchMouse handles mouse clicks inside the viewer Search dialog.
func (m *model) viewerSearchMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil || !v.search.open {
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildViewerSearchDialogLayout(w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	boxRow := msg.Y - top
	boxX := msg.X - left

	if boxRow == hit.inputRow && boxX >= 1 && boxX < hit.outerW-1 {
		v.search.focus = vsFocusInput
		v.search.replaceOnType = false
		return m, nil
	}
	if boxRow == hit.caseRow && boxX >= hit.caseX0 && boxX < hit.caseX1 {
		v.search.focus = vsFocusCase
		v.search.caseSensitive = !v.search.caseSensitive
		return m, nil
	}
	if boxRow == hit.backRow && boxX >= hit.backX0 && boxX < hit.backX1 {
		v.search.focus = vsFocusBack
		v.search.backward = !v.search.backward
		return m, nil
	}
	if boxRow == hit.btnRow {
		btnPop := v.searchDialogButtonsPopup()
		if btnIdx := buttonRowHit(btnPop.buttons, 0, len(btnPop.buttons), left, hit.innerW, msg.X); btnIdx >= 0 {
			v.search.focus = vsFocusButtons
			v.search.btnSel = btnIdx
			if btnIdx == 0 {
				return m.commitViewerSearch()
			}
			v.search.open = false
			return m, nil
		}
	}
	return m, nil
}
