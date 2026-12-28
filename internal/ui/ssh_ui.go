package ui

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Messages sent by the background SSH connection goroutine.
type sshHostKeyMsg struct {
	info  hostKeyPromptInfo
	reply chan bool
}

type sshPasswordReply struct {
	value string
	save  bool
	ok    bool
}

type sshPasswordMsg struct {
	title   string
	prompt  string
	canSave bool
	reply   chan sshPasswordReply
}

type sshConnectDoneMsg struct {
	remote *remoteFS
	err    error
}

// Focus order inside the Quick Connect (SSH) dialog.
const (
	qcFocusName = iota
	qcFocusHost
	qcFocusUser
	qcFocusPort
	qcFocusKey
	qcFocusJump
	qcFocusPass
	qcFocusSave
	qcFocusSavePass
	qcFocusButtons
	qcFocusCount
)

const (
	qcNoKeyLabel  = "(none / password)"
	qcNoJumpLabel = "(none / direct)"
)

// quickConnectState holds the interactive form state for the SSH Quick
// Connect dialog.
type quickConnectState struct {
	focus       int
	name        []rune
	host        []rune
	user        []rune
	port        []rune
	keys        []string // index 0 = qcNoKeyLabel, 1..N = filenames from ~/.ssh
	keyIdx      int
	keyOpen     bool
	keyDropIdx  int
	keyDropOff  int
	jumps       []string // index 0 = qcNoJumpLabel, 1..N = host aliases from SSH configs
	jumpIdx     int
	jumpOpen    bool
	jumpDropIdx int
	jumpDropOff int
	pass        []rune
	save        bool // save host metadata + key/jump into ~/.ssh/lnn_config
	savePass    bool // optional: save SSH login password strictly in OS keyring
	errMsg      string
}

func (m *model) sshDirPath() string {
	if m.sshDir != "" {
		return m.sshDir
	}
	return defaultSSHDir()
}

func (m *model) sshCredStore() smbCredStore {
	if m.sshCreds != nil {
		return m.sshCreds
	}
	return defaultSSHCredStore
}

// openQuickConnectDialog opens the Turbo Vision Quick Connect (SSH)
// dialog, populating the SSH key dropdown from private keys in ~/.ssh
// and the JumpHost dropdown from hosts in ~/.ssh/lnn_config & ~/.ssh/config.
func (m *model) openQuickConnectDialog() {
	sshDir := m.sshDirPath()
	keys := make([]string, 0, 8)
	keys = append(keys, qcNoKeyLabel)
	keys = append(keys, listSSHKeys(sshDir)...)

	sshHosts := loadSSHHosts(sshDir)
	jumps := make([]string, 0, len(sshHosts)+1)
	jumps = append(jumps, qcNoJumpLabel)
	for _, h := range sshHosts {
		jumps = append(jumps, h.Name)
	}

	qc := &quickConnectState{
		focus: qcFocusName,
		user:  []rune(currentOSUser()),
		port:  []rune("22"),
		keys:  keys,
		jumps: jumps,
	}
	m.pop = &popup{
		kind:       popQuickConnect,
		title:      "Quick Connect (SSH)",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		qc:         qc,
	}
	m.pending = pendingOp{kind: "quickconnect"}
}

// openPasswordPopup opens a masked password/passphrase dialog during SSH auth.
// When canSave is true (SSH login password), an optional OS Keyring save
// checkbox (default unchecked) is shown below the input.
func (m *model) openPasswordPopup(title, prompt string, canSave bool) {
	var body []string
	if prompt != "" {
		body = []string{prompt}
	}
	m.pop = &popup{
		kind:    popPassword,
		title:   title,
		body:    body,
		canSave: canSave,
	}
	m.pending = pendingOp{kind: "sshpassword"}
}

// openHostKeyPopup asks the user to verify and trust an unknown SSH host key.
func (m *model) openHostKeyPopup(info hostKeyPromptInfo) {
	m.pop = &popup{
		kind:      popButtons,
		title:     "Unknown Host Key",
		alignLeft: true,
		body: []string{
			"Host: " + info.Host,
			"Type: " + info.KeyType,
			"Fingerprint: " + info.Fingerprint,
			"",
			"Trust this host and save to known_hosts?",
		},
		buttons:    []string{"Trust & Save", "Cancel"},
		btnHotkeys: []rune{'t', 'c'},
		sel:        1, // safe default: Cancel
	}
	m.pending = pendingOp{kind: "sshhostkey", name: info.Host}
}

