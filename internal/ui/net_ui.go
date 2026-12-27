package ui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Messages sent by background LAN discovery and SMB goroutines.
type netDiscoverDoneMsg struct {
	hosts  []netHost
	active bool
	err    error
}

type smbCredsPromptMsg struct {
	info  smbCredsPromptInfo
	reply chan smbCredsReply
}

type smbConnectDoneMsg struct {
	client *smbClient
	err    error
}

type smbMountDoneMsg struct {
	share string
	err   error
}

// Focus order inside the SMB Credentials popup.
const (
	scFocusDomain = iota
	scFocusUser
	scFocusPass
	scFocusSave
	scFocusButtons
	scFocusCount
)

// smbCredsState holds interactive form state for the SMB Credentials popup.
type smbCredsState struct {
	focus  int
	info   smbCredsPromptInfo
	domain []rune
	user   []rune
	pass   []rune
	save   bool
	errMsg string
}

// Focus order inside the Quick Connect (SMB) popup.
const (
	sqcFocusName = iota
	sqcFocusHost
	sqcFocusShare
	sqcFocusDomain
	sqcFocusUser
	sqcFocusPass
	sqcFocusSave
	sqcFocusButtons
	sqcFocusCount
)

// smbQuickConnectState holds interactive form state for Quick Connect (SMB).
type smbQuickConnectState struct {
	focus  int
	name   []rune
	host   []rune
	share  []rune
	domain []rune
	user   []rune
	pass   []rune
	save   bool
	errMsg string
}

func (m *model) smbConfigDirPath() string {
	if m.smbConfigDir != "" {
		return m.smbConfigDir
	}
	if m.configDir != "" {
		return m.configDir
	}
	return defaultLNNConfigDir()
}

func (m *model) credStore() smbCredStore {
	if m.smbCreds != nil {
		return m.smbCreds
	}
	return defaultSMBCredStore
}

// openSMBCredsPopup raises the Turbo Vision SMB Credentials dialog when
// connecting to an SMB host or share that requires authentication.
func (m *model) openSMBCredsPopup(info smbCredsPromptInfo) {
	sc := &smbCredsState{
		focus:  scFocusUser,
		info:   info,
		domain: []rune(info.Domain),
		user:   []rune(info.Username),
	}
	if len(sc.user) > 0 {
		// Username already prefilled — land straight on Password for quick entry.
		sc.focus = scFocusPass
	}
	m.pop = &popup{
		kind:       popSMBCreds,
		title:      "SMB Credentials",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		sc:         sc,
	}
	m.pending = pendingOp{kind: "smbcreds", name: info.Alias}
}

// openSMBQuickConnectDialog opens the Quick Connect (SMB) dialog from
// Connections -> Network -> Quick Connect (SMB)...
func (m *model) openSMBQuickConnectDialog() {
	sqc := &smbQuickConnectState{
		focus: sqcFocusHost,
		user:  []rune(currentOSUser()),
	}
	m.pop = &popup{
		kind:       popSMBQuickConnect,
		title:      "Quick Connect (SMB)",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		sqc:        sqc,
	}
	m.pending = pendingOp{kind: "smbquickconnect"}
}

// smbCredsKey handles keys while the SMB Credentials popup is open.
func (m *model) smbCredsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	sc := p.sc
	if sc == nil {
		return m.cancelPopup()
	}
	s := msg.String()

	switch s {
	case "esc":
		return m.cancelPopup()
	case "tab":
		sc.focus = (sc.focus + 1) % scFocusCount
		return m, nil
	case "shift+tab":
		sc.focus = (sc.focus + scFocusCount - 1) % scFocusCount
		return m, nil
	case "down":
		sc.focus = (sc.focus + 1) % scFocusCount
		return m, nil
	case "up":
		sc.focus = (sc.focus + scFocusCount - 1) % scFocusCount
		return m, nil
	}

	switch sc.focus {
	case scFocusDomain, scFocusUser, scFocusPass:
		buf := sc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
					sc.errMsg = ""
				}
			}
		case tea.KeySpace:
			if sc.focus == scFocusPass || sc.focus == scFocusUser {
				*buf = append(*buf, ' ')
				sc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				sc.errMsg = ""
			}
		case tea.KeyEnter:
			if sc.focus == scFocusUser && len(sc.pass) == 0 {
				sc.focus = scFocusPass
				return m, nil
			}
			return m.commitSMBCreds(sc)
		}

	case scFocusSave:
		switch s {
		case " ", "enter":
			sc.save = !sc.save
		}

	case scFocusButtons:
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
				return m.commitSMBCreds(sc)
			}
			return m.cancelPopup()
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
				r := unicode.ToLower(msg.Runes[0])
				for i := range p.buttons {
					if p.buttonHotkey(i) == r {
						p.sel = i
						if p.sel == 0 {
							return m.commitSMBCreds(sc)
						}
						return m.cancelPopup()
					}
				}
			}
		}
	}
	return m, nil
}

