package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	appConfigFileName = "config.json"

	// Default archive confirmation thresholds (MiB).
	// 16 MiB is ~1.5-2 s on a 100 Mbit/s LAN; 0 always prompts, <0 disables.
	defaultRemoteArchivePromptMB = 16
	defaultLocalTarPromptMB      = 128
)

func intPtr(v int) *int { return &v }

// LaunchOptions configures startup settings loading for lnn.
type LaunchOptions struct {
	ConfigDir     string // empty uses defaultLNNConfigDir()
	ThemeOverride string // optional --theme CLI override
}

// panelConfig stores per-panel display preferences in config.json.
// ShowAttr is a *bool so omitting the field preserves the default (true)
// instead of collapsing to Go's zero value (false).
type panelConfig struct {
	ViewMode string `json:"view_mode,omitempty"`
	SortMode string `json:"sort_mode,omitempty"`
	ShowAttr *bool  `json:"show_attr,omitempty"`
}

// appConfig is the on-disk JSON schema for ~/.config/lnn/config.json.
type appConfig struct {
	Theme                 string      `json:"theme,omitempty"`
	Left                  panelConfig `json:"left,omitempty"`
	Right                 panelConfig `json:"right,omitempty"`
	RemoteArchivePromptMB *int        `json:"remote_archive_prompt_mb,omitempty"`
	LocalTarPromptMB      *int        `json:"local_tar_prompt_mb,omitempty"`
}

func formatViewModeConfig(mode int) string {
	switch mode {
	case viewDetailedExt:
		return "detailed+ext"
	case viewBrief:
		return "brief"
	default:
		return "detailed"
	}
}

func parseViewModeConfig(raw string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "detailed":
		return viewDetailed, true
	case "detailed+ext":
		return viewDetailedExt, true
	case "brief", "brief (3-col)":
		return viewBrief, true
	default:
		return 0, false
	}
}

func formatSortModeConfig(mode int) string {
	if mode >= 0 && mode < len(sortModeNames) {
		return sortModeNames[mode]
	}
	return sortModeNames[sortByName]
}

func parseSortModeConfig(raw string) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	for i, name := range sortModeNames {
		if s == name {
			return i, true
		}
	}
	return 0, false
}

// loadAppConfig reads <configDir>/config.json. A missing file returns
// (zeroConfig, false, nil) rather than an error.
func loadAppConfig(configDir string) (appConfig, bool, error) {
	if configDir == "" {
		return appConfig{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(configDir, appConfigFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return appConfig{}, false, nil
		}
		return appConfig{}, false, err
	}
	var cfg appConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return appConfig{}, false, err
	}
	return cfg, true, nil
}

