package ui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Focus order inside the Turbo Vision Settings dialog.
const (
	stFocusTheme = iota
	stFocusViewerMode
	stFocusViewerCmd
	stFocusEditorMode
	stFocusEditorCmd
	stFocusSaveState
	stFocusAutoSaveExit
	stFocusRunExec
	stFocusFallbackOpen
	stFocusRemoteArchMB
	stFocusLocalTarMB
	stFocusButtons
	stFocusCount
)

// settingsDialogState holds interactive form state for File -> Settings -> Edit settings...
type settingsDialogState struct {
	focus             int
	themeIdx          int
	useExternalViewer bool
	viewerCmd         []rune
	useExternalEditor bool
	editorCmd         []rune
	savePanelState    bool
	autoSaveOnExit    bool
	runExecutables    bool
	fallbackOSOpen    bool
	remoteArchMB      []rune
	localTarMB        []rune
	errMsg            string
}

func (m *model) openSettingsDialog() {
	if len(m.themes) == 0 {
		m.themes = builtinLoadedThemes()
	}
	tIdx := m.themeIdx
	if tIdx < 0 || tIdx >= len(m.themes) {
		tIdx = 0
	}
	st := &settingsDialogState{
		focus:             stFocusTheme,
		themeIdx:          tIdx,
		useExternalViewer: m.useExternalViewer,
		viewerCmd:         []rune(m.externalViewer),
		useExternalEditor: m.useExternalEditor,
		editorCmd:         []rune(m.externalEditor),
		savePanelState:    m.savePanelState,
		autoSaveOnExit:    m.autoSaveOnExit,
		runExecutables:    m.runExecutables,
		fallbackOSOpen:    m.fallbackOSOpen,
		remoteArchMB:      []rune(strconv.Itoa(m.effectiveRemoteArchivePromptMB())),
		localTarMB:        []rune(strconv.Itoa(m.effectiveLocalTarPromptMB())),
	}
	m.pop = &popup{
		kind:       popSettings,
		title:      "Settings",
		buttons:    []string{"Save", "Cancel"},
		btnHotkeys: []rune{'s', 'c'},
		sel:        0,
		st:         st,
	}
	m.pending = pendingOp{kind: "settings"}
}

func (st *settingsDialogState) canFocus(f int) bool {
	switch f {
	case stFocusViewerCmd:
		return st.useExternalViewer
	case stFocusEditorCmd:
		return st.useExternalEditor
	default:
		return true
	}
}

func (st *settingsDialogState) moveFocus(delta int) {
	for range stFocusCount {
		st.focus = (st.focus + delta + stFocusCount) % stFocusCount
		if st.canFocus(st.focus) {
			return
		}
	}
}

func (st *settingsDialogState) activeNumBuf() *[]rune {
	switch st.focus {
	case stFocusRemoteArchMB:
		return &st.remoteArchMB
	case stFocusLocalTarMB:
		return &st.localTarMB
	}
	return nil
}

func (st *settingsDialogState) activeTextBuf() *[]rune {
	switch st.focus {
	case stFocusViewerCmd:
		return &st.viewerCmd
	case stFocusEditorCmd:
		return &st.editorCmd
	}
	return nil
}

func (st *settingsDialogState) cycleTheme(n, delta int) {
	if n <= 0 {
		st.themeIdx = 0
		return
	}
	st.themeIdx = (st.themeIdx + delta + n) % n
}

func (st *settingsDialogState) toggleCheckbox(focus int) {
	switch focus {
	case stFocusSaveState:
		st.savePanelState = !st.savePanelState
	case stFocusAutoSaveExit:
		st.autoSaveOnExit = !st.autoSaveOnExit
	case stFocusRunExec:
		st.runExecutables = !st.runExecutables
	case stFocusFallbackOpen:
		st.fallbackOSOpen = !st.fallbackOSOpen
	}
}