func (sc *smbCredsState) activeTextBuf() *[]rune {
	switch sc.focus {
	case scFocusDomain:
		return &sc.domain
	case scFocusUser:
		return &sc.user
	case scFocusPass:
		return &sc.pass
	default:
		return nil
	}
}

func (m *model) commitSMBCreds(sc *smbCredsState) (tea.Model, tea.Cmd) {
	ans := smbCredsReply{
		Domain:   strings.TrimSpace(string(sc.domain)),
		Username: strings.TrimSpace(string(sc.user)),
		Password: string(sc.pass),
		Save:     sc.save,
		OK:       true,
	}
	m.pop = nil
	m.pending = pendingOp{}
	return m.replySMBCreds(ans)
}

// smbQuickConnectKey handles keys while the Quick Connect (SMB) popup is open.
func (m *model) smbQuickConnectKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	sqc := p.sqc
	if sqc == nil {
		m.closePopup()
		return m, nil
	}
	s := msg.String()

	switch s {
	case "esc":
		m.closePopup()
		return m, nil
	case "tab":
		sqc.focus = (sqc.focus + 1) % sqcFocusCount
		return m, nil
	case "shift+tab":
		sqc.focus = (sqc.focus + sqcFocusCount - 1) % sqcFocusCount
		return m, nil
	case "down":
		sqc.focus = (sqc.focus + 1) % sqcFocusCount
		return m, nil
	case "up":
		sqc.focus = (sqc.focus + sqcFocusCount - 1) % sqcFocusCount
		return m, nil
	}

	switch sqc.focus {
	case sqcFocusName, sqcFocusHost, sqcFocusShare, sqcFocusDomain, sqcFocusUser, sqcFocusPass:
		buf := sqc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
					sqc.errMsg = ""
				}
			}
		case tea.KeySpace:
			if sqc.focus != sqcFocusHost {
				*buf = append(*buf, ' ')
				sqc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				sqc.errMsg = ""
			}
		case tea.KeyEnter:
			if sqc.focus == sqcFocusName && strings.TrimSpace(string(sqc.host)) == "" {
				sqc.focus = sqcFocusHost
				return m, nil
			}
			p.sel = 0
			return m.commitSMBQuickConnect(sqc)
		}

	case sqcFocusSave:
		switch s {
		case " ", "enter":
			sqc.save = !sqc.save
			sqc.errMsg = ""
		}

	case sqcFocusButtons:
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
				return m.commitSMBQuickConnect(sqc)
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
							return m.commitSMBQuickConnect(sqc)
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

func (sqc *smbQuickConnectState) activeTextBuf() *[]rune {
	switch sqc.focus {
	case sqcFocusName:
		return &sqc.name
	case sqcFocusHost:
		return &sqc.host
	case sqcFocusShare:
		return &sqc.share
	case sqcFocusDomain:
		return &sqc.domain
	case sqcFocusUser:
		return &sqc.user
	case sqcFocusPass:
		return &sqc.pass
	default:
		return nil
	}
}

// parseSMBHostSpec parses host[:port] or //host/share inputs cleanly.
func parseSMBHostSpec(rawHost, rawShare string) (host string, port int, share string) {
	s := strings.TrimSpace(rawHost)
	share = strings.Trim(strings.TrimSpace(rawShare), "/\\")
	port = 445

	s = strings.TrimPrefix(s, "smb://")
	s = strings.TrimLeft(s, "/\\")
	s = strings.ReplaceAll(s, "\\", "/")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		if share == "" {
			share = strings.Trim(s[idx+1:], "/")
		}
		s = s[:idx]
	}

	if strings.Count(s, ":") == 1 {
		idx := strings.IndexByte(s, ':')
		if p, err := strconv.Atoi(s[idx+1:]); err == nil && p > 0 && p <= 65535 {
			host = s[:idx]
			port = p
			return host, port, share
		}
	}
	return s, port, share
}

