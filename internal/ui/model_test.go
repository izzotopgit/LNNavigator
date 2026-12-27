package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestSortEntriesDirsFirst(t *testing.T) {
	entries := []entry{
		{name: "zebra.txt"},
		{name: "alpha"},
		{name: "Beta.txt"},
		{name: "archive", isDir: true},
		{name: "Apple", isDir: true},
		{name: "..", isDir: true, isParent: true},
	}
	sortEntries(entries, sortByName)

	got := make([]string, len(entries))
	for i, e := range entries {
		got[i] = e.name
	}
	want := []string{"..", "Apple", "archive", "alpha", "Beta.txt", "zebra.txt"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sortEntries order = %v, want %v", got, want)
		}
	}
}

func TestFit(t *testing.T) {
	if got := fit("hello", 8); got != "hello   " {
		t.Fatalf("fit padding = %q", got)
	}
	if got := fit("hello world", 6); got != "hello…" {
		t.Fatalf("fit truncation = %q", got)
	}
}

func TestSplitNameExtAndDotfiles(t *testing.T) {
	cases := []struct {
		name  string
		isDir bool
		stem  string
		ext   string
	}{
		{"hello.txt", false, "hello", "txt"},
		{"archive.tar.gz", false, "archive.tar", "gz"},
		{".bashrc", false, ".bashrc", ""},
		{".gitattributes", false, ".gitattributes", ""},
		{"README", false, "README", ""},
		{"node.js", true, "node.js", ""},
		{"..", true, "..", ""},
	}
	for _, tc := range cases {
		stem, ext := splitNameExt(tc.name, tc.isDir)
		if stem != tc.stem || ext != tc.ext {
			t.Errorf("splitNameExt(%q, %v) = (%q, %q), want (%q, %q)",
				tc.name, tc.isDir, stem, ext, tc.stem, tc.ext)
		}
	}
}

// TestSortModes checks the non-name sort orders: ext groups by
// extension, size descending, date newest-first. ".." and dirs stay first.
func TestSortModes(t *testing.T) {
	mk := func() []entry {
		return []entry{
			{name: "b.txt", size: 10},
			{name: "a.log", size: 300},
			{name: "c.md", size: 20},
			{name: "zz", isDir: true},
			{name: "..", isDir: true, isParent: true},
		}
	}
	names := func(e []entry) []string {
		got := make([]string, len(e))
		for i := range e {
			got[i] = e[i].name
		}
		return got
	}
	eq := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	e := mk()
	sortEntries(e, sortByExt)
	if !eq(names(e), []string{"..", "zz", "a.log", "c.md", "b.txt"}) {
		t.Errorf("ext sort = %v", names(e))
	}
	e = mk()
	sortEntries(e, sortBySize)
	if !eq(names(e), []string{"..", "zz", "a.log", "c.md", "b.txt"}) {
		t.Errorf("size sort = %v", names(e))
	}

	e = mk()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e[0].modTime = base.Add(time.Hour)     // b.txt
	e[1].modTime = base                    // a.log oldest
	e[2].modTime = base.Add(2 * time.Hour) // c.md newest
	sortEntries(e, sortByDate)
	if !eq(names(e), []string{"..", "zz", "c.md", "b.txt", "a.log"}) {
		t.Errorf("date sort = %v", names(e))
	}
}

