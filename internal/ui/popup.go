package ui

import (
	"fmt"
	"math"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/izzotopgit/lnn/internal/appinfo"
	"github.com/mattn/go-runewidth"
)

// Popup kinds.
const (
	popInput           = iota // single-line text input (mkdir)
	popPassword               // masked single-line input (SSH password / passphrase)
	popButtons                // button row(s) (delete confirm, overwrite conflict, host key trust)
	popInfo                   // multi-line read-only info/help box with [OK]
	popCopyMove               // DN Copy / Move dialog: destination input + File exists radio + [OK]/[Cancel]
	popQuickConnect           // DN Quick Connect (SSH) dialog with key dropdown & save checkbox
	popSMBCreds               // DN SMB Credentials dialog (Domain/User/Pass + Save to OS Keyring)
	popSMBQuickConnect        // DN Quick Connect (SMB) dialog
	popFTPCreds               // DN FTP Credentials dialog (User/Pass + Save to OS Keyring)
	popFTPQuickConnect        // DN Quick Connect (FTP) dialog (Plain / Explicit / Implicit FTPS)
	popS3Creds                // DN S3 Credentials dialog (AccessKey/SecretKey + Save to OS Keyring)
	popS3QuickConnect         // DN Quick Connect (S3) dialog
	popFind                   // DN Alt+F7 Find File criteria form & live results dialog
	popSettings               // DN File -> Settings -> Edit settings dialog
)

// Focus sections inside popCopyMove.
const (
	focusInput = iota
	focusRadio
	focusButtons
)

// owOption pairs a DN "File exists" radio label and hotkey with its mode.
type owOption struct {
	mode   overwriteMode
	label  string
	hotkey rune
}

// copyMoveOwOptions lists the classic DN Copy/Move overwrite modes in
// enum order so radio index == overwriteMode.
var copyMoveOwOptions = []owOption{
	{owAsk, "Ask", 'a'},
	{owOverwrite, "Overwrite all", 'o'},
	{owSkip, "Skip all", 's'},
	{owRefresh, "Refresh old", 'r'},
	{owAppend, "Append all", 'p'},
}

// conflictButtons lists the classic DN File Exists conflict actions.
type conflictBtn struct {
	label  string
	hotkey rune
	action conflictAction
}

var conflictButtons = []conflictBtn{
	{"Overwrite", 'o', actOverwrite},
	{"All", 'a', actOverwriteAll},
	{"Skip", 's', actSkip},
	{"Skip all", 'k', actSkipAll},
	{"Append", 'p', actAppend},
	{"Refresh", 'r', actRefresh},
	{"Cancel", 'c', actCancel},
}

const conflictBtnRowBreak = 4 // Row 1: Overwrite/All/Skip/Skip all; Row 2: Append/Refresh/Cancel

// popup is the modal dialog state. A nil *popup on the model means no
// popup is open. Popups are composited as centered Turbo Vision / DN
// bordered boxes with drop shadows over the live panel screen.
type popup struct {
	kind          int
	title         string
	body          []string              // message or info lines above input/buttons
	buttons       []string              // popButtons/popInfo/popCopyMove: button labels; sel indexes them
	btnHotkeys    []rune                // optional per-button lowercase hotkey runes (0 = first rune)
	btnRowBreak   int                   // if >0, splits buttons onto a second row starting at this index
	sel           int                   // selected button
	buf           []rune                // input buffer (popInput, popCopyMove)
	replaceOnType bool                  // popInput: first typed rune replaces prefilled buf
	checkLabel    string                // popInput: optional checkbox label below input field
	focus         int                   // active control in popCopyMove (focusInput/focusRadio/focusButtons)
	radio         int                   // selected overwriteMode in popCopyMove
	alignLeft     bool                  // left-align body lines (help, file-exists comparison)
	danger        bool                  // true = DN red warning box (F8 delete)
	canSave       bool                  // popPassword: show optional OS keyring save checkbox
	saveChecked   bool                  // popPassword: user opted in to save password to OS keyring
	focusSave     bool                  // popPassword: focus is on the save checkbox
	qc            *quickConnectState    // state for popQuickConnect
	sc            *smbCredsState        // state for popSMBCreds
	sqc           *smbQuickConnectState // state for popSMBQuickConnect
	fc            *ftpCredsState        // state for popFTPCreds
	fqc           *ftpQuickConnectState // state for popFTPQuickConnect
	s3c           *s3CredsState         // state for popS3Creds
	s3qc          *s3QuickConnectState  // state for popS3QuickConnect
	find          *findDialogState      // state for popFind
	st            *settingsDialogState  // state for popSettings
}

// pendingOp describes the file or connection operation a popup confirms.
type pendingOp struct {
	kind          string      // "copy" | "move" | "extract" | "delete" | "mkdir" | "maskselect" | "conflict" | "openarchive" | "archivepass" | "archiveviewpass" | ...
	srcFS         fileSystem  // source filesystem (copy/move/delete/openarchive)
	dstFS         fileSystem  // destination filesystem (copy/move/extract)
	src           string      // single source path (copy/move/delete/openarchive)
	srcs          []string    // batch source paths (copy/move/delete)
	srcDir        string      // base directory for resolving relative destinations
	dstDir        string      // opposite panel dir (for cross-FS relative destinations)
	name          string      // entry name or batch summary, for messages
	archive       *archiveFS  // source archive for "extract" / "archiveviewpass"
	archInner     string      // normalized inner path inside archive for single "extract" / "archiveviewpass"
	archInners    []string    // normalized inner paths inside archive for batch "extract"
	panelIdx      int         // target panel index for "openarchive"
	archDisplay   string      // visible archive path for "openarchive"
	archSize      int64       // archive/entry size in bytes for "openarchive" / "archiveviewpass"
	archMode      os.FileMode // entry mode for "archiveviewpass"
	archJumpLine  int         // 1-based line jump for "archiveviewpass"
	archFindQuery string      // search query to seed viewer after "archiveviewpass"
	archFindCase  bool        // case sensitivity for archFindQuery
	archRemote    bool        // true when "openarchive" downloads from a remote FS
	savedPop      *popup      // underlying popup (e.g. Find Results) to restore after "archiveviewpass"
	batch         bool        // true when operating on multiple tagged items
	clearTags     bool        // clear active panel tags on successful copy/extract
	selectMode    bool        // maskselect: true = select (+), false = unselect (-)
}

// buttonHotkey returns the lowercase hotkey rune for button i.
func (p *popup) buttonHotkey(i int) rune {
	if i >= 0 && i < len(p.btnHotkeys) && p.btnHotkeys[i] != 0 {
		return unicode.ToLower(p.btnHotkeys[i])
	}
	if i >= 0 && i < len(p.buttons) && len(p.buttons[i]) > 0 {
		r, _ := utf8.DecodeRuneInString(p.buttons[i])
		if r != utf8.RuneError {
			return unicode.ToLower(r)
		}
	}
	return 0
}