// quickConnectKey handles every key while the Quick Connect dialog is open.
func (m *model) quickConnectKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	qc := p.qc
	if qc == nil {
		m.closePopup()
		return m, nil
	}
	s := msg.String()

	// When either dropdown (SSH Key or JumpHost) is expanded, it owns navigation and Esc.
	if qc.keyOpen {
		handleQCDropdownKey(s, len(qc.keys), &qc.keyIdx, &qc.keyOpen, &qc.keyDropIdx, &qc.keyDropOff, &qc.errMsg)
		return m, nil
	}
	if qc.jumpOpen {
		handleQCDropdownKey(s, len(qc.jumps), &qc.jumpIdx, &qc.jumpOpen, &qc.jumpDropIdx, &qc.jumpDropOff, &qc.errMsg)
		return m, nil
	}

	switch s {
	case "esc":
		m.closePopup()
		return m, nil
	case "tab":
		qc.focus = (qc.focus + 1) % qcFocusCount
		return m, nil
	case "shift+tab":
		qc.focus = (qc.focus + qcFocusCount - 1) % qcFocusCount
		return m, nil
	case "down":
		if qc.focus < qcFocusCount-1 {
			qc.focus++
		} else {
			qc.focus = 0
		}
		return m, nil
	case "up":
		if qc.focus > 0 {
			qc.focus--
		} else {
			qc.focus = qcFocusCount - 1
		}
		return m, nil
	}

	switch qc.focus {
	case qcFocusName, qcFocusHost, qcFocusUser, qcFocusPort, qcFocusPass:
		buf := qc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r < 0x20 {
					continue
				}
				if qc.focus == qcFocusPort {
					if r < '0' || r > '9' || len(*buf) >= 5 {
						continue
					}
				}
				*buf = append(*buf, r)
				qc.errMsg = ""
			}
		case tea.KeySpace:
			if qc.focus != qcFocusPort && qc.focus != qcFocusHost && qc.focus != qcFocusName {
				*buf = append(*buf, ' ')
				qc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				qc.errMsg = ""
			}
		case tea.KeyEnter:
			// If on Name and Host is still empty, jump to Host for smooth entry;
			// otherwise attempt to connect.
			if qc.focus == qcFocusName && strings.TrimSpace(string(qc.host)) == "" {
				qc.focus = qcFocusHost
				return m, nil
			}
			p.sel = 0
			return m.commitQuickConnect(p)
		}

	case qcFocusKey:
		switch s {
		case "enter", " ":
			qc.keyOpen = true
			qc.keyDropIdx = qc.keyIdx
			ensureDropVisible(len(qc.keys), qc.keyDropIdx, &qc.keyDropOff, 6)
		case "left", "h":
			if len(qc.keys) > 0 {
				qc.keyIdx = (qc.keyIdx + len(qc.keys) - 1) % len(qc.keys)
				qc.errMsg = ""
			}
		case "right", "l":
			if len(qc.keys) > 0 {
				qc.keyIdx = (qc.keyIdx + 1) % len(qc.keys)
				qc.errMsg = ""
			}
		}

	case qcFocusJump:
		switch s {
		case "enter", " ":
			qc.jumpOpen = true
			qc.jumpDropIdx = qc.jumpIdx
			ensureDropVisible(len(qc.jumps), qc.jumpDropIdx, &qc.jumpDropOff, 6)
		case "left", "h":
			if len(qc.jumps) > 0 {
				qc.jumpIdx = (qc.jumpIdx + len(qc.jumps) - 1) % len(qc.jumps)
				qc.errMsg = ""
			}
		case "right", "l":
			if len(qc.jumps) > 0 {
				qc.jumpIdx = (qc.jumpIdx + 1) % len(qc.jumps)
				qc.errMsg = ""
			}
		}

	case qcFocusSave:
		switch s {
		case " ", "enter":
			qc.save = !qc.save
			qc.errMsg = ""
		}

	case qcFocusSavePass:
		switch s {
		case " ", "enter":
			qc.savePass = !qc.savePass
			qc.errMsg = ""
		}

	case qcFocusButtons:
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
				return m.commitQuickConnect(p)
			}
			m.closePopup()
			return m, nil
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
				r := unicode.ToLower(msg.Runes[0])
				for i := range p.buttons {
					if p.buttonHotkey(i) == r {
						p.sel = i
						if p.sel == 0 {
							return m.commitQuickConnect(p)
						}
						m.closePopup()
						return m, nil
					}
				}
			}
		}
	}
	return m, nil
}

