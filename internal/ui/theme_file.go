package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const themesSubdirName = "themes"

// colorStyle defines a single palette slot in a theme JSON file.
// It accepts either an object {"fg": "255", "bg": "240", "bold": true}
// or a plain color string "255" / "#ffffff" / "yellow" (treated as fg).
type colorStyle struct {
	FG   string `json:"fg,omitempty"`
	BG   string `json:"bg,omitempty"`
	Bold *bool  `json:"bold,omitempty"`
}

func (c *colorStyle) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var fg string
		if err := json.Unmarshal(data, &fg); err != nil {
			return err
		}
		c.FG = fg
		return nil
	}
	type rawStyle colorStyle
	var raw rawStyle
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = colorStyle(raw)
	return nil
}

func (c colorStyle) isZero() bool {
	return c.FG == "" && c.BG == "" && c.Bold == nil
}

func mergeStyle(base, over colorStyle) colorStyle {
	out := base
	if strings.TrimSpace(over.FG) != "" {
		out.FG = over.FG
	}
	if strings.TrimSpace(over.BG) != "" {
		out.BG = over.BG
	}
	if over.Bold != nil {
		b := *over.Bold
		out.Bold = &b
	}
	return out
}

func boolPtr(v bool) *bool { return &v }

// themeColors holds all customizable slots of a theme JSON file.
// Omitted fields inherit from the theme's "base" palette (default: Classic Gray).
type themeColors struct {
	PanelBG       string     `json:"panel_bg,omitempty"`
	PanelFG       string     `json:"panel_fg,omitempty"`
	Border        colorStyle `json:"border,omitempty"`
	Divider       colorStyle `json:"divider,omitempty"`
	Header        colorStyle `json:"header,omitempty"`
	HeaderSort    colorStyle `json:"header_sort,omitempty"`
	TitleActive   colorStyle `json:"title_active,omitempty"`
	TitleInactive colorStyle `json:"title_inactive,omitempty"`
	Cursor        colorStyle `json:"cursor,omitempty"`
	CursorTagged  colorStyle `json:"cursor_tagged,omitempty"`
	Footer        colorStyle `json:"footer,omitempty"`
	ScrollTrack   colorStyle `json:"scroll_track,omitempty"`
	ScrollThumb   colorStyle `json:"scroll_thumb,omitempty"`

	DirFG     colorStyle `json:"dir_fg,omitempty"`
	ExecFG    colorStyle `json:"exec_fg,omitempty"`
	ArchiveFG colorStyle `json:"archive_fg,omitempty"`
	HiddenFG  colorStyle `json:"hidden_fg,omitempty"`
	SymlinkFG colorStyle `json:"symlink_fg,omitempty"`
	PlainFG   colorStyle `json:"plain_fg,omitempty"`
	TaggedFG  colorStyle `json:"tagged_fg,omitempty"`

	MenuBase  colorStyle `json:"menu_base,omitempty"`
	MenuKey   colorStyle `json:"menu_key,omitempty"`
	StatusBar colorStyle `json:"status_bar,omitempty"`
	KeyNum    colorStyle `json:"key_num,omitempty"`
	KeyLabel  colorStyle `json:"key_label,omitempty"`

	DialogBase      colorStyle `json:"dialog_base,omitempty"`
	DialogBorder    colorStyle `json:"dialog_border,omitempty"`
	DialogTitle     colorStyle `json:"dialog_title,omitempty"`
	DialogInput     colorStyle `json:"dialog_input,omitempty"`
	DialogBtn       colorStyle `json:"dialog_btn,omitempty"`
	DialogBtnKey    colorStyle `json:"dialog_btn_key,omitempty"`
	DialogBtnSel    colorStyle `json:"dialog_btn_sel,omitempty"`
	DialogBtnSelKey colorStyle `json:"dialog_btn_sel_key,omitempty"`
	DangerBase      colorStyle `json:"danger_base,omitempty"`
	DangerBorder    colorStyle `json:"danger_border,omitempty"`
	ProgressFill    colorStyle `json:"progress_fill,omitempty"`
	ProgressTrack   colorStyle `json:"progress_track,omitempty"`
	Shadow          colorStyle `json:"shadow,omitempty"`

	ViewerBG       string     `json:"viewer_bg,omitempty"`
	ViewerFG       string     `json:"viewer_fg,omitempty"`
	ViewerBar      colorStyle `json:"viewer_bar,omitempty"`
	ViewerCurLine  colorStyle `json:"viewer_cur_line,omitempty"`
	ViewerCurCell  colorStyle `json:"viewer_cur_cell,omitempty"`
	ViewerMatch    colorStyle `json:"viewer_match,omitempty"`
	ViewerCurMatch colorStyle `json:"viewer_cur_match,omitempty"`
}