func (m *model) commitSMBQuickConnect(sqc *smbQuickConnectState) (tea.Model, tea.Cmd) {
	host, port, share := parseSMBHostSpec(string(sqc.host), string(sqc.share))
	if host == "" {
		sqc.errMsg = "Host / IP is required"
		sqc.focus = sqcFocusHost
		return m, nil
	}
	name := strings.TrimSpace(string(sqc.name))
	if name == "" {
		name = host
	}
	usr := strings.TrimSpace(string(sqc.user))
	pw := string(sqc.pass)

	req := smbDialRequest{
		Alias:        name,
		Host:         host,
		Port:         port,
		Share:        share,
		Domain:       strings.TrimSpace(string(sqc.domain)),
		Username:     usr,
		Password:     pw,
		ExplicitAuth: usr != "" || pw != "",
		SaveCreds:    sqc.save,
	}
	m.closePopup()
	return m, m.startSMBConnect(req)
}

// buildSMBCredsBox renders the Turbo Vision SMB Credentials dialog box.
func (m *model) buildSMBCredsBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildSMBCredsBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildSMBCredsBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	sc := p.sc
	base := t.DialogBase
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6
	if maxInner < 24 {
		maxInner = max(16, maxScreenW-2)
	}
	innerW := 54
	if innerW > maxInner {
		innerW = maxInner
	}

	const labelW = 10
	fieldW := innerW - 4 - labelW - 1
	if fieldW < 8 {
		fieldW = 8
	}

	renderRow := func(label, val string, focused bool) string {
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

	target := "smb://" + sc.info.Alias
	if sc.info.Alias == "" {
		target = "smb://" + sc.info.Host
	}
	if sc.info.Share != "" {
		target += "/" + sc.info.Share
	}

	cbBox := "[ ]"
	if sc.save {
		cbBox = "[×]"
	}
	backend := m.credStore().BackendName()
	cbText := fmt.Sprintf(" %s Save credentials (%s) ", cbBox, backend)
	cbRoom := innerW - 4
	if runewidth.StringWidth(cbText) > cbRoom {
		cbText = " " + cbBox + " Save credentials "
	}
	cbRendered := cbText
	if sc.focus == scFocusSave {
		cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
	}

	btnFocusIdx := -1
	if sc.focus == scFocusButtons {
		btnFocusIdx = p.sel
	}
	btnRows := m.renderButtonsRows(p, btnFocusIdx, base)

	var lines []string
	addForm := func(focus int, line string) int {
		row := 1 + len(lines)
		hit.formRows = append(hit.formRows, formRowHit{boxRow: row, focus: focus})
		lines = append(lines, line)
		return row
	}
	lines = append(lines, "")
	lines = append(lines, "  "+fit("Target: "+target, max(1, innerW-4))+"  ")
	if sc.info.Reason != "" {
		lines = append(lines, "  "+t.MenuKey+fit(sc.info.Reason, max(1, innerW-4))+base+"  ")
	}
	lines = append(lines, "")
	addForm(scFocusDomain, renderRow("Domain:", string(sc.domain), sc.focus == scFocusDomain))
	addForm(scFocusUser, renderRow("Username:", string(sc.user), sc.focus == scFocusUser))
	addForm(scFocusPass, renderRow("Password:", strings.Repeat("•", len(sc.pass)), sc.focus == scFocusPass))
	lines = append(lines, "")
	hit.saveRow = addForm(scFocusSave, "  "+cbRendered)
	lines = append(lines, "")
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next   Space: Save   Esc: Cancel", innerW))
	lines = append(lines, "")

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// buildSMBQuickConnectBox renders the Turbo Vision Quick Connect (SMB) dialog.
func (m *model) buildSMBQuickConnectBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildSMBQuickConnectBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildSMBQuickConnectBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	sqc := p.sqc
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

	renderRow := func(label, val string, focused bool) string {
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

	cbBox := "[ ]"
	if sqc.save {
		cbBox = "[×]"
	}
	backend := m.credStore().BackendName()
	cbText := fmt.Sprintf(" %s Save credentials (%s) ", cbBox, backend)
	cbRoom := innerW - 4
	if runewidth.StringWidth(cbText) > cbRoom {
		cbText = " " + cbBox + " Save credentials "
	}
	cbRendered := cbText
	if sqc.focus == sqcFocusSave {
		cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
	}

	btnFocusIdx := -1
	if sqc.focus == sqcFocusButtons {
		btnFocusIdx = p.sel
	}
	btnRows := m.renderButtonsRows(p, btnFocusIdx, base)

	var lines []string
	addForm := func(focus int, line string) int {
		row := 1 + len(lines)
		hit.formRows = append(hit.formRows, formRowHit{boxRow: row, focus: focus})
		lines = append(lines, line)
		return row
	}
	lines = append(lines, "")
	addForm(sqcFocusName, renderRow("Name:", string(sqc.name), sqc.focus == sqcFocusName))
	addForm(sqcFocusHost, renderRow("Host/IP:", string(sqc.host), sqc.focus == sqcFocusHost))
	addForm(sqcFocusShare, renderRow("Share:", string(sqc.share), sqc.focus == sqcFocusShare))
	addForm(sqcFocusDomain, renderRow("Domain:", string(sqc.domain), sqc.focus == sqcFocusDomain))
	addForm(sqcFocusUser, renderRow("Username:", string(sqc.user), sqc.focus == sqcFocusUser))
	addForm(sqcFocusPass, renderRow("Password:", strings.Repeat("•", len(sqc.pass)), sqc.focus == sqcFocusPass))
	lines = append(lines, "")
	hit.saveRow = addForm(sqcFocusSave, "  "+cbRendered)
	if sqc.errMsg != "" {
		lines = append(lines, "  "+t.MenuKey+fit(sqc.errMsg, max(1, innerW-4))+base+"  ")
	} else {
		lines = append(lines, "")
	}
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next   Space: Save   Esc: Cancel", innerW))
	lines = append(lines, "")

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// startNetDiscover launches passive or active /24 LAN discovery in a
// background goroutine, cancellable via Esc.
func (m *model) startNetDiscover(active bool) tea.Cmd {
	if m.busy {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = "scanning"
	if active {
		m.opSubj = "local /24 SMB"
	} else {
		m.opSubj = "local network"
	}
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.smbCredsReply = nil

	discFn := m.netDiscover
	if discFn == nil {
		discFn = discoverNetwork
	}

	go func() {
		rep := func(done, total int64) {
			select {
			case ch <- opProgressMsg{progress: opProgress{done: done, total: total}}:
			case <-ctx.Done():
			}
		}
		hosts, err := discFn(ctx, active, rep)
		ch <- netDiscoverDoneMsg{hosts: hosts, active: active, err: err}
		close(ch)
	}()
	return m.waitOp()
}

// finishNetDiscover attaches discovered LAN hosts to the active panel
// and switches it into Network Browser mode (net://local).
func (m *model) finishNetDiscover(hosts []netHost, active bool, err error) (tea.Model, tea.Cmd) {
	m.clearBusyState()

	if err != nil {
		if errors.Is(err, context.Canceled) {
			m.message = "scan cancelled"
		} else {
			m.message = "network scan: " + err.Error()
			m.openErrorPopup("Network Scan Error", err.Error())
		}
		return m, nil
	}

	p := m.panels[m.active]
	if !p.netBrowse && p.remote == nil && p.smb == nil && p.ftp == nil && p.s3 == nil {
		p.localPath = p.path
	}
	oldRemote := p.remote
	oldSMB := p.smb
	oldFTP := p.ftp
	oldS3 := p.s3
	p.remote = nil
	p.smb = nil
	p.ftp = nil
	p.s3 = nil
	p.archive = nil
	p.archDir = ""
	p.netBrowse = true
	p.netHosts = hosts
	if active {
		p.netScanMode = "active /24"
	} else {
		p.netScanMode = "passive"
	}
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())

	m.closeUnusedRemote(oldRemote)
	m.closeUnusedSMB(oldSMB)
	m.closeUnusedFTP(oldFTP)
	m.closeUnusedS3(oldS3)

	smbCount := 0
	for _, h := range hosts {
		if h.HasSMB {
			smbCount++
		}
	}
	if len(hosts) == 0 {
		m.message = "no hosts found (" + p.netScanMode + ") — press S for active /24 SMB scan"
	} else {
		m.message = fmt.Sprintf("found %d host(s) (%d SMB, %s) — Enter:SMB  r:Refresh  S:Active /24", len(hosts), smbCount, p.netScanMode)
	}
	return m, nil
}

// startSMBConnect connects to an SMB host (or host+share) in the
// background, prompting via popSMBCreds whenever authentication is needed.
func (m *model) startSMBConnect(req smbDialRequest) tea.Cmd {
	if m.busy {
		return nil
	}
	alias := req.Alias
	if alias == "" {
		alias = req.Host
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 4)
	m.busy = true
	m.opLabel = "connecting SMB"
	m.opSubj = alias
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.smbCredsReply = nil

	cfgDir := m.smbConfigDirPath()
	store := m.credStore()
	openFn := m.smbOpenSession

	go func() {
		cb := smbConnectCallbacks{
			askCreds: func(ctx context.Context, info smbCredsPromptInfo) (smbCredsReply, error) {
				reply := make(chan smbCredsReply, 1)
				select {
				case ch <- smbCredsPromptMsg{info: info, reply: reply}:
				case <-ctx.Done():
					return smbCredsReply{}, ctx.Err()
				}
				select {
				case res := <-reply:
					return res, nil
				case <-ctx.Done():
					return smbCredsReply{}, ctx.Err()
				}
			},
		}
		cli, err := dialSMB(ctx, cfgDir, store, req, cb, openFn)
		ch <- smbConnectDoneMsg{client: cli, err: err}
		close(ch)
	}()
	return m.waitOp()
}

func (m *model) replySMBCreds(ans smbCredsReply) (tea.Model, tea.Cmd) {
	reply := m.smbCredsReply
	m.smbCredsReply = nil
	if !ans.OK {
		m.cancelOp()
	}
	if reply != nil {
		select {
		case reply <- ans:
		default:
		}
	}
	if m.busy && m.opCh != nil {
		return m, m.waitOp()
	}
	return m, nil
}

func (m *model) finishSMBConnect(cli *smbClient, err error) (tea.Model, tea.Cmd) {
	m.clearBusyState()

	if err != nil {
		if cli != nil {
			_ = cli.Close()
		}
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
		} else {
			m.message = "smb: " + err.Error()
			m.openErrorPopup("SMB Connection Error", err.Error())
		}
		return m, nil
	}

	p := m.panels[m.active]
	if !p.netBrowse && p.remote == nil && p.smb == nil && p.ftp == nil && p.s3 == nil {
		p.localPath = p.path
	}
	oldRemote := p.remote
	oldSMB := p.smb
	oldFTP := p.ftp
	oldS3 := p.s3
	p.remote = nil
	p.ftp = nil
	p.s3 = nil
	p.archive = nil
	p.archDir = ""
	p.netBrowse = false
	p.smb = cli
	p.path = "/"
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	if failedShare := cli.currentShareName(); failedShare != "" && p.lastErr != nil {
		readErr := p.lastErr
		if len(cli.shares) > 0 {
			cli.unmountShare()
			p.history = []panelLoc{p.currentLoc()}
			p.histIdx = 0
			p.reloadSelect(failedShare, false)
		}
		p.ensureVisible(m.listHeight())
		if oldRemote != nil {
			m.closeUnusedRemote(oldRemote)
		}
		if oldSMB != nil && oldSMB != cli {
			m.closeUnusedSMB(oldSMB)
		}
		if oldFTP != nil {
			m.closeUnusedFTP(oldFTP)
		}
		if oldS3 != nil {
			m.closeUnusedS3(oldS3)
		}
		m.message = "smb: " + readErr.Error()
		m.openErrorPopup("SMB Share Error", fmt.Sprintf("Cannot read share %q on %s:\n%s", failedShare, cli.alias, readErr.Error()))
		return m, nil
	}
	p.ensureVisible(m.listHeight())

	if oldRemote != nil {
		m.closeUnusedRemote(oldRemote)
	}
	if oldSMB != nil && oldSMB != cli {
		m.closeUnusedSMB(oldSMB)
	}
	if oldFTP != nil {
		m.closeUnusedFTP(oldFTP)
	}
	if oldS3 != nil {
		m.closeUnusedS3(oldS3)
	}

	if cli.saveWarn != "" {
		m.message = "connected: " + cli.displayPrefix() + " (not saved: " + cli.saveWarn + ")"
	} else {
		m.message = "connected: " + cli.displayPrefix()
	}
	return m, nil
}

// startSMBMountShare mounts a share selected from the smb://host listing.
func (m *model) startSMBMountShare(shareName string) tea.Cmd {
	p := m.panels[m.active]
	if m.busy || p.smb == nil {
		return nil
	}
	cli := p.smb

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 4)
	m.busy = true
	m.opLabel = "mounting SMB"
	m.opSubj = cli.alias + "/" + shareName
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.smbCredsReply = nil

	go func() {
		err := cli.mountShare(ctx, shareName)
		ch <- smbMountDoneMsg{share: shareName, err: err}
		close(ch)
	}()
	return m.waitOp()
}

