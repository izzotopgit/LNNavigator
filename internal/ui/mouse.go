package ui

import (
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

const (
	mouseWheelStep    = 3
	doubleClickWindow = 500 * time.Millisecond
)

// formRowHit maps a dialog-box-relative row to a form focus constant.
type formRowHit struct {
	boxRow int
	focus  int
}

// dialogHitLayout records the exact box-relative coordinates emitted by
// dialog builders so mouse hit-testing never drifts from rendering.
type dialogHitLayout struct {
	innerW        int
	outerW        int
	outerH        int
	inputRow      int
	saveRow       int
	savePassRow   int
	radioStartRow int
	radioTwoCol   bool
	btnRows       []int
	formRows      []formRowHit
	cancelRow     int
}

func newDialogHitLayout() dialogHitLayout {
	return dialogHitLayout{
		inputRow:      -1,
		saveRow:       -1,
		savePassRow:   -1,
		radioStartRow: -1,
		cancelRow:     -1,
	}
}

func (m *model) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// handleMouse routes all tea.MouseMsg events according to the active
// modal stack: viewer -> popup -> top menu -> busy progress -> panels.
func (m *model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Action == tea.MouseActionRelease {
		m.dragScrollActive = false
		return m, nil
	}

	if msg.Action == tea.MouseActionMotion {
		if m.dragScrollActive && m.viewer == nil && m.pop == nil && m.menu == nil && !m.busy {
			if m.dragScrollPanel == 0 || m.dragScrollPanel == 1 {
				lh := m.listHeight()
				m.scrollPanelToRow(m.panels[m.dragScrollPanel], msg.Y-3, lh)
			}
		}
		return m, nil
	}

	// Any non-motion click/wheel cancels an active scrollbar drag.
	m.dragScrollActive = false

	w := m.screenWidth()
	h := m.screenHeight()
	if msg.X < 0 || msg.Y < 0 || msg.X >= w || msg.Y >= h {
		return m, nil
	}

	if m.viewer != nil {
		return m.viewerMouse(msg, w, h)
	}
	if m.pop != nil {
		return m.popupMouse(msg, w, h)
	}
	if m.menu != nil {
		return m.menuMouse(msg, w, h)
	}
	if m.busy {
		return m.busyMouse(msg, w, h)
	}
	return m.mainMouse(msg, w, h)
}

// menuBarHit returns the index of the top-level menu group on row 0 at
// column x, or -1 if x is outside all menu titles.
func menuBarHit(x, w int) int {
	offs := menuBarOffsets()
	for i, g := range menuGroups {
		left := offs[i]
		right := left + len(g.title) + 2
		if right > w {
			break
		}
		if x >= left && x < right {
			return i
		}
	}
	return -1
}

// keyBarHit returns the slot index (0..n-1) on the bottom F-key bar at
// column x, matching keyBarRow's exact slot width distribution.
func keyBarHit(x, w, n int) int {
	if x < 0 || x >= w || w <= 0 || n <= 0 {
		return -1
	}
	used := 0
	for i := 0; i < n; i++ {
		slotW := (w - used) / (n - i)
		if slotW <= 0 {
			break
		}
		if x >= used && x < used+slotW {
			return i
		}
		used += slotW
	}
	return n - 1
}

// buttonRowHit returns the index into buttons for screen column x on a
// rendered button row spanning buttons[from:to], or -1 if none was hit.
func buttonRowHit(buttons []string, from, to, dlgLeft, innerW, x int) int {
	if from < 0 || to > len(buttons) || from >= to {
		return -1
	}
	totalW := 0
	for i := from; i < to; i++ {
		if i > from {
			totalW += 2
		}
		totalW += runewidth.StringWidth(buttons[i]) + 4
	}
	padL := (innerW - totalW) / 2
	if padL < 0 {
		padL = 0
	}
	curX := dlgLeft + 1 + padL
	for i := from; i < to; i++ {
		bw := runewidth.StringWidth(buttons[i]) + 4
		if x >= curX && x < curX+bw {
			return i
		}
		curX += bw + 2
	}
	return -1
}

// popupButtonHit tests x,y against all rendered button rows of popup p.
func popupButtonHit(p *popup, hit dialogHitLayout, dlgTop, dlgLeft, x, y int) int {
	if len(p.buttons) == 0 || len(hit.btnRows) == 0 {
		return -1
	}
	if p.btnRowBreak > 0 && p.btnRowBreak < len(p.buttons) && len(hit.btnRows) >= 2 {
		if y == dlgTop+hit.btnRows[0] {
			return buttonRowHit(p.buttons, 0, p.btnRowBreak, dlgLeft, hit.innerW, x)
		}
		if y == dlgTop+hit.btnRows[1] {
			return buttonRowHit(p.buttons, p.btnRowBreak, len(p.buttons), dlgLeft, hit.innerW, x)
		}
		return -1
	}
	if y == dlgTop+hit.btnRows[0] {
		return buttonRowHit(p.buttons, 0, len(p.buttons), dlgLeft, hit.innerW, x)
	}
	return -1
}

// mainMouse handles mouse events on the two-panel file manager screen.
func (m *model) mainMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	lh := m.listHeight()
	lw := w / 2
	panelIdx := 0
	panelLeft := 0
	pw := lw
	if msg.X >= lw {
		panelIdx = 1
		panelLeft = lw
		pw = w - lw
	}

	// Scroll wheel scrolls whichever panel is under the pointer.
	if msg.Button == tea.MouseButtonWheelUp {
		m.panels[panelIdx].move(-mouseWheelStep, lh)
		return m, nil
	}
	if msg.Button == tea.MouseButtonWheelDown {
		m.panels[panelIdx].move(mouseWheelStep, lh)
		return m, nil
	}

	if msg.Action != tea.MouseActionPress {
		return m, nil
	}

	// Mouse back/forward side buttons navigate directory history.
	if msg.Button == tea.MouseButtonBackward {
		m.active = panelIdx
		m.lastClickTime = time.Time{}
		m.histNav(true)
		return m, nil
	}
	if msg.Button == tea.MouseButtonForward {
		m.active = panelIdx
		m.lastClickTime = time.Time{}
		m.histNav(false)
		return m, nil
	}

	// Right-click on a panel entry row toggles its selection tag.
	if msg.Button == tea.MouseButtonRight {
		m.lastClickTime = time.Time{}
		if msg.Y >= 3 && msg.Y < 3+lh {
			p := m.panels[panelIdx]
			px := msg.X - panelLeft
			m.active = panelIdx
			if px >= 1 && px <= pw-2 {
				if idx, ok := panelEntryAt(p, pw-2, px-1, msg.Y-3, lh); ok && idx >= 0 && idx < len(p.entries) {
					p.cursor = idx
					p.ensureVisible(lh)
					if p.canTag() {
						p.toggleTagAt(idx)
						m.message = ""
					} else {
						m.message = "cannot tag items here"
					}
				}
			}
		}
		return m, nil
	}

	if msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Row 0: top menu bar.
	if msg.Y == 0 {
		m.lastClickTime = time.Time{}
		m.cancelCmdLine()
		if gIdx := menuBarHit(msg.X, w); gIdx >= 0 {
			m.openMenu(gIdx)
		}
		return m, nil
	}

	// Bottom row: 10-slot DN F-key bar.
	if msg.Y == h-1 {
		m.lastClickTime = time.Time{}
		m.cancelCmdLine()
		return m.triggerMainKeyBar(keyBarHit(msg.X, w, len(mainKeyBarSlots)))
	}

	// Command / status bar row: left click focuses the bottom prompt.
	if msg.Y == h-2 {
		m.lastClickTime = time.Time{}
		m.focusCmdLine()
		return m, nil
	}

	if m.cmd.focused {
		m.cancelCmdLine()
	}

	p := m.panels[panelIdx]
	px := msg.X - panelLeft

	// Row 1 (panel top border) or footer/bottom rows: activate panel.
	if msg.Y == 1 || msg.Y >= 3+lh {
		m.active = panelIdx
		m.lastClickTime = time.Time{}
		return m, nil
	}

	// Row 2: panel column headers -> activate panel and sort by column.
	if msg.Y == 2 {
		m.active = panelIdx
		m.lastClickTime = time.Time{}
		if !p.netBrowse && !p.isSMBShares() && px >= 1 && px <= pw-2 {
			if mode, ok := panelHeaderSortMode(p, pw-2, px-1); ok {
				m.setSortMode(mode)
			}
		}
		return m, nil
	}

	// Rows 3..3+lh-1: entry list or right-edge scrollbar.
	row := msg.Y - 3
	if px == pw-1 && len(p.entries) > p.pageSize(lh) && lh > 1 {
		m.active = panelIdx
		m.lastClickTime = time.Time{}
		m.dragScrollActive = true
		m.dragScrollPanel = panelIdx
		m.scrollPanelToRow(p, row, lh)
		return m, nil
	}

	m.active = panelIdx
	if px < 1 || px > pw-2 {
		m.lastClickTime = time.Time{}
		return m, nil
	}

	idx, ok := panelEntryAt(p, pw-2, px-1, row, lh)
	if !ok || idx < 0 || idx >= len(p.entries) {
		m.lastClickTime = time.Time{}
		return m, nil
	}

	now := m.nowTime()
	isDouble := !m.lastClickTime.IsZero() &&
		m.lastClickPanel == panelIdx &&
		m.lastClickIdx == idx &&
		now.Sub(m.lastClickTime) >= 0 &&
		now.Sub(m.lastClickTime) <= doubleClickWindow

	p.cursor = idx
	p.ensureVisible(lh)

	if isDouble {
		m.lastClickTime = time.Time{}
		return m.activateSelected(true)
	}

	m.lastClickTime = now
	m.lastClickPanel = panelIdx
	m.lastClickIdx = idx
	return m, nil
}