// TestDirHistory drives the panel through enter/[/] and checks browser-
// style history plus DN's chdirUp cursor landing on the exited directory.
func TestDirHistory(t *testing.T) {
	root := t.TempDir()
	subA := filepath.Join(root, "a")
	subB := filepath.Join(root, "b")
	for _, d := range []string{subA, subB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModel(root).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	p := m.panels[0]

	// Row 0 is "..", row 1 is "a". Move down and enter "a".
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if p.path != subA {
		t.Fatalf("after enter path = %q, want %q", p.path, subA)
	}
	// Backspace returns to root and lands cursor back on "a".
	m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if p.path != root {
		t.Fatalf("after backspace path = %q, want %q", p.path, root)
	}
	if got := p.entries[p.cursor].name; got != "a" {
		t.Fatalf("cursor after chdirUp = %q, want %q", got, "a")
	}

	// At history head, ] reports no later location.
	m.Update(keyRune(']'))
	if p.path != root || m.message != "no later location" {
		t.Fatalf("at head: path=%q msg=%q", p.path, m.message)
	}
	// [ walks back to subA, then root.
	m.Update(keyRune('['))
	if p.path != subA {
		t.Fatalf("after [ path = %q, want %q", p.path, subA)
	}
	m.Update(keyRune('['))
	if p.path != root {
		t.Fatalf("after second [ path = %q, want %q", p.path, root)
	}
	m.Update(keyRune('['))
	if m.message != "no earlier location" {
		t.Fatalf("message = %q", m.message)
	}

	// Forward-stack truncation: enter b from root drops subA from history.
	m.Update(keyRune('g'))                  // ".."
	m.Update(tea.KeyMsg{Type: tea.KeyDown}) // "a"
	m.Update(tea.KeyMsg{Type: tea.KeyDown}) // "b"
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if p.path != subB {
		t.Fatalf("after enter b path = %q, want %q", p.path, subB)
	}
	if len(p.history) != 2 || p.history[0].path != root || p.history[1].path != subB {
		t.Fatalf("history not truncated: %v (idx %d)", p.history, p.histIdx)
	}

	// Enter on ".." also goes up and selects "b".
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if p.path != root || p.entries[p.cursor].name != "b" {
		t.Fatalf("enter on ..: path=%q cursor=%q", p.path, p.entries[p.cursor].name)
	}
}

// TestSortCycleKey checks both s and F2 cycle sort modes and re-sort.
func TestSortCycleKey(t *testing.T) {
	dir := t.TempDir()
	for name, size := range map[string]int{"big.txt": 500, "small.log": 1, "mid.md": 50} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	p := m.panels[0]

	if p.sortMode != sortByName {
		t.Fatalf("initial sortMode = %d", p.sortMode)
	}
	m.Update(keyRune('s')) // -> ext
	if p.sortMode != sortByExt || m.message != "sort: ext" {
		t.Fatalf("after s: mode=%d msg=%q", p.sortMode, m.message)
	}
	m.Update(keyType(tea.KeyF2)) // -> size, biggest first (after "..")
	if p.sortMode != sortBySize {
		t.Fatalf("mode = %d", p.sortMode)
	}
	if got := p.entries[1].name; got != "big.txt" {
		t.Fatalf("size sort first file = %q, want big.txt", got)
	}
	// Wrap around through date back to name.
	m.Update(keyRune('s'))
	m.Update(keyRune('s'))
	if p.sortMode != sortByName {
		t.Fatalf("wrap mode = %d", p.sortMode)
	}
}

// TestViewSideBySide guards the DN two-panel geometry: exact height,
// exact visible width on EVERY row (including with dotfiles and small
// files that previously overflowed the header), framed panels, menu
// bar, and bottom F-key bar.
func TestViewSideBySide(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, ".gitattributes"), []byte("*"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(dirA, dirB).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	view := m.View()
	lines := strings.Split(view, "\n")
	if len(lines) != 24 {
		t.Fatalf("View produced %d lines, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("row %d visible width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	// Row 0: top menu bar with LN Navigator.
	if !strings.Contains(lines[0], "LN Navigator") || !strings.Contains(stripSGR(lines[0]), "File") {
		t.Fatalf("row 0 missing DN menu bar:\n%q", stripSGR(lines[0]))
	}
	// Row 1: dual panel top borders.
	if strings.Count(stripSGR(lines[1]), "╔") != 2 || strings.Count(stripSGR(lines[1]), "╗") != 2 {
		t.Fatalf("row 1 should have two panel top borders:\n%q", stripSGR(lines[1]))
	}
	// Row 2: default 3-col DN headers (Name │ Size │ Date).
	hdr := stripSGR(lines[2])
	if !strings.Contains(hdr, "Name") || !strings.Contains(hdr, "Size") || !strings.Contains(hdr, "Date") {
		t.Fatalf("row 2 lacks DN column headers:\n%q", hdr)
	}
	if strings.Contains(hdr, "Ext") {
		t.Fatalf("row 2 should default to 3-col without Ext:\n%q", hdr)
	}
	// Row 3: ".." parent entry on both panels with outer ║ walls intact.
	row3 := stripSGR(lines[3])
	if !strings.HasPrefix(row3, "║") || !strings.HasSuffix(row3, "║") {
		t.Fatalf("entry row missing outer frame walls:\n%q", row3)
	}
	if strings.Count(row3, "<UPDIR>") != 2 {
		t.Fatalf("row 3 missing <UPDIR> on both panels:\n%q", row3)
	}
	// Row 4: full filenames ".gitattributes" on left and "b.txt" on right.
	row4 := stripSGR(lines[4])
	if !strings.Contains(row4, ".gitattributes") || !strings.Contains(row4, "b.txt") {
		t.Fatalf("row 4 missing side-by-side entries:\n%q", row4)
	}
	// Row 23: DN bottom F-key bar.
	keybar := stripSGR(lines[23])
	for _, want := range []string{"Help", "View", "Edit", "Copy", "Delete", "Quit"} {
		if !strings.Contains(keybar, want) {
			t.Fatalf("row 23 F-key bar missing %q:\n%q", want, keybar)
		}
	}
}

// TestJumpBottomScrollsViewport guards the regression where pressing G
// set cursor to the last entry without scrolling offset.
func TestJumpBottomScrollsViewport(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		name := filepath.Join(dir, "file_"+string(rune('a'+i/26))+string(rune('a'+i%26))+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	p := m.panels[0]

	m.Update(keyRune('G'))
	if p.cursor != len(p.entries)-1 {
		t.Fatalf("cursor = %d, want %d", p.cursor, len(p.entries)-1)
	}
	if p.offset == 0 {
		t.Fatalf("offset stayed 0 after G in 40-file dir (cursor off-screen)")
	}
	if p.cursor < p.offset || p.cursor >= p.offset+m.listHeight() {
		t.Fatalf("cursor %d outside visible window [%d, %d)", p.cursor, p.offset, p.offset+m.listHeight())
	}
}

// TestQuickFind drives DN-style Alt+<char> search including UTF-8 runes.
func TestQuickFind(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bandit"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"apple.txt", "apricot.log", "avocado.txt", "banana.txt", "привет.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	p := m.panels[0]
	nameAt := func() string { return p.entries[p.cursor].name }

	for _, want := range []string{"apple.txt", "apricot.log", "avocado.txt", "apple.txt"} {
		drive(m, keyAlt('a'))
		if got := nameAt(); got != want {
			t.Fatalf("Alt+a cycle: cursor = %q, want %q", got, want)
		}
	}

	// UTF-8 rune matching (Cyrillic).
	drive(m, keyAlt('П'))
	if got := nameAt(); got != "привет.txt" {
		t.Fatalf("Alt+П (UTF-8): cursor = %q, want привет.txt", got)
	}

	// Case-insensitive restart; bandit dir sorts first.
	drive(m, keyAlt('b'))
	if got := nameAt(); got != "bandit" {
		t.Fatalf("Alt+b: cursor = %q, want bandit", got)
	}

	// Miss leaves cursor put.
	before := p.cursor
	drive(m, keyAlt('z'))
	if m.message != "no match: z" || p.cursor != before {
		t.Fatalf("miss: msg=%q cursor=%d (was %d)", m.message, p.cursor, before)
	}

	// Directory change resets findCh.
	drive(m, keyAlt('b'))
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if p.findCh != 0 {
		t.Fatalf("findCh after cd = %q, want 0", p.findCh)
	}
	drive(m, tea.KeyMsg{Type: tea.KeyBackspace})
	if p.findCh != 0 {
		t.Fatalf("findCh after cd back = %q, want 0", p.findCh)
	}

	// Per-panel isolation.
	c0, ch0 := p.cursor, p.findCh
	drive(m, tea.KeyMsg{Type: tea.KeyTab})
	drive(m, keyAlt('a'))
	if m.active != 1 || p.cursor != c0 || p.findCh != ch0 {
		t.Fatal("quick find on panel 1 disturbed panel 0")
	}
}

// TestCursorOnlyOnActivePanel guards the DN cursor rule: only the
// active panel renders the teal cursor bar, while the inactive panel
// keeps its cursor index saved for Tab-back.
func TestCursorOnlyOnActivePanel(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dirA, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"d.txt", "e.txt"} {
		if err := os.WriteFile(filepath.Join(dirB, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := NewModelWithDirs(dirA, dirB).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	hl := m.theme.Cursor

	// Move active panel 0 down two entries (row 0=menu, 1=top, 2=hdr,
	// 3="..", 4="a.txt", 5="b.txt" -> cursor index 2 is view line 5).
	m.Update(keyRune('j'))
	m.Update(keyRune('j'))
	if got := m.panels[0].cursor; got != 2 {
		t.Fatalf("panel 0 cursor = %d, want 2", got)
	}
	if !strings.Contains(strings.Split(m.View(), "\n")[5], hl) {
		t.Fatal("active panel cursor row is not highlighted")
	}

	// Tab to panel 1: its cursor (index 0, view line 3) gets highlighted;
	// panel 0's row 5 no longer has the cursor bar.
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	lines := strings.Split(m.View(), "\n")
	if !strings.Contains(lines[3], hl) {
		t.Fatal("panel 1 cursor row is not highlighted after tab")
	}
	if strings.Contains(lines[5], hl) {
		t.Fatal("inactive panel still shows its cursor after tab")
	}

	// Tab back: panel 0's cursor reappears at index 2 (line 5).
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	lines = strings.Split(m.View(), "\n")
	if !strings.Contains(lines[5], hl) {
		t.Fatal("panel 0 cursor did not reappear after tab back")
	}
	if strings.Contains(lines[3], hl) {
		t.Fatal("panel 1 still shows its cursor after tab back")
	}
}

func TestThemeOptionsViaMenu(t *testing.T) {
	m := NewModel(t.TempDir()).(*model)
	if m.theme.Name != "Classic Gray" {
		t.Fatalf("default theme = %q, want Classic Gray", m.theme.Name)
	}
	// F9 -> Left (Help) -> Left (Options) -> hotkey 'b' (Classic Blue)
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	drive(m, keyRune('b'))
	if m.theme.Name != "Classic Blue" {
		t.Fatalf("after Options->Classic Blue theme = %q, want Classic Blue", m.theme.Name)
	}
	// F9 -> Left (Help) -> Left (Options) -> hotkey 'g' (Classic Gray)
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	drive(m, tea.KeyMsg{Type: tea.KeyLeft})
	drive(m, keyRune('g'))
	if m.theme.Name != "Classic Gray" {
		t.Fatalf("after Options->Classic Gray theme = %q, want Classic Gray", m.theme.Name)
	}
}

func TestViewModeToggleAndResponsiveExt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.properties"), []byte("k=v"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)
	p := m.panels[0]

	// Default is detailed mode (Name │ Size │ Date [│ Attr]) with full filename.
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if p.viewMode != viewDetailed {
		t.Fatalf("default viewMode = %d, want viewDetailed", p.viewMode)
	}
	if !strings.Contains(stripSGR(m.View()), "app.properties") {
		t.Fatal("detailed mode should display full app.properties filename")
	}

	// Sort by ext in detailed mode shows "Name (ext)" in header.
	m.Update(keyRune('s'))
	if !strings.Contains(stripSGR(strings.Split(m.View(), "\n")[2]), "Name (ext)") {
		t.Fatalf("detailed sort-by-ext header missing Name (ext): %q", stripSGR(strings.Split(m.View(), "\n")[2]))
	}

	// Press 'v' once -> detailed+ext (per-panel).
	m.Update(keyRune('v'))
	if p.viewMode != viewDetailedExt || m.panels[1].viewMode != viewDetailed {
		t.Fatalf("viewMode = [%d, %d], want [detailed+ext, detailed]", p.viewMode, m.panels[1].viewMode)
	}
	// On 80-col (iw=38), responsive Ext caps at minExtCap (4) to protect Name.
	lay80 := p.layout(38)
	if !lay80.ok || lay80.extW != minExtCap {
		t.Fatalf("80-col layout = %+v, want extW=%d", lay80, minExtCap)
	}
	// On 140-col (iw=68), responsive Ext expands to full "properties" (10 chars)
	// alongside the Attr column!
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 24})
	lay140 := p.layout(68)
	if !lay140.ok || lay140.extW != len("properties") || lay140.attrW != attrColW {
		t.Fatalf("140-col layout = %+v, want extW=%d attrW=%d", lay140, len("properties"), attrColW)
	}
	lines := strings.Split(m.View(), "\n")
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 140 {
			t.Errorf("140-col row %d width = %d, want 140", i, vw)
		}
	}
	if !strings.Contains(stripSGR(lines[4]), "│properties│") {
		t.Fatalf("140-col 4-col row missing full responsive Ext cell:\n%q", stripSGR(lines[4]))
	}

	// Press 'v' again -> brief (3-column files-only), then 'v' wraps back to detailed.
	m.Update(keyRune('v'))
	if p.viewMode != viewBrief {
		t.Fatalf("after second v viewMode = %d, want viewBrief", p.viewMode)
	}
	m.Update(keyRune('v'))
	if p.viewMode != viewDetailed {
		t.Fatalf("after third v viewMode = %d, want viewDetailed", p.viewMode)
	}
}

func TestBriefThreeColumnView(t *testing.T) {
	dir := t.TempDir()
	// Create 60 files so entries span more than one 3-column page (3*16=48).
	for i := 0; i < 60; i++ {
		name := filepath.Join(dir, "f"+string(rune('0'+i/10))+string(rune('0'+i%10))+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewModel(dir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	p := m.panels[0]
	lh := m.listHeight() // 16

	// Switch panel 0 to DN Brief (3-column files-only) via v, v.
	m.Update(keyRune('v'))
	m.Update(keyRune('v'))
	if p.viewMode != viewBrief {
		t.Fatalf("viewMode = %d, want viewBrief", p.viewMode)
	}

	lines := strings.Split(m.View(), "\n")
	if len(lines) != 24 {
		t.Fatalf("height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("brief row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	// Row 3 (first entry row of panel 0) should show ".." in col 0,
	// entries[lh] ("f15.txt") in col 1, and entries[2*lh] ("f31.txt") in col 2!
	leftHalf := stripSGR(lines[3])[:40]
	for _, want := range []string{"..", "f15.txt", "f31.txt"} {
		if !strings.Contains(leftHalf, want) {
			t.Fatalf("brief row 0 left panel missing %q:\n%q", want, leftHalf)
		}
	}
	// Right arrow jumps one column (+lh); left arrow jumps back (-lh).
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if p.cursor != lh {
		t.Fatalf("after right in brief mode cursor = %d, want %d", p.cursor, lh)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if p.cursor != 0 {
		t.Fatalf("after left in brief mode cursor = %d, want 0", p.cursor)
	}
	// G jumps to last entry (index 60) and scrolls offset by whole columns.
	m.Update(keyRune('G'))
	if p.cursor != len(p.entries)-1 {
		t.Fatalf("after G cursor = %d, want %d", p.cursor, len(p.entries)-1)
	}
	if p.offset == 0 || p.offset%lh != 0 {
		t.Fatalf("brief offset after G = %d, want non-zero multiple of %d", p.offset, lh)
	}
	if p.cursor < p.offset || p.cursor >= p.offset+p.pageSize(lh) {
		t.Fatalf("cursor %d outside visible brief page [%d, %d)", p.cursor, p.offset, p.offset+p.pageSize(lh))
	}
}

func TestFormatModeAndAttrColumn(t *testing.T) {
	cases := []struct {
		mode     os.FileMode
		isParent bool
		want     string
	}{
		{0o644, false, "-rw-r--r--"},
		{0o755, false, "-rwxr-xr-x"},
		{os.ModeDir | 0o755, false, "drwxr-xr-x"},
		{os.ModeSymlink | 0o777, false, "lrwxrwxrwx"},
		{os.ModeDir | os.ModeSticky | 0o777, false, "drwxrwxrwt"},
		{os.ModeSetuid | 0o755, false, "-rwsr-xr-x"},
		{os.ModeSetgid | 0o644, false, "-rw-r-Sr--"},
		{0, true, "          "},
	}
	for _, tc := range cases {
		if got := formatMode(tc.mode, tc.isParent); got != tc.want {
			t.Errorf("formatMode(%v, %v) = %q, want %q", tc.mode, tc.isParent, got, tc.want)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewModel(dir).(*model)

	// On 80-col (iw=38), Attr auto-hides to keep Name spacious.
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if strings.Contains(stripSGR(strings.Split(m.View(), "\n")[2]), "Attr") {
		t.Fatal("Attr column should auto-hide on 80-col terminal")
	}

	// On 120-col (iw=58), Attr appears automatically with POSIX modes.
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	lines := strings.Split(m.View(), "\n")
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 120 {
			t.Errorf("120-col row %d width = %d, want 120", i, vw)
		}
	}
	if !strings.Contains(stripSGR(lines[2]), "Attr") {
		t.Fatalf("120-col header missing Attr:\n%q", stripSGR(lines[2]))
	}
	if !strings.Contains(stripSGR(lines[4]), "-rwxr-xr-x") {
		t.Fatalf("120-col row missing POSIX mode -rwxr-xr-x:\n%q", stripSGR(lines[4]))
	}

	// Pressing 'a' toggles Attr off on the active panel only.
	m.Update(keyRune('a'))
	if m.panels[0].showAttr || !m.panels[1].showAttr {
		t.Fatalf("showAttr = [%v, %v], want [false, true]", m.panels[0].showAttr, m.panels[1].showAttr)
	}
	hdr := stripSGR(strings.Split(m.View(), "\n")[2])
	if strings.Count(hdr, "Attr") != 1 {
		t.Fatalf("expected Attr on right panel only after 'a', got:\n%q", hdr)
	}
}

func TestSymlinkToDirNavigable(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(base, "linkdir")
	if err := os.Symlink(realDir, linkPath); err != nil {
		t.Fatal(err)
	}
	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Find linkdir in entries and press Enter.
	p := m.panels[0]
	idx := -1
	for i, e := range p.entries {
		if e.name == "linkdir" {
			idx = i
			if !e.isDir || !e.isSymlink {
				t.Fatalf("linkdir entry = %+v, want isDir=true isSymlink=true", e)
			}
		}
	}
	if idx < 0 {
		t.Fatal("linkdir missing from listing")
	}
	p.cursor = idx
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if p.path != linkPath {
		t.Fatalf("after enter symlink dir path = %q, want %q", p.path, linkPath)
	}
}

// TestPanelHeaderDoesNotBlendWithCursorOrTitle verifies that the active
// panel's column header stays on the panel background (using HeaderSort
// instead of Cursor), TitleActive is distinct from Cursor, and sort
// direction indicators keep exact row width across all modes.
func TestPanelHeaderDoesNotBlendWithCursorOrTitle(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, th := range builtinThemes {
		if th.TitleActive == th.Cursor {
			t.Errorf("%s: TitleActive equals Cursor (%q); path badge blends with cursor", th.Name, th.TitleActive)
		}
		if th.HeaderSort == th.Cursor {
			t.Errorf("%s: HeaderSort equals Cursor (%q); header blends with cursor", th.Name, th.HeaderSort)
		}
		if !strings.Contains(th.HeaderSort, strings.TrimSuffix(strings.TrimPrefix(th.PanelBG, "\x1b["), "m")) {
			t.Errorf("%s: HeaderSort %q does not share PanelBG %q", th.Name, th.HeaderSort, th.PanelBG)
		}
	}

	m := NewModel(dir).(*model)
	for _, width := range []int{80, 120} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		for _, vm := range []int{viewDetailed, viewDetailedExt, viewBrief} {
			m.setViewMode(vm)
			for _, sm := range []int{sortByName, sortByExt, sortBySize, sortByDate} {
				m.setSortMode(sm)
				lines := strings.Split(m.View(), "\n")
				hdr := lines[2]
				if strings.Contains(hdr, m.theme.Cursor) {
					t.Fatalf("w=%d view=%d sort=%d: header row uses Cursor style and blends with cursor", width, vm, sm)
				}
				if !strings.Contains(hdr, m.theme.HeaderSort) {
					t.Fatalf("w=%d view=%d sort=%d: header row missing HeaderSort accent", width, vm, sm)
				}
				wantArrow := sortArrow(sm)
				if !strings.Contains(stripSGR(hdr), wantArrow) {
					t.Fatalf("w=%d view=%d sort=%d: header %q missing sort arrow %q", width, vm, sm, stripSGR(hdr), wantArrow)
				}
				for r, ln := range lines {
					if vw := visWidth(ln); vw != width {
						t.Fatalf("w=%d view=%d sort=%d row %d width = %d, want %d:\n%q", width, vm, sm, r, vw, width, stripSGR(ln))
					}
				}
			}
		}
	}
}
