// lnn — LN Navigator, an orthodox file manager inspired by DOS Navigator.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/izzotopgit/lnn/internal/appinfo"
	"github.com/izzotopgit/lnn/internal/ui"
	"github.com/izzotopgit/lnn/internal/winicon"
)

func resolveStartDir(arg, fallback string) string {
	if arg == "" {
		return fallback
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return fallback
	}
	if info, err := os.Stat(abs); err == nil && info.IsDir() {
		return abs
	}
	return fallback
}

func main() {
	showVersion := flag.Bool("version", false, "print version and author information and exit")
	flag.BoolVar(showVersion, "v", false, "shorthand for --version")
	themeName := flag.String("theme", "", "theme name to use on startup")
	configDir := flag.String("config-dir", "", "configuration directory (default: ~/.config/lnn)")
	flag.Parse()

	if *showVersion {
		fmt.Print(appinfo.CLIVersion())
		return
	}

	home, err := os.UserHomeDir()
	if err != nil {
		home = "/"
	}
	args := flag.Args()
	leftDir := home
	rightDir := home
	if len(args) >= 1 {
		leftDir = resolveStartDir(args[0], home)
		rightDir = leftDir
	}
	if len(args) >= 2 {
		rightDir = resolveStartDir(args[1], leftDir)
	}

	restoreIcon := winicon.Apply()
	defer restoreIcon()

	opts := ui.LaunchOptions{
		ConfigDir:        *configDir,
		ThemeOverride:    *themeName,
		LeftDirExplicit:  len(args) >= 1,
		RightDirExplicit: len(args) >= 1,
	}
	p := tea.NewProgram(
		ui.NewModelWithOptions(leftDir, rightDir, opts),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
	if _, err := p.Run(); err != nil {
		restoreIcon()
		fmt.Fprintln(os.Stderr, "lnn:", err)
		os.Exit(1)
	}
}
