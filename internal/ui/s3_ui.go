package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

// Messages sent by the background S3 connection goroutine.
type s3CredsPromptMsg struct {
	info  s3CredsPromptInfo
	reply chan s3CredsReply
}

type s3ConnectDoneMsg struct {
	s3  *s3FS
	err error
}

// Focus order inside the S3 Credentials popup.
const (
	s3cFocusAccessKey = iota
	s3cFocusSecretKey
	s3cFocusSave
	s3cFocusButtons
	s3cFocusCount
)

// s3CredsState holds interactive form state for the S3 Credentials popup.
type s3CredsState struct {
	focus     int
	info      s3CredsPromptInfo
	accessKey []rune
	secretKey []rune
	save      bool
	errMsg    string
}

// Focus order inside the Quick Connect (S3) dialog.
const (
	s3qcFocusName = iota
	s3qcFocusEndpoint
	s3qcFocusRegion
	s3qcFocusBucket
	s3qcFocusAccessKey
	s3qcFocusSecretKey
	s3qcFocusPathStyle
	s3qcFocusSkipVerify
	s3qcFocusSave
	s3qcFocusButtons
	s3qcFocusCount
)

// s3QuickConnectState holds interactive form state for Quick Connect (S3).
type s3QuickConnectState struct {
	focus      int
	name       []rune
	endpoint   []rune
	region     []rune
	bucket     []rune
	accessKey  []rune
	secretKey  []rune
	pathStyle  bool
	skipVerify bool
	save       bool
	errMsg     string
}

func (m *model) s3ConfigDirPath() string {
	if m.s3ConfigDir != "" {
		return m.s3ConfigDir
	}
	if m.configDir != "" {
		return m.configDir
	}
	return defaultLNNConfigDir()
}

func (m *model) s3CredStore() smbCredStore {
	if m.s3Creds != nil {
		return m.s3Creds
	}
	return defaultS3CredStore
}

// buildS3Submenu populates the cascading Connections -> S3 submenu:
// Quick Connect (S3) at the top, followed by saved S3 profiles from
// ~/.config/lnn/s3.json.
func (m *model) buildS3Submenu() []menuEntry {
	items := []menuEntry{
		{
			label:  "Quick Connect (S3)...",
			hotkey: 'q',
			run: func(m *model) (tea.Model, tea.Cmd) {
				m.openS3QuickConnectDialog()
				return m, nil
			},
		},
	}

	profiles := loadS3Profiles(m.s3ConfigDirPath())
	if len(profiles) > 0 {
		items = append(items, menuEntry{sep: true})
		for _, prof := range profiles {
			p := prof // capture loop value
			hint := p.Bucket
			if hint == "" {
				hint = p.Region
			}
			if runewidth.StringWidth(hint) > 18 {
				hint = strings.TrimRight(fit(hint, 18), " ")
			}
			items = append(items, menuEntry{
				label:    p.Name,
				shortcut: hint,
				checked: func(m *model) bool {
					pan := m.panels[m.active]
					return pan.s3 != nil && pan.s3.alias == p.Name
				},
				run: func(m *model) (tea.Model, tea.Cmd) {
					return m, m.startS3Connect(s3DialRequest{
						Alias:         p.Name,
						Endpoint:      p.Endpoint,
						Region:        p.Region,
						Bucket:        p.Bucket,
						Prefix:        p.Prefix,
						AccessKeyID:   p.AccessKeyID,
						PathStyle:     p.PathStyle,
						SkipTLSVerify: p.SkipTLSVerify,
					})
				},
			})
		}
	}
	return items
}

