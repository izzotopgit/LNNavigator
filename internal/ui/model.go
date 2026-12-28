// Package ui implements the terminal user interface for lnn.
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// Messages sent by background file operations.
type opProgressMsg struct{ progress opProgress }
type opTickMsg struct{}
type opConflictMsg struct {
	info  conflictInfo
	reply chan conflictAction
}
type opDoneMsg struct {
	stats opStats
	err   error
}
type archiveOpenDoneMsg struct {
	panelIdx int
	fsID     string
	dirPath  string
	isRemote bool
	archive  *archiveFS
	err      error
}
type archivePasswordReply struct {
	Password string
	OK       bool
}
type archivePasswordMsg struct {
	title  string
	prompt string
	reply  chan archivePasswordReply
}

// model is the top-level Bubble Tea model: two panels, theme, modal
// popups, full-screen viewer/editor, and background file operations.
type model struct {
	panels   [2]*panel
	active   int
	width    int
	height   int
	message  string
	quitting bool

	configDir             string // user config dir (~/.config/lnn); empty on bare NewModel
	homeDir               string // user home dir for "~" window title shortening
	lastTitle             string // last terminal window title emitted via OSC 2
	hasSavedConfig        bool   // true once config.json was loaded or saved in this session
	savePanelState        bool   // persist & restore panel view/sort/attr preferences (default true)
	savePanelPaths        bool   // persist & restore local panel directories (excluding remotes)
	runExecutables        bool   // run local executable files (+x) on Enter/l (default true)
	fallbackOSOpen        bool   // fall back to xdg-open / open for unmatched files (default false)
	useExternalViewer     bool   // F3 launches externalViewer instead of internal viewer (default false)
	externalViewer        string // path or command for external F3 viewer
	useExternalEditor     bool   // F4 launches externalEditor instead of internal editor (default false)
	externalEditor        string // path or command for external F4 editor
	remoteArchivePromptMB *int   // MiB threshold before prompting on remote archives (nil = default 16)
	localTarPromptMB      *int   // MiB threshold before prompting on local tar* archives (nil = default 128)

	associations []associationRule
	assocLaunch  func(req assocLaunchRequest) error // injectable detached launcher for tests
	openTempDir  string                             // session temp dir for read-only remote/archive opens
	openTempSeq  int                                // monotonic counter for unique temp subdirs

	themes   []loadedTheme
	theme    Theme
	themeIdx int
	now      func() time.Time // clock source for top menu bar (injectable for tests)

	// SSH configuration and dialer (injectable for tests)
	sshDir   string
	sshCreds smbCredStore
	sshDial  func(ctx context.Context, sshDir string, req sshConnectRequest, cb sshConnectCallbacks) (*remoteFS, error)

	// Network discovery & SMB configuration/dialer (injectable for tests)
	smbConfigDir   string
	smbCreds       smbCredStore
	smbOpenSession smbOpenSessionFunc
	netDiscover    netDiscoverFunc

	// FTP configuration and dialer (injectable for tests)
	ftpConfigDir string
	ftpCreds     smbCredStore
	ftpDial      ftpDialFunc

	// S3 configuration and dialer (injectable for tests)
	s3ConfigDir string
	s3Creds     smbCredStore
	s3Dial      s3DialFunc

	// Cloud (rclone) hooks (injectable for tests)
	cloudLookPath   cloudLookPathFunc
	cloudList       cloudListFunc
	cloudDial       cloudDialFunc
	cloudConfigExec cloudConfigExecFunc

	// background file operation / SSH / SMB / LAN scan state
	busy             bool
	opLabel          string // "copying", "moving", "deleting", "connecting", "scanning"
	opSubj           string // subject of the operation (entry name, host alias, scan scope)
	opSelectAfter    string // if non-empty, select this entry in active panel on success
	opClearTagsPanel int    // panel index whose tags should clear on op success (-1 = none)
	lastSelectMask   string // remembered wildcard mask for +/- selection dialogs
	opDoneN          int64
	opTotalN         int64
	opCurSrc         string // active source file/path being copied, moved, extracted, or deleted
	opCurDst         string // active destination path (copy/move/extract)
	opFileDone       int64  // bytes transferred for the active file
	opFileTotal      int64  // total bytes of the active file
	opFilesDone      int    // completed files/items in the current op
	opFilesTotal     int    // total planned files/items in the current op
	opStart          time.Time
	opCh             chan tea.Msg
	opCancel         context.CancelFunc
	conflictReply    chan conflictAction       // non-nil while worker is paused on File Exists dialog
	hostKeyReply     chan bool                 // non-nil while SSH dial is paused on Unknown Host Key dialog
	passwordReply    chan sshPasswordReply     // non-nil while SSH dial is paused on Password dialog
	smbCredsReply    chan smbCredsReply        // non-nil while SMB dial is paused on SMB Credentials dialog
	ftpCredsReply    chan ftpCredsReply        // non-nil while FTP dial is paused on FTP Credentials dialog
	s3CredsReply     chan s3CredsReply         // non-nil while S3 dial is paused on S3 Credentials dialog
	archPassReply    chan archivePasswordReply // non-nil while archive open/extract is paused on Archive Password dialog

	// modal popup state (DN-style floating dialogs); nil = none open.
	pop       *popup
	pending   pendingOp
	findSeq   uint64
	lastFind  findHistory
	savedFind *findDialogState

	// top pull-down menu state (F9); nil when closed.
	menu *menuState

	// full-screen file viewer/editor (F3/F4); nil when closed.
	viewer           *viewer
	cursorCol        int // cursor column within the viewer's current line
	lastViewerSearch viewerSearchHistory

	// bottom command line & foreground shell execution (injectable for tests)
	cmd       cmdLineState
	shellExec func(req shellExecRequest) tea.Cmd

	// mouse interaction state (zero-value safe).
	lastClickTime    time.Time
	lastClickPanel   int
	lastClickIdx     int
	dragScrollActive bool
	dragScrollPanel  int
}

// NewModel builds the initial model with both panels starting in startDir.
func NewModel(startDir string) tea.Model {
	return NewModelWithDirs(startDir, startDir)
}

// NewModelWithDirs builds the initial model with distinct starting
// directories for the left and right panels (pure defaults, no disk config).
func NewModelWithDirs(leftDir, rightDir string) tea.Model {
	themes := builtinLoadedThemes()
	home, _ := os.UserHomeDir()
	return &model{
		panels:           [2]*panel{newPanel(leftDir), newPanel(rightDir)},
		themes:           themes,
		theme:            themes[0].theme,
		themeIdx:         0,
		homeDir:          home,
		savePanelState:   true,
		runExecutables:   true,
		now:              time.Now,
		opClearTagsPanel: -1,
	}
}