func (m *model) finishSMBMountShare(shareName string, err error) (tea.Model, tea.Cmd) {
	m.clearBusyState()
	p := m.panels[m.active]
	if err != nil {
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
			return m, nil
		}
		// If the host allowed guest share enumeration but this share
		// requires authentication, re-dial with share set so the user
		// gets the SMB Credentials popup.
		if isSMBAuthError(err) && p.smb != nil {
			cli := p.smb
			usr := cli.username
			if strings.EqualFold(usr, "Guest") {
				usr = ""
			}
			return m, m.startSMBConnect(smbDialRequest{
				Alias:    cli.alias,
				Host:     cli.host,
				Port:     cli.port,
				Share:    shareName,
				Domain:   cli.domain,
				Username: usr,
				FromNet:  cli.fromNet,
			})
		}
		m.message = "smb mount: " + err.Error()
		m.openErrorPopup("SMB Share Error", fmt.Sprintf("Failed to open share %q:\n%s", shareName, err.Error()))
		return m, nil
	}
	if p.smb == nil {
		return m, nil
	}
	p.path = "/"
	p.reloadFresh()
	if p.lastErr != nil {
		readErr := p.lastErr
		p.smb.unmountShare()
		p.reloadSelect(shareName, false)
		p.ensureVisible(m.listHeight())
		m.message = "smb: " + readErr.Error()
		m.openErrorPopup("SMB Share Error", fmt.Sprintf("Cannot read share %q:\n%s", shareName, readErr.Error()))
		return m, nil
	}
	p.pushHistory(p.currentLoc())
	p.ensureVisible(m.listHeight())
	m.message = "mounted: " + p.smb.displayPrefix()
	return m, nil
}