// settingsKey handles all keyboard input while the Settings dialog is open.
func (m *model) settingsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	st := p.st
	if st == nil {
		return m.cancelPopup()
	}
	s := msg.String()

	switch s {
	case "esc":
		return m.cancelPopup()
	case "tab", "down":
		st.moveFocus(1)
		return m, nil
	case "shift+tab", "up":
		st.moveFocus(-1)
		return m, nil
	}

	switch st.focus {
	case stFocusTheme:
		switch s {
		case "left", "h":
			st.cycleTheme(len(m.themes), -1)
		case "right", "l", " ":
			st.cycleTheme(len(m.themes), 1)
		case "enter":
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusViewerMode:
		switch s {
		case "left", "right", "h", "l", " ":
			st.useExternalViewer = !st.useExternalViewer
			st.errMsg = ""
		case "enter":
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusEditorMode:
		switch s {
		case "left", "right", "h", "l", " ":
			st.useExternalEditor = !st.useExternalEditor
			st.errMsg = ""
		case "enter":
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusViewerCmd, stFocusEditorCmd:
		buf := st.activeTextBuf()
		if s == "ctrl+u" {
			*buf = nil
			st.errMsg = ""
			return m, nil
		}
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
					st.errMsg = ""
				}
			}
		case tea.KeySpace:
			*buf = append(*buf, ' ')
			st.errMsg = ""
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				st.errMsg = ""
			}
		case tea.KeyEnter:
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusSaveState, stFocusAutoSaveExit, stFocusRunExec, stFocusFallbackOpen:
		switch s {
		case " ", "left", "right":
			st.toggleCheckbox(st.focus)
		case "enter":
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusRemoteArchMB, stFocusLocalTarMB:
		buf := st.activeNumBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if (r >= '0' && r <= '9') || (r == '-' && len(*buf) == 0) {
					*buf = append(*buf, r)
					st.errMsg = ""
				}
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				st.errMsg = ""
			}
		case tea.KeyEnter:
			return m.commitSettings(st)
		}
		return m, nil

	case stFocusButtons:
		switch s {
		case "left", "h":
			if p.sel > 0 {
				p.sel--
			}
			return m, nil
		case "right", "l":
			if p.sel < len(p.buttons)-1 {
				p.sel++
			}
			return m, nil
		case "enter", " ":
			if p.sel == 0 {
				return m.commitSettings(st)
			}
			return m.cancelPopup()
		}
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
			r := unicode.ToLower(msg.Runes[0])
			if r == 's' {
				return m.commitSettings(st)
			}
			if r == 'c' {
				return m.cancelPopup()
			}
		}
	}
	return m, nil
}

func parseArchivePromptField(raw []rune, def int) (int, error) {
	txt := strings.TrimSpace(string(raw))
	if txt == "" {
		return def, nil
	}
	v, err := strconv.Atoi(txt)
	if err != nil {
		return 0, fmt.Errorf("must be an integer (-1=off, 0=always)")
	}
	return v, nil
}

func (m *model) commitSettings(st *settingsDialogState) (tea.Model, tea.Cmd) {
	viewerCmd := strings.TrimSpace(string(st.viewerCmd))
	if st.useExternalViewer && viewerCmd == "" {
		st.errMsg = "External viewer path/command is required"
		st.focus = stFocusViewerCmd
		return m, nil
	}
	editorCmd := strings.TrimSpace(string(st.editorCmd))
	if st.useExternalEditor && editorCmd == "" {
		st.errMsg = "External editor path/command is required"
		st.focus = stFocusEditorCmd
		return m, nil
	}
	remoteMB, err := parseArchivePromptField(st.remoteArchMB, defaultRemoteArchivePromptMB)
	if err != nil {
		st.errMsg = "Remote archive prompt: " + err.Error()
		st.focus = stFocusRemoteArchMB
		return m, nil
	}
	localMB, err := parseArchivePromptField(st.localTarMB, defaultLocalTarPromptMB)
	if err != nil {
		st.errMsg = "Local tar prompt: " + err.Error()
		st.focus = stFocusLocalTarMB
		return m, nil
	}

	if st.themeIdx >= 0 && st.themeIdx < len(m.themes) {
		m.themeIdx = st.themeIdx
		m.theme = m.themes[st.themeIdx].theme
	}
	m.useExternalViewer = st.useExternalViewer
	m.externalViewer = viewerCmd
	m.useExternalEditor = st.useExternalEditor
	m.externalEditor = editorCmd
	m.savePanelState = st.savePanelState
	m.autoSaveOnExit = st.autoSaveOnExit
	m.runExecutables = st.runExecutables
	m.fallbackOSOpen = st.fallbackOSOpen
	m.remoteArchivePromptMB = intPtr(remoteMB)
	m.localTarPromptMB = intPtr(localMB)

	m.pop = nil
	m.pending = pendingOp{}
	m.saveSettings()
	return m, nil
}

