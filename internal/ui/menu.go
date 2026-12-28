package ui

import (
	"fmt"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/izzotopgit/lnn/internal/appinfo"
	"github.com/mattn/go-runewidth"
)

// Single-line box-drawing glyphs for classic Turbo Vision / DN pull-down menus.
const (
	menuTopLeft     = "┌"
	menuTopRight    = "┐"
	menuBottomLeft  = "└"
	menuBottomRight = "┘"
	menuSepLeft     = "├"
	menuSepRight    = "┤"
	menuSubArrow    = "▸"
)

// menuState tracks the open F9 top pull-down menu and any expanded
// cascading submenu (such as Connections -> SSH). Nil on model = closed.
type menuState struct {
	barIdx    int         // active top-level menu index (0..len-1)
	itemIdx   int         // active item index inside that menu's dropdown
	subOpen   bool        // true when a cascading submenu is expanded
	subItems  []menuEntry // materialized entries for the open submenu
	subIdx    int         // active item index inside subItems
	subOffset int         // scroll offset for tall submenus
}

type menuAction func(m *model) (tea.Model, tea.Cmd)

type menuEntry struct {
	sep      bool
	label    string // display text
	hotkey   rune   // lowercase hotkey rune (first matching char in label is highlighted)
	shortcut string // right-aligned key hint (e.g. "F3" or remote host)
	checked  func(m *model) bool
	subItems func(m *model) []menuEntry // non-nil = cascading submenu
	run      menuAction
}

type menuGroup struct {
	title  string
	hotkey rune
	items  []menuEntry
}

