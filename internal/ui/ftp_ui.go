package ui

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Messages sent by the background FTP/FTPS connection goroutine.
type ftpCredsPromptMsg struct {
	info  ftpCredsPromptInfo
	reply chan ftpCredsReply
}

type ftpConnectDoneMsg struct {
	ftp *ftpFS
	err error
}

// Focus order inside the FTP Credentials popup.
const (
	fcFocusUser = iota
	fcFocusPass
	fcFocusSave
	fcFocusButtons
	fcFocusCount
)

// ftpCredsState holds interactive form state for the FTP Credentials popup.
type ftpCredsState struct {
	focus  int
	info   ftpCredsPromptInfo
	user   []rune
	pass   []rune
	save   bool
	errMsg string
}

// Focus order inside the Quick Connect (FTP) dialog.
const (
	fqcFocusName = iota
	fqcFocusHost
	fqcFocusPort
	fqcFocusTLS
	fqcFocusUser
	fqcFocusPass
	fqcFocusPath
	fqcFocusSkipVerify
	fqcFocusSave
	fqcFocusButtons
	fqcFocusCount
)

// ftpQuickConnectState holds interactive form state for Quick Connect (FTP).
type ftpQuickConnectState struct {
	focus      int
	name       []rune
	host       []rune
	port       []rune
	tlsIdx     int // index into ftpTLSModes (plain / explicit / implicit)
	user       []rune
	pass       []rune
	remotePath []rune
	skipVerify bool
	save       bool
	errMsg     string
}

func (m *model) ftpConfigDirPath() string {
	if m.ftpConfigDir != "" {
		return m.ftpConfigDir
	}
	if m.configDir != "" {
		return m.configDir
	}
	return defaultLNNConfigDir()
}

func (m *model) ftpCredStore() smbCredStore {
	if m.ftpCreds != nil {
		return m.ftpCreds
	}
	return defaultFTPCredStore
}

// openFTPCredsPopup raises the Turbo Vision FTP Credentials dialog when
// an FTP server requires authentication (530) or rejects saved credentials.
func (m *model) openFTPCredsPopup(info ftpCredsPromptInfo) {
	fc := &ftpCredsState{
		focus: fcFocusUser,
		info:  info,
		user:  []rune(info.Username),
	}
	if len(fc.user) > 0 {
		fc.focus = fcFocusPass
	}
	m.pop = &popup{
		kind:       popFTPCreds,
		title:      "FTP Credentials",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		fc:         fc,
	}
	m.pending = pendingOp{kind: "ftpcreds", name: info.Alias}
}

// openFTPQuickConnectDialog opens the Quick Connect (FTP) dialog from
// Connections -> FTP -> Quick Connect (FTP)...
func (m *model) openFTPQuickConnectDialog() {
	fqc := &ftpQuickConnectState{
		focus:  fqcFocusHost,
		port:   []rune("21"),
		tlsIdx: 0, // Plain (FTP)
	}
	m.pop = &popup{
		kind:       popFTPQuickConnect,
		title:      "Quick Connect (FTP)",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		fqc:        fqc,
	}
	m.pending = pendingOp{kind: "ftpquickconnect"}
}

// ftpCredsKey handles keys while the FTP Credentials popup is open.
func (m *model) ftpCredsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	fc := p.fc
	if fc == nil {
		return m.cancelPopup()
	}
	s := msg.String()

	switch s {
	case "esc":
		return m.cancelPopup()
	case "tab", "down":
		fc.focus = (fc.focus + 1) % fcFocusCount
		return m, nil
	case "shift+tab", "up":
		fc.focus = (fc.focus + fcFocusCount - 1) % fcFocusCount
		return m, nil
	}

	switch fc.focus {
	case fcFocusUser, fcFocusPass:
		buf := fc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
					fc.errMsg = ""
				}
			}
		case tea.KeySpace:
			if fc.focus == fcFocusPass {
				*buf = append(*buf, ' ')
				fc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				fc.errMsg = ""
			}
		case tea.KeyEnter:
			if fc.focus == fcFocusUser && len(fc.pass) == 0 {
				fc.focus = fcFocusPass
				return m, nil
			}
			return m.commitFTPCreds(fc)
		}

	case fcFocusSave:
		switch s {
		case " ", "enter":
			fc.save = !fc.save
		}

	case fcFocusButtons:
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
				return m.commitFTPCreds(fc)
			}
			return m.cancelPopup()
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
				r := unicode.ToLower(msg.Runes[0])
				for i := range p.buttons {
					if p.buttonHotkey(i) == r {
						p.sel = i
						if p.sel == 0 {
							return m.commitFTPCreds(fc)
						}
						return m.cancelPopup()
					}
				}
			}
		}
	}
	return m, nil
}

