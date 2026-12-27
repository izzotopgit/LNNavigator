package appinfo

import (
	"strings"
	"testing"
)

func TestDisplayVersion(t *testing.T) {
	orig := Version
	defer func() { Version = orig }()

	cases := []struct {
		in   string
		want string
	}{
		{"0.1.1", "v0.1.1"},
		{"v0.1.1", "v0.1.1"},
		{"1.2.3-rc1", "v1.2.3-rc1"},
		{"dev", "dev"},
		{"", "dev"},
	}
	for _, tc := range cases {
		Version = tc.in
		if got := DisplayVersion(); got != tc.want {
			t.Errorf("DisplayVersion() for %q = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCLIVersionIncludesMetadata(t *testing.T) {
	out := CLIVersion()
	for _, want := range []string{Name, Binary, DisplayVersion(), Author, License, RepoURL} {
		if !strings.Contains(out, want) {
			t.Errorf("CLIVersion() missing %q:\n%s", want, out)
		}
	}
}
