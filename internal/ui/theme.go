package ui

import (
	"path/filepath"
	"strings"
)

const sgrReset = "\x1b[0m"

// Theme holds the 256-color ANSI palette for every UI element.
// Keeping colors in a struct lets lnn switch palettes at runtime
// (Classic Gray default, Classic Blue preset) and load external themes later.
type Theme struct {
	Name string

	// Panel chrome and listing
	PanelBG       string
	PanelFG       string
	PanelBase     string // PanelBG + PanelFG
	Border        string // PanelBG + bold frame border FG
	Divider       string // PanelBG + inner │/─ divider FG
	Header        string // PanelBG + column header FG (yellow)
	HeaderSort    string // PanelBG + active sort column header FG
	TitleActive   string // inverted badge for active panel path
	TitleInactive string // plain border title for inactive panel path
	Cursor        string // active panel cursor bar (black on teal)
	CursorTagged  string // active panel cursor bar on a tagged entry (bright yellow on teal)
	FooterBase    string // PanelBG + panel footer text FG
	ScrollTrack   string // PanelBG + scrollbar track FG
	ScrollThumb   string // PanelBG + scrollbar thumb FG

	// File-type foregrounds (applied inside PanelBG via colorFG)
	DirFG     string
	ExecFG    string
	ArchiveFG string
	HiddenFG  string
	SymlinkFG string
	PlainFG   string
	TaggedFG  string // tagged entry foreground (classic DN bright yellow)

	// Top menu bar, status bar, bottom DN F-key bar
	MenuBase  string // light gray bg + black text
	MenuKey   string // light gray bg + highlighted hotkey letter
	StatusBar string // command/status row above F-key bar
	KeyNum    string // F-key digit on black
	KeyLabel  string // F-key label on cyan/teal

	// Floating Turbo Vision / DN dialog boxes
	DialogBase      string // light gray bg + black text
	DialogBorder    string // light gray bg + bold white border
	DialogTitle     string // light gray bg + bold title
	DialogInput     string // deep blue input box + bold white text
	DialogBtn       string // unselected button (light gray on dark teal)
	DialogBtnKey    string // unselected button hotkey
	DialogBtnSel    string // selected button (bold black on bright teal, matches Cursor)
	DialogBtnSelKey string // selected button hotkey (bold yellow)
	DangerBase      string // destructive confirm (DN red bg + white text)
	DangerBorder    string // destructive confirm border
	ProgressFill    string // filled blocks of DN progress bar on dialog bg
	ProgressTrack   string // unfilled track & divider of DN progress bar on dialog bg
	Shadow          string // Turbo Vision drop shadow (dim text on near-black)

	// Full-screen viewer / editor (F3/F4)
	ViewerBG       string
	ViewerFG       string
	ViewerBase     string
	ViewerBar      string // top info bar
	ViewerCurLine  string // subtle highlight on current line
	ViewerCurCell  string // block cursor cell in edit mode
	ViewerMatch    string // search match highlight
	ViewerCurMatch string // active (current) search match highlight
}

// ThemeClassicGray is the default classic gray theme (#555555 panels,
// teal cursor bar, light-gray dialogs, red danger confirm).
var ThemeClassicGray = Theme{
	Name: "Classic Gray",

	PanelBG:       "\x1b[48;5;240m",
	PanelFG:       "\x1b[38;5;252m",
	PanelBase:     "\x1b[48;5;240;38;5;252m",
	Border:        "\x1b[1;48;5;240;38;5;255m",
	Divider:       "\x1b[48;5;240;38;5;248m",
	Header:        "\x1b[1;48;5;240;38;5;226m",
	HeaderSort:    "\x1b[1;48;5;240;38;5;87m",
	TitleActive:   "\x1b[1;48;5;23;38;5;255m",
	TitleInactive: "\x1b[48;5;240;38;5;252m",
	Cursor:        "\x1b[30;48;5;37m",
	CursorTagged:  "\x1b[1;38;5;226;48;5;37m",
	FooterBase:    "\x1b[48;5;240;38;5;253m",
	ScrollTrack:   "\x1b[48;5;240;38;5;245m",
	ScrollThumb:   "\x1b[1;48;5;240;38;5;255m",

	DirFG:     "\x1b[1;38;5;255m",
	ExecFG:    "\x1b[1;38;5;82m",
	ArchiveFG: "\x1b[38;5;207m",
	HiddenFG:  "\x1b[38;5;43m",
	SymlinkFG: "\x1b[1;38;5;51m",
	PlainFG:   "\x1b[38;5;250m",
	TaggedFG:  "\x1b[1;38;5;226m",

	MenuBase:  "\x1b[30;48;5;250m",
	MenuKey:   "\x1b[1;38;5;124;48;5;250m",
	StatusBar: "\x1b[38;5;252;48;5;235m",
	KeyNum:    "\x1b[1;38;5;255;48;5;16m",
	KeyLabel:  "\x1b[30;48;5;37m",

	DialogBase:      "\x1b[30;48;5;250m",
	DialogBorder:    "\x1b[1;38;5;255;48;5;250m",
	DialogTitle:     "\x1b[1;30;48;5;250m",
	DialogInput:     "\x1b[1;38;5;255;48;5;24m",
	DialogBtn:       "\x1b[22;38;5;252;48;5;23m",
	DialogBtnKey:    "\x1b[1;38;5;226;48;5;23m",
	DialogBtnSel:    "\x1b[1;30;48;5;37m",
	DialogBtnSelKey: "\x1b[1;38;5;226;48;5;37m",
	DangerBase:      "\x1b[1;38;5;255;48;5;124m",
	DangerBorder:    "\x1b[1;38;5;255;48;5;124m",
	ProgressFill:    "\x1b[38;5;37;48;5;250m",
	ProgressTrack:   "\x1b[38;5;243;48;5;250m",
	Shadow:          "\x1b[38;5;240;48;5;232m",

	ViewerBG:       "\x1b[48;5;237m",
	ViewerFG:       "\x1b[38;5;253m",
	ViewerBase:     "\x1b[48;5;237;38;5;253m",
	ViewerBar:      "\x1b[30;48;5;37m",
	ViewerCurLine:  "\x1b[48;5;239;38;5;255m",
	ViewerCurCell:  "\x1b[30;48;5;226m",
	ViewerMatch:    "\x1b[48;5;37;30m",
	ViewerCurMatch: "\x1b[1;48;5;214;30m",
}