// NewModelWithOptions builds the initial model and loads external themes,
// file associations, and persisted settings from opts.ConfigDir (defaulting
// to ~/.config/lnn).
func NewModelWithOptions(leftDir, rightDir string, opts LaunchOptions) tea.Model {
	m := NewModelWithDirs(leftDir, rightDir).(*model)
	cfgDir := strings.TrimSpace(opts.ConfigDir)
	if cfgDir == "" {
		cfgDir = defaultLNNConfigDir()
	}
	m.configDir = cfgDir
	m.reloadThemes(false)
	m.reloadAssociations(false)

	if cfg, ok, err := loadAppConfig(cfgDir); err != nil {
		m.message = "config error: " + err.Error()
	} else if ok {
		m.hasSavedConfig = true
		if warn := m.applyAppConfig(cfg, opts.LeftDirExplicit, opts.RightDirExplicit); warn != "" {
			m.message = warn
		}
	}

	if override := strings.TrimSpace(opts.ThemeOverride); override != "" {
		if !m.setThemeByName(override) {
			m.message = fmt.Sprintf("theme %q not found; using %s", override, m.theme.Name)
		} else {
			m.message = ""
		}
	}
	return m
}

func (m *model) Init() tea.Cmd { return m.syncWindowTitle(nil) }

// screenWidth / screenHeight return effective dimensions with 80x24
// defaults so navigation and rendering agree even before WindowSizeMsg.
func (m *model) screenWidth() int {
	if m.width <= 0 {
		return 80
	}
	return m.width
}

func (m *model) screenHeight() int {
	if m.height <= 0 {
		return 24
	}
	return m.height
}

// listHeight is how many entry rows fit inside each DN panel.
// Row budget: 1 menu bar + 1 panel top border + 1 column header +
// listHeight entries + 1 footer separator + 1 footer info +
// 1 panel bottom border + 1 status bar + 1 F-key bar = height.
func (m *model) listHeight() int {
	h := m.screenHeight() - 8
	if h < 1 {
		h = 1
	}
	return h
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	return next, m.syncWindowTitle(cmd)
}

func (m *model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		for _, p := range m.panels {
			p.ensureVisible(m.listHeight())
		}
		return m, nil

	case opProgressMsg:
		if m.busy {
			p := msg.progress
			if p.label != "" && p.label != m.opLabel {
				m.opLabel = p.label
				m.opStart = m.nowTime()
			}
			m.opDoneN, m.opTotalN = p.done, p.total
			if p.curSrc != "" {
				m.opCurSrc = p.curSrc
			}
			if p.curDst != "" {
				m.opCurDst = p.curDst
			}
			m.opFileDone, m.opFileTotal = p.fileDone, p.fileTotal
			m.opFilesDone, m.opFilesTotal = p.filesDone, p.filesTotal
			return m, m.waitOp()
		}
		return m, nil

	case opTickMsg:
		if m.busy && m.pop == nil && m.opCh != nil {
			return m, m.waitOp()
		}
		return m, nil

	case opConflictMsg:
		if m.busy {
			m.conflictReply = msg.reply
			m.openConflictPopup(msg.info)
			// Pause waitOp() until the user answers the conflict popup.
			return m, nil
		}
		return m, nil

	case opDoneMsg:
		return m.finishOp(msg.stats, msg.err)

	case archiveOpenDoneMsg:
		return m.finishArchiveOpen(msg)

	case remoteOpenReadyMsg:
		return m.finishRemoteOpen(msg)

	case remoteToolReadyMsg:
		return m.finishRemoteToolDownload(msg)

	case remoteEditUploadDoneMsg:
		return m.finishRemoteEditUpload(msg)

	case archivePasswordMsg:
		if m.busy {
			m.archPassReply = msg.reply
			m.openArchivePasswordPopup(msg.title, msg.prompt, "archivepass")
			return m, nil
		}
		return m, nil

	case sshHostKeyMsg:
		if m.busy {
			m.hostKeyReply = msg.reply
			m.openHostKeyPopup(msg.info)
			return m, nil
		}
		return m, nil

	case sshPasswordMsg:
		if m.busy {
			m.passwordReply = msg.reply
			m.openPasswordPopup(msg.title, msg.prompt, msg.canSave)
			return m, nil
		}
		return m, nil

	case sshConnectDoneMsg:
		return m.finishSSHConnect(msg.remote, msg.err)

	case netDiscoverDoneMsg:
		return m.finishNetDiscover(msg.hosts, msg.active, msg.err)

	case smbCredsPromptMsg:
		if m.busy {
			m.smbCredsReply = msg.reply
			m.openSMBCredsPopup(msg.info)
			return m, nil
		}
		return m, nil

	case smbConnectDoneMsg:
		return m.finishSMBConnect(msg.client, msg.err)

	case smbMountDoneMsg:
		return m.finishSMBMountShare(msg.share, msg.err)

	case ftpCredsPromptMsg:
		if m.busy {
			m.ftpCredsReply = msg.reply
			m.openFTPCredsPopup(msg.info)
			return m, nil
		}
		return m, nil

	case ftpConnectDoneMsg:
		return m.finishFTPConnect(msg.ftp, msg.err)

	case s3CredsPromptMsg:
		if m.busy {
			m.s3CredsReply = msg.reply
			m.openS3CredsPopup(msg.info)
			return m, nil
		}
		return m, nil

	case s3ConnectDoneMsg:
		return m.finishS3Connect(msg.s3, msg.err)

	case cloudConnectDoneMsg:
		return m.finishCloudConnect(msg.remote, msg.err)

	case cloudConfigDoneMsg:
		return m.finishCloudConfig(msg)

	case shellExecDoneMsg:
		return m.finishShellExec(msg)

	case findUpdateMsg:
		return m.handleFindUpdate(msg)

	case findDoneMsg:
		return m.handleFindDone(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		m.lastClickTime = time.Time{}
		m.dragScrollActive = false
		// The viewer is modal: while open it swallows every key.
		if m.viewer != nil {
			return m.viewerKey(msg)
		}
		// A popup owns the keyboard while open.
		if m.pop != nil {
			return m.popupKey(msg)
		}
		// The F9 pull-down top menu owns the keyboard while open.
		if m.menu != nil {
			return m.menuKey(msg)
		}
		// While a file operation or SSH connect runs, only cancel/quit get through.
		if m.busy {
			switch msg.String() {
			case "esc":
				m.cancelOp()
			case "q", "f10", "ctrl+c":
				m.cancelOp()
				m.prepareQuit()
				return m, tea.Quit
			}
			return m, nil
		}
		// Focused bottom command line owns keyboard input until Enter/Esc.
		if m.cmd.focused {
			return m.cmdLineKey(msg)
		}
		// DN-style quick find: Alt+<char> type-ahead search on the
		// active panel. Handled before the String() switch so any
		// character works.
		if msg.Alt && msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
			p := m.panels[m.active]
			if p.quickFind(msg.Runes[0]) {
				p.ensureVisible(m.listHeight())
				m.message = ""
			} else {
				m.message = "no match: " + string(msg.Runes[0])
			}
			return m, nil
		}
		switch msg.String() {
		case "q", "esc", "f10", "ctrl+c":
			m.prepareQuit()
			return m, tea.Quit

		case "tab":
			m.active = 1 - m.active
			return m, nil

		case "up", "k":
			m.panels[m.active].move(-1, m.listHeight())
			return m, nil

		case "down", "j":
			m.panels[m.active].move(1, m.listHeight())
			return m, nil

		case "left":
			p := m.panels[m.active]
			if p.viewMode == viewBrief {
				p.move(-m.listHeight(), m.listHeight())
			}
			return m, nil

		case "right":
			p := m.panels[m.active]
			if p.viewMode == viewBrief {
				p.move(m.listHeight(), m.listHeight())
			}
			return m, nil

		case "pgup":
			p := m.panels[m.active]
			lh := m.listHeight()
			p.move(-p.pageSize(lh), lh)
			return m, nil

		case "pgdown", " ":
			p := m.panels[m.active]
			lh := m.listHeight()
			p.move(p.pageSize(lh), lh)
			return m, nil

		case "g", "home":
			m.panels[m.active].jumpTop()
			return m, nil

		case "G", "end":
			m.panels[m.active].jumpBottom(m.listHeight())
			return m, nil

		case "enter", "l":
			return m.activateSelected(false)

		case "backspace", "h":
			p := m.panels[m.active]
			if p.netBrowse {
				m.exitNetworkToLocal(p)
				m.message = ""
				return m, nil
			}
			if p.isSMBShares() {
				m.returnFromSMBShares(p)
				return m, nil
			}
			p.chdirUp(m.listHeight())
			m.message = ""
			return m, nil

		case "S":
			if m.panels[m.active].netBrowse {
				return m, m.startNetDiscover(true)
			}
			return m, nil

		case "r", "ctrl+r":
			if m.panels[m.active].netBrowse {
				return m, m.startNetDiscover(false)
			}
			return m, nil

		case "[", "]":
			m.histNav(msg.String() == "[")
			return m, nil

		case "s":
			m.cycleSort()
			return m, nil

		case "v":
			m.cycleViewMode()
			return m, nil

		case "a":
			m.toggleAttr()
			return m, nil

		case "insert", "ctrl+t":
			m.toggleTagAtCursor()
			return m, nil

		case "+":
			m.startMaskSelect(true)
			return m, nil

		case "-":
			m.startMaskSelect(false)
			return m, nil

		case "*":
			m.invertActiveSelection()
			return m, nil

		case "f1":
			m.openHelpPopup()
			return m, nil

		case "f2":
			m.cycleSort()
			return m, nil

		case "f3":
			return m.openViewer(false)

		case "f4":
			return m.openViewer(true)

		case "f5":
			return m, m.startCopy()

		case "f6":
			return m.startMove()

		case "f7":
			return m.startMkdir()

		case "alt+f7", "ctrl+f":
			m.openFindDialog()
			return m, nil

		case "f8":
			return m.startDelete()

		case "f9":
			m.openMenu(0)
			return m, nil

		case "ctrl+o":
			return m, m.openOutputScreen()

		case ":", "!", "ctrl+e":
			m.focusCmdLine()
			return m, nil

		case "alt+enter", "ctrl+j":
			m.insertFocusedEntryName()
			return m, nil
		}
	}
	return m, nil
}