// popupKey routes keys while a popup is open.
func (m *model) popupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	s := msg.String()
	if s == "ctrl+c" {
		_, _ = m.cancelPopup()
		m.prepareQuit()
		return m, tea.Quit
	}
	if p.kind == popQuickConnect {
		return m.quickConnectKey(msg)
	}
	if p.kind == popSMBCreds {
		return m.smbCredsKey(msg)
	}
	if p.kind == popSMBQuickConnect {
		return m.smbQuickConnectKey(msg)
	}
	if p.kind == popFTPCreds {
		return m.ftpCredsKey(msg)
	}
	if p.kind == popFTPQuickConnect {
		return m.ftpQuickConnectKey(msg)
	}
	if p.kind == popS3Creds {
		return m.s3CredsKey(msg)
	}
	if p.kind == popS3QuickConnect {
		return m.s3QuickConnectKey(msg)
	}
	if p.kind == popFind {
		return m.findKey(msg)
	}
	if p.kind == popSettings {
		return m.settingsKey(msg)
	}
	if s == "esc" {
		return m.cancelPopup()
	}
	switch p.kind {
	case popInput, popPassword:
		hasCheckbox := (p.kind == popPassword && p.canSave) || (p.kind == popInput && p.checkLabel != "")
		if hasCheckbox {
			switch s {
			case "tab", "shift+tab", "up", "down":
				p.focusSave = !p.focusSave
				p.replaceOnType = false
				return m, nil
			}
			if p.focusSave {
				switch s {
				case " ":
					p.saveChecked = !p.saveChecked
					return m, nil
				case "enter":
					return m.commitPopup()
				}
				return m, nil
			}
		}
		switch msg.Type {
		case tea.KeyRunes:
			if p.replaceOnType {
				p.buf = nil
				p.replaceOnType = false
			}
			for _, r := range msg.Runes {
				if r >= 0x20 {
					p.buf = append(p.buf, r)
				}
			}
		case tea.KeySpace:
			if p.replaceOnType {
				p.buf = nil
				p.replaceOnType = false
			}
			p.buf = append(p.buf, ' ')
		case tea.KeyBackspace:
			p.replaceOnType = false
			if len(p.buf) > 0 {
				p.buf = p.buf[:len(p.buf)-1]
			}
		case tea.KeyEnter:
			return m.commitPopup()
		}

	case popCopyMove:
		return m.copyMovePopupKey(msg)

	case popButtons:
		// Check explicit/initial button hotkeys before vim h/j/k/l so
		// hotkeys like 'k' (Skip all) always activate their button.
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 && !msg.Alt {
			r := unicode.ToLower(msg.Runes[0])
			for i := range p.buttons {
				if p.buttonHotkey(i) == r {
					p.sel = i
					return m.commitPopup()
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
		case "tab":
			p.sel = (p.sel + 1) % len(p.buttons)
		case "shift+tab":
			p.sel = (p.sel + len(p.buttons) - 1) % len(p.buttons)
		case "down", "j":
			if p.btnRowBreak > 0 && p.btnRowBreak < len(p.buttons) {
				if p.sel < p.btnRowBreak {
					p.sel = min(p.btnRowBreak+p.sel, len(p.buttons)-1)
				} else {
					p.sel = min(p.sel-p.btnRowBreak, p.btnRowBreak-1)
				}
			}
		case "up", "k":
			if p.btnRowBreak > 0 && p.btnRowBreak < len(p.buttons) {
				if p.sel >= p.btnRowBreak {
					p.sel = min(p.sel-p.btnRowBreak, p.btnRowBreak-1)
				} else {
					p.sel = min(p.btnRowBreak+p.sel, len(p.buttons)-1)
				}
			}
		case "enter":
			return m.commitPopup()
		}

	case popInfo:
		if s == "enter" || s == " " || s == "f1" || s == "q" {
			m.closePopup()
		}
	}
	return m, nil
}

// copyMovePopupKey handles keys for DN's multi-control Copy/Move popup.
func (m *model) copyMovePopupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	p := m.pop
	s := msg.String()

	// Turbo Vision Alt+<hotkey> switches the File exists radio option
	// directly from any focus section (including while typing a path).
	if msg.Alt && msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		r := unicode.ToLower(msg.Runes[0])
		for i, opt := range copyMoveOwOptions {
			if opt.hotkey == r {
				p.radio = i
				return m, nil
			}
		}
		return m, nil
	}

	switch s {
	case "tab":
		p.focus = (p.focus + 1) % 3
		return m, nil
	case "shift+tab":
		p.focus = (p.focus + 2) % 3
		return m, nil
	}

	switch p.focus {
	case focusInput:
		switch msg.Type {
		case tea.KeyRunes:
			for _, r := range msg.Runes {
				if r >= 0x20 {
					p.buf = append(p.buf, r)
				}
			}
		case tea.KeySpace:
			p.buf = append(p.buf, ' ')
		case tea.KeyBackspace:
			if len(p.buf) > 0 {
				p.buf = p.buf[:len(p.buf)-1]
			}
		case tea.KeyDown:
			p.focus = focusRadio
		case tea.KeyUp:
			p.focus = focusButtons
		case tea.KeyEnter:
			p.sel = 0
			return m.commitPopup()
		}

	case focusRadio:
		n := len(copyMoveOwOptions)
		switch s {
		case "down", "j":
			p.radio = (p.radio + 1) % n
		case "up", "k":
			p.radio = (p.radio + n - 1) % n
		case "left", "right", "h", "l":
			// Toggle between left column (0,1,2) and right column (3,4).
			if p.radio < 3 {
				if p.radio+3 < n {
					p.radio += 3
				} else {
					p.radio = n - 1
				}
			} else {
				p.radio -= 3
			}
		case "enter":
			p.sel = 0
			return m.commitPopup()
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
				r := unicode.ToLower(msg.Runes[0])
				for i, opt := range copyMoveOwOptions {
					if opt.hotkey == r {
						p.radio = i
						return m, nil
					}
				}
			}
		}

	case focusButtons:
		switch s {
		case "left", "h":
			if p.sel > 0 {
				p.sel--
			}
		case "right", "l":
			if p.sel < len(p.buttons)-1 {
				p.sel++
			}
		case "up", "k":
			p.focus = focusRadio
		case "down", "j":
			p.focus = focusInput
		case "enter", " ":
			return m.commitPopup()
		default:
			if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
				r := unicode.ToLower(msg.Runes[0])
				for i := range p.buttons {
					if p.buttonHotkey(i) == r {
						p.sel = i
						return m.commitPopup()
					}
				}
			}
		}
	}
	return m, nil
}