// scrollPanelToRow jumps a panel's cursor proportionally to scrollbar row.
func (m *model) scrollPanelToRow(p *panel, row, lh int) {
	n := len(p.entries)
	if n <= 1 || lh <= 1 {
		return
	}
	if row < 0 {
		row = 0
	}
	if row >= lh {
		row = lh - 1
	}
	p.cursor = row * (n - 1) / (lh - 1)
	p.ensureVisible(lh)
}

// panelHeaderSortMode maps an inner column offset ix on the panel header
// row to its corresponding sort mode.
func panelHeaderSortMode(p *panel, iw, ix int) (int, bool) {
	lay := p.layout(iw)
	if !lay.ok || lay.brief {
		return sortByName, true
	}
	if ix < 0 || ix >= iw {
		return 0, false
	}
	if ix < lay.nameW {
		return sortByName, true
	}
	pos := lay.nameW + 1 // skip │ divider
	if lay.extW > 0 {
		if ix == lay.nameW {
			return 0, false
		}
		if ix < pos+lay.extW {
			return sortByExt, true
		}
		pos += lay.extW + 1
	}
	if ix == pos-1 {
		return 0, false
	}
	if ix < pos+lay.sizeW {
		return sortBySize, true
	}
	pos += lay.sizeW + 1
	if ix == pos-1 {
		return 0, false
	}
	if ix < pos+lay.dateW {
		return sortByDate, true
	}
	return 0, false
}