// menuGroups defines the live DN top menu bar and its pull-down items.
var menuGroups = []menuGroup{
	{
		title:  "File",
		hotkey: 'f',
		items: []menuEntry{
			{label: "View", hotkey: 'v', shortcut: "F3", run: func(m *model) (tea.Model, tea.Cmd) { return m.openViewer(false) }},
			{label: "Edit", hotkey: 'e', shortcut: "F4", run: func(m *model) (tea.Model, tea.Cmd) { return m.openViewer(true) }},
			{label: "Find file...", hotkey: 'f', shortcut: "Alt+F7", run: func(m *model) (tea.Model, tea.Cmd) { m.openFindDialog(); return m, nil }},
			{sep: true},
			{label: "Command line", hotkey: 'c', shortcut: ":", run: func(m *model) (tea.Model, tea.Cmd) { m.focusCmdLine(); return m, nil }},
			{label: "Toggle output", hotkey: 'o', shortcut: "Ctrl+O", run: func(m *model) (tea.Model, tea.Cmd) { return m, m.openOutputScreen() }},
			{label: "Subshell", hotkey: 's', run: func(m *model) (tea.Model, tea.Cmd) { return m, m.openSubshell() }},
			{sep: true},
			{
				label:    "Settings",
				hotkey:   't',
				subItems: func(m *model) []menuEntry { return m.buildSettingsSubmenu() },
			},
			{sep: true},
			{label: "Quit", hotkey: 'q', shortcut: "F10", run: func(m *model) (tea.Model, tea.Cmd) { m.prepareQuit(); return m, tea.Quit }},
		},
	},
	{
		title:  "Panel",
		hotkey: 'p',
		items: []menuEntry{
			{
				label: "Detailed", hotkey: 'd',
				checked: func(m *model) bool { return m.panels[m.active].viewMode == viewDetailed },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setViewMode(viewDetailed); return m, nil },
			},
			{
				label: "Detailed + Ext", hotkey: 'e',
				checked: func(m *model) bool { return m.panels[m.active].viewMode == viewDetailedExt },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setViewMode(viewDetailedExt); return m, nil },
			},
			{
				label: "Brief (3-col)", hotkey: 'b',
				checked: func(m *model) bool { return m.panels[m.active].viewMode == viewBrief },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setViewMode(viewBrief); return m, nil },
			},
			{sep: true},
			{
				label: "Attributes col", hotkey: 'a', shortcut: "a",
				checked: func(m *model) bool { return m.panels[m.active].showAttr },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.toggleAttr(); return m, nil },
			},
			{sep: true},
			{
				label: "Sort by Name", hotkey: 'n',
				checked: func(m *model) bool { return m.panels[m.active].sortMode == sortByName },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setSortMode(sortByName); return m, nil },
			},
			{
				label: "Sort by Ext", hotkey: 'x',
				checked: func(m *model) bool { return m.panels[m.active].sortMode == sortByExt },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setSortMode(sortByExt); return m, nil },
			},
			{
				label: "Sort by Size", hotkey: 's',
				checked: func(m *model) bool { return m.panels[m.active].sortMode == sortBySize },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setSortMode(sortBySize); return m, nil },
			},
			{
				label: "Sort by Date", hotkey: 't',
				checked: func(m *model) bool { return m.panels[m.active].sortMode == sortByDate },
				run:     func(m *model) (tea.Model, tea.Cmd) { m.setSortMode(sortByDate); return m, nil },
			},
		},
	},
	{
		title:  "Ops",
		hotkey: 'o',
		items: []menuEntry{
			{label: "Copy", hotkey: 'c', shortcut: "F5", run: func(m *model) (tea.Model, tea.Cmd) { return m, m.startCopy() }},
			{label: "Move / Rename", hotkey: 'm', shortcut: "F6", run: func(m *model) (tea.Model, tea.Cmd) { return m.startMove() }},
			{label: "Make Directory", hotkey: 'k', shortcut: "F7", run: func(m *model) (tea.Model, tea.Cmd) { return m.startMkdir() }},
			{label: "Delete", hotkey: 'd', shortcut: "F8", run: func(m *model) (tea.Model, tea.Cmd) { return m.startDelete() }},
			{sep: true},
			{label: "Select group...", hotkey: 's', shortcut: "+", run: func(m *model) (tea.Model, tea.Cmd) { m.startMaskSelect(true); return m, nil }},
			{label: "Unselect group...", hotkey: 'u', shortcut: "-", run: func(m *model) (tea.Model, tea.Cmd) { m.startMaskSelect(false); return m, nil }},
			{label: "Invert selection", hotkey: 'i', shortcut: "*", run: func(m *model) (tea.Model, tea.Cmd) { m.invertActiveSelection(); return m, nil }},
			{label: "Unselect all", hotkey: 'n', run: func(m *model) (tea.Model, tea.Cmd) { m.clearActiveSelection(); return m, nil }},
		},
	},
	{
		title:  "Connections",
		hotkey: 'c',
		items: []menuEntry{
			{
				label:    "SSH",
				hotkey:   's',
				subItems: func(m *model) []menuEntry { return m.buildSSHSubmenu() },
			},
			{
				label:    "FTP",
				hotkey:   'f',
				subItems: func(m *model) []menuEntry { return m.buildFTPSubmenu() },
			},
			{
				label:    "S3",
				hotkey:   '3',
				subItems: func(m *model) []menuEntry { return m.buildS3Submenu() },
			},
			{
				label:    "Cloud (rclone)",
				hotkey:   'c',
				subItems: func(m *model) []menuEntry { return m.buildCloudSubmenu() },
			},
			{
				label:    "Network",
				hotkey:   'n',
				subItems: func(m *model) []menuEntry { return m.buildNetworkSubmenu() },
			},
			{sep: true},
			{
				label:  "Disconnect",
				hotkey: 'd',
				run:    func(m *model) (tea.Model, tea.Cmd) { m.disconnectActivePanel(); return m, nil },
			},
		},
	},
	{
		title:  "Help",
		hotkey: 'h',
		items: []menuEntry{
			{
				label: "Key reference", hotkey: 'k', shortcut: "F1",
				run: func(m *model) (tea.Model, tea.Cmd) { m.openHelpPopup(); return m, nil },
			},
			{sep: true},
			{
				label: "About LN Navigator...", hotkey: 'a',
				run: func(m *model) (tea.Model, tea.Cmd) { m.openAboutPopup(); return m, nil },
			},
		},
	},
}

