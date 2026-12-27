// Package appinfo holds build-time version and project metadata for LN Navigator.
package appinfo

import (
	"fmt"
	"strings"
)

const (
	Name        = "LN Navigator"
	Binary      = "lnn"
	Description = "Orthodox two-panel file manager for the terminal"
	Author      = "Sergey Kudryavtsev (@izzotopgit)"
	Copyright   = "Copyright (c) 2026 Sergey Kudryavtsev (@izzotopgit)"
	License     = "GNU General Public License v3.0"
	LicenseURL  = "https://www.gnu.org/licenses/gpl-3.0.html"
	RepoURL     = "https://github.com/izzotopgit/lnn"
)

// Version is the current application version (SemVer without leading "v").
// Overridable at link time via:
//
//	-ldflags "-X github.com/izzotopgit/lnn/internal/appinfo.Version=X.Y.Z"
var Version = "0.2.0"

// DisplayVersion returns Version with a leading "v" for numeric SemVer strings
// (e.g. "0.1.1" -> "v0.1.1"), leaving labels like "dev" unchanged.
func DisplayVersion() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return "dev"
	}
	if strings.HasPrefix(v, "v") {
		return v
	}
	if v[0] >= '0' && v[0] <= '9' {
		return "v" + v
	}
	return v
}

// CLIVersion returns the multi-line version and developer block for --version.
func CLIVersion() string {
	return fmt.Sprintf(
		"%s (%s) %s\n%s\nLicense: %s <%s>\nSource:  %s\n",
		Name, Binary, DisplayVersion(),
		Copyright,
		License, LicenseURL,
		RepoURL,
	)
}