func (qc *quickConnectState) activeTextBuf() *[]rune {
	switch qc.focus {
	case qcFocusName:
		return &qc.name
	case qcFocusHost:
		return &qc.host
	case qcFocusUser:
		return &qc.user
	case qcFocusPort:
		return &qc.port
	case qcFocusPass:
		return &qc.pass
	default:
		return nil
	}
}

func handleQCDropdownKey(s string, n int, selIdx *int, open *bool, dropIdx, dropOff *int, errMsg *string) {
	const maxDropVis = 6
	switch s {
	case "esc":
		*open = false
	case "up", "k":
		if *dropIdx > 0 {
			*dropIdx--
		} else if n > 0 {
			*dropIdx = n - 1
		}
		ensureDropVisible(n, *dropIdx, dropOff, maxDropVis)
	case "down", "j":
		if *dropIdx < n-1 {
			*dropIdx++
		} else {
			*dropIdx = 0
		}
		ensureDropVisible(n, *dropIdx, dropOff, maxDropVis)
	case "home":
		*dropIdx = 0
		ensureDropVisible(n, *dropIdx, dropOff, maxDropVis)
	case "end":
		if n > 0 {
			*dropIdx = n - 1
		}
		ensureDropVisible(n, *dropIdx, dropOff, maxDropVis)
	case "enter", " ":
		*selIdx = *dropIdx
		*open = false
		*errMsg = ""
	}
}

func ensureDropVisible(total, cur int, off *int, maxVis int) {
	if total <= maxVis {
		*off = 0
		return
	}
	if cur < *off {
		*off = cur
	}
	if cur >= *off+maxVis {
		*off = cur - maxVis + 1
	}
	if maxOff := total - maxVis; *off > maxOff {
		*off = maxOff
	}
	if *off < 0 {
		*off = 0
	}
}

// commitQuickConnect validates the Quick Connect form, optionally saves
// the connection into ~/.ssh/lnn_config, and starts the SSH dial.
func (m *model) commitQuickConnect(p *popup) (tea.Model, tea.Cmd) {
	qc := p.qc
	if qc == nil {
		m.closePopup()
		return m, nil
	}

	rawHost := strings.TrimSpace(string(qc.host))
	if rawHost == "" {
		qc.errMsg = "Host / IP is required"
		qc.focus = qcFocusHost
		return m, nil
	}

	port := 22
	if ps := strings.TrimSpace(string(qc.port)); ps != "" {
		parsed, err := strconv.Atoi(ps)
		if err != nil || parsed <= 0 || parsed > 65535 {
			qc.errMsg = "Port must be 1..65535"
			qc.focus = qcFocusPort
			return m, nil
		}
		port = parsed
	}

	host, usr, port := parseQuickHostSpec(rawHost, string(qc.user), port)
	if host == "" {
		qc.errMsg = "Host / IP is required"
		qc.focus = qcFocusHost
		return m, nil
	}
	if usr == "" {
		usr = currentOSUser()
	}

	name := strings.TrimSpace(string(qc.name))
	if name == "" {
		name = host
	}
	if qc.save && strings.ContainsAny(name, " \t\r\n*?") {
		qc.errMsg = "Name cannot contain spaces or wildcards"
		qc.focus = qcFocusName
		return m, nil
	}

	entry := sshHostEntry{
		Name:     name,
		HostName: host,
		User:     usr,
		Port:     port,
		Source:   "lnn",
	}
	if qc.keyIdx > 0 && qc.keyIdx < len(qc.keys) {
		keyPath := filepath.Join(m.sshDirPath(), qc.keys[qc.keyIdx])
		entry.IdentityFiles = []string{keyPath}
		entry.IdentitiesOnly = true
	}
	if qc.jumpIdx > 0 && qc.jumpIdx < len(qc.jumps) {
		jumpHost := qc.jumps[qc.jumpIdx]
		if strings.EqualFold(jumpHost, name) {
			qc.errMsg = "Jump host cannot be the same as Name"
			qc.focus = qcFocusJump
			return m, nil
		}
		entry.ProxyJump = jumpHost
	}

	if qc.save {
		// Format key path with ~/ when inside user's ~/.ssh for portable configs.
		saveEntry := entry
		if qc.keyIdx > 0 && qc.keyIdx < len(qc.keys) {
			if m.sshDir == "" {
				saveEntry.IdentityFiles = []string{"~/.ssh/" + qc.keys[qc.keyIdx]}
			} else {
				saveEntry.IdentityFiles = []string{filepath.Join(m.sshDirPath(), qc.keys[qc.keyIdx])}
			}
		}
		if err := saveSSHHost(m.sshDirPath(), saveEntry); err != nil {
			qc.errMsg = "save failed: " + err.Error()
			return m, nil
		}
	}

	req := sshConnectRequest{
		Host:         entry,
		Password:     string(qc.pass),
		SavePassword: qc.savePass,
	}
	m.closePopup()
	return m, m.startSSHConnect(req)
}