// panelEntryAt resolves inner panel coordinates (ix, row) to an entry
// index, handling both single-column views and 3-column DN Brief view.
func panelEntryAt(p *panel, iw, ix, row, lh int) (int, bool) {
	if row < 0 || row >= lh || ix < 0 || ix >= iw {
		return -1, false
	}
	if !p.netBrowse {
		lay := p.layout(iw)
		if lay.ok && lay.brief {
			c0End := lay.briefW[0]
			c1Start := c0End + 1
			c1End := c1Start + lay.briefW[1]
			c2Start := c1End + 1
			col := -1
			switch {
			case ix < c0End:
				col = 0
			case ix >= c1Start && ix < c1End:
				col = 1
			case ix >= c2Start:
				col = 2
			default:
				return -1, false // clicked on a │ divider
			}
			return p.offset + col*lh + row, true
		}
	}
	return p.offset + row, true
}

// triggerMainKeyBar dispatches a click on bottom F-key bar slot 0..9.
func (m *model) triggerMainKeyBar(slot int) (tea.Model, tea.Cmd) {
	switch slot {
	case 0:
		m.openHelpPopup()
	case 1:
		m.cycleSort()
	case 2:
		return m.openViewer(false)
	case 3:
		return m.openViewer(true)
	case 4:
		return m, m.startCopy()
	case 5:
		return m.startMove()
	case 6:
		return m.startMkdir()
	case 7:
		return m.startDelete()
	case 8:
		m.openMenu(0)
	case 9:
		m.prepareQuit()
		return m, tea.Quit
	}
	return m, nil
}