func (m *model) buildSettingsBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildSettingsBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildSettingsBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	st := p.st
	t := m.theme
	base := t.DialogBase
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6
	if maxInner < 36 {
		maxInner = max(24, maxScreenW-2)
	}
	innerW := 62
	if innerW > maxInner {
		innerW = maxInner
	}

	const toolLabelW = 18
	toolFieldW := max(10, innerW-4-toolLabelW-1)
	const numLabelW = 30
	numFieldW := max(10, innerW-4-numLabelW-1)

	themeName := m.theme.Name
	if st.themeIdx >= 0 && st.themeIdx < len(m.themes) {
		themeName = m.themes[st.themeIdx].theme.Name
	}

	renderSelectorRow := func(label, value string, labelW, fieldW int, focused bool) string {
		lbl := fit(label, labelW)
		if focused {
			lbl = t.DialogTitle + lbl + base
		}
		selText := "< " + value + " >"
		if runewidth.StringWidth(selText) > fieldW {
			selText = strings.TrimRight(fit(selText, fieldW), " ")
		}
		style := t.DialogInput
		if focused {
			style = t.DialogBtnSel
		}
		return "  " + lbl + " " + style + fit(selText, fieldW) + base + "  "
	}

	renderToolPathRow := func(label string, buf []rune, enabled, focused bool) string {
		lbl := fit(label, toolLabelW)
		if focused {
			lbl = t.DialogTitle + lbl + base
		}
		val := string(buf)
		if !enabled {
			if strings.TrimSpace(val) == "" {
				val = "(using internal)"
			}
			return "  " + lbl + " " + fitLeft(val, toolFieldW) + "  "
		}
		if focused {
			val += "_"
		}
		field := t.DialogInput + fitLeft(val, toolFieldW) + base
		return "  " + lbl + " " + field + "  "
	}

	renderCheckbox := func(checked bool, label string, focused bool) string {
		box := "[ ]"
		if checked {
			box = "[×]"
		}
		text := " " + box + " " + label + " "
		room := max(1, innerW-4)
		if runewidth.StringWidth(text) > room {
			text = strings.TrimRight(fit(text, room), " ")
		}
		if focused {
			return "  " + t.DialogBtnSel + fit(text, room) + base + "  "
		}
		return "  " + fit(text, room) + "  "
	}

	renderNumRow := func(label string, buf []rune, focused bool) string {
		lbl := fit(label, numLabelW)
		if focused {
			lbl = t.DialogTitle + lbl + base
		}
		val := string(buf)
		if focused {
			val += "_"
		}
		field := t.DialogInput + fitLeft(val, numFieldW) + base
		return "  " + lbl + " " + field + "  "
	}

	viewerModeLabel := "Internal"
	if st.useExternalViewer {
		viewerModeLabel = "External"
	}
	editorModeLabel := "Internal"
	if st.useExternalEditor {
		editorModeLabel = "External"
	}

	var lines []string
	addForm := func(focus int, line string) {
		row := 1 + len(lines)
		hit.formRows = append(hit.formRows, formRowHit{boxRow: row, focus: focus})
		lines = append(lines, line)
	}

	addForm(stFocusTheme, renderSelectorRow("Theme:", themeName, toolLabelW, toolFieldW, st.focus == stFocusTheme))

	lines = append(lines, "")
	addForm(stFocusViewerMode, renderSelectorRow("Viewer (F3):", viewerModeLabel, toolLabelW, toolFieldW, st.focus == stFocusViewerMode))
	addForm(stFocusViewerCmd, renderToolPathRow("Viewer path/cmd:", st.viewerCmd, st.useExternalViewer, st.focus == stFocusViewerCmd))
	addForm(stFocusEditorMode, renderSelectorRow("Editor (F4):", editorModeLabel, toolLabelW, toolFieldW, st.focus == stFocusEditorMode))
	addForm(stFocusEditorCmd, renderToolPathRow("Editor path/cmd:", st.editorCmd, st.useExternalEditor, st.focus == stFocusEditorCmd))

	lines = append(lines, "")
	addForm(stFocusSaveState, renderCheckbox(st.savePanelState, "Save panel state (paths, view, sort, attrs)", st.focus == stFocusSaveState))
	addForm(stFocusAutoSaveExit, renderCheckbox(st.autoSaveOnExit, "Auto-save state on exit", st.focus == stFocusAutoSaveExit))
	addForm(stFocusRunExec, renderCheckbox(st.runExecutables, "Run executable files on Enter", st.focus == stFocusRunExec))
	addForm(stFocusFallbackOpen, renderCheckbox(st.fallbackOSOpen, "Fallback to OS opener (xdg-open/open)", st.focus == stFocusFallbackOpen))

	lines = append(lines, "")
	addForm(stFocusRemoteArchMB, renderNumRow("Remote archive prompt (MiB):", st.remoteArchMB, st.focus == stFocusRemoteArchMB))
	addForm(stFocusLocalTarMB, renderNumRow("Local tar prompt (MiB):", st.localTarMB, st.focus == stFocusLocalTarMB))

	if st.errMsg != "" {
		lines = append(lines, "  "+t.MenuKey+fit(st.errMsg, max(1, innerW-4))+base+"  ")
	} else {
		lines = append(lines, "")
	}

	btnFocusIdx := -1
	if st.focus == stFocusButtons {
		btnFocusIdx = p.sel
	}
	for _, br := range m.renderButtonsRows(p, btnFocusIdx, base) {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}

	hint := "Tab/↑↓: Move  Space/←→: Change  Enter: Save"
	if runewidth.StringWidth(hint) > innerW {
		hint = "Tab: Move  Space: Change  Enter: Save"
	}
	lines = append(lines, centerVis(hint, innerW))

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// handleSettingsMouse routes mouse clicks inside the Settings dialog.
func (m *model) handleSettingsMouse(msg tea.MouseMsg, w, h int) (tea.Model, tea.Cmd) {
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	p := m.pop
	if p == nil || p.st == nil {
		return m, nil
	}
	st := p.st
	_, _, hit := m.buildSettingsBoxLayout(p, w)
	top := max(0, (h-hit.outerH)/2)
	left := max(0, (w-hit.outerW)/2)
	inInnerX := msg.X >= left+1 && msg.X < left+hit.outerW-1
	boxRow := msg.Y - top

	if inInnerX {
		for _, fr := range hit.formRows {
			if boxRow == fr.boxRow {
				switch fr.focus {
				case stFocusTheme:
					st.focus = fr.focus
					st.cycleTheme(len(m.themes), 1)
				case stFocusViewerMode:
					st.focus = fr.focus
					st.useExternalViewer = !st.useExternalViewer
					st.errMsg = ""
				case stFocusViewerCmd:
					st.useExternalViewer = true
					st.focus = fr.focus
					st.errMsg = ""
				case stFocusEditorMode:
					st.focus = fr.focus
					st.useExternalEditor = !st.useExternalEditor
					st.errMsg = ""
				case stFocusEditorCmd:
					st.useExternalEditor = true
					st.focus = fr.focus
					st.errMsg = ""
				case stFocusSaveState, stFocusAutoSaveExit, stFocusRunExec, stFocusFallbackOpen:
					st.focus = fr.focus
					st.toggleCheckbox(fr.focus)
				default:
					st.focus = fr.focus
				}
				return m, nil
			}
		}
	}
	if btnIdx := popupButtonHit(p, hit, top, left, msg.X, msg.Y); btnIdx >= 0 {
		st.focus = stFocusButtons
		p.sel = btnIdx
		if btnIdx == 0 {
			return m.commitSettings(st)
		}
		return m.cancelPopup()
	}
	return m, nil
}