func (fc *ftpCredsState) activeTextBuf() *[]rune {
	switch fc.focus {
	case fcFocusUser:
		return &fc.user
	case fcFocusPass:
		return &fc.pass
	default:
		return nil
	}
}

func (m *model) commitFTPCreds(fc *ftpCredsState) (tea.Model, tea.Cmd) {
	ans := ftpCredsReply{
		Username: strings.TrimSpace(string(fc.user)),
		Password: string(fc.pass),
		Save:     fc.save,
		OK:       true,
	}
	m.pop = nil
	m.pending = pendingOp{}
	return m.replyFTPCreds(ans)
}

// cycleFTPTLSMode moves tlsIdx by delta and updates the Port input
// automatically between 21 and 990 when it still holds the old default.
func (fqc *ftpQuickConnectState) cycleTLSMode(delta int) {
	oldDef := strconv.Itoa(defaultFTPPort(ftpTLSModes[fqc.tlsIdx]))
	n := len(ftpTLSModes)
	fqc.tlsIdx = (fqc.tlsIdx + delta + n) % n
	newDef := strconv.Itoa(defaultFTPPort(ftpTLSModes[fqc.tlsIdx]))
	curPort := strings.TrimSpace(string(fqc.port))
	if curPort == "" || curPort == oldDef {
		fqc.port = []rune(newDef)
	}
	fqc.errMsg = ""
}

// ftpQuickConnectKey handles keys while Quick Connect (FTP) is open.
func (m *model) ftpQuickConnectKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	fqc := p.fqc
	if fqc == nil {
		m.closePopup()
		return m, nil
	}
	s := msg.String()

	switch s {
	case "esc":
		m.closePopup()
		return m, nil
	case "tab", "down":
		fqc.focus = (fqc.focus + 1) % fqcFocusCount
		return m, nil
	case "shift+tab", "up":
		fqc.focus = (fqc.focus + fqcFocusCount - 1) % fqcFocusCount
		return m, nil
	}

	switch fqc.focus {
	case fqcFocusName, fqcFocusHost, fqcFocusPort, fqcFocusUser, fqcFocusPass, fqcFocusPath:
		buf := fqc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r < 0x20 {
					continue
				}
				if fqc.focus == fqcFocusPort {
					if r < '0' || r > '9' || len(*buf) >= 5 {
						continue
					}
				}
				*buf = append(*buf, r)
				fqc.errMsg = ""
			}
		case tea.KeySpace:
			if fqc.focus != fqcFocusPort && fqc.focus != fqcFocusHost {
				*buf = append(*buf, ' ')
				fqc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				fqc.errMsg = ""
			}
		case tea.KeyEnter:
			if fqc.focus == fqcFocusName && strings.TrimSpace(string(fqc.host)) == "" {
				fqc.focus = fqcFocusHost
				return m, nil
			}
			p.sel = 0
			return m.commitFTPQuickConnect(fqc)
		}

	case fqcFocusTLS:
		switch s {
		case "left", "h":
			fqc.cycleTLSMode(-1)
		case "right", "l", " ", "enter":
			fqc.cycleTLSMode(1)
		}

	case fqcFocusSkipVerify:
		switch s {
		case " ", "enter":
			fqc.skipVerify = !fqc.skipVerify
			fqc.errMsg = ""
		}

	case fqcFocusSave:
		switch s {
		case " ", "enter":
			fqc.save = !fqc.save
			fqc.errMsg = ""
		}

	case fqcFocusButtons:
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
				return m.commitFTPQuickConnect(fqc)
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
							return m.commitFTPQuickConnect(fqc)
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