// buildSettingsSubmenu populates the cascading File -> Settings submenu:
// Settings dialog, associations.json editor, Save settings, all built-in
// and custom themes, plus Export/Reload themes.
func (m *model) buildSettingsSubmenu() []menuEntry {
	if len(m.themes) == 0 {
		m.themes = builtinLoadedThemes()
	}
	items := make([]menuEntry, 0, len(m.themes)+8)
	items = append(items,
		menuEntry{
			label:  "Edit settings...",
			hotkey: 's',
			run:    func(m *model) (tea.Model, tea.Cmd) { m.openSettingsDialog(); return m, nil },
		},
		menuEntry{
			label:  "Edit associations...",
			hotkey: 'a',
			run:    func(m *model) (tea.Model, tea.Cmd) { return m.editAssociations() },
		},
		menuEntry{
			label:  "Save settings",
			hotkey: 'w',
			run:    func(m *model) (tea.Model, tea.Cmd) { m.saveSettings(); return m, nil },
		},
		menuEntry{sep: true},
	)
	for i, lt := range m.themes {
		idx := i // capture loop index
		hint := "custom"
		if lt.builtin {
			hint = "built-in"
		}
		var hk rune
		switch idx {
		case 0:
			hk = 'g'
		case 1:
			hk = 'b'
		}
		items = append(items, menuEntry{
			label:    "Theme: " + lt.theme.Name,
			hotkey:   hk,
			shortcut: hint,
			checked:  func(m *model) bool { return m.themeIdx == idx },
			run:      func(m *model) (tea.Model, tea.Cmd) { m.setTheme(idx); return m, nil },
		})
	}
	items = append(items,
		menuEntry{sep: true},
		menuEntry{
			label:  "Export theme...",
			hotkey: 'e',
			run:    func(m *model) (tea.Model, tea.Cmd) { m.startExportTheme(); return m, nil },
		},
		menuEntry{
			label:  "Reload themes",
			hotkey: 'r',
			run:    func(m *model) (tea.Model, tea.Cmd) { m.reloadThemes(true); return m, nil },
		},
	)
	return items
}

// buildSSHSubmenu populates the cascading Connections -> SSH submenu:
// Quick Connect at the top, followed by all concrete hosts loaded from
// ~/.ssh/lnn_config and ~/.ssh/config.
func (m *model) buildSSHSubmenu() []menuEntry {
	items := []menuEntry{
		{
			label:  "Quick Connect...",
			hotkey: 'q',
			run: func(m *model) (tea.Model, tea.Cmd) {
				m.openQuickConnectDialog()
				return m, nil
			},
		},
	}
	hosts := loadSSHHosts(m.sshDirPath())
	if len(hosts) > 0 {
		items = append(items, menuEntry{sep: true})
		for _, h := range hosts {
			host := h // capture loop value
			hint := ""
			if host.HostName != "" && host.HostName != host.Name {
				hint = host.HostName
				if runewidth.StringWidth(hint) > 18 {
					hint = strings.TrimRight(fit(hint, 18), " ")
				}
			}
			items = append(items, menuEntry{
				label:    host.Name,
				shortcut: hint,
				checked: func(m *model) bool {
					p := m.panels[m.active]
					return p.remote != nil && !p.remote.isCloud() && p.remote.alias == host.Name
				},
				run: func(m *model) (tea.Model, tea.Cmd) {
					return m, m.startSSHConnect(sshConnectRequest{Host: host})
				},
			})
		}
	}
	return items
}

// buildFTPSubmenu populates the cascading Connections -> FTP submenu:
// Quick Connect (FTP) at the top, followed by saved FTP/FTPS bookmarks
// from ~/.config/lnn/ftp.json.
func (m *model) buildFTPSubmenu() []menuEntry {
	items := []menuEntry{
		{
			label:  "Quick Connect (FTP)...",
			hotkey: 'q',
			run: func(m *model) (tea.Model, tea.Cmd) {
				m.openFTPQuickConnectDialog()
				return m, nil
			},
		},
	}

	hosts := loadFTPHosts(m.ftpConfigDirPath())
	if len(hosts) > 0 {
		items = append(items, menuEntry{sep: true})
		for _, h := range hosts {
			host := h // capture loop value
			hint := host.Host
			if host.TLSMode != ftpTLSPlain {
				hint = "ftps://" + host.Host
			}
			if hint == host.Name {
				hint = ""
			}
			if runewidth.StringWidth(hint) > 18 {
				hint = strings.TrimRight(fit(hint, 18), " ")
			}
			items = append(items, menuEntry{
				label:    host.Name,
				shortcut: hint,
				checked: func(m *model) bool {
					p := m.panels[m.active]
					return p.ftp != nil && p.ftp.alias == host.Name
				},
				run: func(m *model) (tea.Model, tea.Cmd) {
					return m, m.startFTPConnect(ftpDialRequest{
						Alias:         host.Name,
						Host:          host.Host,
						Port:          host.Port,
						TLSMode:       host.TLSMode,
						SkipTLSVerify: host.SkipTLSVerify,
						Username:      host.Username,
						RemotePath:    host.RemotePath,
					})
				},
			})
		}
	}
	return items
}