// saveAppConfig atomically writes <configDir>/config.json (mode 0600, dir 0700).
func saveAppConfig(configDir string, cfg appConfig) (string, error) {
	if configDir == "" {
		return "", errors.New("config directory is empty")
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')

	target := filepath.Join(configDir, appConfigFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return target, nil
}

func (m *model) configDirPath() string {
	if m.configDir != "" {
		return m.configDir
	}
	return defaultLNNConfigDir()
}

func (m *model) effectiveRemoteArchivePromptMB() int {
	if m.remoteArchivePromptMB != nil {
		return *m.remoteArchivePromptMB
	}
	return defaultRemoteArchivePromptMB
}

func (m *model) effectiveLocalTarPromptMB() int {
	if m.localTarPromptMB != nil {
		return *m.localTarPromptMB
	}
	return defaultLocalTarPromptMB
}

func (m *model) currentAppConfig() appConfig {
	capture := func(p *panel) panelConfig {
		return panelConfig{
			ViewMode: formatViewModeConfig(p.viewMode),
			SortMode: formatSortModeConfig(p.sortMode),
			ShowAttr: boolPtr(p.showAttr),
		}
	}
	cfg := appConfig{
		Theme:                 m.theme.Name,
		Left:                  capture(m.panels[0]),
		Right:                 capture(m.panels[1]),
		RemoteArchivePromptMB: intPtr(m.effectiveRemoteArchivePromptMB()),
	}
	if m.localTarPromptMB != nil {
		cfg.LocalTarPromptMB = intPtr(*m.localTarPromptMB)
	}
	return cfg
}

func applyPanelConfig(p *panel, pc panelConfig, listH int) {
	if vm, ok := parseViewModeConfig(pc.ViewMode); ok {
		p.viewMode = vm
	}
	if pc.ShowAttr != nil {
		p.showAttr = *pc.ShowAttr
	}
	if sm, ok := parseSortModeConfig(pc.SortMode); ok && sm != p.sortMode {
		p.sortMode = sm
		sortEntries(p.entries, p.sortMode)
		p.cursor = 0
		p.offset = 0
	}
	p.ensureVisible(listH)
}

// applyAppConfig applies saved theme and panel defaults, returning a
// non-fatal warning message if the saved theme is no longer available.
func (m *model) applyAppConfig(cfg appConfig) string {
	lh := m.listHeight()
	applyPanelConfig(m.panels[0], cfg.Left, lh)
	applyPanelConfig(m.panels[1], cfg.Right, lh)

	if cfg.RemoteArchivePromptMB != nil {
		m.remoteArchivePromptMB = intPtr(*cfg.RemoteArchivePromptMB)
	}
	if cfg.LocalTarPromptMB != nil {
		m.localTarPromptMB = intPtr(*cfg.LocalTarPromptMB)
	}

	if name := strings.TrimSpace(cfg.Theme); name != "" {
		if !m.setThemeByName(name) {
			return fmt.Sprintf("saved theme %q not found; using %s", name, m.theme.Name)
		}
		m.message = ""
	}
	return ""
}

// reloadThemes rescans <configDir>/themes/*.json and updates m.themes,
// preserving the active theme by name whenever possible.
func (m *model) reloadThemes(announce bool) {
	prevName := m.theme.Name
	themes, warnings := loadAllThemes(m.configDir)
	m.themes = themes

	matched := false
	for i, lt := range m.themes {
		if strings.EqualFold(lt.theme.Name, prevName) {
			m.themeIdx = i
			m.theme = lt.theme
			matched = true
			break
		}
	}
	if !matched && len(m.themes) > 0 {
		m.themeIdx = 0
		m.theme = m.themes[0].theme
	}

	if announce {
		customCount := max(0, len(m.themes)-len(builtinThemes))
		if len(warnings) > 0 {
			m.message = fmt.Sprintf("themes reloaded (%d custom, %d invalid)", customCount, len(warnings))
			m.openErrorPopup("Theme Warnings", strings.Join(warnings, "\n"))
			return
		}
		m.message = fmt.Sprintf("themes reloaded (%d custom)", customCount)
	} else if len(warnings) > 0 {
		m.message = "theme warning: " + warnings[0]
	}
}

func (m *model) activeThemeSpec() themeFile {
	if m.themeIdx >= 0 && m.themeIdx < len(m.themes) {
		return m.themes[m.themeIdx].spec
	}
	return classicGraySpec
}

// saveSettings persists the active theme and both panels' view/sort/attr
// preferences to <configDir>/config.json.
func (m *model) saveSettings() {
	cfgDir := m.configDirPath()
	path, err := saveAppConfig(cfgDir, m.currentAppConfig())
	if err != nil {
		m.message = "save config: " + err.Error()
		m.openErrorPopup("Config Error", "Failed to save settings:\n"+err.Error())
		return
	}
	m.message = "saved settings: " + path
}

// startExportTheme opens a DN input popup to export the active palette
// into <configDir>/themes/<slug>.json as a customizable starter theme.
func (m *model) startExportTheme() {
	prefill := "my-theme"
	if m.themeIdx >= len(builtinThemes) {
		if slug := themeFileSlug(m.theme.Name); slug != "" {
			prefill = slug + "-copy"
		}
	}
	m.openInputPopup("Export Theme", "Save active palette as theme name:", prefill)
	m.pending = pendingOp{kind: "exporttheme"}
}

func (m *model) commitExportTheme(p *popup) (tea.Model, tea.Cmd) {
	name := strings.TrimSpace(string(p.buf))
	if name == "" {
		return m, nil
	}
	cfgDir := m.configDirPath()
	// Ensure m.configDir is set so reloadThemes discovers the exported file
	// even if the model started without explicit configDir.
	if m.configDir == "" {
		m.configDir = cfgDir
	}
	path, err := exportThemeFile(cfgDir, name, m.activeThemeSpec())
	if err != nil {
		m.message = "export theme: " + err.Error()
		m.openErrorPopup("Theme Export Error", err.Error())
		return m, nil
	}
	m.reloadThemes(false)
	m.setThemeByName(name)
	m.message = "exported theme: " + path
	return m, nil
}