// activateSelected enters the focused directory, archive, SMB host, or
// SMB share on the active panel. When openFileInViewer is true (used by
// mouse double-click), regular non-archive files open in the viewer.
func (m *model) activateSelected(openFileInViewer bool) (tea.Model, tea.Cmd) {
	p := m.panels[m.active]
	if p.netBrowse {
		if p.cursor < 0 || p.cursor >= len(p.entries) {
			return m, nil
		}
		e := p.entries[p.cursor]
		if e.isParent {
			m.exitNetworkToLocal(p)
			m.message = ""
			return m, nil
		}
		if e.netHost != nil {
			h := *e.netHost
			return m, m.startSMBConnect(smbDialRequest{
				Alias:      h.preferredAlias(),
				Host:       h.IP,
				Candidates: []string{h.IP, h.LocalName, h.DNSName},
				FromNet:    true,
			})
		}
		return m, nil
	}
	if p.isSMBShares() {
		if p.cursor < 0 || p.cursor >= len(p.entries) {
			return m, nil
		}
		e := p.entries[p.cursor]
		if e.isParent {
			m.returnFromSMBShares(p)
			return m, nil
		}
		return m, m.startSMBMountShare(e.name)
	}
	if !p.inArchive() && p.cursor >= 0 && p.cursor < len(p.entries) {
		e := p.entries[p.cursor]
		if !e.isParent && !e.isDir && isArchivePath(e.name) {
			return m.requestOpenArchive(m.active, e)
		}
	}
	wasDir := p.cursor >= 0 && p.cursor < len(p.entries) && p.entries[p.cursor].isDir
	if np, err := p.chdir(m.listHeight()); err != nil {
		m.message = err.Error()
		if wasDir || p.isSMB() || p.isFTP() {
			title := "Directory Error"
			if p.isSMB() {
				title = "SMB Error"
			} else if p.isFTP() {
				title = "FTP Error"
			} else if p.remote != nil {
				title = "SFTP Error"
			}
			m.openErrorPopup(title, err.Error())
		}
	} else if np != "" {
		m.message = ""
	} else if p.cursor < len(p.entries) {
		e := p.entries[p.cursor]
		if !e.isParent && !e.isDir {
			return m.activateRegularFile(p, e, openFileInViewer)
		}
		if openFileInViewer {
			return m.openViewer(false)
		}
		m.message = "not a directory: " + e.name
	}
	return m, nil
}

// setViewMode switches the active panel to a specific view mode.
func (m *model) setViewMode(mode int) {
	p := m.panels[m.active]
	p.viewMode = mode
	p.ensureVisible(m.listHeight())
	m.message = "view: " + viewModeNames[p.viewMode]
}

// cycleViewMode cycles the active panel between:
// detailed (default: Name │ Size │ Date [│ Attr]),
// detailed+ext (classic DN with responsive Ext column), and
// brief (DN 3-column files-only: Name │ Name │ Name).
func (m *model) cycleViewMode() {
	p := m.panels[m.active]
	m.setViewMode((p.viewMode + 1) % len(viewModeNames))
}

// toggleAttr shows or hides the POSIX file attributes column (Attr) on
// the active panel (appears automatically whenever panel width allows).
func (m *model) toggleAttr() {
	p := m.panels[m.active]
	p.showAttr = !p.showAttr
	if p.showAttr {
		m.message = "attributes column: on"
	} else {
		m.message = "attributes column: off"
	}
}

// setTheme selects a loaded palette by index.
func (m *model) setTheme(idx int) {
	if len(m.themes) == 0 {
		m.themes = builtinLoadedThemes()
	}
	if idx < 0 || idx >= len(m.themes) {
		return
	}
	m.themeIdx = idx
	m.theme = m.themes[idx].theme
	m.message = "theme: " + m.theme.Name
}

// setThemeByName selects the first loaded theme matching name
// (case-insensitive) and returns true if found.
func (m *model) setThemeByName(name string) bool {
	if len(m.themes) == 0 {
		m.themes = builtinLoadedThemes()
	}
	target := strings.TrimSpace(name)
	for i, lt := range m.themes {
		if strings.EqualFold(lt.theme.Name, target) {
			m.setTheme(i)
			return true
		}
	}
	return false
}

// cycleTheme switches to the next loaded palette.
func (m *model) cycleTheme() {
	if len(m.themes) == 0 {
		m.themes = builtinLoadedThemes()
	}
	m.setTheme((m.themeIdx + 1) % len(m.themes))
}