// buildNetworkSubmenu populates the cascading Connections -> Network
// submenu: Browse Local Network (passive LAN scan), Quick Connect (SMB),
// and saved SMB connections from ~/.config/lnn/smb.json.
func (m *model) buildNetworkSubmenu() []menuEntry {
	items := []menuEntry{
		{
			label:  "Browse Local Network",
			hotkey: 'b',
			checked: func(m *model) bool {
				return m.panels[m.active].netBrowse
			},
			run: func(m *model) (tea.Model, tea.Cmd) {
				return m, m.startNetDiscover(false)
			},
		},
		{
			label:  "Quick Connect (SMB)...",
			hotkey: 'q',
			run: func(m *model) (tea.Model, tea.Cmd) {
				m.openSMBQuickConnectDialog()
				return m, nil
			},
		},
	}

	hosts := loadSMBHosts(m.smbConfigDirPath())
	if len(hosts) > 0 {
		items = append(items, menuEntry{sep: true})
		for _, h := range hosts {
			host := h // capture loop value
			hint := host.Host
			if host.Share != "" {
				hint += "/" + host.Share
			}
			if hint == host.Name {
				hint = ""
			}
			if runewidth.StringWidth(hint) > 18 {
				hint = strings.TrimRight(fit(hint, 18), " ")
			}
			items = append(items, menuEntry{
				label:    host.Name,
				shortcut: hint,
				checked: func(m *model) bool {
					p := m.panels[m.active]
					return p.smb != nil && p.smb.alias == host.Name
				},
				run: func(m *model) (tea.Model, tea.Cmd) {
					return m, m.startSMBConnect(smbDialRequest{
						Alias:  host.Name,
						Host:   host.Host,
						Port:   host.Port,
						Share:  host.Share,
						Domain: host.Domain,
					})
				},
			})
		}
	}
	return items
}

// openMenu activates the top pull-down menu at group index barIdx.
func (m *model) openMenu(barIdx int) {
	if barIdx < 0 || barIdx >= len(menuGroups) {
		barIdx = 0
	}
	m.menu = &menuState{barIdx: barIdx, itemIdx: firstMenuItem(barIdx)}
}

func firstMenuItem(barIdx int) int {
	return firstSelectableEntry(menuGroups[barIdx].items)
}

func firstSelectableEntry(items []menuEntry) int {
	for i, it := range items {
		if !it.sep {
			return i
		}
	}
	return 0
}

// moveMenuEntry steps cur through non-separator items by delta.
func moveMenuEntry(items []menuEntry, cur, delta int) int {
	n := len(items)
	if n == 0 {
		return 0
	}
	idx := cur
	for range n {
		idx = (idx + delta + n) % n
		if !items[idx].sep {
			return idx
		}
	}
	return cur
}

// openSubmenu expands the cascading submenu for the currently focused
// item if it has subItems. Returns true if a submenu was opened.
func (m *model) openSubmenu(ms *menuState) bool {
	items := menuGroups[ms.barIdx].items
	if ms.itemIdx < 0 || ms.itemIdx >= len(items) {
		return false
	}
	it := items[ms.itemIdx]
	if it.sep || it.subItems == nil {
		return false
	}
	sub := it.subItems(m)
	ms.subOpen = true
	ms.subItems = sub
	ms.subIdx = firstSelectableEntry(sub)
	ms.subOffset = 0
	return true
}

func (ms *menuState) closeSubmenu() {
	ms.subOpen = false
	ms.subItems = nil
	ms.subIdx = 0
	ms.subOffset = 0
}

func (m *model) subMenuMaxVisible(ms *menuState) int {
	subTop := 1 + ms.itemIdx
	avail := m.screenHeight() - subTop - 3 // top border, bottom border, bottom keybar
	if avail < 3 {
		avail = 3
	}
	return avail
}

func (m *model) ensureSubVisible(ms *menuState) {
	maxVis := m.subMenuMaxVisible(ms)
	if len(ms.subItems) <= maxVis {
		ms.subOffset = 0
		return
	}
	if ms.subIdx < ms.subOffset {
		ms.subOffset = ms.subIdx
	}
	if ms.subIdx >= ms.subOffset+maxVis {
		ms.subOffset = ms.subIdx - maxVis + 1
	}
	maxOff := len(ms.subItems) - maxVis
	if ms.subOffset > maxOff {
		ms.subOffset = maxOff
	}
	if ms.subOffset < 0 {
		ms.subOffset = 0
	}
}