// themeFile is the on-disk JSON schema for ~/.config/lnn/themes/*.json.
type themeFile struct {
	Name   string      `json:"name"`
	Base   string      `json:"base,omitempty"`
	Colors themeColors `json:"colors"`
}

// loadedTheme pairs a compiled Theme with its source spec and origin.
type loadedTheme struct {
	theme   Theme
	spec    themeFile
	path    string
	builtin bool
}

var (
	classicGraySpec = themeFile{
		Name: "Classic Gray",
		Colors: themeColors{
			PanelBG:       "240",
			PanelFG:       "252",
			Border:        colorStyle{FG: "255", Bold: boolPtr(true)},
			Divider:       colorStyle{FG: "248"},
			Header:        colorStyle{FG: "226", Bold: boolPtr(true)},
			HeaderSort:    colorStyle{FG: "87", Bold: boolPtr(true)},
			TitleActive:   colorStyle{FG: "255", BG: "23", Bold: boolPtr(true)},
			TitleInactive: colorStyle{FG: "252"},
			Cursor:        colorStyle{FG: "black", BG: "37"},
			CursorTagged:  colorStyle{FG: "226", BG: "37", Bold: boolPtr(true)},
			Footer:        colorStyle{FG: "253"},
			ScrollTrack:   colorStyle{FG: "245"},
			ScrollThumb:   colorStyle{FG: "255", Bold: boolPtr(true)},

			DirFG:     colorStyle{FG: "255", Bold: boolPtr(true)},
			ExecFG:    colorStyle{FG: "82", Bold: boolPtr(true)},
			ArchiveFG: colorStyle{FG: "207"},
			HiddenFG:  colorStyle{FG: "43"},
			SymlinkFG: colorStyle{FG: "51", Bold: boolPtr(true)},
			PlainFG:   colorStyle{FG: "250"},
			TaggedFG:  colorStyle{FG: "226", Bold: boolPtr(true)},

			MenuBase:  colorStyle{FG: "black", BG: "250"},
			MenuKey:   colorStyle{FG: "124", BG: "250", Bold: boolPtr(true)},
			StatusBar: colorStyle{FG: "252", BG: "235"},
			KeyNum:    colorStyle{FG: "255", BG: "16", Bold: boolPtr(true)},
			KeyLabel:  colorStyle{FG: "black", BG: "37"},

			DialogBase:      colorStyle{FG: "black", BG: "250"},
			DialogBorder:    colorStyle{FG: "255", BG: "250", Bold: boolPtr(true)},
			DialogTitle:     colorStyle{FG: "black", BG: "250", Bold: boolPtr(true)},
			DialogInput:     colorStyle{FG: "255", BG: "24", Bold: boolPtr(true)},
			DialogBtn:       colorStyle{FG: "252", BG: "23"},
			DialogBtnKey:    colorStyle{FG: "226", BG: "23", Bold: boolPtr(true)},
			DialogBtnSel:    colorStyle{FG: "black", BG: "37", Bold: boolPtr(true)},
			DialogBtnSelKey: colorStyle{FG: "226", BG: "37", Bold: boolPtr(true)},
			DangerBase:      colorStyle{FG: "255", BG: "124", Bold: boolPtr(true)},
			DangerBorder:    colorStyle{FG: "255", BG: "124", Bold: boolPtr(true)},
			ProgressFill:    colorStyle{FG: "37", BG: "250"},
			ProgressTrack:   colorStyle{FG: "243", BG: "250"},
			Shadow:          colorStyle{FG: "240", BG: "232"},

			ViewerBG:       "237",
			ViewerFG:       "253",
			ViewerBar:      colorStyle{FG: "black", BG: "37"},
			ViewerCurLine:  colorStyle{FG: "255", BG: "239"},
			ViewerCurCell:  colorStyle{FG: "black", BG: "226"},
			ViewerMatch:    colorStyle{FG: "black", BG: "37"},
			ViewerCurMatch: colorStyle{FG: "black", BG: "214", Bold: boolPtr(true)},
		},
	}

	classicBlueSpec = themeFile{
		Name: "Classic Blue",
		Colors: themeColors{
			PanelBG:       "19",
			PanelFG:       "159",
			Border:        colorStyle{FG: "51", Bold: boolPtr(true)},
			Divider:       colorStyle{FG: "45"},
			Header:        colorStyle{FG: "226", Bold: boolPtr(true)},
			HeaderSort:    colorStyle{FG: "255", Bold: boolPtr(true)},
			TitleActive:   colorStyle{FG: "255", BG: "23", Bold: boolPtr(true)},
			TitleInactive: colorStyle{FG: "51"},
			Cursor:        colorStyle{FG: "black", BG: "37"},
			CursorTagged:  colorStyle{FG: "226", BG: "37", Bold: boolPtr(true)},
			Footer:        colorStyle{FG: "159"},
			ScrollTrack:   colorStyle{FG: "39"},
			ScrollThumb:   colorStyle{FG: "255", Bold: boolPtr(true)},

			DirFG:     colorStyle{FG: "255", Bold: boolPtr(true)},
			ExecFG:    colorStyle{FG: "82", Bold: boolPtr(true)},
			ArchiveFG: colorStyle{FG: "213", Bold: boolPtr(true)},
			HiddenFG:  colorStyle{FG: "37"},
			SymlinkFG: colorStyle{FG: "51", Bold: boolPtr(true)},
			PlainFG:   colorStyle{FG: "159"},
			TaggedFG:  colorStyle{FG: "226", Bold: boolPtr(true)},

			MenuBase:  colorStyle{FG: "black", BG: "250"},
			MenuKey:   colorStyle{FG: "124", BG: "250", Bold: boolPtr(true)},
			StatusBar: colorStyle{FG: "252", BG: "16"},
			KeyNum:    colorStyle{FG: "255", BG: "16", Bold: boolPtr(true)},
			KeyLabel:  colorStyle{FG: "black", BG: "37"},

			DialogBase:      colorStyle{FG: "black", BG: "250"},
			DialogBorder:    colorStyle{FG: "255", BG: "250", Bold: boolPtr(true)},
			DialogTitle:     colorStyle{FG: "black", BG: "250", Bold: boolPtr(true)},
			DialogInput:     colorStyle{FG: "255", BG: "19", Bold: boolPtr(true)},
			DialogBtn:       colorStyle{FG: "252", BG: "23"},
			DialogBtnKey:    colorStyle{FG: "226", BG: "23", Bold: boolPtr(true)},
			DialogBtnSel:    colorStyle{FG: "black", BG: "37", Bold: boolPtr(true)},
			DialogBtnSelKey: colorStyle{FG: "226", BG: "37", Bold: boolPtr(true)},
			DangerBase:      colorStyle{FG: "255", BG: "124", Bold: boolPtr(true)},
			DangerBorder:    colorStyle{FG: "255", BG: "124", Bold: boolPtr(true)},
			ProgressFill:    colorStyle{FG: "19", BG: "250"},
			ProgressTrack:   colorStyle{FG: "243", BG: "250"},
			Shadow:          colorStyle{FG: "240", BG: "232"},

			ViewerBG:       "18",
			ViewerFG:       "159",
			ViewerBar:      colorStyle{FG: "black", BG: "37"},
			ViewerCurLine:  colorStyle{FG: "255", BG: "24"},
			ViewerCurCell:  colorStyle{FG: "black", BG: "226"},
			ViewerMatch:    colorStyle{FG: "black", BG: "37"},
			ViewerCurMatch: colorStyle{FG: "black", BG: "214", Bold: boolPtr(true)},
		},
	}
)