// menuMouse handles clicks and wheel scrolling while the F9 menu is open.
func (m *model) menuMouse(msg tea.MouseMsg, w, _ int) (tea.Model, tea.Cmd) {
	ms := m.menu
	if ms == nil || ms.barIdx < 0 || ms.barIdx >= len(menuGroups) {
		m.menu = nil
		return m, nil
	}

	pBox, pTop, pLeft, pOuterW := m.menuDropdownBox(ms.barIdx, ms.itemIdx, w)

	if ms.subOpen && len(ms.subItems) > 0 {
		sBox, sTop, sLeft, sOuterW, sMaxVis := m.subMenuDropdownBox(ms, pLeft, pOuterW, w)
		inSub := msg.X >= sLeft && msg.X < sLeft+sOuterW && msg.Y >= sTop && msg.Y < sTop+len(sBox)
		if msg.Button == tea.MouseButtonWheelUp {
			if inSub {
				ms.subIdx = moveMenuEntry(ms.subItems, ms.subIdx, -1)
				m.ensureSubVisible(ms)
			}
			return m, nil
		}
		if msg.Button == tea.MouseButtonWheelDown {
			if inSub {
				ms.subIdx = moveMenuEntry(ms.subItems, ms.subIdx, 1)
				m.ensureSubVisible(ms)
			}
			return m, nil
		}
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft && inSub {
			relY := msg.Y - sTop
			if relY == 0 {
				if ms.subOffset > 0 {
					ms.subOffset--
					if ms.subIdx >= ms.subOffset+sMaxVis {
						ms.subIdx = ms.subOffset + sMaxVis - 1
					}
				}
				return m, nil
			}
			if relY == len(sBox)-1 {
				maxOff := max(0, len(ms.subItems)-sMaxVis)
				if ms.subOffset < maxOff {
					ms.subOffset++
					if ms.subIdx < ms.subOffset {
						ms.subIdx = ms.subOffset
					}
				}
				return m, nil
			}
			idx := ms.subOffset + (relY - 1)
			if idx >= 0 && idx < len(ms.subItems) && !ms.subItems[idx].sep {
				ms.subIdx = idx
				if action := ms.subItems[idx].run; action != nil {
					m.menu = nil
					return action(m)
				}
			}
			return m, nil
		}
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Row 0: switch to another top-level menu or toggle close.
	if msg.Y == 0 {
		gIdx := menuBarHit(msg.X, w)
		if gIdx < 0 || gIdx == ms.barIdx {
			m.menu = nil
			return m, nil
		}
		ms.barIdx = gIdx
		ms.itemIdx = firstMenuItem(gIdx)
		ms.closeSubmenu()
		return m, nil
	}

	// Parent dropdown box.
	if msg.X >= pLeft && msg.X < pLeft+pOuterW && msg.Y >= pTop && msg.Y < pTop+len(pBox) {
		relY := msg.Y - pTop
		items := menuGroups[ms.barIdx].items
		idx := relY - 1
		if idx >= 0 && idx < len(items) && !items[idx].sep {
			ms.itemIdx = idx
			if items[idx].subItems != nil {
				m.openSubmenu(ms)
				return m, nil
			}
			if action := items[idx].run; action != nil {
				m.menu = nil
				return action(m)
			}
		}
		return m, nil
	}

	// Click outside all menu boxes closes the menu.
	m.menu = nil
	return m, nil
}

// busyMouse allows cancelling a running background op by clicking its
// "Esc: Cancel" line in the progress dialog.
func (m *model) busyMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildProgressBoxLayout(w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	if hit.cancelRow >= 0 && msg.Y == top+hit.cancelRow && msg.X >= left+1 && msg.X < left+hit.outerW-1 {
		m.cancelOp()
	}
	return m, nil
}

// popupMouse routes clicks and wheel scrolling to the active dialog.
func (m *model) popupMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	p := m.pop
	if p == nil {
		return m, nil
	}

	switch p.kind {
	case popQuickConnect:
		return m.quickConnectMouse(msg, p, w, h)
	case popSMBCreds:
		return m.smbCredsMouse(msg, p, w, h)
	case popSMBQuickConnect:
		return m.smbQuickConnectMouse(msg, p, w, h)
	case popFTPCreds:
		return m.ftpCredsMouse(msg, p, w, h)
	case popFTPQuickConnect:
		return m.ftpQuickConnectMouse(msg, p, w, h)
	case popS3Creds:
		return m.s3CredsMouse(msg, p, w, h)
	case popS3QuickConnect:
		return m.s3QuickConnectMouse(msg, p, w, h)
	case popFind:
		return m.findMouse(msg, p, w, h)
	case popSettings:
		return m.handleSettingsMouse(msg, w, h)
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	_, _, hit := m.buildDialogPopupLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	switch p.kind {
	case popInput, popPassword:
		hasCheckbox := (p.kind == popPassword && p.canSave) || (p.kind == popInput && p.checkLabel != "")
		if hasCheckbox && inInnerX {
			if hit.inputRow >= 0 && boxRow == hit.inputRow {
				p.focusSave = false
			} else if hit.saveRow >= 0 && boxRow == hit.saveRow {
				p.focusSave = true
				p.replaceOnType = false
				p.saveChecked = !p.saveChecked
			}
		}

	case popCopyMove:
		if inInnerX && hit.inputRow >= 0 && boxRow == hit.inputRow {
			p.focus = focusInput
			return m, nil
		}
		if inInnerX && hit.radioStartRow >= 0 {
			r := boxRow - hit.radioStartRow
			if hit.radioTwoCol && r >= 0 && r < 3 {
				relX := msg.X - (left + 1)
				const leftColStart = 2
				const leftColW = 21
				const rightColStart = leftColStart + leftColW + 1
				const rightColW = 19
				if relX >= leftColStart && relX < leftColStart+leftColW {
					p.focus = focusRadio
					p.radio = r
					return m, nil
				}
				if relX >= rightColStart && relX < rightColStart+rightColW && r+3 < len(copyMoveOwOptions) {
					p.focus = focusRadio
					p.radio = r + 3
					return m, nil
				}
			} else if !hit.radioTwoCol && r >= 0 && r < len(copyMoveOwOptions) {
				p.focus = focusRadio
				p.radio = r
				return m, nil
			}
		}
		if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
			p.focus = focusButtons
			p.sel = btnIdx
			return m.commitPopup()
		}

	case popButtons:
		if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
			p.sel = btnIdx
			return m.commitPopup()
		}

	case popInfo:
		if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
			m.closePopup()
		}
	}
	return m, nil
}

