// lnn — LN Navigator, an orthodox file manager inspired by DOS Navigator.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/izzotopgit/lnn/internal/ui"
)

// version is overridden at build time via -ldflags "-X main.version=X.Y.Z"
var version = "dev"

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
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("lnn %s\n", version)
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

	p := tea.NewProgram(ui.NewModelWithDirs(leftDir, rightDir), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "lnn:", err)
		os.Exit(1)
	}
}