// histNav walks the active panel's directory history.
func (m *model) histNav(back bool) {
	p := m.panels[m.active]
	var moved bool
	if back {
		moved = p.histBack()
	} else {
		moved = p.histFwd()
	}
	if moved {
		m.message = ""
	} else if back {
		m.message = "no earlier location"
	} else {
		m.message = "no later location"
	}
}

// setSortMode sets the active panel's sort mode, re-sorting while
// keeping the cursor on the same entry.
func (m *model) setSortMode(mode int) {
	p := m.panels[m.active]
	keep := ""
	if p.cursor >= 0 && p.cursor < len(p.entries) {
		keep = p.entries[p.cursor].name
	}
	p.sortMode = mode
	sortEntries(p.entries, p.sortMode)
	p.cursor = 0
	p.offset = 0
	if keep != "" {
		for i, e := range p.entries {
			if e.name == keep {
				p.cursor = i
				break
			}
		}
		p.ensureVisible(m.listHeight())
	}
	m.message = "sort: " + sortModeNames[p.sortMode]
}

// cycleSort advances the active panel to the next sort mode.
func (m *model) cycleSort() {
	p := m.panels[m.active]
	m.setSortMode((p.sortMode + 1) % len(sortModeNames))
}

// toggleTagAtCursor toggles the focused entry's tag and advances the
// cursor down by one row (classic DN Insert behavior).
func (m *model) toggleTagAtCursor() {
	p := m.panels[m.active]
	if !p.canTag() {
		m.message = "cannot tag items here"
		return
	}
	p.toggleTagAtCursor(m.listHeight())
	m.message = ""
}

// startMaskSelect opens the DN Select (+) or Unselect (-) wildcard mask dialog.
func (m *model) startMaskSelect(selectMode bool) {
	p := m.panels[m.active]
	if !p.canTag() {
		m.message = "cannot tag items here"
		return
	}
	prefill := m.lastSelectMask
	if prefill == "" {
		prefill = "*"
	}
	if selectMode {
		m.openInputPopup("Select", "Select files matching mask (use ; for multiple):", prefill)
		m.pop.checkLabel = "Include directories"
	} else {
		m.openInputPopup("Unselect", "Unselect items matching mask (use ; for multiple):", prefill)
	}
	m.pop.replaceOnType = true
	m.pending = pendingOp{kind: "maskselect", selectMode: selectMode}
}

// commitMaskSelect applies the entered wildcard mask to the active panel.
func (m *model) commitMaskSelect(p *popup, selectMode bool) (tea.Model, tea.Cmd) {
	mask := strings.TrimSpace(string(p.buf))
	if mask == "" {
		m.message = ""
		return m, nil
	}
	m.lastSelectMask = mask
	ap := m.panels[m.active]
	matched, err := ap.selectByMask(mask, selectMode, p.saveChecked)
	if err != nil {
		m.message = err.Error()
		return m, nil
	}
	count, _, _ := ap.tagStats()
	if selectMode {
		m.message = fmt.Sprintf("selected %d matching (%d tagged)", matched, count)
	} else {
		m.message = fmt.Sprintf("unselected %d matching (%d tagged)", matched, count)
	}
	return m, nil
}

// invertActiveSelection flips file tags on the active panel (* key).
func (m *model) invertActiveSelection() {
	p := m.panels[m.active]
	if !p.canTag() {
		m.message = "cannot tag items here"
		return
	}
	n := p.invertSelection()
	if n == 0 {
		m.message = "selection cleared"
	} else {
		m.message = fmt.Sprintf("inverted selection (%d tagged)", n)
	}
}

// clearActiveSelection clears all tags on the active panel.
func (m *model) clearActiveSelection() {
	p := m.panels[m.active]
	p.clearTags()
	m.message = "selection cleared"
}

// activeOpTargets returns the batch of tagged entries when one or more
// entries are tagged on the active panel, otherwise the focused entry.
func (m *model) activeOpTargets() ([]entry, bool) {
	p := m.panels[m.active]
	if tagged := p.taggedEntries(); len(tagged) > 0 {
		return tagged, true
	}
	if e, ok := m.currentTarget(); ok {
		return []entry{e}, false
	}
	return nil, false
}

// currentTarget returns the entry under the cursor of the active panel.
// Synthetic ".." rows and directory read error rows are not valid targets.
func (m *model) currentTarget() (entry, bool) {
	p := m.panels[m.active]
	if p.cursor < 0 || p.cursor >= len(p.entries) {
		return entry{}, false
	}
	e := p.entries[p.cursor]
	if e.isParent || strings.HasPrefix(e.name, "error: ") {
		return entry{}, false
	}
	return e, true
}

// startCopy (F5) opens DN's Copy (or Extract) dialog pre-filled with
// the opposite panel's directory (or the entry's own name when both
// panels show the same directory on the same filesystem, allowing
// in-place duplication). When entries are tagged, copies/extracts all
// tagged entries in a single batch.
func (m *model) startCopy() tea.Cmd {
	p := m.panels[m.active]
	if p.isVirtualBrowser() {
		if p.netBrowse {
			m.message = "press Enter to connect via SMB first"
		} else {
			m.message = "enter an SMB share first"
		}
		return nil
	}
	targets, fromTags := m.activeOpTargets()
	if len(targets) == 0 {
		m.message = "nothing to copy"
		return nil
	}
	other := m.panels[1-m.active]
	if other.inArchive() {
		m.message = "destination archive is read-only"
		return nil
	}
	if other.isVirtualBrowser() {
		m.message = "cannot copy into network/share list"
		return nil
	}
	dstFS := other.fs()
	dstLabel := other.remotePrefix()
	if p.inArchive() {
		if len(targets) > 1 {
			inners := make([]string, len(targets))
			for i, e := range targets {
				inners[i] = joinInner(p.archDir, e.name)
			}
			m.openCopyMoveBatchDialog("extract", len(inners), other.path, other.path, dstLabel)
			m.pending.srcFS = hostFS
			m.pending.dstFS = dstFS
			m.pending.dstDir = other.path
			m.pending.archive = p.archive
			m.pending.archInners = inners
			m.pending.clearTags = fromTags
			return nil
		}
		e := targets[0]
		inner := joinInner(p.archDir, e.name)
		m.openCopyMoveDialog("extract", inner, other.path, e.name, other.path, dstLabel)
		m.pending.srcFS = hostFS
		m.pending.dstFS = dstFS
		m.pending.dstDir = other.path
		m.pending.archive = p.archive
		m.pending.archInner = inner
		m.pending.clearTags = fromTags
		return nil
	}
	srcFS := p.fs()
	sameFS := srcFS.ID() == dstFS.ID()
	if !sameFS && !other.isRemote() && p.isRemote() {
		dstLabel = "local"
	}
	if len(targets) > 1 {
		srcs := make([]string, len(targets))
		for i, e := range targets {
			srcs[i] = srcFS.Join(p.path, e.name)
		}
		if sameFS && srcFS.Clean(other.path) == srcFS.Clean(p.path) {
			dstLabel = ""
		}
		m.openCopyMoveBatchDialog("copy", len(srcs), p.path, other.path, dstLabel)
		m.pending.srcFS = srcFS
		m.pending.dstFS = dstFS
		m.pending.dstDir = other.path
		m.pending.srcs = srcs
		m.pending.clearTags = fromTags
		return nil
	}
	e := targets[0]
	src := srcFS.Join(p.path, e.name)
	prefill := other.path
	if sameFS && srcFS.Clean(other.path) == srcFS.Clean(p.path) {
		prefill = e.name
		dstLabel = ""
	} else if sameFS && e.isDir && srcFS.IsSubpath(src, dstFS.Join(other.path, e.name)) {
		m.message = "cannot copy directory into itself"
		return nil
	}
	m.openCopyMoveDialog("copy", src, p.path, e.name, prefill, dstLabel)
	m.pending.srcFS = srcFS
	m.pending.dstFS = dstFS
	m.pending.dstDir = other.path
	m.pending.clearTags = fromTags
	return nil
}