func builtinLoadedThemes() []loadedTheme {
	return []loadedTheme{
		{theme: ThemeClassicGray, spec: classicGraySpec, builtin: true},
		{theme: ThemeClassicBlue, spec: classicBlueSpec, builtin: true},
	}
}

var namedANSIColors = map[string][2]string{
	"black":          {"30", "40"},
	"red":            {"31", "41"},
	"green":          {"32", "42"},
	"yellow":         {"33", "43"},
	"blue":           {"34", "44"},
	"magenta":        {"35", "45"},
	"cyan":           {"36", "46"},
	"white":          {"37", "47"},
	"gray":           {"90", "100"},
	"grey":           {"90", "100"},
	"bright_black":   {"90", "100"},
	"bright_red":     {"91", "101"},
	"bright_green":   {"92", "102"},
	"bright_yellow":  {"93", "103"},
	"bright_blue":    {"94", "104"},
	"bright_magenta": {"95", "105"},
	"bright_cyan":    {"96", "106"},
	"bright_white":   {"97", "107"},
}

// parseColorCode converts a color string ("240", "#1e1e2e", "#abc", or a
// standard ANSI name like "black"/"bright_cyan") into its SGR parameter.
func parseColorCode(raw string, isBG bool) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errors.New("empty color value")
	}
	if pair, ok := namedANSIColors[s]; ok {
		if isBG {
			return pair[1], nil
		}
		return pair[0], nil
	}
	if strings.HasPrefix(s, "#") {
		hex := s[1:]
		if len(hex) == 3 {
			hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
		}
		if len(hex) != 6 {
			return "", fmt.Errorf("invalid hex color %q (expected #rrggbb)", raw)
		}
		v, err := strconv.ParseUint(hex, 16, 32)
		if err != nil {
			return "", fmt.Errorf("invalid hex color %q: %w", raw, err)
		}
		r, g, b := (v>>16)&0xff, (v>>8)&0xff, v&0xff
		if isBG {
			return fmt.Sprintf("48;2;%d;%d;%d", r, g, b), nil
		}
		return fmt.Sprintf("38;2;%d;%d;%d", r, g, b), nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 255 {
		return "", fmt.Errorf("invalid color %q (use 0-255, #rrggbb, or ANSI name)", raw)
	}
	if isBG {
		return fmt.Sprintf("48;5;%d", n), nil
	}
	return fmt.Sprintf("38;5;%d", n), nil
}