// openS3CredsPopup raises the Turbo Vision S3 Credentials dialog when
// a secret key is missing or rejected by the endpoint.
func (m *model) openS3CredsPopup(info s3CredsPromptInfo) {
	sc := &s3CredsState{
		focus:     s3cFocusAccessKey,
		info:      info,
		accessKey: []rune(info.AccessKeyID),
	}
	if len(sc.accessKey) > 0 {
		sc.focus = s3cFocusSecretKey
	}
	m.pop = &popup{
		kind:       popS3Creds,
		title:      "S3 Credentials",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		s3c:        sc,
	}
	m.pending = pendingOp{kind: "s3creds", name: info.Alias}
}

// openS3QuickConnectDialog opens the Quick Connect (S3) dialog from
// Connections -> S3 -> Quick Connect (S3)...
func (m *model) openS3QuickConnectDialog() {
	sqc := &s3QuickConnectState{
		focus:     s3qcFocusEndpoint,
		endpoint:  []rune("https://s3.amazonaws.com"),
		region:    []rune(defaultS3Region),
		pathStyle: true,
	}
	m.pop = &popup{
		kind:       popS3QuickConnect,
		title:      "Quick Connect (S3)",
		buttons:    []string{"Connect", "Cancel"},
		btnHotkeys: []rune{'c', 'a'},
		sel:        0,
		s3qc:       sqc,
	}
	m.pending = pendingOp{kind: "s3quickconnect"}
}

func (sc *s3CredsState) activeTextBuf() *[]rune {
	switch sc.focus {
	case s3cFocusAccessKey:
		return &sc.accessKey
	case s3cFocusSecretKey:
		return &sc.secretKey
	}
	return nil
}

func (sqc *s3QuickConnectState) activeTextBuf() *[]rune {
	switch sqc.focus {
	case s3qcFocusName:
		return &sqc.name
	case s3qcFocusEndpoint:
		return &sqc.endpoint
	case s3qcFocusRegion:
		return &sqc.region
	case s3qcFocusBucket:
		return &sqc.bucket
	case s3qcFocusAccessKey:
		return &sqc.accessKey
	case s3qcFocusSecretKey:
		return &sqc.secretKey
	}
	return nil
}

// s3CredsKey handles keyboard input while the S3 Credentials popup is open.
func (m *model) s3CredsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	sc := p.s3c
	if sc == nil {
		return m.cancelPopup()
	}
	s := msg.String()

	switch s {
	case "esc":
		return m.cancelPopup()
	case "tab", "down":
		sc.focus = (sc.focus + 1) % s3cFocusCount
		return m, nil
	case "shift+tab", "up":
		sc.focus = (sc.focus + s3cFocusCount - 1) % s3cFocusCount
		return m, nil
	}

	switch sc.focus {
	case s3cFocusAccessKey, s3cFocusSecretKey:
		buf := sc.activeTextBuf()
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					*buf = append(*buf, r)
					sc.errMsg = ""
				}
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				sc.errMsg = ""
			}
		case tea.KeyEnter:
			return m.commitS3Creds(sc)
		}
		return m, nil

	case s3cFocusSave:
		switch s {
		case " ":
			sc.save = !sc.save
		case "enter":
			return m.commitS3Creds(sc)
		}
		return m, nil

	case s3cFocusButtons:
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 && !msg.Alt {
			r := unicode.ToLower(msg.Runes[0])
			for i := range p.buttons {
				if p.buttonHotkey(i) == r {
					p.sel = i
					if p.sel == 0 {
						return m.commitS3Creds(sc)
					}
					return m.cancelPopup()
				}
			}
		}
		switch s {
		case "left", "h":
			if p.sel > 0 {
				p.sel--
			}
		case "right", "l":
			if p.sel < len(p.buttons)-1 {
				p.sel++
			}
		case "enter":
			if p.sel == 0 {
				return m.commitS3Creds(sc)
			}
			return m.cancelPopup()
		}
		return m, nil
	}
	return m, nil
}

func (m *model) commitS3Creds(sc *s3CredsState) (tea.Model, tea.Cmd) {
	ans := s3CredsReply{
		AccessKeyID: strings.TrimSpace(string(sc.accessKey)),
		SecretKey:   string(sc.secretKey),
		Save:        sc.save,
		OK:          true,
	}
	m.pop = nil
	m.pending = pendingOp{}
	return m.replyS3Creds(ans)
}