// startMove (F6) opens DN's Rename / Move dialog pre-filled with the
// opposite panel's directory (or the entry's own name when both panels
// show the same directory on the same filesystem for in-place rename).
// When entries are tagged, moves all tagged entries in a single batch.
func (m *model) startMove() (tea.Model, tea.Cmd) {
	p := m.panels[m.active]
	if p.isVirtualBrowser() {
		if p.netBrowse {
			m.message = "press Enter to connect via SMB first"
		} else {
			m.message = "enter an SMB share first"
		}
		return m, nil
	}
	targets, _ := m.activeOpTargets()
	if len(targets) == 0 {
		m.message = "nothing to move"
		return m, nil
	}
	other := m.panels[1-m.active]
	if p.inArchive() || other.inArchive() {
		m.message = "archive is read-only (use F5 to extract)"
		return m, nil
	}
	if other.isVirtualBrowser() {
		m.message = "cannot move into network/share list"
		return m, nil
	}
	srcFS := p.fs()
	dstFS := other.fs()
	sameFS := srcFS.ID() == dstFS.ID()
	dstLabel := other.remotePrefix()
	if !sameFS && !other.isRemote() && p.isRemote() {
		dstLabel = "local"
	}
	if len(targets) > 1 {
		srcs := make([]string, len(targets))
		for i, e := range targets {
			srcs[i] = srcFS.Join(p.path, e.name)
		}
		if sameFS && srcFS.Clean(other.path) == srcFS.Clean(p.path) {
			dstLabel = ""
		}
		m.openCopyMoveBatchDialog("move", len(srcs), p.path, other.path, dstLabel)
		m.pending.srcFS = srcFS
		m.pending.dstFS = dstFS
		m.pending.dstDir = other.path
		m.pending.srcs = srcs
		return m, nil
	}
	e := targets[0]
	src := srcFS.Join(p.path, e.name)
	prefill := other.path
	if sameFS && srcFS.Clean(other.path) == srcFS.Clean(p.path) {
		prefill = e.name
		dstLabel = ""
	} else if sameFS && e.isDir && srcFS.IsSubpath(src, dstFS.Join(other.path, e.name)) {
		m.message = "cannot move directory into itself"
		return m, nil
	}
	m.openCopyMoveDialog("move", src, p.path, e.name, prefill, dstLabel)
	m.pending.srcFS = srcFS
	m.pending.dstFS = dstFS
	m.pending.dstDir = other.path
	return m, nil
}

// resolveBatchDstDir resolves the destination directory path on dstFS
// for a multi-item batch copy, move, or extract operation.
func resolveBatchDstDir(srcFS, dstFS fileSystem, srcDir, dstDir, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if srcFS == nil {
		srcFS = hostFS
	}
	if dstFS == nil {
		dstFS = hostFS
	}
	target := raw
	if !dstFS.IsAbs(target) {
		base := srcDir
		if srcFS.ID() != dstFS.ID() && dstDir != "" {
			base = dstDir
		}
		target = dstFS.Join(base, target)
	}
	return dstFS.Clean(target)
}

// resolveCopyMoveDst resolves the user-entered local destination path
// from DN's Copy/Move dialog.
func resolveCopyMoveDst(src, srcDir, raw string) string {
	return resolveCopyMoveDstFS(hostFS, hostFS, src, srcDir, srcDir, raw)
}

// resolveCopyMoveDstFS resolves the destination path on dstFS. Relative
// paths resolve against srcDir on the same filesystem, or dstDir when
// copying/moving across different filesystems (e.g. local <-> SFTP).
func resolveCopyMoveDstFS(srcFS, dstFS fileSystem, src, srcDir, dstDir, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if srcFS == nil {
		srcFS = hostFS
	}
	if dstFS == nil {
		dstFS = hostFS
	}
	trailingSep := strings.HasSuffix(raw, "/") || (dstFS.ID() == hostFS.ID() && strings.HasSuffix(raw, string(filepath.Separator)))
	target := raw
	if !dstFS.IsAbs(target) {
		base := srcDir
		if srcFS.ID() != dstFS.ID() && dstDir != "" {
			base = dstDir
		}
		target = dstFS.Join(base, target)
	}
	target = dstFS.Clean(target)
	baseName := srcFS.Base(src)
	if trailingSep {
		return dstFS.Join(target, baseName)
	}
	samePath := srcFS.ID() == dstFS.ID() && dstFS.Clean(target) == srcFS.Clean(src)
	if info, err := dstFS.Stat(target); err == nil && info.IsDir() && !samePath {
		return dstFS.Join(target, baseName)
	}
	return target
}