// menuKey handles every key while the F9 pull-down menu is open.
func (m *model) menuKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	ms := m.menu
	if ms == nil {
		return m, nil
	}
	s := msg.String()

	if ms.subOpen {
		return m.subMenuKey(msg)
	}

	switch s {
	case "esc", "f9":
		m.menu = nil
		return m, nil
	case "left":
		ms.barIdx = (ms.barIdx + len(menuGroups) - 1) % len(menuGroups)
		ms.itemIdx = firstMenuItem(ms.barIdx)
		return m, nil
	case "right", "tab":
		ms.barIdx = (ms.barIdx + 1) % len(menuGroups)
		ms.itemIdx = firstMenuItem(ms.barIdx)
		return m, nil
	case "shift+tab":
		ms.barIdx = (ms.barIdx + len(menuGroups) - 1) % len(menuGroups)
		ms.itemIdx = firstMenuItem(ms.barIdx)
		return m, nil
	case "up":
		ms.itemIdx = moveMenuEntry(menuGroups[ms.barIdx].items, ms.itemIdx, -1)
		return m, nil
	case "down":
		ms.itemIdx = moveMenuEntry(menuGroups[ms.barIdx].items, ms.itemIdx, 1)
		return m, nil
	case "enter", " ":
		items := menuGroups[ms.barIdx].items
		if ms.itemIdx >= 0 && ms.itemIdx < len(items) && !items[ms.itemIdx].sep {
			if items[ms.itemIdx].subItems != nil {
				m.openSubmenu(ms)
				return m, nil
			}
			if items[ms.itemIdx].run != nil {
				action := items[ms.itemIdx].run
				m.menu = nil
				return action(m)
			}
		}
		m.menu = nil
		return m, nil
	}

	// Single-letter hotkey activates the matching item in the open dropdown.
	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		r := unicode.ToLower(msg.Runes[0])
		for idx, it := range menuGroups[ms.barIdx].items {
			if !it.sep && it.hotkey == r {
				if it.subItems != nil {
					ms.itemIdx = idx
					m.openSubmenu(ms)
					return m, nil
				}
				if it.run != nil {
					m.menu = nil
					return it.run(m)
				}
			}
		}
	}
	return m, nil
}

// subMenuKey handles keys while a cascading submenu (e.g. Connections -> SSH) is open.
func (m *model) subMenuKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	ms := m.menu
	s := msg.String()
	switch s {
	case "f9":
		m.menu = nil
		return m, nil
	case "esc", "left":
		ms.closeSubmenu()
		return m, nil
	case "up":
		ms.subIdx = moveMenuEntry(ms.subItems, ms.subIdx, -1)
		m.ensureSubVisible(ms)
		return m, nil
	case "down":
		ms.subIdx = moveMenuEntry(ms.subItems, ms.subIdx, 1)
		m.ensureSubVisible(ms)
		return m, nil
	case "home":
		ms.subIdx = firstSelectableEntry(ms.subItems)
		m.ensureSubVisible(ms)
		return m, nil
	case "end":
		for i := len(ms.subItems) - 1; i >= 0; i-- {
			if !ms.subItems[i].sep {
				ms.subIdx = i
				break
			}
		}
		m.ensureSubVisible(ms)
		return m, nil
	case "pgup":
		step := max(1, m.subMenuMaxVisible(ms)-1)
		for range step {
			next := moveMenuEntry(ms.subItems, ms.subIdx, -1)
			if next >= ms.subIdx {
				break
			}
			ms.subIdx = next
		}
		m.ensureSubVisible(ms)
		return m, nil
	case "pgdown":
		step := max(1, m.subMenuMaxVisible(ms)-1)
		for range step {
			next := moveMenuEntry(ms.subItems, ms.subIdx, 1)
			if next <= ms.subIdx {
				break
			}
			ms.subIdx = next
		}
		m.ensureSubVisible(ms)
		return m, nil
	case "enter", " ":
		if ms.subIdx >= 0 && ms.subIdx < len(ms.subItems) && !ms.subItems[ms.subIdx].sep && ms.subItems[ms.subIdx].run != nil {
			action := ms.subItems[ms.subIdx].run
			m.menu = nil
			return action(m)
		}
		m.menu = nil
		return m, nil
	}

	if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
		r := unicode.ToLower(msg.Runes[0])
		for _, it := range ms.subItems {
			if !it.sep && it.hotkey != 0 && it.hotkey == r && it.run != nil {
				m.menu = nil
				return it.run(m)
			}
		}
	}
	return m, nil
}