// cancelPopup closes any open popup. If a live overwrite conflict or
// interactive SSH prompt was open, it aborts the waiting goroutine cleanly.
func (m *model) cancelPopup() (tea.Model, tea.Cmd) {
	switch m.pending.kind {
	case "conflict":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyConflict(actCancel)
	case "sshhostkey":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyHostKey(false)
	case "sshpassword":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyPassword("", false, false)
	case "smbcreds":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replySMBCreds(smbCredsReply{OK: false})
	case "ftpcreds":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyFTPCreds(ftpCredsReply{OK: false})
	case "s3creds":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyS3Creds(s3CredsReply{OK: false})
	case "archivepass":
		m.pop = nil
		m.pending = pendingOp{}
		return m.replyArchivePassword("", false)
	case "archiveviewpass":
		saved := m.pending.savedPop
		m.pop = saved
		if saved != nil && saved.find != nil {
			m.pending = pendingOp{kind: "find"}
		} else {
			m.pending = pendingOp{}
		}
		m.message = "cancelled"
		return m, nil
	}
	m.closePopup()
	return m, nil
}

// commitPopup dispatches the committed popup to its pending operation.
func (m *model) commitPopup() (tea.Model, tea.Cmd) {
	p := m.pop
	m.pop = nil
	pend := m.pending
	m.pending = pendingOp{}
	if p == nil {
		return m, nil
	}
	switch pend.kind {
	case "mkdir":
		return m.commitMkdir(p)
	case "maskselect":
		return m.commitMaskSelect(p, pend.selectMode)
	case "exporttheme":
		return m.commitExportTheme(p)
	case "delete":
		if p.sel == 0 {
			if len(pend.srcs) > 1 {
				return m.startDeleteManyOp(pend.srcFS, pend.srcs)
			}
			return m.startDeleteOp(pend.srcFS, pend.src)
		}
		m.message = ""
		return m, nil
	case "copy", "move", "extract":
		if p.sel != 0 {
			m.message = ""
			return m, nil
		}
		return m.commitCopyMoveDialog(p, pend)
	case "conflict":
		act := actCancel
		if p.sel >= 0 && p.sel < len(conflictButtons) {
			act = conflictButtons[p.sel].action
		}
		return m.replyConflict(act)
	case "sshhostkey":
		return m.replyHostKey(p.sel == 0)
	case "sshpassword":
		return m.replyPassword(string(p.buf), p.saveChecked, true)
	case "openarchive":
		if p.sel == 0 {
			return m, m.startOpenArchive(pend.panelIdx, pend.srcFS, pend.src, pend.archDisplay, pend.archSize, pend.archRemote)
		}
		m.message = ""
		return m, nil
	case "archivepass":
		return m.replyArchivePassword(string(p.buf), true)
	case "archiveviewpass":
		return m.commitArchiveViewPassword(string(p.buf), pend)
	}
	return m, nil
}

// closePopup dismisses the popup and clears the pending operation.
func (m *model) closePopup() {
	if m.pop != nil && m.pop.find != nil {
		m.pop.find.stop()
		m.saveFindResults(m.pop.find)
	}
	m.pop = nil
	m.pending = pendingOp{}
	m.message = ""
}

// openInputPopup opens a single-line text input dialog.
func (m *model) openInputPopup(title, prompt, prefill string) {
	var body []string
	if prompt != "" {
		body = []string{prompt}
	}
	m.pop = &popup{kind: popInput, title: title, body: body, buf: []rune(prefill)}
}

// openCopyMoveDialog opens DN's Copy, Extract, or Rename/Move popup
// with an editable destination input and the "File exists" radio group.
func (m *model) openCopyMoveDialog(kind, src, srcDir, name, prefill, dstLabel string) {
	title := "Copy"
	verb := "Copy"
	switch kind {
	case "move":
		title = "Rename / Move"
		verb = "Rename or move"
	case "extract":
		title = "Extract"
		verb = "Extract"
	}
	prompt := fmt.Sprintf("%s %q to:", verb, name)
	if dstLabel != "" {
		prompt = fmt.Sprintf("%s %q to (%s):", verb, name, dstLabel)
	}
	m.pop = &popup{
		kind:       popCopyMove,
		title:      title,
		body:       []string{prompt},
		buf:        []rune(prefill),
		focus:      focusInput,
		radio:      int(owAsk),
		buttons:    []string{"OK", "Cancel"},
		btnHotkeys: []rune{'o', 'c'},
		sel:        0,
	}
	m.pending = pendingOp{kind: kind, src: src, srcDir: srcDir, name: name}
}

// openCopyMoveBatchDialog opens DN's Copy, Extract, or Move dialog for
// multiple tagged items targeting a destination directory.
func (m *model) openCopyMoveBatchDialog(kind string, count int, srcDir, prefill, dstLabel string) {
	title := "Copy"
	verb := "Copy"
	switch kind {
	case "move":
		title = "Move"
		verb = "Move"
	case "extract":
		title = "Extract"
		verb = "Extract"
	}
	prompt := fmt.Sprintf("%s %d selected items to:", verb, count)
	if dstLabel != "" {
		prompt = fmt.Sprintf("%s %d selected items to (%s):", verb, count, dstLabel)
	}
	m.pop = &popup{
		kind:       popCopyMove,
		title:      title,
		body:       []string{prompt},
		buf:        []rune(prefill),
		focus:      focusInput,
		radio:      int(owAsk),
		buttons:    []string{"OK", "Cancel"},
		btnHotkeys: []rune{'o', 'c'},
		sel:        0,
	}
	m.pending = pendingOp{
		kind:   kind,
		srcDir: srcDir,
		name:   fmt.Sprintf("%d items", count),
		batch:  true,
	}
}

// openConflictPopup opens DN's File Exists dialog comparing New (source)
// vs Existing (destination) size and timestamp.
func (m *model) openConflictPopup(info conflictInfo) {
	tag := ""
	if !info.srcTime.IsZero() && !info.dstTime.IsZero() {
		switch {
		case info.srcTime.After(info.dstTime):
			tag = "(newer)"
		case info.srcTime.Before(info.dstTime):
			tag = "(older)"
		default:
			tag = "(same)"
		}
	}
	newSize := humanSize(info.srcSize)
	if info.isSymlink {
		newSize = "<LINK>"
	}
	body := []string{
		"File already exists: " + info.relName,
		"",
		formatConflictLine("New:", newSize, info.srcTime, tag),
		formatConflictLine("Existing:", humanSize(info.dstSize), info.dstTime, ""),
	}
	labels := make([]string, len(conflictButtons))
	hotkeys := make([]rune, len(conflictButtons))
	for i, b := range conflictButtons {
		labels[i] = b.label
		hotkeys[i] = b.hotkey
	}
	m.pop = &popup{
		kind:        popButtons,
		title:       "Warning",
		body:        body,
		buttons:     labels,
		btnHotkeys:  hotkeys,
		btnRowBreak: conflictBtnRowBreak,
		sel:         0,
		alignLeft:   true,
	}
	m.pending = pendingOp{kind: "conflict", name: info.relName}
}