// s3QuickConnectKey handles keyboard input while Quick Connect (S3) is open.
func (m *model) s3QuickConnectKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	sqc := p.s3qc
	if sqc == nil {
		m.closePopup()
		return m, nil
	}
	s := msg.String()

	switch s {
	case "esc":
		m.closePopup()
		return m, nil
	case "tab", "down":
		sqc.focus = (sqc.focus + 1) % s3qcFocusCount
		return m, nil
	case "shift+tab", "up":
		sqc.focus = (sqc.focus + s3qcFocusCount - 1) % s3qcFocusCount
		return m, nil
	}

	switch sqc.focus {
	case s3qcFocusName, s3qcFocusEndpoint, s3qcFocusRegion, s3qcFocusBucket, s3qcFocusAccessKey, s3qcFocusSecretKey:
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
			if sqc.focus == s3qcFocusName {
				*buf = append(*buf, ' ')
				sqc.errMsg = ""
			}
		case tea.KeyBackspace:
			if len(*buf) > 0 {
				*buf = (*buf)[:len(*buf)-1]
				sqc.errMsg = ""
			}
		case tea.KeyCtrlU:
			*buf = nil
			sqc.errMsg = ""
		case tea.KeyEnter:
			return m.commitS3QuickConnect(sqc)
		}
		return m, nil

	case s3qcFocusPathStyle:
		switch s {
		case " ":
			sqc.pathStyle = !sqc.pathStyle
			sqc.errMsg = ""
		case "enter":
			return m.commitS3QuickConnect(sqc)
		}
		return m, nil

	case s3qcFocusSkipVerify:
		switch s {
		case " ":
			sqc.skipVerify = !sqc.skipVerify
			sqc.errMsg = ""
		case "enter":
			return m.commitS3QuickConnect(sqc)
		}
		return m, nil

	case s3qcFocusSave:
		switch s {
		case " ":
			sqc.save = !sqc.save
			sqc.errMsg = ""
		case "enter":
			return m.commitS3QuickConnect(sqc)
		}
		return m, nil

	case s3qcFocusButtons:
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 && !msg.Alt {
			r := unicode.ToLower(msg.Runes[0])
			for i := range p.buttons {
				if p.buttonHotkey(i) == r {
					p.sel = i
					if p.sel == 0 {
						return m.commitS3QuickConnect(sqc)
					}
					m.closePopup()
					return m, nil
				}
			}
		}
		switch s {
		case "left", "h":
			if p.sel > 0 {
				p.sel--
			}
		case "right", "l":
			if p.sel < len(p.buttons)-1 {
				p.sel++
			}
		case "enter":
			if p.sel == 0 {
				return m.commitS3QuickConnect(sqc)
			}
			m.closePopup()
			return m, nil
		}
		return m, nil
	}
	return m, nil
}

func (m *model) commitS3QuickConnect(sqc *s3QuickConnectState) (tea.Model, tea.Cmd) {
	ep, err := normalizeS3Endpoint(string(sqc.endpoint))
	if err != nil {
		sqc.errMsg = err.Error()
		sqc.focus = s3qcFocusEndpoint
		return m, nil
	}
	bucket := strings.Trim(strings.TrimSpace(string(sqc.bucket)), "/")
	if strings.Contains(bucket, "/") {
		sqc.errMsg = "Bucket must not contain '/'"
		sqc.focus = s3qcFocusBucket
		return m, nil
	}
	region := normalizeS3Region(string(sqc.region))
	alias := strings.TrimSpace(string(sqc.name))
	if alias == "" {
		alias = defaultS3Alias(ep, bucket)
	}
	req := s3DialRequest{
		Alias:         alias,
		Endpoint:      ep,
		Region:        region,
		Bucket:        bucket,
		AccessKeyID:   strings.TrimSpace(string(sqc.accessKey)),
		SecretKey:     string(sqc.secretKey),
		PathStyle:     sqc.pathStyle,
		SkipTLSVerify: sqc.skipVerify,
		Save:          sqc.save,
	}
	m.closePopup()
	return m, m.startS3Connect(req)
}