func compileStyle(slot string, st colorStyle, defaultBG string, fgOnly, forceUnbold bool) (string, error) {
	var parts []string
	if st.Bold != nil && *st.Bold {
		parts = append(parts, "1")
	} else if forceUnbold {
		parts = append(parts, "22")
	}
	if !fgOnly {
		bg := strings.TrimSpace(st.BG)
		if bg == "" {
			bg = strings.TrimSpace(defaultBG)
		}
		if bg != "" {
			code, err := parseColorCode(bg, true)
			if err != nil {
				return "", fmt.Errorf("%s bg: %w", slot, err)
			}
			parts = append(parts, code)
		}
	}
	if fg := strings.TrimSpace(st.FG); fg != "" {
		code, err := parseColorCode(fg, false)
		if err != nil {
			return "", fmt.Errorf("%s fg: %w", slot, err)
		}
		parts = append(parts, code)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("%s has no color defined", slot)
	}
	return "\x1b[" + strings.Join(parts, ";") + "m", nil
}

func mergeThemeColors(base, over themeColors) themeColors {
	out := base
	if strings.TrimSpace(over.PanelBG) != "" {
		out.PanelBG = over.PanelBG
	}
	if strings.TrimSpace(over.PanelFG) != "" {
		out.PanelFG = over.PanelFG
	}
	out.Border = mergeStyle(out.Border, over.Border)
	out.Divider = mergeStyle(out.Divider, over.Divider)
	out.Header = mergeStyle(out.Header, over.Header)
	out.HeaderSort = mergeStyle(out.HeaderSort, over.HeaderSort)
	out.TitleActive = mergeStyle(out.TitleActive, over.TitleActive)
	out.TitleInactive = mergeStyle(out.TitleInactive, over.TitleInactive)
	out.Cursor = mergeStyle(out.Cursor, over.Cursor)
	out.CursorTagged = mergeStyle(out.CursorTagged, over.CursorTagged)
	out.Footer = mergeStyle(out.Footer, over.Footer)
	out.ScrollTrack = mergeStyle(out.ScrollTrack, over.ScrollTrack)
	out.ScrollThumb = mergeStyle(out.ScrollThumb, over.ScrollThumb)

	out.DirFG = mergeStyle(out.DirFG, over.DirFG)
	out.ExecFG = mergeStyle(out.ExecFG, over.ExecFG)
	out.ArchiveFG = mergeStyle(out.ArchiveFG, over.ArchiveFG)
	out.HiddenFG = mergeStyle(out.HiddenFG, over.HiddenFG)
	out.SymlinkFG = mergeStyle(out.SymlinkFG, over.SymlinkFG)
	out.PlainFG = mergeStyle(out.PlainFG, over.PlainFG)
	out.TaggedFG = mergeStyle(out.TaggedFG, over.TaggedFG)

	out.MenuBase = mergeStyle(out.MenuBase, over.MenuBase)
	out.MenuKey = mergeStyle(out.MenuKey, over.MenuKey)
	out.StatusBar = mergeStyle(out.StatusBar, over.StatusBar)
	out.KeyNum = mergeStyle(out.KeyNum, over.KeyNum)
	out.KeyLabel = mergeStyle(out.KeyLabel, over.KeyLabel)

	out.DialogBase = mergeStyle(out.DialogBase, over.DialogBase)
	out.DialogBorder = mergeStyle(out.DialogBorder, over.DialogBorder)
	out.DialogTitle = mergeStyle(out.DialogTitle, over.DialogTitle)
	out.DialogInput = mergeStyle(out.DialogInput, over.DialogInput)
	out.DialogBtn = mergeStyle(out.DialogBtn, over.DialogBtn)
	out.DialogBtnKey = mergeStyle(out.DialogBtnKey, over.DialogBtnKey)
	out.DialogBtnSel = mergeStyle(out.DialogBtnSel, over.DialogBtnSel)
	out.DialogBtnSelKey = mergeStyle(out.DialogBtnSelKey, over.DialogBtnSelKey)
	out.DangerBase = mergeStyle(out.DangerBase, over.DangerBase)
	out.DangerBorder = mergeStyle(out.DangerBorder, over.DangerBorder)
	out.ProgressFill = mergeStyle(out.ProgressFill, over.ProgressFill)
	out.ProgressTrack = mergeStyle(out.ProgressTrack, over.ProgressTrack)
	out.Shadow = mergeStyle(out.Shadow, over.Shadow)

	if strings.TrimSpace(over.ViewerBG) != "" {
		out.ViewerBG = over.ViewerBG
	}
	if strings.TrimSpace(over.ViewerFG) != "" {
		out.ViewerFG = over.ViewerFG
	}
	out.ViewerBar = mergeStyle(out.ViewerBar, over.ViewerBar)
	out.ViewerCurLine = mergeStyle(out.ViewerCurLine, over.ViewerCurLine)
	out.ViewerCurCell = mergeStyle(out.ViewerCurCell, over.ViewerCurCell)
	out.ViewerMatch = mergeStyle(out.ViewerMatch, over.ViewerMatch)
	out.ViewerCurMatch = mergeStyle(out.ViewerCurMatch, over.ViewerCurMatch)
	return out
}