func formatConflictLine(label, sizeStr string, mod time.Time, tag string) string {
	ts := "                   "
	if !mod.IsZero() {
		ts = mod.Format("02.01.2006 15:04:05")
	}
	line := fmt.Sprintf("%-9s %8s  %s", label, sizeStr, ts)
	if tag != "" {
		line += "  " + tag
	}
	return line
}

// openArchivePasswordPopup opens a masked password dialog for encrypted
// archives (.zip, .7z, .rar). Archive passwords are held only in memory
// for the open archive session and never persisted.
func (m *model) openArchivePasswordPopup(title, prompt, pendingKind string) {
	var body []string
	if prompt != "" {
		body = []string{prompt}
	}
	m.pop = &popup{
		kind:    popPassword,
		title:   title,
		body:    body,
		canSave: false,
	}
	m.pending = pendingOp{kind: pendingKind}
}

// openArchiveConfirmPopup raises a safe-default ([ Cancel ]) Turbo Vision
// dialog before downloading a large remote archive or scanning a large
// local tar archive.
func (m *model) openArchiveConfirmPopup(panelIdx int, fsys fileSystem, archPath, displayRoot, name string, size int64, isRemote bool) {
	sizeLabel := "unknown size"
	if size >= 0 {
		sizeLabel = humanSize(size)
	}
	var title string
	var body []string
	var buttons []string
	var hotkeys []rune
	if isRemote {
		title = "Open Remote Archive"
		body = []string{
			fmt.Sprintf("%s (%s)", name, sizeLabel),
			"Remote archive will be downloaded to a temp cache.",
			"Press Esc at any time to cancel.",
		}
		buttons = []string{"Download", "Cancel"}
		hotkeys = []rune{'d', 'c'}
	} else {
		title = "Open Large Archive"
		body = []string{
			fmt.Sprintf("%s (%s)", name, sizeLabel),
			"Scanning a large tar archive may take a moment.",
			"Press Esc at any time to cancel.",
		}
		buttons = []string{"Open", "Cancel"}
		hotkeys = []rune{'o', 'c'}
	}
	m.pop = &popup{
		kind:       popButtons,
		title:      title,
		body:       body,
		buttons:    buttons,
		btnHotkeys: hotkeys,
		sel:        1, // safe default: Cancel
	}
	m.pending = pendingOp{
		kind:        "openarchive",
		srcFS:       fsys,
		src:         archPath,
		name:        name,
		panelIdx:    panelIdx,
		archDisplay: displayRoot,
		archSize:    size,
		archRemote:  isRemote,
	}
}

// openButtonsPopup opens a confirmation/choice dialog with default selection.
func (m *model) openButtonsPopup(title, prompt string, buttons []string, defSel int, danger bool) {
	var body []string
	if prompt != "" {
		body = []string{prompt}
	}
	m.pop = &popup{
		kind:    popButtons,
		title:   title,
		body:    body,
		buttons: buttons,
		sel:     defSel,
		danger:  danger,
	}
}

// openErrorPopup displays an error message in a classic DN red danger
// dialog box, wrapping long error text cleanly across multiple lines so
// network/SMB errors are never truncated on a single status bar line.
func (m *model) openErrorPopup(title, msg string) {
	if title == "" {
		title = "Error"
	}
	wrapW := min(54, max(24, m.screenWidth()-12))
	body := wrapPopupText(strings.TrimSpace(msg), wrapW)
	if len(body) == 0 {
		body = []string{"Unknown error"}
	}
	m.pop = &popup{
		kind:      popInfo,
		title:     title,
		body:      body,
		buttons:   []string{"OK"},
		sel:       0,
		alignLeft: true,
		danger:    true,
	}
	m.pending = pendingOp{}
}

// wrapPopupText wraps text into lines of at most maxW display columns,
// preserving explicit newlines and hard-wrapping extra-long tokens.
func wrapPopupText(text string, maxW int) []string {
	if maxW < 8 {
		maxW = 8
	}
	if text == "" {
		return nil
	}
	var out []string
	for _, para := range strings.Split(text, "\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			out = append(out, "")
			continue
		}
		words := strings.Fields(para)
		cur := ""
		curW := 0
		for _, w := range words {
			ww := runewidth.StringWidth(w)
			if cur == "" {
				if ww <= maxW {
					cur = w
					curW = ww
					continue
				}
				// Hard-wrap an overlong token (e.g. long path or URL).
				out = append(out, hardWrapWord(w, maxW)...)
				continue
			}
			if curW+1+ww <= maxW {
				cur += " " + w
				curW += 1 + ww
			} else {
				out = append(out, cur)
				if ww <= maxW {
					cur = w
					curW = ww
				} else {
					chunks := hardWrapWord(w, maxW)
					out = append(out, chunks[:len(chunks)-1]...)
					cur = chunks[len(chunks)-1]
					curW = runewidth.StringWidth(cur)
				}
			}
		}
		if cur != "" {
			out = append(out, cur)
		}
	}
	return out
}