func (fqc *ftpQuickConnectState) activeTextBuf() *[]rune {
	switch fqc.focus {
	case fqcFocusName:
		return &fqc.name
	case fqcFocusHost:
		return &fqc.host
	case fqcFocusPort:
		return &fqc.port
	case fqcFocusUser:
		return &fqc.user
	case fqcFocusPass:
		return &fqc.pass
	case fqcFocusPath:
		return &fqc.remotePath
	default:
		return nil
	}
}

// parseFTPHostSpec parses host, host:port, [ipv6]:port, user@host:port,
// or ftp[s|es]://[user@]host[:port][/path] cleanly.
func parseFTPHostSpec(rawHost, rawUser, rawPath string, port int, tlsMode string) (host, user, remotePath string, outPort int, outTLS string) {
	s := strings.TrimSpace(rawHost)
	user = strings.TrimSpace(rawUser)
	remotePath = strings.TrimSpace(rawPath)
	outTLS = normalizeFTPTLSMode(tlsMode)
	outPort = port

	low := strings.ToLower(s)
	switch {
	case strings.HasPrefix(low, "ftpes://"):
		s = s[len("ftpes://"):]
		if outTLS == ftpTLSPlain {
			outTLS = ftpTLSExplicit
		}
	case strings.HasPrefix(low, "ftps://"):
		s = s[len("ftps://"):]
		if outTLS == ftpTLSPlain {
			outTLS = ftpTLSExplicit
		}
	case strings.HasPrefix(low, "ftp://"):
		s = s[len("ftp://"):]
	}

	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		if remotePath == "" {
			remotePath = s[slash:]
		}
		s = s[:slash]
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		if user == "" {
			user = strings.TrimSpace(s[:at])
		}
		s = s[at+1:]
	}

	if h, pStr, err := net.SplitHostPort(s); err == nil {
		if p, perr := strconv.Atoi(pStr); perr == nil && p > 0 && p <= 65535 {
			s = h
			outPort = p
		}
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}

	if outPort <= 0 {
		outPort = defaultFTPPort(outTLS)
	}
	return strings.TrimSpace(s), user, remotePath, outPort, outTLS
}

func (m *model) commitFTPQuickConnect(fqc *ftpQuickConnectState) (tea.Model, tea.Cmd) {
	tlsMode := ftpTLSModes[fqc.tlsIdx]
	port := defaultFTPPort(tlsMode)
	if ps := strings.TrimSpace(string(fqc.port)); ps != "" {
		parsed, err := strconv.Atoi(ps)
		if err != nil || parsed <= 0 || parsed > 65535 {
			fqc.errMsg = "Port must be 1..65535"
			fqc.focus = fqcFocusPort
			return m, nil
		}
		port = parsed
	}

	host, usr, rpath, port, tlsMode := parseFTPHostSpec(
		string(fqc.host),
		string(fqc.user),
		string(fqc.remotePath),
		port,
		tlsMode,
	)
	if host == "" {
		fqc.errMsg = "Host / IP is required"
		fqc.focus = fqcFocusHost
		return m, nil
	}

	name := strings.TrimSpace(string(fqc.name))
	if name == "" {
		name = host
	}
	pw := string(fqc.pass)

	req := ftpDialRequest{
		Alias:         name,
		Host:          host,
		Port:          port,
		TLSMode:       tlsMode,
		SkipTLSVerify: fqc.skipVerify,
		Username:      usr,
		Password:      pw,
		RemotePath:    rpath,
		ExplicitAuth:  usr != "" || pw != "",
		SaveCreds:     fqc.save,
	}
	m.closePopup()
	return m, m.startFTPConnect(req)
}