// exitNetworkToLocal leaves net://local and returns the active panel to
// its remembered local directory.
func (m *model) exitNetworkToLocal(p *panel) {
	p.netBrowse = false
	restore := p.localPath
	if restore == "" {
		restore = "/"
	}
	p.path = restore
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())
}

// returnFromSMBShares steps back from smb://host to net://local (when
// entered from the network browser) or disconnects to the local dir.
func (m *model) returnFromSMBShares(p *panel) {
	if p.smb == nil {
		return
	}
	old := p.smb
	fromNet := old.fromNet
	hostIP := old.host
	p.smb = nil
	m.closeUnusedSMB(old)

	if fromNet {
		p.netBrowse = true
		p.history = []panelLoc{p.currentLoc()}
		p.histIdx = 0
		p.reloadSelect(hostIP, false)
		p.ensureVisible(m.listHeight())
		m.message = ""
		return
	}
	restore := p.localPath
	if restore == "" {
		restore = "/"
	}
	p.path = restore
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())
	m.message = "disconnected: " + old.displayPrefix()
}

func (m *model) clearBusyState() {
	m.busy = false
	m.opCh = nil
	m.opCancel = nil
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.smbCredsReply = nil
	m.ftpCredsReply = nil
	m.s3CredsReply = nil
	m.opLabel, m.opSubj, m.opSelectAfter = "", "", ""
	m.resetOpProgress()
}

func (m *model) closeUnusedSMB(c *smbClient) {
	if c == nil {
		return
	}
	for _, p := range m.panels {
		if p != nil && p.smb == c {
			return
		}
	}
	_ = c.Close()
}