// menuBarOffsets returns the starting screen column of each top-level
// menu group on row 0 so each dropdown anchors right under its header.
func menuBarOffsets() []int {
	offs := make([]int, len(menuGroups))
	x := 1
	for i, g := range menuGroups {
		offs[i] = x
		x += len(g.title) + 2 // " Title "
	}
	return offs
}

// writeHotkeyLabel writes label into b, highlighting the first rune
// matching hotkey with keyStyle and the rest with baseStyle.
func writeHotkeyLabel(b *strings.Builder, label string, hotkey rune, baseStyle, keyStyle string) {
	highlighted := false
	for _, r := range label {
		if !highlighted && hotkey != 0 && unicode.ToLower(r) == hotkey {
			b.WriteString(keyStyle)
			b.WriteRune(r)
			b.WriteString(baseStyle)
			highlighted = true
		} else {
			b.WriteRune(r)
		}
	}
}

// menuBarRow renders row 0: the DN light-gray top menu bar with red
// hotkey letters, highlighting the active group when F9 menu is open,
// plus LN Navigator and clock on the right.
func (m *model) menuBarRow(w int) string {
	t := m.theme
	var left strings.Builder
	leftW := 0
	left.WriteString(t.MenuBase)
	left.WriteByte(' ')
	leftW++

	for i, g := range menuGroups {
		itemW := len(g.title) + 2 // " Title "
		if leftW+itemW > w {
			break
		}
		base, key := t.MenuBase, t.MenuKey
		if m.menu != nil && m.menu.barIdx == i {
			base, key = t.DialogBtnSel, t.DialogBtnSelKey
		}
		left.WriteString(base)
		left.WriteByte(' ')
		writeHotkeyLabel(&left, g.title, g.hotkey, base, key)
		left.WriteByte(' ')
		left.WriteString(t.MenuBase)
		leftW += itemW
	}

	clock := "00:00"
	if m.now != nil {
		clock = m.now().Format("15:04")
	}
	rightCandidates := []string{
		fmt.Sprintf("%s %s  %s ", appinfo.Name, appinfo.DisplayVersion(), clock),
		fmt.Sprintf("%s  %s ", appinfo.Name, clock),
		fmt.Sprintf("%s ", clock),
	}
	for _, rightText := range rightCandidates {
		rightW := runewidth.StringWidth(rightText)
		if leftW+rightW <= w {
			pad := strings.Repeat(" ", w-leftW-rightW)
			return left.String() + pad + rightText + sgrReset
		}
	}
	return padVis(truncateVis(left.String(), w), w) + sgrReset
}

