package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// keyType builds a synthetic key message for special keys (F-keys etc.).
func keyType(t tea.KeyType) tea.KeyMsg { return tea.KeyMsg{Type: t} }

// drive feeds a message to the model and runs any resulting commands
// (background file operations, batched commands) to completion.
func drive(m *model, msg tea.Msg) {
	_, cmd := m.Update(msg)
	drainCmd(m, cmd)
}

func drainCmd(m *model, cmd tea.Cmd) {
	for cmd != nil {
		next := cmd()
		if next == nil {
			return
		}
		if batch, ok := next.(tea.BatchMsg); ok {
			for _, c := range batch {
				drainCmd(m, c)
			}
			return
		}
		_, cmd = m.Update(next)
	}
}

// typeString types a string into an open input popup, one rune at a time.
func typeString(m *model, s string) {
	for _, r := range s {
		drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

// confirmYes answers an open confirm/overwrite popup with Enter.
func confirmYes(m *model) {
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
}

// selectEntry moves the active panel's cursor onto the named entry.
func selectEntry(t *testing.T, m *model, name string) {
	t.Helper()
	p := m.panels[m.active]
	for i, e := range p.entries {
		if e.name == name {
			p.cursor = i
			return
		}
	}
	t.Fatalf("entry %q not found in %s (%+v)", name, p.path, p.entries)
}

func setupPanels(t *testing.T) (*model, string) {
	t.Helper()
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("hello lnn"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(srcDir, dstDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "hello.txt")
	return m, base
}

func TestCopyFileBetweenPanels(t *testing.T) {
	m, base := setupPanels(t)
	src := filepath.Join(base, "src", "hello.txt")
	dst := filepath.Join(base, "dst", "hello.txt")

	drive(m, keyType(tea.KeyF5))
	confirmYes(m)

	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("copied file missing: %v", err)
	}
	if string(data) != "hello lnn" {
		t.Errorf("copied content = %q, want %q", data, "hello lnn")
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source must remain after copy: %v", err)
	}
	if m.message != "copied: hello.txt" {
		t.Errorf("message = %q", m.message)
	}
}

func TestCopyDirTreeBetweenPanels(t *testing.T) {
	m, base := setupPanels(t)
	srcTree := filepath.Join(base, "src", "tree")
	if err := os.MkdirAll(filepath.Join(srcTree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcTree, "a.txt"), []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcTree, "sub", "b.txt"), []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	m.panels[0].reload()
	selectEntry(t, m, "tree")
	drive(m, keyType(tea.KeyF5))
	confirmYes(m)

	dstTree := filepath.Join(base, "dst", "tree")
	for _, f := range []string{"a.txt", filepath.Join("sub", "b.txt")} {
		if _, err := os.ReadFile(filepath.Join(dstTree, f)); err != nil {
			t.Fatalf("copied %s missing: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(srcTree, "sub", "b.txt")); err != nil {
		t.Errorf("source tree must remain after copy: %v", err)
	}
}

// TestCopyProgressMonotonicNoOvercount guards the quadratic countingWriter bug.
func TestCopyProgressMonotonicNoOvercount(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.bin")
	dst := filepath.Join(dir, "copy.bin")
	const size = 128 * 1024 // 4 x 32 KiB io.Copy chunks
	if err := os.WriteFile(src, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}

	var lastDone, lastTotal int64
	calls := 0
	err := copyTree(context.Background(), src, dst, func(done, total int64) error {
		calls++
		if done < lastDone {
			t.Errorf("progress went backwards: %d < %d", done, lastDone)
		}
		if done > total {
			t.Errorf("progress overcounted: done=%d > total=%d", done, total)
		}
		lastDone, lastTotal = done, total
		return nil
	})
	if err != nil {
		t.Fatalf("copyTree error: %v", err)
	}
	if calls < 2 {
		t.Errorf("expected multiple progress callbacks for %dB file, got %d", size, calls)
	}
	if lastDone != size || lastTotal != size {
		t.Fatalf("final progress = %d / %d, want %d / %d", lastDone, lastTotal, size, size)
	}
}

func TestCopyDirIntoItselfRefused(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewModelWithDirs(base, sub).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "sub")

	drive(m, keyType(tea.KeyF5))
	if m.pop != nil {
		t.Fatal("should not open copy popup when copying dir into itself")
	}
	if !strings.Contains(m.message, "into itself") {
		t.Fatalf("message = %q, want self-copy refusal", m.message)
	}
}

func TestCopyPreservesSymlink(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "link")
	dst := filepath.Join(base, "link_copy")
	if err := os.Symlink("/some/target", src); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(context.Background(), src, dst, nil); err != nil {
		t.Fatalf("copyTree symlink failed: %v", err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("lstat dst: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dst mode = %v, want symlink", info.Mode())
	}
	target, err := os.Readlink(dst)
	if err != nil || target != "/some/target" {
		t.Fatalf("readlink dst = %q, err %v", target, err)
	}
}

func TestRemoveTreeHonorsCancel(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := removeTree(ctx, dir); err != context.Canceled {
		t.Fatalf("removeTree with canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("file was deleted despite canceled context: %v", err)
	}
}

func TestMoveFileBetweenPanels(t *testing.T) {
	m, base := setupPanels(t)
	src := filepath.Join(base, "src", "hello.txt")
	dst := filepath.Join(base, "dst", "hello.txt")

	drive(m, keyType(tea.KeyF6))
	confirmYes(m)

	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source should be gone after move, stat err = %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("moved file missing: %v", err)
	}
	if string(data) != "hello lnn" {
		t.Errorf("moved content = %q", data)
	}
}

func TestRenameInPlace(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "old.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "old.txt")

	drive(m, keyType(tea.KeyF6))
	if m.pop == nil || m.pop.kind != popCopyMove {
		t.Fatalf("pop = %+v, want popCopyMove dialog", m.pop)
	}
	for range "old.txt" {
		drive(m, tea.KeyMsg{Type: tea.KeyBackspace})
	}
	typeString(m, "new.txt")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})

	if _, err := os.Stat(filepath.Join(base, "old.txt")); !os.IsNotExist(err) {
		t.Errorf("old name should be gone, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "new.txt")); err != nil {
		t.Errorf("renamed file missing: %v", err)
	}
	// Cursor should follow the renamed file.
	if got := m.panels[0].entries[m.panels[0].cursor].name; got != "new.txt" {
		t.Errorf("cursor after rename = %q, want new.txt", got)
	}
}

func TestMkdir(t *testing.T) {
	base := t.TempDir()
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	drive(m, keyType(tea.KeyF7))
	if m.pop == nil || m.pop.kind != popInput {
		t.Fatalf("pop = %+v, want input popup", m.pop)
	}
	typeString(m, " subdir")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})

	info, err := os.Stat(filepath.Join(base, "subdir"))
	if err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("subdir is not a directory")
	}
	if got := m.panels[0].entries[m.panels[0].cursor].name; got != "subdir" {
		t.Errorf("cursor after mkdir = %q, want subdir", got)
	}
}

func TestDeleteConfirm(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "doomed.txt")
	if err := os.WriteFile(target, []byte("bye"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "doomed.txt")

	// 'n' cancels.
	drive(m, keyType(tea.KeyF8))
	if m.pop == nil || m.pop.kind != popButtons || !m.pop.danger {
		t.Fatalf("pop = %+v, want danger buttons popup", m.pop)
	}
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	if _, err := os.Stat(target); err != nil {
		t.Errorf("file must survive 'n': %v", err)
	}

	// 'y' deletes.
	drive(m, keyType(tea.KeyF8))
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("file should be gone after 'y', stat err = %v", err)
	}
}

func TestDeleteDirTree(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "sub", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	selectEntry(t, m, "tree")

	drive(m, keyType(tea.KeyF8))
	drive(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})

	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Errorf("tree should be gone after delete, stat err = %v", err)
	}
}