// buildQuickConnectBox renders the Turbo Vision Quick Connect (SSH)
// dialog box and returns its lines, outer width, and the dialog-relative
// row indices of the SSH Key and JumpHost dropdown rows.
func (m *model) buildQuickConnectBox(p *popup, maxScreenW int) ([]string, int, int, int) {
	box, outerW, keyBoxRow, jumpBoxRow, _ := m.buildQuickConnectBoxLayout(p, maxScreenW)
	return box, outerW, keyBoxRow, jumpBoxRow
}

func (m *model) buildQuickConnectBoxLayout(p *popup, maxScreenW int) ([]string, int, int, int, dialogHitLayout) {
	t := m.theme
	qc := p.qc
	base := t.DialogBase
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6
	if maxInner < 24 {
		maxInner = max(16, maxScreenW-2)
	}
	innerW := 56
	if innerW > maxInner {
		innerW = maxInner
	}

	const labelW = 10
	fieldW := innerW - 4 - labelW - 1
	if fieldW < 8 {
		fieldW = 8
	}

	renderInputRow := func(label, val string, focused bool) string {
		text := val
		if focused {
			text += "_"
		}
		lbl := fit(label, labelW)
		if focused {
			lbl = t.DialogTitle + lbl + base
		}
		field := t.DialogInput + fitLeft(text, fieldW) + base
		return "  " + lbl + " " + field + "  "
	}

	renderDropRow := func(label, val string, focused bool) string {
		dropInnerW := max(4, fieldW-4)
		text := " " + fit(val, dropInnerW) + " ▼ "
		style := t.DialogInput
		lbl := fit(label, labelW)
		if focused {
			style = t.DialogBtnSel
			lbl = t.DialogTitle + lbl + base
		}
		return "  " + lbl + " " + style + text + base + "  "
	}

	keyLabel := qcNoKeyLabel
	if qc.keyIdx >= 0 && qc.keyIdx < len(qc.keys) {
		keyLabel = qc.keys[qc.keyIdx]
	}
	keyRow := renderDropRow("SSH Key:", keyLabel, qc.focus == qcFocusKey)

	jumpLabel := qcNoJumpLabel
	if qc.jumpIdx >= 0 && qc.jumpIdx < len(qc.jumps) {
		jumpLabel = qc.jumps[qc.jumpIdx]
	}
	jumpRow := renderDropRow("JumpHost:", jumpLabel, qc.focus == qcFocusJump)

	maskedPass := strings.Repeat("•", len(qc.pass))

	cbBox := "[ ]"
	if qc.save {
		cbBox = "[×]"
	}
	cbText := " " + cbBox + " Save connection (~/.ssh/lnn_config) "
	cbRoom := innerW - 4
	if runewidth.StringWidth(cbText) > cbRoom {
		cbText = " " + cbBox + " Save connection "
	}
	cbRendered := cbText
	if qc.focus == qcFocusSave {
		cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
	}

	pwBox := "[ ]"
	if qc.savePass {
		pwBox = "[×]"
	}
	pwText := " " + pwBox + " Save password (" + m.sshCredStore().BackendName() + ") "
	if runewidth.StringWidth(pwText) > cbRoom {
		pwText = " " + pwBox + " Save password (keyring) "
	}
	pwRendered := pwText
	if qc.focus == qcFocusSavePass {
		pwRendered = t.DialogBtnSel + fit(pwText, min(runewidth.StringWidth(pwText), cbRoom)) + base
	}

	btnFocusIdx := -1
	if qc.focus == qcFocusButtons {
		btnFocusIdx = p.sel
	}
	btnRows := m.renderButtonsRows(p, btnFocusIdx, base)

	var lines []string
	lines = append(lines, "")
	addForm := func(focus int, line string) int {
		row := 1 + len(lines)
		hit.formRows = append(hit.formRows, formRowHit{boxRow: row, focus: focus})
		lines = append(lines, line)
		return row
	}
	addForm(qcFocusName, renderInputRow("Name:", string(qc.name), qc.focus == qcFocusName))
	addForm(qcFocusHost, renderInputRow("Host/IP:", string(qc.host), qc.focus == qcFocusHost))
	addForm(qcFocusUser, renderInputRow("User:", string(qc.user), qc.focus == qcFocusUser))
	addForm(qcFocusPort, renderInputRow("Port:", string(qc.port), qc.focus == qcFocusPort))
	keyBoxRow := addForm(qcFocusKey, keyRow)
	jumpBoxRow := addForm(qcFocusJump, jumpRow)
	addForm(qcFocusPass, renderInputRow("Password:", maskedPass, qc.focus == qcFocusPass))
	lines = append(lines, "")
	hit.saveRow = addForm(qcFocusSave, "  "+cbRendered)
	hit.savePassRow = addForm(qcFocusSavePass, "  "+pwRendered)
	if qc.errMsg != "" {
		errLine := fit(qc.errMsg, max(1, innerW-4))
		lines = append(lines, "  "+t.MenuKey+errLine+base+"  ")
	} else {
		lines = append(lines, "")
	}
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next   Space: Toggle   Esc: Cancel", innerW))
	lines = append(lines, "")

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, keyBoxRow, jumpBoxRow, hit
}