// quickConnectMouse handles clicks and wheel scrolling in Quick Connect (SSH).
func (m *model) quickConnectMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	qc := p.qc
	if qc == nil {
		return m, nil
	}
	_, _, keyBoxRow, jumpBoxRow, hit := m.buildQuickConnectBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)

	// Handle expanded SSH Key or JumpHost dropdown list first.
	if qc.keyOpen || qc.jumpOpen {
		var (
			items   []string
			selIdx  *int
			open    *bool
			dropIdx *int
			dropOff *int
			boxRow  int
		)
		if qc.keyOpen {
			items, selIdx, open, dropIdx, dropOff, boxRow = qc.keys, &qc.keyIdx, &qc.keyOpen, &qc.keyDropIdx, &qc.keyDropOff, keyBoxRow
		} else {
			items, selIdx, open, dropIdx, dropOff, boxRow = qc.jumps, &qc.jumpIdx, &qc.jumpOpen, &qc.jumpDropIdx, &qc.jumpDropOff, jumpBoxRow
		}
		const maxVis = 6
		ensureDropVisible(len(items), *dropIdx, dropOff, maxVis)
		dTop, dLeft, dOuterW, _, start, end := qcDropdownGeometry(top, left, hit.outerW, boxRow, len(items), dropOff, h, w)
		boxH := (end - start) + 2
		inDrop := msg.X >= dLeft && msg.X < dLeft+dOuterW && msg.Y >= dTop && msg.Y < dTop+boxH

		if msg.Button == tea.MouseButtonWheelUp {
			if inDrop && *dropIdx > 0 {
				*dropIdx--
				ensureDropVisible(len(items), *dropIdx, dropOff, maxVis)
			}
			return m, nil
		}
		if msg.Button == tea.MouseButtonWheelDown {
			if inDrop && *dropIdx < len(items)-1 {
				*dropIdx++
				ensureDropVisible(len(items), *dropIdx, dropOff, maxVis)
			}
			return m, nil
		}
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			if !inDrop {
				*open = false
				return m, nil
			}
			relY := msg.Y - dTop
			if relY == 0 {
				if *dropOff > 0 {
					*dropOff--
				}
				return m, nil
			}
			if relY == boxH-1 {
				if maxOff := max(0, len(items)-maxVis); *dropOff < maxOff {
					*dropOff++
				}
				return m, nil
			}
			idx := start + (relY - 1)
			if idx >= 0 && idx < len(items) {
				*selIdx = idx
				*dropIdx = idx
				*open = false
				qc.errMsg = ""
			}
		}
		return m, nil
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top
	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow != fr.boxRow {
				continue
			}
			qc.focus = fr.focus
			switch fr.focus {
			case qcFocusKey:
				qc.keyOpen = true
				qc.jumpOpen = false
				qc.keyDropIdx = qc.keyIdx
				ensureDropVisible(len(qc.keys), qc.keyDropIdx, &qc.keyDropOff, 6)
			case qcFocusJump:
				qc.jumpOpen = true
				qc.keyOpen = false
				qc.jumpDropIdx = qc.jumpIdx
				ensureDropVisible(len(qc.jumps), qc.jumpDropIdx, &qc.jumpDropOff, 6)
			case qcFocusSave:
				qc.save = !qc.save
				qc.errMsg = ""
			case qcFocusSavePass:
				qc.savePass = !qc.savePass
				qc.errMsg = ""
			}
			return m, nil
		}
	}

	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		qc.focus = qcFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitQuickConnect(p)
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

