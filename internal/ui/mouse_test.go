package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func mouseClick(x, y int) tea.MouseMsg {
	return tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft}
}

func mouseRelease(x, y int) tea.MouseMsg {
	return tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionRelease, Button: tea.MouseButtonNone}
}

func mouseDrag(x, y int) tea.MouseMsg {
	return tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft}
}

func mouseWheel(x, y int, up bool) tea.MouseMsg {
	btn := tea.MouseButtonWheelDown
	if up {
		btn = tea.MouseButtonWheelUp
	}
	return tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionPress, Button: btn}
}

// findSubstringInRow locates the visible column of substr in a rendered screen row.
func findSubstringInRow(t *testing.T, row, substr string) int {
	t.Helper()
	plain := stripSGR(row)
	byteIdx := strings.Index(plain, substr)
	if byteIdx < 0 {
		t.Fatalf("%q not found in row %q", substr, plain)
	}
	return len([]rune(plain[:byteIdx]))
}

func TestMousePanelClickDoubleClickAndHistory(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "alpha")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "note.txt"), []byte("hello mouse"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "inside.txt"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(base, base).(*model)
	curTime := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return curTime }
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Entries in base: 0="..", 1="alpha", 2="note.txt".
	// Click row 1 ("alpha") in right panel (x=45, y=4): switches active panel to 1 and selects "alpha".
	drive(m, mouseClick(45, 4))
	if m.active != 1 {
		t.Fatalf("active = %d, want 1", m.active)
	}
	if got := m.panels[1].entries[m.panels[1].cursor].name; got != "alpha" {
		t.Fatalf("right cursor = %q, want alpha", got)
	}

	// Slow second click (>500ms) must NOT enter alpha.
	curTime = curTime.Add(600 * time.Millisecond)
	drive(m, mouseClick(45, 4))
	if m.panels[1].path != base {
		t.Fatalf("slow second click entered dir: path = %q", m.panels[1].path)
	}

	// Fast double-click (200ms) enters alpha.
	curTime = curTime.Add(200 * time.Millisecond)
	drive(m, mouseClick(45, 4))
	if m.panels[1].path != sub {
		t.Fatalf("double-click did not enter alpha: path = %q", m.panels[1].path)
	}

	// Mouse back/forward buttons walk directory history.
	drive(m, tea.MouseMsg{X: 45, Y: 4, Action: tea.MouseActionPress, Button: tea.MouseButtonBackward})
	if m.panels[1].path != base {
		t.Fatalf("MouseButtonBackward path = %q, want %q", m.panels[1].path, base)
	}
	drive(m, tea.MouseMsg{X: 45, Y: 4, Action: tea.MouseActionPress, Button: tea.MouseButtonForward})
	if m.panels[1].path != sub {
		t.Fatalf("MouseButtonForward path = %q, want %q", m.panels[1].path, sub)
	}

	// Double-click ".." (row 0 -> y=3) exits back to base.
	curTime = curTime.Add(time.Second)
	drive(m, mouseClick(45, 3))
	curTime = curTime.Add(150 * time.Millisecond)
	drive(m, mouseClick(45, 3))
	if m.panels[1].path != base {
		t.Fatalf("double-click .. path = %q, want %q", m.panels[1].path, base)
	}

	// Key press between two fast clicks cancels double-click.
	curTime = curTime.Add(time.Second)
	drive(m, mouseClick(5, 5)) // left panel, row 2 ("note.txt")
	if m.active != 0 {
		t.Fatalf("active = %d, want 0", m.active)
	}
	drive(m, tea.KeyMsg{Type: tea.KeyUp})
	curTime = curTime.Add(100 * time.Millisecond)
	drive(m, mouseClick(5, 5))
	if m.viewer != nil {
		t.Fatal("key between clicks should not trigger double-click")
	}

	// Rapid double-click on regular file "note.txt" opens read-only viewer.
	curTime = curTime.Add(150 * time.Millisecond)
	drive(m, mouseClick(5, 5))
	if m.viewer == nil || m.viewer.rw {
		t.Fatalf("viewer = %+v, want read-only viewer on note.txt", m.viewer)
	}
}