// qcDropdownGeometry returns the exact screen placement and visible slice
// bounds for an expanded Quick Connect dropdown (SSH Key or JumpHost).
func qcDropdownGeometry(dlgTop, dlgLeft, dlgOuterW, boxRow, totalItems int, dropOff *int, screenH, w int) (dropTop, dropLeft, dropOuterW, dropInnerW, start, end int) {
	const labelW = 10
	const maxVis = 6
	innerW := dlgOuterW - 2
	fieldW := innerW - 4 - labelW - 1
	if fieldW < 10 {
		fieldW = 10
	}
	dropInnerW = fieldW - 2
	if dropInnerW < 8 {
		dropInnerW = 8
	}
	start = *dropOff
	if start < 0 {
		start = 0
	}
	end = totalItems
	if end-start > maxVis {
		end = start + maxVis
	}
	boxH := (end - start) + 2
	dropOuterW = dropInnerW + 2
	dropTop = dlgTop + boxRow + 1
	if dropTop+boxH > screenH-1 {
		dropTop = max(1, screenH-1-boxH)
	}
	dropLeft = dlgLeft + 1 + 2 + labelW + 1 // border + "  " + label + " "
	if dropLeft+dropOuterW > w {
		dropLeft = max(0, w-dropOuterW)
	}
	return dropTop, dropLeft, dropOuterW, dropInnerW, start, end
}