// commitCopyMoveDialog launches the background copy, extract, or move
// using the destination and overwrite mode selected in DN's dialog.
func (m *model) commitCopyMoveDialog(p *popup, pend pendingOp) (tea.Model, tea.Cmd) {
	mode := overwriteMode(p.radio)
	srcFS := pend.srcFS
	if srcFS == nil {
		srcFS = hostFS
	}
	dstFS := pend.dstFS
	if dstFS == nil {
		dstFS = hostFS
	}

	if pend.batch {
		dstDir := resolveBatchDstDir(srcFS, dstFS, pend.srcDir, pend.dstDir, string(p.buf))
		if dstDir == "" {
			m.message = ""
			return m, nil
		}
		if info, err := dstFS.Stat(dstDir); err == nil && !info.IsDir() {
			m.message = "destination must be a directory for multiple items"
			return m, nil
		}
		m.opSelectAfter = ""
		if pend.kind == "extract" {
			if pend.clearTags {
				m.opClearTagsPanel = m.active
			}
			return m, m.startArchiveExtractOp(pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver, askPass archivePasswordPrompter) (opStats, error) {
				return extractManyArchiveToFS(ctx, pend.archive, pend.archInners, dstFS, dstDir, copyOpts{mode: mode, onProgress: prog, onConflict: ask, onPassword: askPass})
			})
		}
		sameFS := srcFS.ID() == dstFS.ID()
		if sameFS {
			if srcFS.Clean(dstDir) == srcFS.Clean(pend.srcDir) {
				m.message = "source and destination are the same"
				return m, nil
			}
			for _, src := range pend.srcs {
				dst := dstFS.Join(dstDir, srcFS.Base(src))
				if info, err := srcFS.Lstat(src); err == nil && info.IsDir() && srcFS.IsSubpath(src, dst) {
					if pend.kind == "copy" {
						m.message = "cannot copy directory into itself"
					} else {
						m.message = "cannot move directory into itself"
					}
					return m, nil
				}
			}
		}
		if pend.kind == "copy" {
			if pend.clearTags {
				m.opClearTagsPanel = m.active
			}
			return m, m.startOp("copying", pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver) (opStats, error) {
				return copyManyBetween(ctx, srcFS, pend.srcs, dstFS, dstDir, copyOpts{mode: mode, onProgress: prog, onConflict: ask})
			})
		}
		return m, m.startOp("moving", pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver) (opStats, error) {
			return moveManyBetween(ctx, srcFS, pend.srcs, dstFS, dstDir, copyOpts{mode: mode, onProgress: prog, onConflict: ask})
		})
	}

	if pend.kind == "extract" {
		dst := resolveCopyMoveDstFS(hostFS, dstFS, pend.name, pend.srcDir, pend.dstDir, string(p.buf))
		if dst == "" {
			m.message = ""
			return m, nil
		}
		m.opSelectAfter = ""
		if pend.clearTags {
			m.opClearTagsPanel = m.active
		}
		return m, m.startArchiveExtractOp(pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver, askPass archivePasswordPrompter) (opStats, error) {
			return extractArchiveToFS(ctx, pend.archive, pend.archInner, dstFS, dst, copyOpts{mode: mode, onProgress: prog, onConflict: ask, onPassword: askPass})
		})
	}

	dst := resolveCopyMoveDstFS(srcFS, dstFS, pend.src, pend.srcDir, pend.dstDir, string(p.buf))
	if dst == "" {
		m.message = ""
		return m, nil
	}
	sameFS := srcFS.ID() == dstFS.ID()
	if sameFS && srcFS.Clean(dst) == srcFS.Clean(pend.src) {
		m.message = "source and destination are the same"
		return m, nil
	}
	if sameFS {
		if info, err := srcFS.Lstat(pend.src); err == nil && info.IsDir() && srcFS.IsSubpath(pend.src, dst) {
			if pend.kind == "copy" {
				m.message = "cannot copy directory into itself"
			} else {
				m.message = "cannot move directory into itself"
			}
			return m, nil
		}
	}

	// If the destination lands in the active panel (in-place rename or
	// duplicate), follow the new entry name with the cursor on success.
	selectAfter := ""
	activeFS := m.panels[m.active].fs()
	if dstFS.ID() == activeFS.ID() && dstFS.Clean(dstFS.Dir(dst)) == activeFS.Clean(m.panels[m.active].path) {
		selectAfter = dstFS.Base(dst)
	}

	if pend.kind == "copy" {
		m.opSelectAfter = selectAfter
		if pend.clearTags {
			m.opClearTagsPanel = m.active
		}
		return m, m.startOp("copying", pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver) (opStats, error) {
			return copyBetween(ctx, srcFS, pend.src, dstFS, dst, copyOpts{mode: mode, onProgress: prog, onConflict: ask})
		})
	}
	m.opSelectAfter = selectAfter
	return m, m.startOp("moving", pend.name, func(ctx context.Context, prog progressFunc, ask conflictResolver) (opStats, error) {
		return moveBetween(ctx, srcFS, pend.src, dstFS, dst, copyOpts{mode: mode, onProgress: prog, onConflict: ask})
	})
}

// replyConflict delivers the user's File Exists choice to the paused
// background worker and resumes listening on opCh.
func (m *model) replyConflict(act conflictAction) (tea.Model, tea.Cmd) {
	reply := m.conflictReply
	m.conflictReply = nil
	if act == actCancel {
		m.cancelOp()
	}
	if reply != nil {
		// reply is buffered (cap 1), so sending never blocks Update.
		select {
		case reply <- act:
		default:
		}
	}
	if m.busy && m.opCh != nil {
		return m, m.waitOp()
	}
	return m, nil
}

// startMkdir (F7) prompts for a new directory name in the active panel.
func (m *model) startMkdir() (tea.Model, tea.Cmd) {
	p := m.panels[m.active]
	if p.inArchive() {
		m.message = "archive is read-only"
		return m, nil
	}
	if p.isVirtualBrowser() {
		m.message = "cannot create directory here"
		return m, nil
	}
	m.openInputPopup("Make Directory", "Create directory:", "")
	m.pending = pendingOp{kind: "mkdir"}
	return m, nil
}

// startDelete (F8) raises a red DN danger dialog confirming deletion
// (safe default: No). Deletes all tagged entries when any are tagged.
func (m *model) startDelete() (tea.Model, tea.Cmd) {
	p := m.panels[m.active]
	if p.inArchive() {
		m.message = "archive is read-only"
		return m, nil
	}
	if p.isVirtualBrowser() {
		m.message = "cannot delete from network/share list"
		return m, nil
	}
	targets, _ := m.activeOpTargets()
	if len(targets) == 0 {
		m.message = "nothing to delete"
		return m, nil
	}
	fsys := p.fs()
	if len(targets) > 1 {
		srcs := make([]string, len(targets))
		for i, e := range targets {
			srcs[i] = fsys.Join(p.path, e.name)
		}
		m.openButtonsPopup(
			"Delete",
			fmt.Sprintf("Do you really want to delete %d selected items?", len(srcs)),
			[]string{"Yes", "No"},
			1,
			true,
		)
		m.pending = pendingOp{
			kind:  "delete",
			srcFS: fsys,
			srcs:  srcs,
			name:  fmt.Sprintf("%d items", len(srcs)),
			batch: true,
		}
		return m, nil
	}
	e := targets[0]
	m.openButtonsPopup(
		"Delete",
		fmt.Sprintf("Do you really want to delete %q?", e.name),
		[]string{"Yes", "No"},
		1,
		true,
	)
	m.pending = pendingOp{kind: "delete", srcFS: fsys, src: fsys.Join(p.path, e.name), name: e.name}
	return m, nil
}

// commitMkdir finalises the mkdir input popup on either local or remote panels.
func (m *model) commitMkdir(p *popup) (tea.Model, tea.Cmd) {
	name := strings.TrimSpace(string(p.buf))
	if name == "" {
		return m, nil
	}
	ap := m.panels[m.active]
	fsys := ap.fs()
	target := fsys.Join(ap.path, name)
	if err := fsys.Mkdir(target, 0o755); err != nil {
		m.message = "mkdir: " + err.Error()
		if ap.isSMB() {
			m.openErrorPopup("SMB Error", "mkdir: "+err.Error())
		} else if ap.isFTP() {
			m.openErrorPopup("FTP Error", "mkdir: "+err.Error())
		}
	} else {
		m.message = "created " + name
		ap.reloadSelect(name, false)
		ap.ensureVisible(m.listHeight())
		// Refresh opposite panel too if it shows the same FS and directory.
		other := m.panels[1-m.active]
		if other.fs().ID() == fsys.ID() && other.fs().Clean(other.path) == fsys.Clean(ap.path) {
			other.reload()
			other.ensureVisible(m.listHeight())
		}
	}
	return m, nil
}