// smbCredsMouse handles clicks in the SMB Credentials dialog.
func (m *model) smbCredsMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	sc := p.sc
	if sc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildSMBCredsBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				sc.focus = fr.focus
				if fr.focus == scFocusSave {
					sc.save = !sc.save
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		sc.focus = scFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitSMBCreds(sc)
		}
		return m.cancelPopup()
	}
	return m, nil
}

// smbQuickConnectMouse handles clicks in the Quick Connect (SMB) dialog.
func (m *model) smbQuickConnectMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	sqc := p.sqc
	if sqc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildSMBQuickConnectBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				sqc.focus = fr.focus
				if fr.focus == sqcFocusSave {
					sqc.save = !sqc.save
					sqc.errMsg = ""
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		sqc.focus = sqcFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitSMBQuickConnect(sqc)
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

// ftpCredsMouse handles clicks in the FTP Credentials dialog.
func (m *model) ftpCredsMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	fc := p.fc
	if fc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildFTPCredsBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				fc.focus = fr.focus
				if fr.focus == fcFocusSave {
					fc.save = !fc.save
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		fc.focus = fcFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitFTPCreds(fc)
		}
		return m.cancelPopup()
	}
	return m, nil
}

// ftpQuickConnectMouse handles clicks in the Quick Connect (FTP) dialog.
func (m *model) ftpQuickConnectMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	fqc := p.fqc
	if fqc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildFTPQuickConnectBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				fqc.focus = fr.focus
				switch fr.focus {
				case fqcFocusTLS:
					fqc.cycleTLSMode(1)
				case fqcFocusSkipVerify:
					fqc.skipVerify = !fqc.skipVerify
					fqc.errMsg = ""
				case fqcFocusSave:
					fqc.save = !fqc.save
					fqc.errMsg = ""
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		fqc.focus = fqcFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitFTPQuickConnect(fqc)
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

// s3CredsMouse handles clicks in the S3 Credentials dialog.
func (m *model) s3CredsMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	sc := p.s3c
	if sc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildS3CredsBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				sc.focus = fr.focus
				if fr.focus == s3cFocusSave {
					sc.save = !sc.save
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		sc.focus = s3cFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitS3Creds(sc)
		}
		return m.cancelPopup()
	}
	return m, nil
}