// compositeQuickConnectDropdown overlays whichever Quick Connect
// dropdown list (SSH Key or JumpHost) is currently expanded.
func (m *model) compositeQuickConnectDropdown(screenRows []string, dlgTop, dlgLeft, dlgOuterW, keyBoxRow, jumpBoxRow, w int) {
	if m.pop == nil || m.pop.qc == nil {
		return
	}
	qc := m.pop.qc
	var (
		items   []string
		selIdx  int
		dropIdx int
		dropOff *int
		boxRow  int
	)
	switch {
	case qc.keyOpen:
		items, selIdx, dropIdx, dropOff, boxRow = qc.keys, qc.keyIdx, qc.keyDropIdx, &qc.keyDropOff, keyBoxRow
	case qc.jumpOpen:
		items, selIdx, dropIdx, dropOff, boxRow = qc.jumps, qc.jumpIdx, qc.jumpDropIdx, &qc.jumpDropOff, jumpBoxRow
	default:
		return
	}
	t := m.theme

	const maxVis = 6
	ensureDropVisible(len(items), dropIdx, dropOff, maxVis)
	dropTop, dropLeft, dropOuterW, dropInnerW, start, end := qcDropdownGeometry(dlgTop, dlgLeft, dlgOuterW, boxRow, len(items), dropOff, len(screenRows), w)
	hasAbove := start > 0
	hasBelow := end < len(items)

	border := t.MenuBase
	topFill := strings.Repeat(boxSingleH, dropInnerW)
	if hasAbove && dropInnerW >= 3 {
		lp := (dropInnerW - 1) / 2
		topFill = strings.Repeat(boxSingleH, lp) + "▲" + strings.Repeat(boxSingleH, dropInnerW-lp-1)
	}
	botFill := strings.Repeat(boxSingleH, dropInnerW)
	if hasBelow && dropInnerW >= 3 {
		lp := (dropInnerW - 1) / 2
		botFill = strings.Repeat(boxSingleH, lp) + "▼" + strings.Repeat(boxSingleH, dropInnerW-lp-1)
	}

	dropBox := make([]string, 0, (end-start)+2)
	dropBox = append(dropBox, border+menuTopLeft+topFill+menuTopRight+sgrReset)
	for i := start; i < end; i++ {
		style := t.MenuBase
		if i == dropIdx {
			style = t.DialogBtnSel
		}
		mark := "  "
		if i == selIdx {
			mark = "• "
		}
		cell := fit(mark+items[i], dropInnerW)
		dropBox = append(dropBox, border+boxSingleV+style+cell+border+boxSingleV+sgrReset)
	}
	dropBox = append(dropBox, border+menuBottomLeft+botFill+menuBottomRight+sgrReset)

	m.compositeBoxAt(screenRows, dropBox, dropTop, dropLeft, dropOuterW, w)
}

// startSSHConnect dials the remote SSH/SFTP server in a background
// goroutine using the same progress/cancel/prompt channel architecture
// as background file operations.
func (m *model) startSSHConnect(req sshConnectRequest) tea.Cmd {
	if m.busy {
		return nil
	}
	alias := req.Host.Name
	if alias == "" {
		alias = req.Host.HostName
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 4)
	m.busy = true
	m.opLabel = "connecting"
	m.opSubj = alias
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil

	sshDir := m.sshDirPath()
	if req.CredStore == nil {
		req.CredStore = m.sshCredStore()
	}
	dialFn := m.sshDial
	if dialFn == nil {
		dialFn = dialSSH
	}

	go func() {
		cb := sshConnectCallbacks{
			askHostKey: func(ctx context.Context, info hostKeyPromptInfo) (bool, error) {
				reply := make(chan bool, 1)
				select {
				case ch <- sshHostKeyMsg{info: info, reply: reply}:
				case <-ctx.Done():
					return false, ctx.Err()
				}
				select {
				case ok := <-reply:
					return ok, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			},
			askPassword: func(ctx context.Context, title, prompt string, canSave bool) (string, bool, error) {
				reply := make(chan sshPasswordReply, 1)
				select {
				case ch <- sshPasswordMsg{title: title, prompt: prompt, canSave: canSave, reply: reply}:
				case <-ctx.Done():
					return "", false, ctx.Err()
				}
				select {
				case res := <-reply:
					if !res.ok {
						return "", false, context.Canceled
					}
					return res.value, res.save, nil
				case <-ctx.Done():
					return "", false, ctx.Err()
				}
			},
		}
		remote, err := dialFn(ctx, sshDir, req, cb)
		ch <- sshConnectDoneMsg{remote: remote, err: err}
		close(ch)
	}()
	return m.waitOp()
}

func (m *model) replyHostKey(trust bool) (tea.Model, tea.Cmd) {
	reply := m.hostKeyReply
	m.hostKeyReply = nil
	if !trust {
		m.cancelOp()
	}
	if reply != nil {
		select {
		case reply <- trust:
		default:
		}
	}
	if m.busy && m.opCh != nil {
		return m, m.waitOp()
	}
	return m, nil
}

func (m *model) replyPassword(val string, save, ok bool) (tea.Model, tea.Cmd) {
	reply := m.passwordReply
	m.passwordReply = nil
	if !ok {
		m.cancelOp()
	}
	if reply != nil {
		select {
		case reply <- sshPasswordReply{value: val, save: save, ok: ok}:
		default:
		}
	}
	if m.busy && m.opCh != nil {
		return m, m.waitOp()
	}
	return m, nil
}

// finishSSHConnect attaches the newly opened SFTP session to the active
// panel (closing any prior remote session no longer in use) or reports
// the connection error.
func (m *model) finishSSHConnect(remote *remoteFS, err error) (tea.Model, tea.Cmd) {
	m.busy = false
	m.opCh = nil
	m.opCancel = nil
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.opLabel, m.opSubj, m.opSelectAfter = "", "", ""
	m.resetOpProgress()

	if err != nil {
		if remote != nil {
			_ = remote.Close()
		}
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
		} else {
			m.message = "ssh: " + err.Error()
		}
		return m, nil
	}

	p := m.panels[m.active]
	oldRemote := p.remote
	oldSMB := p.smb
	oldFTP := p.ftp
	oldS3 := p.s3
	if oldRemote == nil && oldSMB == nil && oldFTP == nil && oldS3 == nil && !p.netBrowse {
		// Remember the local directory so Disconnect returns here.
		p.localPath = p.path
	}
	p.closeArchive()
	p.netBrowse = false
	p.smb = nil
	p.ftp = nil
	p.s3 = nil
	p.remote = remote
	p.path = remote.homeDir
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())

	if oldRemote != nil && oldRemote != remote {
		m.closeUnusedRemote(oldRemote)
	}
	if oldSMB != nil {
		m.closeUnusedSMB(oldSMB)
	}
	if oldFTP != nil {
		m.closeUnusedFTP(oldFTP)
	}
	if oldS3 != nil {
		m.closeUnusedS3(oldS3)
	}
	if remote.saveWarn != "" {
		m.message = "connected: " + remote.displayPrefix() + " (password not saved: " + remote.saveWarn + ")"
	} else {
		m.message = "connected: " + remote.displayPrefix()
	}
	return m, nil
}