// startDeleteOp removes src on srcFS in the background.
func (m *model) startDeleteOp(srcFS fileSystem, src string) (tea.Model, tea.Cmd) {
	if srcFS == nil {
		srcFS = hostFS
	}
	return m, m.startOp("deleting", srcFS.Base(src), func(ctx context.Context, prog progressFunc, _ conflictResolver) (opStats, error) {
		return opStats{}, removeBetweenWithProgress(ctx, srcFS, src, prog)
	})
}

// startDeleteManyOp removes multiple targets on srcFS in the background.
func (m *model) startDeleteManyOp(srcFS fileSystem, srcs []string) (tea.Model, tea.Cmd) {
	if srcFS == nil {
		srcFS = hostFS
	}
	subj := fmt.Sprintf("%d items", len(srcs))
	return m, m.startOp("deleting", subj, func(ctx context.Context, prog progressFunc, _ conflictResolver) (opStats, error) {
		return opStats{}, removeManyBetween(ctx, srcFS, srcs, prog)
	})
}

func (m *model) resetOpProgress() {
	m.opDoneN, m.opTotalN = 0, 0
	m.opCurSrc, m.opCurDst = "", ""
	m.opFileDone, m.opFileTotal = 0, 0
	m.opFilesDone, m.opFilesTotal = 0, 0
	m.opStart = time.Time{}
}

// startOp runs fn on a background goroutine and wires progress,
// interactive conflict prompts, and completion back into the model
// as Bubble Tea messages.
func (m *model) startOp(label, subj string, fn opFunc) tea.Cmd {
	if m.busy {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = label
	m.opSubj = subj
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil

	go func() {
		prog := func(p opProgress) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Drop intermediate progress frames if the UI channel is
			// already full so fast local disk copies never stall on
			// terminal rendering. Conflicts and completion always block.
			select {
			case ch <- opProgressMsg{progress: p}:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			default:
				return ctx.Err()
			}
		}
		ask := func(ctx context.Context, info conflictInfo) (conflictAction, error) {
			reply := make(chan conflictAction, 1)
			select {
			case ch <- opConflictMsg{info: info, reply: reply}:
			case <-ctx.Done():
				return actCancel, ctx.Err()
			}
			select {
			case act := <-reply:
				return act, nil
			case <-ctx.Done():
				return actCancel, ctx.Err()
			}
		}
		stats, err := fn(ctx, prog, ask)
		ch <- opDoneMsg{stats: stats, err: err}
		close(ch)
	}()
	return m.waitOp()
}