// s3QuickConnectMouse handles clicks in the Quick Connect (S3) dialog.
func (m *model) s3QuickConnectMouse(msg tea.MouseMsg, p *popup, w, h int) (tea.Model, tea.Cmd) {
	sqc := p.s3qc
	if sqc == nil || msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	_, _, hit := m.buildS3QuickConnectBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				sqc.focus = fr.focus
				switch fr.focus {
				case s3qcFocusPathStyle:
					sqc.pathStyle = !sqc.pathStyle
					sqc.errMsg = ""
				case s3qcFocusSkipVerify:
					sqc.skipVerify = !sqc.skipVerify
					sqc.errMsg = ""
				case s3qcFocusSave:
					sqc.save = !sqc.save
					sqc.errMsg = ""
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		sqc.focus = s3qcFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitS3QuickConnect(sqc)
		}
		m.closePopup()
		return m, nil
	}
	return m, nil
}

// viewerMouse handles mouse wheel and clicks in the F3/F4 viewer/editor.
func (m *model) viewerMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	v := m.viewer
	if v == nil {
		return m, nil
	}

	if v.confirm {
		if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
			return m, nil
		}
		savePop := v.saveConfirmPopup()
		_, _, hit := m.buildDialogPopupLayout(savePop, w)
		top := max(0, (h-hit.outerH)/2)
		left := max(0, (w-hit.outerW)/2)
		if btnIdx := popupButtonHit(savePop, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
			v.confirmSel = btnIdx
			return m.commitViewerConfirm(btnIdx)
		}
		return m, nil
	}
	if v.search.open {
		return m.viewerSearchMouse(msg, w, h)
	}
	if v.helpOpen {
		if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
			return m, nil
		}
		helpPop := v.helpPopup()
		_, _, hit := m.buildDialogPopupLayout(helpPop, w)
		top := max(0, (h-hit.outerH)/2)
		left := max(0, (w-hit.outerW)/2)
		if btnIdx := popupButtonHit(helpPop, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
			v.helpOpen = false
		}
		return m, nil
	}

	if msg.Button == tea.MouseButtonWheelUp {
		m.message = ""
		m.moveViewer(-mouseWheelStep)
		return m, nil
	}
	if msg.Button == tea.MouseButtonWheelDown {
		m.message = ""
		m.moveViewer(mouseWheelStep)
		return m, nil
	}

	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Bottom F-key bar in viewer/editor.
	if msg.Y == h-1 {
		slot := keyBarHit(msg.X, w, len(viewerKeyBarSlots))
		switch slot {
		case 0:
			v.helpOpen = true
		case 1:
			if v.rw {
				return m.saveViewer()
			}
		case 2, 9:
			return m.viewerEsc()
		case 5:
			m.viewerStepMatch(false)
		case 6:
			m.openViewerSearch(false, false)
		case 7:
			m.viewerStepMatch(true)
		}
		return m, nil
	}

	// Content area: click moves cursor line (and column in edit mode).
	ch := m.viewerContentHeight()
	if msg.Y >= 1 && msg.Y <= ch {
		lineIdx := v.offset + (msg.Y - 1)
		if lineIdx >= 0 && lineIdx < len(v.lines) {
			m.message = ""
			prevLine := v.cursor
			v.cursor = lineIdx
			if v.rw {
				startCol := 0
				if lineIdx == prevLine {
					startCol = v.colOffset
				}
				m.cursorCol = viewerColAtX(v.lines[lineIdx], startCol, msg.X)
			} else if lineIdx != prevLine {
				v.colOffset = 0
			}
			m.moveViewer(0)
		}
	}
	return m, nil
}

// viewerColAtX maps a screen column x on a rendered viewer line (starting
// from rune index start) back to the rune column index for editor clicks.
func viewerColAtX(raw string, start, x int) int {
	runes := []rune(raw)
	if start < 0 {
		start = 0
	}
	if start > len(runes) {
		start = len(runes)
	}
	vis := 0
	for i := start; i < len(runes); i++ {
		cw := 1
		if runes[i] == '\t' {
			cw = 4
		} else {
			dr := sanitizeDisplayRune(runes[i])
			if rw := runewidth.RuneWidth(dr); rw > 0 {
				cw = rw
			}
		}
		if x < vis+cw {
			return i
		}
		vis += cw
	}
	return len(runes)
}
