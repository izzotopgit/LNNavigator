package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/izzotopgit/lnn/internal/appinfo"
)

func TestMenuF9OpenNavigateAndClose(t *testing.T) {
	m := NewModel(t.TempDir()).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// F9 opens the top menu at group 0 (File), item 0 (View).
	drive(m, keyType(tea.KeyF9))
	if m.menu == nil || m.menu.barIdx != 0 || m.menu.itemIdx != 0 {
		t.Fatalf("after F9 menu = %+v, want barIdx=0 itemIdx=0", m.menu)
	}

	// Render every top-level menu dropdown and verify exact 80-col width
	// + Turbo Vision drop shadow on every row.
	for g := range menuGroups {
		lines := strings.Split(m.View(), "\n")
		if len(lines) != 24 {
			t.Fatalf("menu group %d view height = %d, want 24", g, len(lines))
		}
		for i, ln := range lines {
			if vw := visWidth(ln); vw != 80 {
				t.Errorf("menu group %d row %d width = %d, want 80:\n%q", g, i, vw, stripSGR(ln))
			}
		}
		if !strings.Contains(m.View(), m.theme.Shadow) {
			t.Errorf("menu group %d missing drop shadow", g)
		}
		drive(m, tea.KeyMsg{Type: tea.KeyRight})
	}
	// Wrapping around all groups returns to barIdx 0.
	if m.menu.barIdx != 0 {
		t.Fatalf("after cycling right barIdx = %d, want 0", m.menu.barIdx)
	}

	// Down skips separator rows inside File menu (View -> Edit -> Find file -> [sep] -> Command line).
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Edit (1)
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // Find file... (2)
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // skips sep (3), lands on Command line (4)
	if m.menu.itemIdx != 4 {
		t.Fatalf("itemIdx after skipping sep = %d, want 4 (Command line)", m.menu.itemIdx)
	}
	// Up skips separator back to Find file... (2).
	drive(m, tea.KeyMsg{Type: tea.KeyUp})
	if m.menu.itemIdx != 2 {
		t.Fatalf("itemIdx after up skipping sep = %d, want 2 (Find file...)", m.menu.itemIdx)
	}

	// F9 or Esc closes the menu.
	drive(m, keyType(tea.KeyF9))
	if m.menu != nil {
		t.Fatal("second F9 did not close menu")
	}
	drive(m, keyType(tea.KeyF9))
	drive(m, keyType(tea.KeyEsc))
	if m.menu != nil {
		t.Fatal("esc did not close menu")
	}
}

func TestMenuExecutesPanelOpsAndOptions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	selectEntry(t, m, "a.txt")

	// 1) F9 -> Right (Panel) -> hotkey 'b' switches active panel to Brief (3-col).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('b'))
	if m.menu != nil {
		t.Fatal("menu should close after activating Brief")
	}
	if m.panels[0].viewMode != viewBrief {
		t.Fatalf("viewMode = %d, want viewBrief", m.panels[0].viewMode)
	}

	// 2) F9 -> Left wraps to Help (barIdx 4); File -> Settings submenu shows Classic Gray checkmark and switches to Classic Blue.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	if m.menu.barIdx != 4 || menuGroups[m.menu.barIdx].title != "Help" {
		t.Fatalf("after left from File barIdx = %d, want 4 (Help)", m.menu.barIdx)
	}
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // back to File
	drive(m, keyRune('t'))                   // open Settings submenu
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("expected File -> Settings submenu to open")
	}
	if !strings.Contains(stripSGR(m.View()), "• Theme: Classic Gray") {
		t.Fatalf("Settings submenu missing checkmark on Classic Gray:\n%s", stripSGR(m.View()))
	}
	drive(m, keyRune('b')) // Theme: Classic Blue
	if m.theme.Name != "Classic Blue" {
		t.Fatalf("theme = %q, want Classic Blue", m.theme.Name)
	}

	// 3) F9 -> Ops -> hotkey 'k' opens Make Directory popup.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, keyRune('k'))
	if m.menu != nil {
		t.Fatal("menu still open after Ops -> MkDir")
	}
	if m.pop == nil || m.pop.kind != popInput || m.pop.title != "Make Directory" {
		t.Fatalf("pop = %+v, want Make Directory input popup", m.pop)
	}
	drive(m, keyType(tea.KeyEsc))

	// 4) F9 -> File -> hotkey 'v' opens F3 viewer on a.txt.
	drive(m, keyType(tea.KeyF9))
	drive(m, keyRune('v'))
	if m.viewer == nil || m.viewer.rw {
		t.Fatalf("File -> View did not open read-only viewer")
	}
	drive(m, keyType(tea.KeyEsc))

	// 5) F9 -> Left (Help) -> hotkey 'a' opens About dialog with version and author.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	drive(m, keyRune('a'))
	if m.menu != nil {
		t.Fatal("menu should close after opening About")
	}
	if m.pop == nil || m.pop.kind != popInfo || m.pop.title != "About" {
		t.Fatalf("pop = %+v, want About info popup", m.pop)
	}
	view := stripSGR(m.View())
	for _, want := range []string{appinfo.Name, appinfo.DisplayVersion(), appinfo.Author, appinfo.License, appinfo.RepoURL} {
		if !strings.Contains(view, want) {
			t.Errorf("About dialog missing %q:\n%s", want, view)
		}
	}
	drive(m, keyType(tea.KeyEsc))
	if m.pop != nil {
		t.Fatal("Esc did not close About dialog")
	}

	// 6) Top menu bar displays the application version on an 80-col screen.
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	topRow := stripSGR(strings.Split(m.View(), "\n")[0])
	if !strings.Contains(topRow, appinfo.DisplayVersion()) {
		t.Errorf("top menu bar on 80 cols missing %q: %q", appinfo.DisplayVersion(), topRow)
	}
}