// archivePasswordChannelPrompter bridges background archive password
// requests onto the Bubble Tea op channel, blocking until the user
// submits a password or cancels via Esc.
func archivePasswordChannelPrompter(ch chan tea.Msg) archivePasswordPrompter {
	return func(ctx context.Context, archiveName string, wrongPass bool) (string, error) {
		prompt := fmt.Sprintf("Password for %s:", archiveName)
		if wrongPass {
			prompt = fmt.Sprintf("Incorrect password for %s:", archiveName)
		}
		reply := make(chan archivePasswordReply, 1)
		select {
		case ch <- archivePasswordMsg{title: "Archive Password", prompt: prompt, reply: reply}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		select {
		case ans := <-reply:
			if !ans.OK {
				return "", context.Canceled
			}
			return ans.Password, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// replyArchivePassword delivers the user's password (or cancel) to a
// paused background archive open or extraction goroutine.
func (m *model) replyArchivePassword(pw string, ok bool) (tea.Model, tea.Cmd) {
	reply := m.archPassReply
	m.archPassReply = nil
	if !ok {
		m.cancelOp()
	}
	if reply != nil {
		select {
		case reply <- archivePasswordReply{Password: pw, OK: ok}:
		default:
		}
	}
	if m.busy && m.opCh != nil {
		return m, m.waitOp()
	}
	return m, nil
}

// startArchiveExtractOp runs an archive extraction in the background
// with progress, overwrite conflict prompts, and interactive archive
// password prompts.
func (m *model) startArchiveExtractOp(subj string, fn func(ctx context.Context, prog progressFunc, ask conflictResolver, askPass archivePasswordPrompter) (opStats, error)) tea.Cmd {
	if m.busy {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	m.opLabel = "extracting"
	m.opSubj = subj
	m.resetOpProgress()
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.archPassReply = nil

	go func() {
		prog := func(p opProgress) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case ch <- opProgressMsg{progress: p}:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			default:
				return ctx.Err()
			}
		}
		ask := func(ctx context.Context, info conflictInfo) (conflictAction, error) {
			reply := make(chan conflictAction, 1)
			select {
			case ch <- opConflictMsg{info: info, reply: reply}:
			case <-ctx.Done():
				return actCancel, ctx.Err()
			}
			select {
			case act := <-reply:
				return act, nil
			case <-ctx.Done():
				return actCancel, ctx.Err()
			}
		}
		askPass := archivePasswordChannelPrompter(ch)
		stats, err := fn(ctx, prog, ask, askPass)
		ch <- opDoneMsg{stats: stats, err: err}
		close(ch)
	}()
	return m.waitOp()
}

// archiveNeedsConfirm reports whether opening name (size bytes) should
// ask for user confirmation first to prevent accidental Enter stalls.
func (m *model) archiveNeedsConfirm(name string, size int64, isRemote bool) bool {
	if isRemote {
		mb := m.effectiveRemoteArchivePromptMB()
		if mb < 0 {
			return false
		}
		if mb == 0 || size < 0 {
			return true
		}
		return size >= int64(mb)<<20
	}
	// Local .zip, .7z, and .rar read file headers without decompressing payloads.
	switch detectArchiveKind(name) {
	case archZip, arch7z, archRar:
		return false
	}
	mb := m.effectiveLocalTarPromptMB()
	if mb < 0 {
		return false
	}
	if mb == 0 {
		return true
	}
	return size >= int64(mb)<<20
}

// requestOpenArchive either opens the confirmation dialog (for large
// remote or local tar archives) or starts opening the archive
// asynchronously with Esc cancellation.
func (m *model) requestOpenArchive(panelIdx int, e entry) (tea.Model, tea.Cmd) {
	p := m.panels[panelIdx]
	fsys := p.fs()
	isRemote := p.isRemote()
	if isRemote && isMultiVolumeArchiveName(e.name) {
		msg := "multi-volume remote archives require copying all parts locally with F5"
		m.message = "archive: " + msg
		m.openErrorPopup("Archive Error", msg)
		return m, nil
	}
	archPath := fsys.Join(p.path, e.name)
	displayRoot := displayFSPath(fsys, archPath)

	size := e.size
	if e.isSymlink {
		if info, err := fsys.Stat(archPath); err == nil && info != nil {
			size = info.Size()
		} else if isRemote {
			size = -1
		}
	}

	if m.archiveNeedsConfirm(e.name, size, isRemote) {
		m.openArchiveConfirmPopup(panelIdx, fsys, archPath, displayRoot, e.name, size, isRemote)
		return m, nil
	}
	return m, m.startOpenArchive(panelIdx, fsys, archPath, displayRoot, size, isRemote)
}

// startOpenArchive downloads (if remote) and indexes an archive in a
// background goroutine so Esc cancels immediately without freezing the UI.
func (m *model) startOpenArchive(panelIdx int, fsys fileSystem, archPath, displayRoot string, size int64, isRemote bool) tea.Cmd {
	if m.busy {
		return nil
	}
	if panelIdx < 0 || panelIdx >= len(m.panels) {
		return nil
	}
	if fsys == nil {
		fsys = hostFS
	}
	p := m.panels[panelIdx]
	fsID := fsys.ID()
	dirPath := p.path

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 8)
	m.busy = true
	if isRemote {
		m.opLabel = "downloading"
	} else {
		m.opLabel = "opening"
	}
	m.opSubj = fsys.Base(archPath)
	m.resetOpProgress()
	m.opCurSrc = displayRoot
	if size > 0 {
		m.opTotalN = size
	}
	m.opStart = m.nowTime()
	m.opCh = ch
	m.opCancel = cancel
	m.conflictReply = nil
	m.archPassReply = nil

	go func() {
		prog := func(pr opProgress) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			select {
			case ch <- opProgressMsg{progress: pr}:
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			default:
				return ctx.Err()
			}
		}
		askPass := archivePasswordChannelPrompter(ch)
		var (
			afs *archiveFS
			err error
		)
		if isRemote {
			afs, err = openRemoteArchiveInteractive(ctx, fsys, archPath, displayRoot, size, prog, askPass)
		} else {
			afs, err = openArchiveInteractive(ctx, archPath, prog, askPass)
		}
		ch <- archiveOpenDoneMsg{
			panelIdx: panelIdx,
			fsID:     fsID,
			dirPath:  dirPath,
			isRemote: isRemote,
			archive:  afs,
			err:      err,
		}
		close(ch)
	}()
	return m.waitOp()
}

// finishArchiveOpen completes a background archive open, entering the
// archive on the target panel or surfacing errors/cancellation cleanly.
func (m *model) finishArchiveOpen(msg archiveOpenDoneMsg) (tea.Model, tea.Cmd) {
	m.busy = false
	m.opCh = nil
	m.opCancel = nil
	m.conflictReply = nil
	m.archPassReply = nil
	m.opLabel, m.opSubj, m.opSelectAfter = "", "", ""
	m.opClearTagsPanel = -1
	m.resetOpProgress()

	if msg.err != nil {
		if msg.archive != nil {
			_ = msg.archive.Close()
		}
		if errors.Is(msg.err, context.Canceled) {
			m.message = "cancelled"
			return m, nil
		}
		m.message = "archive: " + msg.err.Error()
		if msg.isRemote {
			m.openErrorPopup("Archive Error", msg.err.Error())
		}
		return m, nil
	}

	if msg.panelIdx < 0 || msg.panelIdx >= len(m.panels) {
		if msg.archive != nil {
			_ = msg.archive.Close()
		}
		return m, nil
	}
	p := m.panels[msg.panelIdx]
	if p.fs().ID() != msg.fsID || p.path != msg.dirPath {
		if msg.archive != nil {
			_ = msg.archive.Close()
		}
		return m, nil
	}

	p.setArchive(msg.archive, "")
	p.pushHistory(p.currentLoc())
	p.reloadFresh()
	p.ensureVisible(m.listHeight())
	m.message = ""
	return m, nil
}

// finishOp clears the busy state after an operation and refreshes panels.
func (m *model) finishOp(stats opStats, err error) (tea.Model, tea.Cmd) {
	label, subj, selectAfter, clearTagsPanel := m.opLabel, m.opSubj, m.opSelectAfter, m.opClearTagsPanel
	m.busy = false
	m.opCh = nil
	m.opCancel = nil
	m.conflictReply = nil
	m.archPassReply = nil
	m.opLabel, m.opSubj, m.opSelectAfter = "", "", ""
	m.opClearTagsPanel = -1
	m.resetOpProgress()

	if err == nil && clearTagsPanel >= 0 && clearTagsPanel < len(m.panels) {
		m.panels[clearTagsPanel].clearTags()
	}

	for i, p := range m.panels {
		if i == m.active && err == nil && selectAfter != "" && (stats.copied > 0 || stats.appended > 0) {
			p.reloadSelect(selectAfter, false)
		} else {
			p.reload()
		}
		p.ensureVisible(m.listHeight())
	}

	switch {
	case err == nil:
		m.message = formatOpSummary(label, subj, stats)
	case errors.Is(err, context.Canceled):
		m.message = "cancelled"
	default:
		m.message = "error: " + err.Error()
		if m.panels[0].isSMB() || m.panels[1].isSMB() {
			m.openErrorPopup("SMB Error", err.Error())
		} else if m.panels[0].isFTP() || m.panels[1].isFTP() {
			m.openErrorPopup("FTP Error", err.Error())
		}
	}
	return m, nil
}

// formatOpSummary builds the status bar message after a successful op.
func formatOpSummary(label, subj string, stats opStats) string {
	past := map[string]string{
		"copying":    "copied",
		"moving":     "moved",
		"deleting":   "deleted",
		"extracting": "extracted",
	}[label]
	if past == "" {
		past = "done"
	}
	if stats.skipped == 0 && stats.appended == 0 {
		return past + ": " + subj
	}
	if stats.copied == 0 && stats.appended == 0 && stats.skipped > 0 {
		return "skipped: " + subj
	}
	if stats.copied == 0 && stats.skipped == 0 && stats.appended > 0 {
		return "appended: " + subj
	}
	var parts []string
	if stats.copied > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", stats.copied, past))
	}
	if stats.appended > 0 {
		parts = append(parts, fmt.Sprintf("%d appended", stats.appended))
	}
	if stats.skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", stats.skipped))
	}
	return fmt.Sprintf("%s: %s (%s)", past, subj, strings.Join(parts, ", "))
}

// cancelOp requests cancellation of the running file operation.
func (m *model) cancelOp() {
	if m.opCancel != nil {
		m.opCancel()
	}
}

// waitOp returns a command that blocks until the next message from the
// running operation arrives, or emits a 1-second opTickMsg so elapsed
// time and ETA stay live even during slow network waits.
func (m *model) waitOp() tea.Cmd {
	ch := m.opCh
	return func() tea.Msg {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			return msg
		case <-timer.C:
			return opTickMsg{}
		}
	}
}

// progressText describes the running operation for the status bar.
func (m *model) progressText() string {
	subj := m.opSubj
	if m.opCurSrc != "" {
		subj = filepath.Base(m.opCurSrc)
	}
	if m.opTotalN > 0 {
		pct := float64(m.opDoneN) / float64(m.opTotalN) * 100
		if m.opLabel == "scanning" || m.opLabel == "deleting" {
			return fmt.Sprintf("%s %s: %d / %d (%.0f%%)", m.opLabel, subj,
				m.opDoneN, m.opTotalN, pct)
		}
		return fmt.Sprintf("%s %s: %s / %s (%.0f%%)", m.opLabel, subj,
			humanSize(m.opDoneN), humanSize(m.opTotalN), pct)
	}
	if m.opDoneN > 0 {
		return fmt.Sprintf("%s %s: %s", m.opLabel, subj, humanSize(m.opDoneN))
	}
	return fmt.Sprintf("%s %s…", m.opLabel, subj)
}
