package ui

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// extractWindowTitles executes a tea.Cmd (expanding nested BatchMsgs)
// and collects any string values produced by tea.SetWindowTitle.
func extractWindowTitles(cmd tea.Cmd) []string {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []string
		for _, c := range batch {
			out = append(out, extractWindowTitles(c)...)
		}
		return out
	}
	// Bubble Tea's setWindowTitleMsg is an unexported string type.
	v := reflect.ValueOf(msg)
	if v.Kind() == reflect.String && v.Type().Name() == "setWindowTitleMsg" {
		return []string{v.String()}
	}
	return nil
}

func TestShortenHomePath(t *testing.T) {
	cases := []struct {
		path string
		home string
		want string
	}{
		{"/home/alice", "/home/alice", "~"},
		{"/home/alice", "/home/alice/", "~"},
		{"/home/alice/src/project", "/home/alice", "~/src/project"},
		{"/home/alice/pack.zip:/sub", "/home/alice", "~/pack.zip:/sub"},
		{"/home/alice2/docs", "/home/alice", "/home/alice2/docs"},
		{"/etc/hosts", "/home/alice", "/etc/hosts"},
		{"sftp://box:/home/alice/work", "/home/alice", "sftp://box:/home/alice/work"},
		{"smb://nas/share:/dir", "/home/alice", "smb://nas/share:/dir"},
		{"net://local", "/home/alice", "net://local"},
		{"/var/log", "/", "/var/log"},
		{"/var/log", "", "/var/log"},
	}
	for _, tc := range cases {
		if got := shortenHomePath(tc.path, tc.home); got != tc.want {
			t.Errorf("shortenHomePath(%q, %q) = %q, want %q", tc.path, tc.home, got, tc.want)
		}
	}
}

func TestSanitizeWindowTitle(t *testing.T) {
	in := "~/dir/\x1b]0;evil\x07name\nline2"
	got := sanitizeWindowTitle(in)
	want := "~/dir/]0;evilnameline2"
	if got != want {
		t.Fatalf("sanitizeWindowTitle(%q) = %q, want %q", in, got, want)
	}
}

func TestWindowTitleUpdatesWithNavigationViewerAndShell(t *testing.T) {
	home := t.TempDir()
	sub := filepath.Join(home, "work")
	other := filepath.Join(home, "notes")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "readme.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(home, other).(*model)
	m.homeDir = home

	// Init emits "~" for the home directory.
	if titles := extractWindowTitles(m.Init()); len(titles) != 1 || titles[0] != "~" {
		t.Fatalf("Init titles = %v, want [~]", titles)
	}

	// Unrelated key (moving cursor) must not emit redundant title commands.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if titles := extractWindowTitles(cmd); len(titles) != 0 {
		t.Fatalf("expected no title update on cursor move, got %v", titles)
	}

	// Tab switches to the right panel ("~/notes").
	_, cmd = m.Update(keyType(tea.KeyTab))
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~/notes" {
		t.Fatalf("Tab titles = %v, want [~/notes]", titles)
	}

	// Tab back to left panel ("~"), then enter "work" ("~/work").
	_, cmd = m.Update(keyType(tea.KeyTab))
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~" {
		t.Fatalf("Tab back titles = %v, want [~]", titles)
	}
	selectEntry(t, m, "work")
	_, cmd = m.Update(keyType(tea.KeyEnter))
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~/work" {
		t.Fatalf("Enter subdir titles = %v, want [~/work]", titles)
	}

	// Opening F3 viewer updates title to the file path; closing restores "~/work".
	selectEntry(t, m, "readme.txt")
	_, cmd = m.Update(keyType(tea.KeyF3))
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~/work/readme.txt" {
		t.Fatalf("Viewer open titles = %v, want [~/work/readme.txt]", titles)
	}
	_, cmd = m.Update(keyType(tea.KeyEsc))
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~/work" {
		t.Fatalf("Viewer close titles = %v, want [~/work]", titles)
	}

	// Returning from Ctrl+O / shell re-emits the active path title alongside mouse restore.
	_, cmd = m.Update(shellExecDoneMsg{kind: shellExecOutput})
	if titles := extractWindowTitles(cmd); len(titles) != 1 || titles[0] != "~/work" {
		t.Fatalf("shellExecDoneMsg titles = %v, want [~/work]", titles)
	}
}