// ThemeClassicBlue is the classic deep navy-blue palette (#0000AA
// panels, bright cyan/white listings, yellow headers, teal cursor).
var ThemeClassicBlue = Theme{
	Name: "Classic Blue",

	PanelBG:       "\x1b[48;5;19m",
	PanelFG:       "\x1b[38;5;159m",
	PanelBase:     "\x1b[48;5;19;38;5;159m",
	Border:        "\x1b[1;48;5;19;38;5;51m",
	Divider:       "\x1b[48;5;19;38;5;45m",
	Header:        "\x1b[1;48;5;19;38;5;226m",
	HeaderSort:    "\x1b[1;48;5;19;38;5;255m",
	TitleActive:   "\x1b[1;48;5;23;38;5;255m",
	TitleInactive: "\x1b[48;5;19;38;5;51m",
	Cursor:        "\x1b[30;48;5;37m",
	CursorTagged:  "\x1b[1;38;5;226;48;5;37m",
	FooterBase:    "\x1b[48;5;19;38;5;159m",
	ScrollTrack:   "\x1b[48;5;19;38;5;39m",
	ScrollThumb:   "\x1b[1;48;5;19;38;5;255m",

	DirFG:     "\x1b[1;38;5;255m",
	ExecFG:    "\x1b[1;38;5;82m",
	ArchiveFG: "\x1b[1;38;5;213m",
	HiddenFG:  "\x1b[38;5;37m",
	SymlinkFG: "\x1b[1;38;5;51m",
	PlainFG:   "\x1b[38;5;159m",
	TaggedFG:  "\x1b[1;38;5;226m",

	MenuBase:  "\x1b[30;48;5;250m",
	MenuKey:   "\x1b[1;38;5;124;48;5;250m",
	StatusBar: "\x1b[38;5;252;48;5;16m",
	KeyNum:    "\x1b[1;38;5;255;48;5;16m",
	KeyLabel:  "\x1b[30;48;5;37m",

	DialogBase:      "\x1b[30;48;5;250m",
	DialogBorder:    "\x1b[1;38;5;255;48;5;250m",
	DialogTitle:     "\x1b[1;30;48;5;250m",
	DialogInput:     "\x1b[1;38;5;255;48;5;19m",
	DialogBtn:       "\x1b[22;38;5;252;48;5;23m",
	DialogBtnKey:    "\x1b[1;38;5;226;48;5;23m",
	DialogBtnSel:    "\x1b[1;30;48;5;37m",
	DialogBtnSelKey: "\x1b[1;38;5;226;48;5;37m",
	DangerBase:      "\x1b[1;38;5;255;48;5;124m",
	DangerBorder:    "\x1b[1;38;5;255;48;5;124m",
	ProgressFill:    "\x1b[38;5;19;48;5;250m",
	ProgressTrack:   "\x1b[38;5;243;48;5;250m",
	Shadow:          "\x1b[38;5;240;48;5;232m",

	ViewerBG:       "\x1b[48;5;18m",
	ViewerFG:       "\x1b[38;5;159m",
	ViewerBase:     "\x1b[48;5;18;38;5;159m",
	ViewerBar:      "\x1b[30;48;5;37m",
	ViewerCurLine:  "\x1b[48;5;24;38;5;255m",
	ViewerCurCell:  "\x1b[30;48;5;226m",
	ViewerMatch:    "\x1b[48;5;37;30m",
	ViewerCurMatch: "\x1b[1;48;5;214;30m",
}

var builtinThemes = []Theme{ThemeClassicGray, ThemeClassicBlue}

// archiveExts lists the extensions DN colored as archive members.
var archiveExts = map[string]bool{
	".zip": true, ".tar": true, ".gz": true, ".bz2": true,
	".xz": true, ".7z": true, ".rar": true, ".arc": true,
	".lzh": true, ".lz4": true, ".zst": true, ".tgz": true,
	".tbz2": true, ".tbz": true,
}

// entryFG returns the foreground color code for an entry under theme t,
// following DN's file-type coloring.
func (t Theme) entryFG(e entry) string {
	switch {
	case e.isSymlink:
		return t.SymlinkFG
	case e.isDir:
		return t.DirFG
	case e.mode&0o111 != 0:
		return t.ExecFG
	case archiveExts[strings.ToLower(filepath.Ext(e.name))]:
		return t.ArchiveFG
	case strings.HasPrefix(e.name, "."):
		return t.HiddenFG
	default:
		return t.PlainFG
	}
}

// entryFG uses the default Classic Gray theme (convenience wrapper).
func entryFG(e entry) string {
	return ThemeClassicGray.entryFG(e)
}

// colorFG wraps text with a foreground color, resetting only bold and
// foreground (\x1b[22;39m) afterwards so the row's background survives
// without leaking bold weight into later columns.
func colorFG(s, fg string) string {
	return fg + s + "\x1b[22;39m"
}