func hardWrapWord(s string, maxW int) []string {
	var out []string
	var cur strings.Builder
	curW := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if rw <= 0 {
			rw = 1
		}
		if curW+rw > maxW && curW > 0 {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
		cur.WriteRune(r)
		curW += rw
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// openHelpPopup opens the F1 key reference dialog.
func (m *model) openHelpPopup() {
	m.pop = &popup{
		kind:      popInfo,
		title:     fmt.Sprintf("%s %s — Keys", appinfo.Name, appinfo.DisplayVersion()),
		alignLeft: true,
		body: []string{
			"Tab            Switch panel",
			"Up/Dn, j/k     Move cursor       g/G  First/Last",
			"Enter, l       Open/run file/dir h/BS Parent / exit arc",
			"[ / ]          History back/fwd  Alt+ch Quick find",
			"F2, s          Cycle sort        v    Cycle panel view",
			"a              Toggle Attr col   F9   Menu (SSH/FTP/S3/Cloud)",
			"r / S (in net) Passive refresh / Active /24 SMB scan",
			"F3 / F4        View / Edit (F7 or / search, n/N/F8/F6 next)",
			"F5 / F6        Copy / Move or Rename (with overwrite options)",
			"F7 / F8        Make dir / Delete",
			"Alt+F7, Ctrl+F Recursive file / content search",
			"Ins / Ctrl+T   Tag item          +/-/* Mask select/invert",
			": / !          Command line      Ctrl+O Toggle output / shell",
			"Alt+Enter      Paste filename    Alt+T/P/O Paste tags/dirs",
			"F10, q, Esc    Quit (Esc cancels op / exits cmd line)",
			"Mouse          Click/DblClick, RClick tag, Wheel, Menu/F-bar",
		},
		buttons: []string{"OK"},
		sel:     0,
	}
}

// openAboutPopup opens the classic DN-style About dialog with version,
// developer, license, and source repository details.
func (m *model) openAboutPopup() {
	m.pop = &popup{
		kind:  popInfo,
		title: "About",
		body: []string{
			fmt.Sprintf("%s %s", appinfo.Name, appinfo.DisplayVersion()),
			"",
			appinfo.Description,
			"",
			appinfo.Copyright,
			"License: " + appinfo.License,
			appinfo.RepoURL,
		},
		buttons: []string{"OK"},
		sel:     0,
	}
}

// renderButtonsRange renders a slice of classic Turbo Vision / DN
// bracketed buttons with highlighted yellow hotkey letters.
// activeIdx is the index (relative to the full p.buttons slice) shown
// with the focused button style (-1 = none focused, default button 0
// still keeps brackets in DialogBtn).
func (m *model) renderButtonsRange(p *popup, from, to, activeIdx int, baseStyle string) string {
	t := m.theme
	var b strings.Builder
	for i := from; i < to; i++ {
		if i > from {
			b.WriteString(baseStyle)
			b.WriteString("  ")
		}
		focused := i == activeIdx
		bracketed := focused || (activeIdx < 0 && i == p.sel)
		btnStyle, keyStyle := t.DialogBtn, t.DialogBtnKey
		if focused {
			btnStyle, keyStyle = t.DialogBtnSel, t.DialogBtnSelKey
		}
		b.WriteString(btnStyle)
		if bracketed {
			b.WriteString("[ ")
		} else {
			b.WriteString("  ")
		}
		writeHotkeyLabel(&b, p.buttons[i], p.buttonHotkey(i), btnStyle, keyStyle)
		if bracketed {
			b.WriteString(" ]")
		} else {
			b.WriteString("  ")
		}
	}
	b.WriteString(baseStyle)
	return b.String()
}

// renderButtonsRows returns 1 or 2 rendered button lines for popup p.
func (m *model) renderButtonsRows(p *popup, activeIdx int, baseStyle string) []string {
	if len(p.buttons) == 0 {
		return nil
	}
	if p.btnRowBreak > 0 && p.btnRowBreak < len(p.buttons) {
		return []string{
			m.renderButtonsRange(p, 0, p.btnRowBreak, activeIdx, baseStyle),
			m.renderButtonsRange(p, p.btnRowBreak, len(p.buttons), activeIdx, baseStyle),
		}
	}
	return []string{m.renderButtonsRange(p, 0, len(p.buttons), activeIdx, baseStyle)}
}

// renderRadioItem renders one Turbo Vision radio option like " (•) Ask "
// with highlighted hotkey letter and focus highlight when active.
func (m *model) renderRadioItem(opt owOption, selected, focused bool, width int) string {
	t := m.theme
	base, key := t.DialogBase, t.MenuKey
	if focused {
		base, key = t.DialogBtnSel, t.DialogBtnSelKey
	}
	dot := "( ) "
	if selected {
		dot = "(•) "
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteByte(' ')
	b.WriteString(dot)
	writeHotkeyLabel(&b, opt.label, opt.hotkey, base, key)
	used := 1 + runewidth.StringWidth(dot) + runewidth.StringWidth(opt.label)
	if used < width {
		b.WriteString(strings.Repeat(" ", width-used))
	} else {
		b.WriteByte(' ')
	}
	b.WriteString(t.DialogBase)
	return b.String()
}

// renderDialogBox builds the box rows (exact width outerW = innerW+2)
// for a Turbo Vision / DN floating dialog.
func (m *model) renderDialogBox(title string, lines []string, innerW int, danger bool) []string {
	t := m.theme
	base := t.DialogBase
	border := t.DialogBorder
	if danger {
		base = t.DangerBase
		border = t.DangerBorder
	}
	if innerW < 10 {
		innerW = 10
	}

	// Top border with centered title: ╔═══ Title ═══╗
	var top string
	if title != "" {
		tt := " " + title + " "
		if runewidth.StringWidth(tt) > innerW-2 {
			tt = fit(tt, innerW-2)
		}
		tw := runewidth.StringWidth(tt)
		rem := innerW - tw
		lp := rem / 2
		rp := rem - lp
		top = border + boxTopLeft + strings.Repeat(boxHoriz, lp) + tt + strings.Repeat(boxHoriz, rp) + boxTopRight + sgrReset
	} else {
		top = border + boxTopLeft + strings.Repeat(boxHoriz, innerW) + boxTopRight + sgrReset
	}

	rows := make([]string, 0, len(lines)+2)
	rows = append(rows, top)
	for _, ln := range lines {
		clipped := truncateVis(ln, innerW)
		padded := padVis(clipped, innerW)
		rows = append(rows, border+boxVert+base+padded+border+boxVert+sgrReset)
	}
	rows = append(rows, border+boxBottomLeft+strings.Repeat(boxHoriz, innerW)+boxBottomRight+sgrReset)
	return rows
}

// buildPopupBox returns the dialog box rows and their outer width for
// the currently open popup (or running operation progress dialog).
func (m *model) buildPopupBox(maxScreenW int) ([]string, int) {
	if m.pop != nil {
		if m.pop.kind == popSMBCreds && m.pop.sc != nil {
			return m.buildSMBCredsBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popSMBQuickConnect && m.pop.sqc != nil {
			return m.buildSMBQuickConnectBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popFTPCreds && m.pop.fc != nil {
			return m.buildFTPCredsBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popFTPQuickConnect && m.pop.fqc != nil {
			return m.buildFTPQuickConnectBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popS3Creds && m.pop.s3c != nil {
			return m.buildS3CredsBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popS3QuickConnect && m.pop.s3qc != nil {
			return m.buildS3QuickConnectBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popFind && m.pop.find != nil {
			return m.buildFindBox(m.pop, maxScreenW)
		}
		if m.pop.kind == popSettings && m.pop.st != nil {
			return m.buildSettingsBox(m.pop, maxScreenW)
		}
		return m.buildDialogPopup(m.pop, maxScreenW)
	}
	if m.busy {
		return m.buildProgressBox(maxScreenW)
	}
	return nil, 0
}

func (m *model) buildDialogPopup(p *popup, maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildDialogPopupLayout(p, maxScreenW)
	return box, outerW
}

func (m *model) buildDialogPopupLayout(p *popup, maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	base := t.DialogBase
	if p.danger {
		base = t.DangerBase
	}
	hit := newDialogHitLayout()

	maxInner := maxScreenW - 6 // leave room for borders + drop shadow
	if maxInner < 16 {
		maxInner = max(8, maxScreenW-2)
	}

	innerW := 32
	if p.kind == popCopyMove {
		innerW = 50
	}
	if tw := runewidth.StringWidth(p.title) + 6; tw > innerW {
		innerW = tw
	}
	for _, b := range p.body {
		if bw := runewidth.StringWidth(b) + 4; bw > innerW {
			innerW = bw
		}
	}
	if p.kind == popInput || p.kind == popPassword || p.kind == popCopyMove {
		if iw := runewidth.StringWidth(string(p.buf)) + 6; iw > innerW {
			innerW = iw
		}
	}
	if p.kind == popPassword && p.canSave {
		cbLabel := " [ ] Save password (" + m.sshCredStore().BackendName() + ") "
		if bw := runewidth.StringWidth(cbLabel) + 4; bw > innerW {
			innerW = bw
		}
		if hw := runewidth.StringWidth("Tab: Save   Enter: OK   Esc: Cancel") + 4; hw > innerW {
			innerW = hw
		}
	}
	if p.kind == popInput && p.checkLabel != "" {
		cbLabel := " [ ] " + p.checkLabel + " "
		if bw := runewidth.StringWidth(cbLabel) + 4; bw > innerW {
			innerW = bw
		}
		if hw := runewidth.StringWidth("Tab: Options   Enter: OK   Esc: Cancel") + 4; hw > innerW {
			innerW = hw
		}
	}

	btnFocusIdx := p.sel
	if p.kind == popCopyMove && p.focus != focusButtons {
		btnFocusIdx = -1
	}
	btnRows := m.renderButtonsRows(p, btnFocusIdx, base)
	for _, br := range btnRows {
		if bw := visWidth(br) + 4; bw > innerW {
			innerW = bw
		}
	}
	if innerW > maxInner {
		innerW = maxInner
	}

	var lines []string
	lines = append(lines, "") // top breathing room
	for _, bl := range p.body {
		if bl == "" {
			lines = append(lines, "")
			continue
		}
		if p.alignLeft || p.kind == popCopyMove {
			text := bl
			// Preserve the leaf filename on long conflict paths.
			if strings.HasPrefix(text, "File already exists: ") && runewidth.StringWidth(text) > innerW-4 {
				prefix := "File already exists: "
				avail := max(4, innerW-4-runewidth.StringWidth(prefix))
				text = prefix + strings.TrimRight(fitLeft(strings.TrimPrefix(text, prefix), avail), " ")
			}
			lines = append(lines, "  "+fit(text, max(1, innerW-4))+"  ")
		} else {
			lines = append(lines, centerVis(fit(bl, min(runewidth.StringWidth(bl), innerW-2)), innerW))
		}
	}

	switch p.kind {
	case popInput, popPassword:
		fieldW := innerW - 4
		if fieldW < 4 {
			fieldW = innerW
		}
		var text string
		if p.kind == popPassword {
			text = strings.Repeat("•", len(p.buf))
			if !p.focusSave {
				text += "_"
			}
		} else {
			text = string(p.buf)
			if !(p.checkLabel != "" && p.focusSave) {
				text += "_"
			}
		}
		field := t.DialogInput + fitLeft(text, fieldW) + base
		lines = append(lines, "")
		hit.inputRow = 1 + len(lines)
		lines = append(lines, centerVis(field, innerW))
		if p.kind == popPassword && p.canSave {
			cbBox := "[ ]"
			if p.saveChecked {
				cbBox = "[×]"
			}
			cbText := " " + cbBox + " Save password (" + m.sshCredStore().BackendName() + ") "
			cbRoom := max(1, innerW-4)
			if runewidth.StringWidth(cbText) > cbRoom {
				cbText = " " + cbBox + " Save password "
			}
			cbRendered := cbText
			if p.focusSave {
				cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
			}
			lines = append(lines, "")
			hit.saveRow = 1 + len(lines)
			lines = append(lines, "  "+cbRendered)
			lines = append(lines, "", centerVis("Tab: Save   Enter: OK   Esc: Cancel", innerW))
		} else if p.kind == popInput && p.checkLabel != "" {
			cbBox := "[ ]"
			if p.saveChecked {
				cbBox = "[×]"
			}
			cbText := " " + cbBox + " " + p.checkLabel + " "
			cbRoom := max(1, innerW-4)
			cbRendered := cbText
			if p.focusSave {
				cbRendered = t.DialogBtnSel + fit(cbText, min(runewidth.StringWidth(cbText), cbRoom)) + base
			}
			lines = append(lines, "")
			hit.saveRow = 1 + len(lines)
			lines = append(lines, "  "+cbRendered)
			lines = append(lines, "", centerVis("Tab: Options   Enter: OK   Esc: Cancel", innerW))
		} else {
			lines = append(lines, "", centerVis("Enter: OK   Esc: Cancel", innerW))
		}

	case popCopyMove:
		fieldW := innerW - 4
		if fieldW < 4 {
			fieldW = innerW
		}
		text := string(p.buf)
		if p.focus == focusInput {
			text += "_"
		}
		field := t.DialogInput + fitLeft(text, fieldW) + base
		hit.inputRow = 1 + len(lines)
		lines = append(lines, centerVis(field, innerW))
		lines = append(lines, "")
		lines = append(lines, "  "+fit("File exists:", max(1, innerW-4))+"  ")

		hit.radioStartRow = 1 + len(lines)
		// Classic 2-column DN radio cluster when wide enough; stacked fallback on narrow screens.
		if innerW >= 42 {
			hit.radioTwoCol = true
			const leftColW = 21
			const rightColW = 19
			for row := 0; row < 3; row++ {
				leftIdx := row
				rightIdx := row + 3
				leftCell := m.renderRadioItem(
					copyMoveOwOptions[leftIdx],
					p.radio == leftIdx,
					p.focus == focusRadio && p.radio == leftIdx,
					leftColW,
				)
				rightCell := ""
				if rightIdx < len(copyMoveOwOptions) {
					rightCell = m.renderRadioItem(
						copyMoveOwOptions[rightIdx],
						p.radio == rightIdx,
						p.focus == focusRadio && p.radio == rightIdx,
						rightColW,
					)
				}
				lines = append(lines, "  "+leftCell+" "+rightCell)
			}
		} else {
			colW := max(12, innerW-4)
			for i, opt := range copyMoveOwOptions {
				lines = append(lines, "  "+m.renderRadioItem(opt, p.radio == i, p.focus == focusRadio && p.radio == i, colW))
			}
		}

		lines = append(lines, "")
		for _, br := range btnRows {
			hit.btnRows = append(hit.btnRows, 1+len(lines))
			lines = append(lines, centerVis(br, innerW))
		}
		lines = append(lines, centerVis("Tab: Focus   Alt+Key: Mode   Esc: Cancel", innerW))

	case popButtons, popInfo:
		lines = append(lines, "")
		for _, br := range btnRows {
			hit.btnRows = append(hit.btnRows, 1+len(lines))
			lines = append(lines, centerVis(br, innerW))
		}
	}
	lines = append(lines, "") // bottom breathing room

	box := m.renderDialogBox(p.title, lines, innerW, p.danger)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

func (m *model) buildProgressBox(maxScreenW int) ([]string, int) {
	box, outerW, _ := m.buildProgressBoxLayout(maxScreenW)
	return box, outerW
}

func progressTitleAndVerb(opLabel string) (title, verb string) {
	switch opLabel {
	case "copying":
		return "Copy", "Copying the file"
	case "moving":
		return "Move", "Moving the file"
	case "extracting":
		return "Extract", "Extracting the file"
	case "deleting":
		return "Delete", "Deleting"
	case "scanning":
		return "Network Scan", "Scanning"
	case "connecting":
		return "SSH Connect", "Connecting to"
	case "connecting SMB":
		return "SMB Connect", "Connecting to"
	case "mounting SMB":
		return "SMB Mount", "Mounting"
	case "downloading":
		return "Open Archive", "Downloading remote archive"
	case "opening":
		return "Open Archive", "Opening archive"
	default:
		if opLabel == "" {
			return "Working", "Working"
		}
		return strings.ToUpper(opLabel[:1]) + opLabel[1:], opLabel
	}
}

func progressPercent(done, total int64) float64 {
	if total <= 0 {
		return 0
	}
	pct := float64(done) / float64(total) * 100
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int64(d / time.Second)
	h := secs / 3600
	min := (secs % 3600) / 60
	sec := secs % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, min, sec)
	}
	return fmt.Sprintf("%02d:%02d", min, sec)
}

// formatETA estimates the remaining duration from done/total progress
// and elapsed time. Returns "--:--" until enough progress has elapsed.
func formatETA(done, total int64, elapsed time.Duration) string {
	if total <= 0 || done <= 0 || elapsed < 200*time.Millisecond {
		return "--:--"
	}
	if done >= total {
		return "00:00"
	}
	rem := float64(total - done)
	rate := float64(done) / elapsed.Seconds()
	if rate <= 0 {
		return "--:--"
	}
	etaSecs := math.Ceil(rem / rate)
	const maxETASecs = 99*3600 + 59*60 + 59
	if math.IsNaN(etaSecs) || math.IsInf(etaSecs, 0) || etaSecs > maxETASecs {
		return "--:--"
	}
	return formatElapsed(time.Duration(etaSecs) * time.Second)
}

// renderProgressGauge draws a DN-styled colored block bar (█ fill over
// ░ track) of width barW, restoring normal DialogBase styling afterwards.
func (m *model) renderProgressGauge(done, total int64, barW int) string {
	if barW <= 0 {
		return ""
	}
	t := m.theme
	fill := t.ProgressFill
	if fill == "" {
		fill = t.DialogBtnSel
	}
	track := t.ProgressTrack
	if track == "" {
		track = t.DialogBase
	}
	filled := 0
	if total > 0 {
		filled = int(float64(done) / float64(total) * float64(barW))
		if filled > barW {
			filled = barW
		}
		if filled < 0 {
			filled = 0
		}
	}
	var b strings.Builder
	b.WriteString("\x1b[22m")
	if filled > 0 {
		b.WriteString(fill)
		b.WriteString(strings.Repeat("█", filled))
	}
	if filled < barW {
		b.WriteString(track)
		b.WriteString(strings.Repeat("░", barW-filled))
	}
	b.WriteString("\x1b[22m")
	b.WriteString(t.DialogBase)
	return b.String()
}

// renderProgressBarRow formats a labeled or unlabeled DN progress bar
// row ("  File   ████░░░  42.0%  ") fitting exactly within innerW.
func (m *model) renderProgressBarRow(label string, done, total int64, contentW int) string {
	normal := "\x1b[22m" + m.theme.DialogBase
	pct := progressPercent(done, total)
	pctStr := fmt.Sprintf(" %5.1f%%", pct)
	labelW := 0
	prefix := ""
	if label != "" {
		labelW = 7
		prefix = fit(label, labelW)
	}
	barW := contentW - labelW - len(pctStr)
	if barW < 8 {
		pctStr = fmt.Sprintf(" %3.0f%%", pct)
		barW = contentW - labelW - len(pctStr)
	}
	if barW < 4 {
		barW = 4
	}
	return normal + "  " + prefix + m.renderProgressGauge(done, total, barW) + pctStr + "  "
}

// formatProgressStatsRow packs left-aligned counters and right-aligned
// transfer rate / elapsed time into contentW columns.
func formatProgressStatsRow(leftParts, rightParts []string, contentW int) string {
	left := strings.Join(leftParts, "   ")
	right := strings.Join(rightParts, "  ")
	if right == "" {
		return fit(left, contentW)
	}
	lw := runewidth.StringWidth(left)
	rw := runewidth.StringWidth(right)
	if lw+2+rw <= contentW {
		return left + strings.Repeat(" ", contentW-lw-rw) + right
	}
	// If tight, try keeping only the last right-hand stat (elapsed time).
	if len(rightParts) > 1 {
		shortRight := rightParts[len(rightParts)-1]
		srw := runewidth.StringWidth(shortRight)
		if lw+2+srw <= contentW {
			return left + strings.Repeat(" ", contentW-lw-srw) + shortRight
		}
	}
	return fit(left, contentW)
}

func (m *model) buildProgressBoxLayout(maxScreenW int) ([]string, int, dialogHitLayout) {
	t := m.theme
	normal := "\x1b[22m" + t.DialogBase
	ruleStyle := "\x1b[22m" + t.ProgressTrack
	if t.ProgressTrack == "" {
		ruleStyle = normal
	}
	hit := newDialogHitLayout()

	innerW := 56
	if maxScreenW >= 96 {
		innerW = min(64, maxScreenW-16)
	}
	if maxW := maxScreenW - 6; innerW > maxW {
		innerW = max(20, maxW)
	}
	contentW := max(12, innerW-4)

	title, verb := progressTitleAndVerb(m.opLabel)
	isFileTransfer := m.opLabel == "copying" || m.opLabel == "moving" || m.opLabel == "extracting"
	isByteProgress := isFileTransfer || m.opLabel == "downloading" || m.opLabel == "opening"

	srcText := m.opCurSrc
	if srcText == "" {
		srcText = m.opSubj
	}

	var lines []string
	lines = append(lines, "") // top breathing room
	lines = append(lines, normal+"  "+fit(verb, contentW)+"  ")
	if srcText != "" {
		lines = append(lines, normal+"  "+t.DialogTitle+fitLeft(srcText, contentW)+normal+"  ")
	}
	if isFileTransfer && m.opCurDst != "" {
		lines = append(lines, normal+"  "+fit("to", contentW)+"  ")
		lines = append(lines, normal+"  "+fitLeft(m.opCurDst, contentW)+"  ")
	}
	lines = append(lines, "")

	hasMultiFiles := isFileTransfer && m.opFilesTotal > 1
	switch {
	case hasMultiFiles:
		lines = append(lines, m.renderProgressBarRow("File", m.opFileDone, m.opFileTotal, contentW))
		totDone, totTotal := m.opDoneN, m.opTotalN
		if totTotal <= 0 && m.opFilesTotal > 0 {
			totDone, totTotal = int64(m.opFilesDone), int64(m.opFilesTotal)
		}
		lines = append(lines, m.renderProgressBarRow("Total", totDone, totTotal, contentW))
	case m.opTotalN > 0:
		lines = append(lines, m.renderProgressBarRow("", m.opDoneN, m.opTotalN, contentW))
	default:
		status := "Working…"
		if isFileTransfer || m.opLabel == "deleting" {
			status = "Preparing…"
		}
		lines = append(lines, normal+centerVis(status, innerW))
	}

	// Compute elapsed time and ETA across all progress windows.
	var etaDone, etaTotal int64
	if isFileTransfer {
		if m.opTotalN > 0 {
			etaDone, etaTotal = m.opDoneN, m.opTotalN
		} else if m.opFilesTotal > 0 {
			etaDone, etaTotal = int64(m.opFilesDone), int64(m.opFilesTotal)
		}
	} else if m.opTotalN > 0 {
		etaDone, etaTotal = m.opDoneN, m.opTotalN
	}

	var elapsed time.Duration
	hasElapsed := false
	if !m.opStart.IsZero() {
		elapsed = m.nowTime().Sub(m.opStart)
		if elapsed < 0 {
			elapsed = 0
		}
		hasElapsed = true
	}

	var leftStats, rightStats []string
	if isByteProgress {
		if isFileTransfer && m.opFilesTotal > 1 {
			leftStats = append(leftStats, fmt.Sprintf("Files: %d / %d", m.opFilesDone, m.opFilesTotal))
		}
		if m.opTotalN > 0 {
			leftStats = append(leftStats, fmt.Sprintf("%s / %s", humanSize(m.opDoneN), humanSize(m.opTotalN)))
		}
		if hasElapsed && elapsed >= 200*time.Millisecond && m.opDoneN > 0 {
			bps := int64(float64(m.opDoneN) / elapsed.Seconds())
			if bps > 0 {
				rightStats = append(rightStats, humanSize(bps)+"/s")
			}
		}
	} else if m.opLabel == "deleting" && m.opTotalN > 0 {
		leftStats = append(leftStats, fmt.Sprintf("Items: %d / %d", m.opDoneN, m.opTotalN))
	} else if m.opLabel == "scanning" && m.opTotalN > 0 {
		leftStats = append(leftStats, fmt.Sprintf("Hosts: %d / %d", m.opDoneN, m.opTotalN))
	}

	elapsedStr := "--:--"
	etaStr := "--:--"
	if hasElapsed {
		elapsedStr = formatElapsed(elapsed)
		etaStr = formatETA(etaDone, etaTotal, elapsed)
	}
	timeRow := formatProgressStatsRow(
		[]string{"Elapsed: " + elapsedStr},
		[]string{"ETA: " + etaStr},
		contentW,
	)

	lines = append(lines, normal+"  "+ruleStyle+strings.Repeat(boxSingleH, contentW)+normal+"  ")
	if len(leftStats) > 0 || len(rightStats) > 0 {
		lines = append(lines, normal+"  "+formatProgressStatsRow(leftStats, rightStats, contentW)+"  ")
	}
	lines = append(lines, normal+"  "+timeRow+"  ")

	lines = append(lines, "")
	var cancelBtn strings.Builder
	cancelBtn.WriteString(t.DialogBtnSel)
	cancelBtn.WriteString("[ ")
	writeHotkeyLabel(&cancelBtn, "Cancel", 'c', t.DialogBtnSel, t.DialogBtnSelKey)
	cancelBtn.WriteString(" ]")
	cancelBtn.WriteString(normal)
	hit.cancelRow = 1 + len(lines)
	lines = append(lines, normal+centerVis(cancelBtn.String(), innerW), "")

	box := m.renderDialogBox(title, lines, innerW, false)
	hit.innerW = innerW
	hit.outerW = innerW + 2
	hit.outerH = len(box)
	return box, innerW + 2, hit
}

// compositeOverlay draws the active popup or progress box centered
// over screenRows, keeping underlying panel cells visible on both
// sides and casting a 2-column × 1-row Turbo Vision drop shadow.
func (m *model) compositeOverlay(screenRows []string, w int) {
	if m.pop != nil && m.pop.kind == popQuickConnect && m.pop.qc != nil {
		box, outerW, keyBoxRow, jumpBoxRow := m.buildQuickConnectBox(m.pop, w)
		if len(box) == 0 {
			return
		}
		top := max(0, (len(screenRows)-len(box))/2)
		left := max(0, (w-outerW)/2)
		m.compositeBoxAt(screenRows, box, top, left, outerW, w)
		m.compositeQuickConnectDropdown(screenRows, top, left, outerW, keyBoxRow, jumpBoxRow, w)
		return
	}
	box, outerW := m.buildPopupBox(w)
	if len(box) == 0 {
		return
	}
	m.compositeBox(screenRows, box, outerW, w)
}

// compositeBox centers a rendered box (width outerW) onto screenRows
// with a classic DN/Turbo Vision drop shadow.
func (m *model) compositeBox(screenRows, box []string, outerW, w int) {
	top := (len(screenRows) - len(box)) / 2
	if top < 0 {
		top = 0
	}
	left := (w - outerW) / 2
	if left < 0 {
		left = 0
	}
	m.compositeBoxAt(screenRows, box, top, left, outerW, w)
}

// compositeBoxAt overlays any rendered box (width outerW) at screen
// position (top, left) with a 2-column × 1-row Turbo Vision drop shadow.
func (m *model) compositeBoxAt(screenRows, box []string, top, left, outerW, w int) {
	t := m.theme
	if top < 0 {
		top = 0
	}
	if left < 0 {
		left = 0
	}

	const shadowCols = 2
	for i, bRow := range box {
		y := top + i
		if y < 0 || y >= len(screenRows) {
			continue
		}
		orig := screenRows[y]
		pre := sliceVisPrefix(orig, left)
		afterBox := left + outerW
		if i >= 1 && afterBox < w {
			sw := min(shadowCols, w-afterBox)
			sh := t.Shadow + plainSliceVis(orig, afterBox, sw) + sgrReset
			suf := sliceVisSuffix(orig, afterBox+sw)
			screenRows[y] = pre + bRow + sh + suf
		} else {
			suf := sliceVisSuffix(orig, afterBox)
			screenRows[y] = pre + bRow + suf
		}
	}

	// Bottom drop shadow row (shifted right by 2 columns).
	botY := top + len(box)
	if botY >= 0 && botY < len(screenRows) {
		orig := screenRows[botY]
		shStart := left + shadowCols
		if shStart < w {
			shW := min(outerW, w-shStart)
			pre := sliceVisPrefix(orig, shStart)
			sh := t.Shadow + plainSliceVis(orig, shStart, shW) + sgrReset
			suf := sliceVisSuffix(orig, shStart+shW)
			screenRows[botY] = pre + sh + suf
		}
	}
}