func TestMouseBriefViewColumnClicks(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("f%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.setViewMode(viewBrief)

	lh := m.listHeight() // 16
	lw := 50             // left panel width
	lay := m.panels[0].layout(lw - 2)
	if !lay.ok || !lay.brief {
		t.Fatalf("expected brief layout, got %+v", lay)
	}

	// Click column 1, row 2 -> entry index lh + 2.
	col1X := 1 + lay.briefW[0] + 1 + 1
	drive(m, mouseClick(col1X, 3+2))
	if got, want := m.panels[0].cursor, lh+2; got != want {
		t.Fatalf("brief col 1 click cursor = %d, want %d", got, want)
	}

	// Click column 2, row 1 -> entry index 2*lh + 1.
	col2X := 1 + lay.briefW[0] + 1 + lay.briefW[1] + 1 + 1
	drive(m, mouseClick(col2X, 3+1))
	if got, want := m.panels[0].cursor, 2*lh+1; got != want {
		t.Fatalf("brief col 2 click cursor = %d, want %d", got, want)
	}
}

func TestMouseWheelAndScrollbarDrag(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 50; i++ {
		name := fmt.Sprintf("file%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Active panel is 0; wheel down over right panel (x=60) scrolls panel 1 without stealing active focus.
	drive(m, mouseWheel(60, 10, false))
	if m.active != 0 {
		t.Fatalf("wheel changed active panel to %d", m.active)
	}
	if m.panels[1].cursor != mouseWheelStep {
		t.Fatalf("right panel cursor after wheel down = %d, want %d", m.panels[1].cursor, mouseWheelStep)
	}
	drive(m, mouseWheel(60, 10, true))
	if m.panels[1].cursor != 0 {
		t.Fatalf("right panel cursor after wheel up = %d, want 0", m.panels[1].cursor)
	}

	// Click & drag left panel right-edge scrollbar (x=39, rows 3..3+lh-1).
	lh := m.listHeight()
	drive(m, mouseClick(39, 3+lh-1))
	if !m.dragScrollActive || m.dragScrollPanel != 0 {
		t.Fatalf("expected dragScrollActive on panel 0")
	}
	if want := len(m.panels[0].entries) - 1; m.panels[0].cursor != want {
		t.Fatalf("scrollbar bottom click cursor = %d, want %d", m.panels[0].cursor, want)
	}

	// Drag to top of scrollbar.
	drive(m, mouseDrag(39, 3))
	if m.panels[0].cursor != 0 {
		t.Fatalf("scrollbar top drag cursor = %d, want 0", m.panels[0].cursor)
	}

	// Release ends drag so subsequent motion does nothing.
	drive(m, mouseRelease(39, 3))
	drive(m, mouseDrag(39, 3+lh-1))
	if m.panels[0].cursor != 0 {
		t.Fatalf("motion after release moved cursor to %d", m.panels[0].cursor)
	}
}

func TestMouseHeaderSortClicks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.setViewMode(viewDetailedExt)

	rows := strings.Split(m.View(), "\n")
	hdrRow := rows[2]
	extX := findSubstringInRow(t, hdrRow, "Ext")
	sizeX := findSubstringInRow(t, hdrRow, "Size")
	dateX := findSubstringInRow(t, hdrRow, "Date")
	nameX := findSubstringInRow(t, hdrRow, "Name")

	drive(m, mouseClick(extX, 2))
	if m.panels[0].sortMode != sortByExt {
		t.Fatalf("sortMode = %d, want sortByExt", m.panels[0].sortMode)
	}
	drive(m, mouseClick(sizeX, 2))
	if m.panels[0].sortMode != sortBySize {
		t.Fatalf("sortMode = %d, want sortBySize", m.panels[0].sortMode)
	}
	drive(m, mouseClick(dateX, 2))
	if m.panels[0].sortMode != sortByDate {
		t.Fatalf("sortMode = %d, want sortByDate", m.panels[0].sortMode)
	}
	drive(m, mouseClick(nameX, 2))
	if m.panels[0].sortMode != sortByName {
		t.Fatalf("sortMode = %d, want sortByName", m.panels[0].sortMode)
	}
}

func TestMouseMenuBarAndSubmenu(t *testing.T) {
	m := NewModel(t.TempDir()).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	rows := strings.Split(m.View(), "\n")
	fileX := findSubstringInRow(t, rows[0], "File")
	panelX := findSubstringInRow(t, rows[0], "Panel")

	// Click "File" on row 0 opens File dropdown (barIdx 0).
	drive(m, mouseClick(fileX, 0))
	if m.menu == nil || m.menu.barIdx != 0 {
		t.Fatalf("menu after clicking File = %+v", m.menu)
	}

	// Click "Panel" switches dropdown to barIdx 1.
	drive(m, mouseClick(panelX, 0))
	if m.menu == nil || m.menu.barIdx != 1 {
		t.Fatalf("menu after clicking Panel = %+v", m.menu)
	}

	// Clicking active "Panel" again closes the menu.
	drive(m, mouseClick(panelX, 0))
	if m.menu != nil {
		t.Fatal("clicking active menu title should close menu")
	}

	// Open File -> click "Settings" (item 8 -> pTop+9) to open cascading submenu,
	// then click "Theme: Classic Blue" (submenu item 5 -> sTop+6).
	drive(m, mouseClick(fileX, 0))
	_, pTop, pLeft, pOuterW := m.menuDropdownBox(m.menu.barIdx, m.menu.itemIdx, 80)
	drive(m, mouseClick(pLeft+3, pTop+9))
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("expected File -> Settings cascading submenu to open")
	}
	_, sTop, sLeft, _, _ := m.subMenuDropdownBox(m.menu, pLeft, pOuterW, 80)
	drive(m, mouseClick(sLeft+3, sTop+6))
	if m.menu != nil {
		t.Fatal("menu should close after clicking submenu item")
	}
	if m.theme.Name != "Classic Blue" {
		t.Fatalf("theme = %q, want Classic Blue", m.theme.Name)
	}

	// Open File -> Settings -> click "Theme: Classic Gray" (submenu item 4 -> sTop+5).
	drive(m, mouseClick(fileX, 0))
	_, pTop, pLeft, pOuterW = m.menuDropdownBox(m.menu.barIdx, m.menu.itemIdx, 80)
	drive(m, mouseClick(pLeft+3, pTop+9))
	_, sTop, sLeft, _, _ = m.subMenuDropdownBox(m.menu, pLeft, pOuterW, 80)
	drive(m, mouseClick(sLeft+3, sTop+5))
	if m.menu != nil {
		t.Fatal("menu should close after clicking submenu item")
	}
	if m.theme.Name != "Classic Gray" {
		t.Fatalf("theme = %q, want Classic Gray", m.theme.Name)
	}

	// Click "Help" on row 0 opens Help dropdown (barIdx 4), clicking "About" opens About popup.
	helpX := findSubstringInRow(t, rows[0], "Help")
	drive(m, mouseClick(helpX, 0))
	if m.menu == nil || m.menu.barIdx != 4 {
		t.Fatalf("menu after clicking Help = %+v", m.menu)
	}
	_, hTop, hLeft, _ := m.menuDropdownBox(m.menu.barIdx, m.menu.itemIdx, 80)
	// Item 0 = Key reference (hTop+1), item 1 = sep (hTop+2), item 2 = About (hTop+3).
	drive(m, mouseClick(hLeft+3, hTop+3))
	if m.menu != nil || m.pop == nil || m.pop.title != "About" {
		t.Fatalf("clicking Help -> About gave menu=%+v pop=%+v", m.menu, m.pop)
	}
	drive(m, keyType(tea.KeyEsc))

	// Clicking outside open menu closes it.
	drive(m, mouseClick(fileX, 0))
	drive(m, mouseClick(5, 20))
	if m.menu != nil {
		t.Fatal("clicking outside should close menu")
	}
}

func TestMouseKeyBarAndPopups(t *testing.T) {
	m, base := setupPanels(t)

	// Click 1Help on bottom row (y=23, x=2).
	drive(m, mouseClick(2, 23))
	if m.pop == nil || m.pop.kind != popInfo {
		t.Fatalf("expected Help popup, got %+v", m.pop)
	}

	// Click [ OK ] in Help popup closes it.
	_, _, hit := m.buildDialogPopupLayout(m.pop, 80)
	top := (24 - hit.outerH) / 2
	left := (80 - hit.outerW) / 2
	drive(m, mouseClick(left+hit.outerW/2, top+hit.btnRows[0]))
	if m.pop != nil {
		t.Fatal("clicking OK should close Help popup")
	}

	// Click 5Copy on bottom row (slot 4 -> x = 4*8 + 2 = 34) opens Copy popup.
	drive(m, mouseClick(34, 23))
	if m.pop == nil || m.pop.kind != popCopyMove {
		t.Fatalf("expected Copy popup, got %+v", m.pop)
	}

	// Click "Overwrite all" radio option (row 1 of radio cluster, left column).
	_, _, hit = m.buildDialogPopupLayout(m.pop, 80)
	top = (24 - hit.outerH) / 2
	left = (80 - hit.outerW) / 2
	drive(m, mouseClick(left+5, top+hit.radioStartRow+1))
	if m.pop.radio != int(owOverwrite) || m.pop.focus != focusRadio {
		t.Fatalf("radio=%d focus=%d, want owOverwrite/focusRadio", m.pop.radio, m.pop.focus)
	}

	// Click [ OK ] button in Copy popup executes the copy.
	rows := strings.Split(m.View(), "\n")
	okX := findSubstringInRow(t, rows[top+hit.btnRows[0]], "OK")
	drive(m, mouseClick(okX, top+hit.btnRows[0]))
	if m.pop != nil {
		t.Fatal("Copy popup should close after clicking OK")
	}
	if _, err := os.Stat(filepath.Join(base, "dst", "hello.txt")); err != nil {
		t.Fatalf("copied file missing after mouse OK: %v", err)
	}

	// Click 8Delete (slot 7 -> x = 7*8 + 2 = 58), click [ No ] -> file preserved.
	drive(m, mouseClick(58, 23))
	if m.pop == nil || m.pop.kind != popButtons {
		t.Fatalf("expected Delete popup, got %+v", m.pop)
	}
	_, _, hit = m.buildDialogPopupLayout(m.pop, 80)
	top = (24 - hit.outerH) / 2
	rows = strings.Split(m.View(), "\n")
	noX := findSubstringInRow(t, rows[top+hit.btnRows[0]], "No")
	drive(m, mouseClick(noX, top+hit.btnRows[0]))
	if _, err := os.Stat(filepath.Join(base, "src", "hello.txt")); err != nil {
		t.Fatalf("file deleted despite clicking No: %v", err)
	}

	// Click 10Quit (slot 9 -> x = 75) quits cleanly.
	_, cmd := m.Update(mouseClick(75, 23))
	if !m.quitting || cmd == nil {
		t.Fatal("clicking 10Quit should quit")
	}
}

func TestMouseQuickConnectFormAndDropdown(t *testing.T) {
	m := NewModel(t.TempDir()).(*model)
	m.sshDir = t.TempDir()
	// Create a dummy key file so the SSH Key dropdown has >1 item.
	if err := os.WriteFile(filepath.Join(m.sshDir, "id_ed25519"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.openQuickConnectDialog()

	_, _, keyBoxRow, _, hit := m.buildQuickConnectBoxLayout(m.pop, 80)
	top := (24 - hit.outerH) / 2
	left := (80 - hit.outerW) / 2

	// Click SSH Key row to open dropdown.
	drive(m, mouseClick(left+15, top+keyBoxRow))
	if !m.pop.qc.keyOpen {
		t.Fatal("clicking SSH Key row should open key dropdown")
	}

	// Click second item ("id_ed25519") inside the expanded dropdown.
	dTop, dLeft, _, _, _, _ := qcDropdownGeometry(top, left, hit.outerW, keyBoxRow, len(m.pop.qc.keys), &m.pop.qc.keyDropOff, 24, 80)
	drive(m, mouseClick(dLeft+3, dTop+2))
	if m.pop.qc.keyOpen {
		t.Fatal("clicking dropdown item should close dropdown")
	}
	if m.pop.qc.keyIdx != 1 {
		t.Fatalf("keyIdx = %d, want 1 (id_ed25519)", m.pop.qc.keyIdx)
	}

	// Click Save connection checkbox toggles qc.save.
	drive(m, mouseClick(left+5, top+hit.saveRow))
	if !m.pop.qc.save {
		t.Fatal("clicking Save connection row should toggle save=true")
	}

	// Click Cancel button closes dialog.
	rows := strings.Split(m.View(), "\n")
	cancelX := findSubstringInRow(t, rows[top+hit.btnRows[0]], "Cancel")
	drive(m, mouseClick(cancelX, top+hit.btnRows[0]))
	if m.pop != nil {
		t.Fatal("clicking Cancel should close Quick Connect dialog")
	}
}

func TestMouseViewerAndEditor(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for i := 0; i < 30; i++ {
		lines = append(lines, fmt.Sprintf("line %02d: abcdef", i))
	}
	fpath := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(fpath, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "doc.txt")

	// Open F4 editor via keybar slot 3 (4Edit -> x=26, y=23).
	drive(m, mouseClick(26, 23))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("expected F4 editor, got %+v", m.viewer)
	}

	// Scroll down with mouse wheel.
	drive(m, mouseWheel(10, 5, false))
	if m.viewer.cursor != mouseWheelStep {
		t.Fatalf("editor cursor after wheel down = %d, want %d", m.viewer.cursor, mouseWheelStep)
	}

	// Click on row y=6 (line index offset+5) at column x=4.
	drive(m, mouseClick(4, 6))
	if m.viewer.cursor != m.viewer.offset+5 {
		t.Fatalf("editor cursor line = %d, want %d", m.viewer.cursor, m.viewer.offset+5)
	}
	if m.cursorCol != 4 {
		t.Fatalf("editor cursorCol = %d, want 4", m.cursorCol)
	}

	// Type a character to mark dirty, then click 3Close (slot 2 -> x=18, y=23).
	drive(m, keyRune('X'))
	if !m.viewer.dirty {
		t.Fatal("expected dirty editor")
	}
	drive(m, mouseClick(18, 23))
	if !m.viewer.confirm {
		t.Fatal("clicking 3Close on dirty file should open Save Changes dialog")
	}

	// Click "No" in Save Changes dialog to discard & close.
	savePop := m.viewer.saveConfirmPopup()
	_, _, hit := m.buildDialogPopupLayout(savePop, 80)
	top := (24 - hit.outerH) / 2
	rows := strings.Split(m.View(), "\n")
	noX := findSubstringInRow(t, rows[top+hit.btnRows[0]], "No")
	drive(m, mouseClick(noX, top+hit.btnRows[0]))
	if m.viewer != nil {
		t.Fatal("clicking No in Save Changes should close editor")
	}
}