// compileThemeFile resolves a themeFile against its base built-in palette
// (Classic Gray by default) and compiles every slot into ANSI SGR codes.
func compileThemeFile(spec themeFile) (Theme, themeFile, error) {
	baseSpec := classicGraySpec
	if strings.EqualFold(strings.TrimSpace(spec.Base), "Classic Blue") {
		baseSpec = classicBlueSpec
	} else if b := strings.TrimSpace(spec.Base); b != "" && !strings.EqualFold(b, "Classic Gray") {
		return Theme{}, themeFile{}, fmt.Errorf("unknown base theme %q (use Classic Gray or Classic Blue)", b)
	}

	merged := mergeThemeColors(baseSpec.Colors, spec.Colors)
	resolved := themeFile{
		Name:   strings.TrimSpace(spec.Name),
		Colors: merged,
	}

	panelBGCode, err := parseColorCode(merged.PanelBG, true)
	if err != nil {
		return Theme{}, themeFile{}, fmt.Errorf("panel_bg: %w", err)
	}
	panelFGCode, err := parseColorCode(merged.PanelFG, false)
	if err != nil {
		return Theme{}, themeFile{}, fmt.Errorf("panel_fg: %w", err)
	}
	viewerBGCode, err := parseColorCode(merged.ViewerBG, true)
	if err != nil {
		return Theme{}, themeFile{}, fmt.Errorf("viewer_bg: %w", err)
	}
	viewerFGCode, err := parseColorCode(merged.ViewerFG, false)
	if err != nil {
		return Theme{}, themeFile{}, fmt.Errorf("viewer_fg: %w", err)
	}

	t := Theme{
		Name:       resolved.Name,
		PanelBG:    "\x1b[" + panelBGCode + "m",
		PanelFG:    "\x1b[" + panelFGCode + "m",
		PanelBase:  "\x1b[" + panelBGCode + ";" + panelFGCode + "m",
		ViewerBG:   "\x1b[" + viewerBGCode + "m",
		ViewerFG:   "\x1b[" + viewerFGCode + "m",
		ViewerBase: "\x1b[" + viewerBGCode + ";" + viewerFGCode + "m",
	}

	type slotAssign struct {
		dst         *string
		name        string
		style       colorStyle
		defaultBG   string
		fgOnly      bool
		forceUnbold bool
	}
	slots := []slotAssign{
		{&t.Border, "border", merged.Border, merged.PanelBG, false, false},
		{&t.Divider, "divider", merged.Divider, merged.PanelBG, false, false},
		{&t.Header, "header", merged.Header, merged.PanelBG, false, false},
		{&t.HeaderSort, "header_sort", merged.HeaderSort, merged.PanelBG, false, false},
		{&t.TitleActive, "title_active", merged.TitleActive, "", false, false},
		{&t.TitleInactive, "title_inactive", merged.TitleInactive, merged.PanelBG, false, false},
		{&t.Cursor, "cursor", merged.Cursor, "", false, false},
		{&t.CursorTagged, "cursor_tagged", merged.CursorTagged, "", false, false},
		{&t.FooterBase, "footer", merged.Footer, merged.PanelBG, false, false},
		{&t.ScrollTrack, "scroll_track", merged.ScrollTrack, merged.PanelBG, false, false},
		{&t.ScrollThumb, "scroll_thumb", merged.ScrollThumb, merged.PanelBG, false, false},

		{&t.DirFG, "dir_fg", merged.DirFG, "", true, false},
		{&t.ExecFG, "exec_fg", merged.ExecFG, "", true, false},
		{&t.ArchiveFG, "archive_fg", merged.ArchiveFG, "", true, false},
		{&t.HiddenFG, "hidden_fg", merged.HiddenFG, "", true, false},
		{&t.SymlinkFG, "symlink_fg", merged.SymlinkFG, "", true, false},
		{&t.PlainFG, "plain_fg", merged.PlainFG, "", true, false},
		{&t.TaggedFG, "tagged_fg", merged.TaggedFG, "", true, false},

		{&t.MenuBase, "menu_base", merged.MenuBase, "", false, false},
		{&t.MenuKey, "menu_key", merged.MenuKey, "", false, false},
		{&t.StatusBar, "status_bar", merged.StatusBar, "", false, false},
		{&t.KeyNum, "key_num", merged.KeyNum, "", false, false},
		{&t.KeyLabel, "key_label", merged.KeyLabel, "", false, false},

		{&t.DialogBase, "dialog_base", merged.DialogBase, "", false, false},
		{&t.DialogBorder, "dialog_border", merged.DialogBorder, "", false, false},
		{&t.DialogTitle, "dialog_title", merged.DialogTitle, "", false, false},
		{&t.DialogInput, "dialog_input", merged.DialogInput, "", false, false},
		{&t.DialogBtn, "dialog_btn", merged.DialogBtn, "", false, true},
		{&t.DialogBtnKey, "dialog_btn_key", merged.DialogBtnKey, "", false, false},
		{&t.DialogBtnSel, "dialog_btn_sel", merged.DialogBtnSel, "", false, false},
		{&t.DialogBtnSelKey, "dialog_btn_sel_key", merged.DialogBtnSelKey, "", false, false},
		{&t.DangerBase, "danger_base", merged.DangerBase, "", false, false},
		{&t.DangerBorder, "danger_border", merged.DangerBorder, "", false, false},
		{&t.ProgressFill, "progress_fill", merged.ProgressFill, "", false, false},
		{&t.ProgressTrack, "progress_track", merged.ProgressTrack, "", false, false},
		{&t.Shadow, "shadow", merged.Shadow, "", false, false},

		{&t.ViewerBar, "viewer_bar", merged.ViewerBar, "", false, false},
		{&t.ViewerCurLine, "viewer_cur_line", merged.ViewerCurLine, "", false, false},
		{&t.ViewerCurCell, "viewer_cur_cell", merged.ViewerCurCell, "", false, false},
		{&t.ViewerMatch, "viewer_match", merged.ViewerMatch, "", false, false},
		{&t.ViewerCurMatch, "viewer_cur_match", merged.ViewerCurMatch, "", false, false},
	}

	for _, s := range slots {
		compiled, err := compileStyle(s.name, s.style, s.defaultBG, s.fgOnly, s.forceUnbold)
		if err != nil {
			return Theme{}, themeFile{}, err
		}
		*s.dst = compiled
	}
	return t, resolved, nil
}