// buildS3CredsBox renders the Turbo Vision S3 Credentials dialog.
func (m *model) buildS3CredsBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildS3CredsBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildS3CredsBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	sc := p.s3c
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

	const labelW = 11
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

	target := sc.info.Endpoint
	if sc.info.Bucket != "" {
		target += "/" + sc.info.Bucket
	}

	cbBox := "[ ]"
	if sc.save {
		cbBox = "[×]"
	}
	backend := m.s3CredStore().BackendName()
	cbText := fmt.Sprintf(" %s Save secret (%s) ", cbBox, backend)
	cbRoom := innerW - 4
	if runewidth.StringWidth(cbText) > cbRoom {
		cbText = " " + cbBox + " Save secret "
	}
	cbRendered := cbText
	if sc.focus == s3cFocusSave {
		cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
	}

	btnFocusIdx := -1
	if sc.focus == s3cFocusButtons {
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
	addForm(s3cFocusAccessKey, renderRow("Access Key:", string(sc.accessKey), sc.focus == s3cFocusAccessKey))
	addForm(s3cFocusSecretKey, renderRow("Secret Key:", strings.Repeat("•", len(sc.secretKey)), sc.focus == s3cFocusSecretKey))
	lines = append(lines, "")
	hit.saveRow = addForm(s3cFocusSave, "  "+cbRendered)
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

// buildS3QuickConnectBox renders the Turbo Vision Quick Connect (S3) dialog.
func (m *model) buildS3QuickConnectBox(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildS3QuickConnectBoxLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildS3QuickConnectBoxLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	sqc := p.s3qc
	base := t.DialogBase
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6
	if maxInner < 24 {
		maxInner = max(16, maxScreenW-2)
	}
	innerW := 58
	if innerW > maxInner {
		innerW = maxInner
	}

	const labelW = 11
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

	bucketDisplay := string(sqc.bucket)
	if bucketDisplay == "" && sqc.focus != s3qcFocusBucket {
		bucketDisplay = "(all buckets)"
	}
	akDisplay := string(sqc.accessKey)
	if akDisplay == "" && sqc.focus != s3qcFocusAccessKey {
		akDisplay = "(anonymous)"
	}

	pathStyleRow := renderCheck(sqc.pathStyle, "Path-style URLs (MinIO / R2 / Ceph / custom)", "Path-style URLs", sqc.focus == s3qcFocusPathStyle)
	skipRow := renderCheck(sqc.skipVerify, "Skip TLS certificate verify (self-signed)", "Skip TLS cert verify", sqc.focus == s3qcFocusSkipVerify)
	saveRow := renderCheck(sqc.save, fmt.Sprintf("Save profile (Secret -> %s)", m.s3CredStore().BackendName()), "Save profile", sqc.focus == s3qcFocusSave)

	btnFocusIdx := -1
	if sqc.focus == s3qcFocusButtons {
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
	addForm(s3qcFocusName, renderRow("Name:", string(sqc.name), sqc.focus == s3qcFocusName))
	addForm(s3qcFocusEndpoint, renderRow("Endpoint:", string(sqc.endpoint), sqc.focus == s3qcFocusEndpoint))
	addForm(s3qcFocusRegion, renderRow("Region:", string(sqc.region), sqc.focus == s3qcFocusRegion))
	addForm(s3qcFocusBucket, renderRow("Bucket:", bucketDisplay, sqc.focus == s3qcFocusBucket))
	addForm(s3qcFocusAccessKey, renderRow("Access Key:", akDisplay, sqc.focus == s3qcFocusAccessKey))
	addForm(s3qcFocusSecretKey, renderRow("Secret Key:", strings.Repeat("•", len(sqc.secretKey)), sqc.focus == s3qcFocusSecretKey))
	addForm(s3qcFocusPathStyle, pathStyleRow)
	addForm(s3qcFocusSkipVerify, skipRow)
	hit.saveRow = addForm(s3qcFocusSave, saveRow)
	if sqc.errMsg != "" {
		lines = append(lines, "  "+t.MenuKey+fit(sqc.errMsg, max(1, innerW-4))+base+"  ")
	} else {
		lines = append(lines, "")
	}
	for _, br := range btnRows {
		hit.btnRows = append(hit.btnRows, 1+len(lines))
		lines = append(lines, centerVis(br, innerW))
	}
	lines = append(lines, centerVis("Tab: Next   Ctrl+U: Clear   Space: Toggle   Esc: Cancel", innerW))

	box := m.renderDialogBox(p.title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// startS3Connect connects to an S3 endpoint in the background,
// prompting via popS3Creds whenever credentials are missing or rejected.
func (m *model) startS3Connect(req s3DialRequest) tea.Cmd {
	if m.busy {
		return nil
	}
	alias := req.Alias
	if alias == "" {
		alias = defaultS3Alias(req.Endpoint, req.Bucket)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 4)
	m.busy = true
	m.opLabel = "connecting S3"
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
	m.s3CredsReply = nil

	cfgDir := m.s3ConfigDirPath()
	store := m.s3CredStore()
	dialFn := m.s3Dial
	if dialFn == nil {
		dialFn = dialS3
	}

	go func() {
		cb := s3ConnectCallbacks{
			askCreds: func(ctx context.Context, info s3CredsPromptInfo) (s3CredsReply, error) {
				reply := make(chan s3CredsReply, 1)
				select {
				case ch <- s3CredsPromptMsg{info: info, reply: reply}:
				case <-ctx.Done():
					return s3CredsReply{}, ctx.Err()
				}
				select {
				case res := <-reply:
					return res, nil
				case <-ctx.Done():
					return s3CredsReply{}, ctx.Err()
				}
			},
		}
		sfs, err := dialFn(ctx, cfgDir, store, req, cb)
		ch <- s3ConnectDoneMsg{s3: sfs, err: err}
		close(ch)
	}()
	return m.waitOp()
}

func (m *model) replyS3Creds(ans s3CredsReply) (tea.Model, tea.Cmd) {
	reply := m.s3CredsReply
	m.s3CredsReply = nil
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

// finishS3Connect attaches the newly opened S3 session to the active
// panel (closing any prior remote session no longer in use) or surfaces
// the error in a DN Error dialog.
func (m *model) finishS3Connect(sfs *s3FS, err error) (tea.Model, tea.Cmd) {
	m.clearBusyState()

	if err != nil {
		if sfs != nil {
			_ = sfs.Close()
		}
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
		} else {
			m.message = "s3: " + err.Error()
			m.openErrorPopup("S3 Connection Error", err.Error())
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
	p.archive = nil
	p.archDir = ""
	p.netBrowse = false
	p.s3 = sfs
	p.path = sfs.homeDir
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
	if oldFTP != nil {
		m.closeUnusedFTP(oldFTP)
	}
	if oldS3 != nil && oldS3 != sfs {
		m.closeUnusedS3(oldS3)
	}

	if sfs.saveWarn != "" {
		m.message = "connected: " + sfs.displayPrefix() + " (not saved: " + sfs.saveWarn + ")"
	} else {
		m.message = "connected: " + sfs.displayPrefix()
	}
	return m, nil
}

func (m *model) closeUnusedS3(s *s3FS) {
	if s == nil {
		return
	}
	for _, p := range m.panels {
		if p != nil && p.s3 == s {
			return
		}
	}
	_ = s.Close()
}