// disconnectActivePanel closes the active panel's remote SFTP/SMB/FTP/S3/Cloud
// session (or exits Network Browser) and returns to the saved local dir.
func (m *model) disconnectActivePanel() {
	p := m.panels[m.active]
	if p.remote == nil && p.smb == nil && p.ftp == nil && p.s3 == nil && !p.netBrowse {
		m.message = "active panel is local"
		return
	}
	oldRemote := p.remote
	oldSMB := p.smb
	oldFTP := p.ftp
	oldS3 := p.s3
	wasNet := p.netBrowse

	label := "net://local"
	if oldRemote != nil {
		label = oldRemote.displayPrefix()
	} else if oldSMB != nil {
		label = oldSMB.displayPrefix()
	} else if oldFTP != nil {
		label = oldFTP.displayPrefix()
	} else if oldS3 != nil {
		label = oldS3.displayPrefix()
	}

	p.remote = nil
	p.smb = nil
	p.ftp = nil
	p.s3 = nil
	p.netBrowse = false
	p.closeArchive()
	restore := p.localPath
	if restore == "" {
		restore = "/"
	}
	p.path = restore
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())

	m.closeUnusedRemote(oldRemote)
	m.closeUnusedSMB(oldSMB)
	m.closeUnusedFTP(oldFTP)
	m.closeUnusedS3(oldS3)
	if wasNet && oldRemote == nil && oldSMB == nil && oldFTP == nil && oldS3 == nil {
		m.message = "closed network browser"
	} else {
		m.message = "disconnected: " + label
	}
}

func (m *model) closeUnusedRemote(r *remoteFS) {
	if r == nil {
		return
	}
	for _, p := range m.panels {
		if p != nil && p.remote == r {
			return
		}
	}
	_ = r.Close()
}

func (m *model) closeAllRemotes() {
	m.cleanupOpenTempFiles()
	seenSSH := make(map[*remoteFS]bool)
	seenSMB := make(map[*smbClient]bool)
	seenFTP := make(map[*ftpFS]bool)
	seenS3 := make(map[*s3FS]bool)
	for _, p := range m.panels {
		if p == nil {
			continue
		}
		p.closeArchive()
		if p.remote != nil && !seenSSH[p.remote] {
			seenSSH[p.remote] = true
			_ = p.remote.Close()
			p.remote = nil
		}
		if p.smb != nil && !seenSMB[p.smb] {
			seenSMB[p.smb] = true
			_ = p.smb.Close()
			p.smb = nil
		}
		if p.ftp != nil && !seenFTP[p.ftp] {
			seenFTP[p.ftp] = true
			_ = p.ftp.Close()
			p.ftp = nil
		}
		if p.s3 != nil && !seenS3[p.s3] {
			seenS3[p.s3] = true
			_ = p.s3.Close()
			p.s3 = nil
		}
	}
}