// buildFTPCredsBox renders the Turbo Vision FTP Credentials dialog box.
func (m *model) buildFTPCredsBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildFTPCredsBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildFTPCredsBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	fc := p.fc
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

	scheme := "ftp://"
	if normalizeFTPTLSMode(fc.info.TLSMode) != ftpTLSPlain {
		scheme = "ftps://"
	}
	target := scheme + fc.info.Alias
	if fc.info.Alias == "" {
		target = scheme + fc.info.Host
	}

	cbBox := "[ ]"
	if fc.save {
		cbBox = "[×]"
	}
	backend := m.ftpCredStore().BackendName()
	cbText := fmt.Sprintf(" %s Save credentials (%s) ", cbBox, backend)
	cbRoom := innerW - 4
	if runewidth.StringWidth(cbText) > cbRoom {
		cbText = " " + cbBox + " Save credentials "
	}
	cbRendered := cbText
	if fc.focus == fcFocusSave {
		cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
	}

	btnFocusIdx := -1
	if fc.focus == fcFocusButtons {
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
	if fc.info.Reason != "" {
		lines = append(lines, "  "+t.MenuKey+fit(fc.info.Reason, max(1, innerW-4))+base+"  ")
	}
	lines = append(lines, "")
	addForm(fcFocusUser, renderRow("Username:", string(fc.user), fc.focus == fcFocusUser))
	addForm(fcFocusPass, renderRow("Password:", strings.Repeat("•", len(fc.pass)), fc.focus == fcFocusPass))
	lines = append(lines, "")
	hit.saveRow = addForm(fcFocusSave, "  "+cbRendered)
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

// buildFTPQuickConnectBox renders the Turbo Vision Quick Connect (FTP) dialog.
func (m *model) buildFTPQuickConnectBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildFTPQuickConnectBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildFTPQuickConnectBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	fqc := p.fqc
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

	renderCycleRow := func(label, val string, focused bool) string {
		innerCycleW := max(4, fieldW-6)
		text := " ◄ " + fit(val, innerCycleW) + " ► "
		style := t.DialogInput
		lbl := fit(label, labelW)
		if focused {
			style = t.DialogBtnSel
			lbl = t.DialogTitle + lbl + base
		}
		return "  " + lbl + " " + style + text + base + "  "
	}

	cbRoom := innerW - 4
	renderCheck := func(checked bool, fullLabel, shortLabel string, focused bool) string {
		box := "[ ]"
		if checked {
			box = "[×]"
		}
		txt := " " + box + " " + fullLabel + " "
		if runewidth.StringWidth(txt) > cbRoom {
			txt = " " + box + " " + shortLabel + " "
		}
		if focused {
			return "  " + t.DialogBtnSel + fit(txt, min(runewidth.StringWidth(txt), cbRoom)) + base
		}
		return "  " + txt
	}

	tlsLabel := ftpTLSModeLabel(ftpTLSModes[fqc.tlsIdx])
	userDisplay := string(fqc.user)
	if userDisplay == "" && fqc.focus != fqcFocusUser {
		userDisplay = "(anonymous)"
	}

	skipRow := renderCheck(fqc.skipVerify, "Skip TLS certificate verify (self-signed)", "Skip TLS cert verify", fqc.focus == fqcFocusSkipVerify)
	saveRow := renderCheck(fqc.save, fmt.Sprintf("Save connection (%s)", m.ftpCredStore().BackendName()), "Save connection", fqc.focus == fqcFocusSave)

	btnFocusIdx := -1
	if fqc.focus == fqcFocusButtons {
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
	addForm(fqcFocusName, renderRow("Name:", string(fqc.name), fqc.focus == fqcFocusName))
	addForm(fqcFocusHost, renderRow("Host/IP:", string(fqc.host), fqc.focus == fqcFocusHost))
	addForm(fqcFocusPort, renderRow("Port:", string(fqc.port), fqc.focus == fqcFocusPort))
	addForm(fqcFocusTLS, renderCycleRow("TLS:", tlsLabel, fqc.focus == fqcFocusTLS))
	addForm(fqcFocusUser, renderRow("Username:", userDisplay, fqc.focus == fqcFocusUser))
	addForm(fqcFocusPass, renderRow("Password:", strings.Repeat("•", len(fqc.pass)), fqc.focus == fqcFocusPass))
	addForm(fqcFocusPath, renderRow("Path:", string(fqc.remotePath), fqc.focus == fqcFocusPath))
	addForm(fqcFocusSkipVerify, skipRow)
	hit.saveRow = addForm(fqcFocusSave, saveRow)
	if fqc.errMsg != "" {
		lines = append(lines, "  "+t.MenuKey+fit(fqc.errMsg, max(1, innerW-4))+base+"  ")
	} else {
		lines = append(lines, "")
	}
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next  ◄/►: TLS  Space: Toggle  Esc: Cancel", innerW))

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// startFTPConnect connects to an FTP/FTPS server in the background,
// prompting via popFTPCreds whenever authentication is required.
func (m *model) startFTPConnect(req ftpDialRequest) tea.Cmd {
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
	m.opLabel = "connecting FTP"
	m.opSubj = alias
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.smbCredsReply = nil
	m.ftpCredsReply = nil

	cfgDir := m.ftpConfigDirPath()
	store := m.ftpCredStore()
	dialFn := m.ftpDial
	if dialFn == nil {
		dialFn = dialFTP
	}

	go func() {
		cb := ftpConnectCallbacks{
			askCreds: func(ctx context.Context, info ftpCredsPromptInfo) (ftpCredsReply, error) {
				reply := make(chan ftpCredsReply, 1)
				select {
				case ch <- ftpCredsPromptMsg{info: info, reply: reply}:
				case <-ctx.Done():
					return ftpCredsReply{}, ctx.Err()
				}
				select {
				case res := <-reply:
					return res, nil
				case <-ctx.Done():
					return ftpCredsReply{}, ctx.Err()
				}
			},
		}
		ffs, err := dialFn(ctx, cfgDir, store, req, cb)
		ch <- ftpConnectDoneMsg{ftp: ffs, err: err}
		close(ch)
	}()
	return m.waitOp()
}

func (m *model) replyFTPCreds(ans ftpCredsReply) (tea.Model, tea.Cmd) {
	reply := m.ftpCredsReply
	m.ftpCredsReply = nil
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

// finishFTPConnect attaches the newly opened FTP/FTPS session to the
// active panel (closing any prior remote session no longer in use) or
// surfaces the connection error in a DN Error dialog.
func (m *model) finishFTPConnect(ffs *ftpFS, err error) (tea.Model, tea.Cmd) {
	m.clearBusyState()

	if err != nil {
		if ffs != nil {
			_ = ffs.Close()
		}
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
		} else {
			m.message = "ftp: " + err.Error()
			m.openErrorPopup("FTP Connection Error", err.Error())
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
	p.s3 = nil
	p.archive = nil
	p.archDir = ""
	p.netBrowse = false
	p.ftp = ffs
	p.path = ffs.homeDir
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())

	if oldRemote != nil {
		m.closeUnusedRemote(oldRemote)
	}
	if oldSMB != nil {
		m.closeUnusedSMB(oldSMB)
	}
	if oldFTP != nil && oldFTP != ffs {
		m.closeUnusedFTP(oldFTP)
	}
	if oldS3 != nil {
		m.closeUnusedS3(oldS3)
	}

	if ffs.saveWarn != "" {
		m.message = "connected: " + ffs.displayPrefix() + " (not saved: " + ffs.saveWarn + ")"
	} else {
		m.message = "connected: " + ffs.displayPrefix()
	}
	return m, nil
}

func (m *model) closeUnusedFTP(f *ftpFS) {
	if f == nil {
		return
	}
	for _, p := range m.panels {
		if p != nil && p.ftp == f {
			return
		}
	}
	_ = f.Close()
}