// loadThemeFile parses and compiles a single JSON theme file.
func loadThemeFile(path string) (loadedTheme, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return loadedTheme{}, err
	}
	var spec themeFile
	if err := json.Unmarshal(raw, &spec); err != nil {
		return loadedTheme{}, err
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if strings.TrimSpace(spec.Name) == "" {
		spec.Name = stem
	}
	th, resolved, err := compileThemeFile(spec)
	if err != nil {
		return loadedTheme{}, err
	}
	return loadedTheme{theme: th, spec: resolved, path: path}, nil
}

// loadAllThemes returns the two immutable built-in themes followed by all
// valid external themes from <configDir>/themes/*.json. Malformed files
// are skipped and reported in warnings instead of aborting startup.
func loadAllThemes(configDir string) (themes []loadedTheme, warnings []string) {
	themes = builtinLoadedThemes()
	if configDir == "" {
		return themes, nil
	}
	dir := filepath.Join(configDir, themesSubdirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return themes, nil
	}

	var files []string
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		if strings.EqualFold(filepath.Ext(de.Name()), ".json") {
			files = append(files, de.Name())
		}
	}
	sort.Strings(files)

	seen := make(map[string]bool, len(themes))
	for _, lt := range themes {
		seen[strings.ToLower(lt.theme.Name)] = true
	}

	for _, name := range files {
		full := filepath.Join(dir, name)
		lt, err := loadThemeFile(full)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		key := strings.ToLower(lt.theme.Name)
		if seen[key] {
			lt.theme.Name = fmt.Sprintf("%s (%s)", lt.theme.Name, stem)
			lt.spec.Name = lt.theme.Name
			key = strings.ToLower(lt.theme.Name)
		}
		seen[key] = true
		themes = append(themes, lt)
	}
	return themes, warnings
}

// themeFileSlug turns a theme name into a safe filename stem (without .json).
func themeFileSlug(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
			prevDash = false
		case !prevDash && b.Len() > 0:
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-_")
}

// exportThemeFile writes a full JSON theme file into <configDir>/themes/<slug>.json
// atomically (0644) and returns the written path.
func exportThemeFile(configDir, name string, baseSpec themeFile) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("theme name is required")
	}
	slug := themeFileSlug(name)
	if slug == "" {
		return "", errors.New("theme name must contain letters or digits")
	}
	dir := filepath.Join(configDir, themesSubdirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	out := themeFile{
		Name:   name,
		Colors: baseSpec.Colors,
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')

	target := filepath.Join(dir, slug+".json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return target, nil
}