// buildMenuDropdownBox renders a slice of menuEntry items into a
// single-line Turbo Vision bordered dropdown box with optional scroll
// window (offset, maxVis).
func (m *model) buildMenuDropdownBox(items []menuEntry, activeIdx, offset, maxVis, maxScreenW int) ([]string, int) {
	t := m.theme

	// Compute inner width: " • " (3) + label + "  " + shortcut/arrow + " " (1).
	innerW := 18
	for _, it := range items {
		if it.sep {
			continue
		}
		rightHint := it.shortcut
		if it.subItems != nil {
			rightHint = menuSubArrow
		}
		lw := 3 + runewidth.StringWidth(it.label) + 1
		if rightHint != "" {
			lw += 2 + runewidth.StringWidth(rightHint)
		}
		if lw > innerW {
			innerW = lw
		}
	}
	if maxW := maxScreenW - 4; innerW > maxW {
		innerW = max(10, maxW)
	}

	start := offset
	end := len(items)
	if maxVis > 0 && end-start > maxVis {
		end = start + maxVis
	}
	hasAbove := start > 0
	hasBelow := end < len(items)

	border := t.MenuBase
	topFill := strings.Repeat(boxSingleH, innerW)
	if hasAbove && innerW >= 3 {
		lp := (innerW - 1) / 2
		topFill = strings.Repeat(boxSingleH, lp) + "▲" + strings.Repeat(boxSingleH, innerW-lp-1)
	}
	botFill := strings.Repeat(boxSingleH, innerW)
	if hasBelow && innerW >= 3 {
		lp := (innerW - 1) / 2
		botFill = strings.Repeat(boxSingleH, lp) + "▼" + strings.Repeat(boxSingleH, innerW-lp-1)
	}

	box := make([]string, 0, (end-start)+2)
	box = append(box, border+menuTopLeft+topFill+menuTopRight+sgrReset)

	for i := start; i < end; i++ {
		it := items[i]
		if it.sep {
			box = append(box, border+menuSepLeft+strings.Repeat(boxSingleH, innerW)+menuSepRight+sgrReset)
			continue
		}
		base, key := t.MenuBase, t.MenuKey
		if i == activeIdx {
			base, key = t.DialogBtnSel, t.DialogBtnSelKey
		}

		prefix := "   "
		if it.checked != nil && it.checked(m) {
			prefix = " • "
		}
		rightHint := it.shortcut
		if it.subItems != nil {
			rightHint = menuSubArrow
		}
		shortW := runewidth.StringWidth(rightHint)
		labelRoom := innerW - 3 - 1
		if shortW > 0 {
			labelRoom -= shortW + 1
		}
		labelText := it.label
		if runewidth.StringWidth(labelText) > labelRoom {
			labelText = strings.TrimRight(fit(labelText, max(1, labelRoom)), " ")
		}

		var row strings.Builder
		row.WriteString(border + boxSingleV + base)
		row.WriteString(prefix)
		writeHotkeyLabel(&row, labelText, it.hotkey, base, key)
		used := 3 + runewidth.StringWidth(labelText)
		if shortW > 0 && used+shortW+1 <= innerW {
			row.WriteString(strings.Repeat(" ", innerW-used-shortW-1))
			row.WriteString(rightHint)
			row.WriteByte(' ')
		} else if used < innerW {
			row.WriteString(strings.Repeat(" ", innerW-used))
		}
		row.WriteString(border + boxSingleV + sgrReset)
		box = append(box, row.String())
	}
	box = append(box, border+menuBottomLeft+botFill+menuBottomRight+sgrReset)
	return box, innerW + 2
}

// menuDropdownBox renders the active top-level dropdown and returns its
// box rows together with its exact screen placement (top, left, outerW).
func (m *model) menuDropdownBox(barIdx, activeIdx, w int) (box []string, top, left, outerW int) {
	group := menuGroups[barIdx]
	box, outerW = m.buildMenuDropdownBox(group.items, activeIdx, 0, 0, w)
	left = menuBarOffsets()[barIdx]
	if left+outerW > w {
		left = max(0, w-outerW)
	}
	return box, 1, left, outerW
}

// subMenuDropdownBox renders the open cascading submenu and returns its
// box rows, screen placement (top, left, outerW), and max visible rows.
func (m *model) subMenuDropdownBox(ms *menuState, parentLeft, parentOuterW, w int) (box []string, top, left, outerW, maxVis int) {
	m.ensureSubVisible(ms)
	top = 1 + ms.itemIdx
	maxVis = m.subMenuMaxVisible(ms)
	box, outerW = m.buildMenuDropdownBox(ms.subItems, ms.subIdx, ms.subOffset, maxVis, w)
	left = parentLeft + parentOuterW
	if left+outerW > w {
		// Try opening to the left of the parent menu if room allows,
		// otherwise clamp neatly to the right edge.
		if parentLeft-outerW >= 0 {
			left = parentLeft - outerW
		} else {
			left = max(0, w-outerW)
		}
	}
	return box, top, left, outerW, maxVis
}

// compositeMenu draws the open pull-down dropdown directly below its
// menu bar header (row 1) and any expanded cascading submenu beside it,
// each with a classic Turbo Vision drop shadow.
func (m *model) compositeMenu(screenRows []string, w int) {
	ms := m.menu
	if ms == nil || ms.barIdx < 0 || ms.barIdx >= len(menuGroups) {
		return
	}
	box, top, left, outerW := m.menuDropdownBox(ms.barIdx, ms.itemIdx, w)
	m.compositeBoxAt(screenRows, box, top, left, outerW, w)

	if ms.subOpen && len(ms.subItems) > 0 {
		subBox, subTop, subLeft, subOuterW, _ := m.subMenuDropdownBox(ms, left, outerW, w)
		m.compositeBoxAt(screenRows, subBox, subTop, subLeft, subOuterW, w)
	}
}
