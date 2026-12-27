package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestParseColorCode(t *testing.T) {
	tests := []struct {
		raw  string
		isBG bool
		want string
	}{
		{"240", true, "48;5;240"},
		{"255", false, "38;5;255"},
		{"0", false, "38;5;0"},
		{"black", false, "30"},
		{"black", true, "40"},
		{"bright_cyan", false, "96"},
		{"grey", true, "100"},
		{"#1e1e2e", true, "48;2;30;30;46"},
		{"#89b4fa", false, "38;2;137;180;250"},
		{"#0f8", false, "38;2;0;255;136"},
	}
	for _, tc := range tests {
		got, err := parseColorCode(tc.raw, tc.isBG)
		if err != nil {
			t.Errorf("parseColorCode(%q, %v) unexpected err: %v", tc.raw, tc.isBG, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseColorCode(%q, %v) = %q, want %q", tc.raw, tc.isBG, got, tc.want)
		}
	}

	invalid := []string{"", "-1", "256", "#12345", "#zzzzzz", "octarine"}
	for _, raw := range invalid {
		if _, err := parseColorCode(raw, false); err == nil {
			t.Errorf("parseColorCode(%q) expected error, got nil", raw)
		}
	}
}

func TestBuiltinSpecsCompileCleanly(t *testing.T) {
	for _, tc := range []struct {
		spec themeFile
		want Theme
	}{
		{classicGraySpec, ThemeClassicGray},
		{classicBlueSpec, ThemeClassicBlue},
	} {
		got, _, err := compileThemeFile(tc.spec)
		if err != nil {
			t.Fatalf("compileThemeFile(%q) error: %v", tc.spec.Name, err)
		}
		if got.Name != tc.want.Name {
			t.Errorf("Name = %q, want %q", got.Name, tc.want.Name)
		}
		if got.PanelBG != tc.want.PanelBG || got.PanelFG != tc.want.PanelFG || got.PanelBase != tc.want.PanelBase {
			t.Errorf("%s panel colors mismatch: got (%q,%q,%q) want (%q,%q,%q)",
				tc.spec.Name, got.PanelBG, got.PanelFG, got.PanelBase,
				tc.want.PanelBG, tc.want.PanelFG, tc.want.PanelBase)
		}
		if got.HeaderSort != tc.want.HeaderSort || got.TitleActive != tc.want.TitleActive {
			t.Errorf("%s header/title mismatch: got (%q,%q) want (%q,%q)",
				tc.spec.Name, got.HeaderSort, got.TitleActive, tc.want.HeaderSort, tc.want.TitleActive)
		}
		if got.ViewerBG != tc.want.ViewerBG || got.ViewerBase != tc.want.ViewerBase ||
			got.ViewerMatch != tc.want.ViewerMatch || got.ViewerCurMatch != tc.want.ViewerCurMatch {
			t.Errorf("%s viewer colors mismatch", tc.spec.Name)
		}
		if !strings.Contains(got.DialogBtnSel, "48;5;37") {
			t.Errorf("%s DialogBtnSel = %q, want teal bg", tc.spec.Name, got.DialogBtnSel)
		}
		if !strings.Contains(got.DialogBtn, "22;") {
			t.Errorf("%s DialogBtn = %q, want normal-weight SGR 22", tc.spec.Name, got.DialogBtn)
		}
	}
}

func TestPartialCustomThemeInheritsBaseAndHex(t *testing.T) {
	cfgDir := t.TempDir()
	themesDir := filepath.Join(cfgDir, themesSubdirName)
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{
  "name": "Midnight Hex",
  "base": "Classic Blue",
  "colors": {
    "panel_bg": "#1e1e2e",
    "cursor": { "fg": "black", "bg": "#89b4fa", "bold": true },
    "dir_fg": "#f9e2af"
  }
}`
	path := filepath.Join(themesDir, "midnight.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	lt, err := loadThemeFile(path)
	if err != nil {
		t.Fatalf("loadThemeFile error: %v", err)
	}
	th := lt.theme
	if th.Name != "Midnight Hex" {
		t.Fatalf("Name = %q, want Midnight Hex", th.Name)
	}
	if th.PanelBG != "\x1b[48;2;30;30;46m" {
		t.Errorf("PanelBG = %q, want truecolor #1e1e2e", th.PanelBG)
	}
	// Border and HeaderSort inherit the new hex panel_bg.
	if !strings.Contains(th.Border, "48;2;30;30;46") || !strings.Contains(th.Border, "38;5;51") || !strings.Contains(th.Border, "\x1b[1;") {
		t.Errorf("Border = %q, want bold + #1e1e2e bg + 51 fg", th.Border)
	}
	if !strings.Contains(th.HeaderSort, "48;2;30;30;46") {
		t.Errorf("HeaderSort = %q, want inherited #1e1e2e bg", th.HeaderSort)
	}
	// Shorthand string dir_fg sets fg while keeping Classic Blue's bold: true.
	if th.DirFG != "\x1b[1;38;2;249;226;175m" {
		t.Errorf("DirFG = %q, want bold #f9e2af", th.DirFG)
	}
	if th.Cursor != "\x1b[1;48;2;137;180;250;30m" {
		t.Errorf("Cursor = %q, want bold black on #89b4fa", th.Cursor)
	}
	// Unspecified ViewerBG inherits from Classic Blue (18), not Classic Gray (237).
	if th.ViewerBG != "\x1b[48;5;18m" {
		t.Errorf("ViewerBG = %q, want Classic Blue viewer_bg 18", th.ViewerBG)
	}
}

func TestLoadAllThemesSkipsInvalidAndDisambiguatesDuplicates(t *testing.T) {
	cfgDir := t.TempDir()
	themesDir := filepath.Join(cfgDir, themesSubdirName)
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(themesDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("amber.json", `{"name": "Amber", "colors": {"panel_bg": "234"}}`)
	write("broken.json", `{not valid json`)
	write("badcolor.json", `{"name": "Bad", "colors": {"panel_bg": "999"}}`)
	write("dupe.json", `{"name": "Classic Gray", "colors": {"panel_bg": "235"}}`)

	themes, warnings := loadAllThemes(cfgDir)
	if len(themes) != 4 {
		t.Fatalf("loaded %d themes, want 4 (2 built-ins + amber + disambiguated dupe)", len(themes))
	}
	if themes[0].theme.Name != "Classic Gray" || !themes[0].builtin {
		t.Fatalf("themes[0] = %q builtin=%v, want built-in Classic Gray", themes[0].theme.Name, themes[0].builtin)
	}
	if themes[1].theme.Name != "Classic Blue" || !themes[1].builtin {
		t.Fatalf("themes[1] = %q builtin=%v, want built-in Classic Blue", themes[1].theme.Name, themes[1].builtin)
	}
	if themes[2].theme.Name != "Amber" {
		t.Errorf("themes[2] = %q, want Amber", themes[2].theme.Name)
	}
	if themes[3].theme.Name != "Classic Gray (dupe)" {
		t.Errorf("themes[3] = %q, want Classic Gray (dupe)", themes[3].theme.Name)
	}
	if len(warnings) != 2 {
		t.Errorf("warnings = %v (len %d), want 2", warnings, len(warnings))
	}
}

func TestConfigRoundTripAndStartupApply(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"alpha.txt", "beta.log"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgDir := t.TempDir()
	themesDir := filepath.Join(cfgDir, themesSubdirName)
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "forest.json"),
		[]byte(`{"name": "Forest", "colors": {"panel_bg": "22"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})

	// Configure left panel: brief, sort by size, attr off.
	m.setViewMode(viewBrief)
	m.setSortMode(sortBySize)
	m.toggleAttr()

	// Configure right panel: detailed+ext, sort by date, attr on.
	m.active = 1
	m.setViewMode(viewDetailedExt)
	m.setSortMode(sortByDate)

	// Switch to custom Forest theme via Options -> Themes submenu.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Help
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Options
	drive(m, keyRune('t'))                  // open Themes submenu
	if m.menu == nil || !m.menu.subOpen {
		t.Fatalf("expected Options -> Themes submenu to open")
	}
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Classic Blue
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Forest
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.theme.Name != "Forest" {
		t.Fatalf("active theme = %q, want Forest", m.theme.Name)
	}

	// Save settings via F9 -> Options -> hotkey 's'.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Help
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Options
	drive(m, keyRune('s'))                  // Save settings

	cfgPath := filepath.Join(cfgDir, appConfigFileName)
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("config.json not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("config.json mode = %o, want 0600", perm)
	}

	// Fresh launch restores theme and both panels' settings.
	m2 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m2.theme.Name != "Forest" {
		t.Errorf("restored theme = %q, want Forest", m2.theme.Name)
	}
	if m2.theme.PanelBG != "\x1b[48;5;22m" {
		t.Errorf("restored PanelBG = %q, want 22", m2.theme.PanelBG)
	}
	if m2.panels[0].viewMode != viewBrief || m2.panels[0].sortMode != sortBySize || m2.panels[0].showAttr {
		t.Errorf("left panel = (view=%d sort=%d attr=%v), want (brief, size, false)",
			m2.panels[0].viewMode, m2.panels[0].sortMode, m2.panels[0].showAttr)
	}
	if m2.panels[1].viewMode != viewDetailedExt || m2.panels[1].sortMode != sortByDate || !m2.panels[1].showAttr {
		t.Errorf("right panel = (view=%d sort=%d attr=%v), want (detailed+ext, date, true)",
			m2.panels[1].viewMode, m2.panels[1].sortMode, m2.panels[1].showAttr)
	}

	// Minimal hand-edited config.json omitting show_attr must preserve default true.
	if err := os.WriteFile(cfgPath, []byte(`{"theme": "Classic Blue"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m3 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m3.theme.Name != "Classic Blue" {
		t.Errorf("minimal config theme = %q, want Classic Blue", m3.theme.Name)
	}
	if !m3.panels[0].showAttr || !m3.panels[1].showAttr {
		t.Errorf("minimal config unexpectedly disabled showAttr: left=%v right=%v",
			m3.panels[0].showAttr, m3.panels[1].showAttr)
	}
	if m3.effectiveRemoteArchivePromptMB() != defaultRemoteArchivePromptMB {
		t.Errorf("minimal config remoteArchivePromptMB = %d, want default %d",
			m3.effectiveRemoteArchivePromptMB(), defaultRemoteArchivePromptMB)
	}

	// Explicit remote_archive_prompt_mb: 0 (always prompt) and local_tar_prompt_mb: 64 round-trip cleanly.
	if err := os.WriteFile(cfgPath, []byte(`{"remote_archive_prompt_mb": 0, "local_tar_prompt_mb": 64}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m4 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m4.effectiveRemoteArchivePromptMB() != 0 {
		t.Errorf("remoteArchivePromptMB = %d, want 0", m4.effectiveRemoteArchivePromptMB())
	}
	if m4.effectiveLocalTarPromptMB() != 64 {
		t.Errorf("localTarPromptMB = %d, want 64", m4.effectiveLocalTarPromptMB())
	}
	m4.saveSettings()
	m5 := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m5.effectiveRemoteArchivePromptMB() != 0 || m5.effectiveLocalTarPromptMB() != 64 {
		t.Errorf("re-saved thresholds = (%d, %d), want (0, 64)",
			m5.effectiveRemoteArchivePromptMB(), m5.effectiveLocalTarPromptMB())
	}
}

func TestLaunchOptionsThemeOverrideAndMissingFallback(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, appConfigFileName),
		[]byte(`{"theme": "Deleted Theme"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	if m.theme.Name != "Classic Gray" {
		t.Fatalf("missing theme fallback = %q, want Classic Gray", m.theme.Name)
	}
	if !strings.Contains(m.message, "Deleted Theme") {
		t.Errorf("expected warning mentioning missing theme, got %q", m.message)
	}

	// CLI --theme override takes precedence over saved config.
	m2 := NewModelWithOptions(dir, dir, LaunchOptions{
		ConfigDir:     cfgDir,
		ThemeOverride: "classic blue",
	}).(*model)
	if m2.theme.Name != "Classic Blue" {
		t.Fatalf("CLI override theme = %q, want Classic Blue", m2.theme.Name)
	}
}

func TestExportThemeAndLiveReloadViaMenu(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Open F9 -> Options -> Export theme... ('e').
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Help
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Options
	drive(m, keyRune('e'))
	if m.pop == nil || m.pop.kind != popInput || m.pop.title != "Export Theme" {
		t.Fatalf("expected Export Theme input popup, got %+v", m.pop)
	}

	// Clear prefill and enter "Amber Test".
	for range len(m.pop.buf) {
		drive(m, keyType(tea.KeyBackspace))
	}
	for _, r := range "Amber Test" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyEnter))

	exported := filepath.Join(cfgDir, themesSubdirName, "amber-test.json")
	if _, err := os.Stat(exported); err != nil {
		t.Fatalf("exported theme file missing: %v", err)
	}
	if m.theme.Name != "Amber Test" {
		t.Fatalf("active theme after export = %q, want Amber Test", m.theme.Name)
	}

	// Modify the exported theme on disk and trigger F9 -> Options -> Themes -> Reload ('r').
	edited := `{"name": "Amber Test", "colors": {"panel_bg": "#201800"}}`
	if err := os.WriteFile(exported, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Help
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Options
	drive(m, keyRune('t'))                  // Themes submenu
	drive(m, keyRune('r'))                  // Reload themes
	if m.theme.PanelBG != "\x1b[48;2;32;24;0m" {
		t.Fatalf("after Reload themes PanelBG = %q, want truecolor #201800", m.theme.PanelBG)
	}
}

func TestOptionsThemesSubmenuLayout80x24(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	themesDir := filepath.Join(cfgDir, themesSubdirName)
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "solar.json"),
		[]byte(`{"name": "Solarized", "colors": {"panel_bg": "#002b36"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithOptions(dir, dir, LaunchOptions{ConfigDir: cfgDir}).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Help
	drive(m, tea.KeyMsg{Type: tea.KeyLeft}) // Options
	drive(m, keyRune('t'))                  // Themes submenu

	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != 24 {
		t.Fatalf("view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	plain := stripSGR(view)
	for _, want := range []string{"Save settings", "Export theme...", "Solarized", "Reload themes"} {
		if !strings.Contains(plain, want) {
			t.Errorf("view missing %q:\n%s", want, plain)
		}
	}
}
