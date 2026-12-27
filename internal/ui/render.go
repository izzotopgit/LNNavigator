package ui

import (
	"fmt"
	"strings"

	"github.com/mattn/go-runewidth"
)

// View renders the entire screen: either the full-screen viewer/editor
// or the authentic two-panel DOS Navigator interface with top menu bar,
// dual framed panels, status bar, bottom F-key bar, and any floating
// Turbo Vision / DN dialog composited on top.
func (m *model) View() string {
	if m.quitting {
		return ""
	}
	w := m.screenWidth()
	h := m.screenHeight()

	if m.viewer != nil {
		return m.viewerView(w, h)
	}

	lh := m.listHeight()
	lw := w / 2
	rw := w - lw

	rows := make([]string, 0, h)
	rows = append(rows, m.menuBarRow(w))
	rows = append(rows, m.panelTopBorder(0, lw)+m.panelTopBorder(1, rw))
	rows = append(rows, m.panelHeaderRow(0, lw)+m.panelHeaderRow(1, rw))
	for row := 0; row < lh; row++ {
		rows = append(rows, m.panelEntryRow(0, row, lw, lh)+m.panelEntryRow(1, row, rw, lh))
	}
	rows = append(rows, m.panelSepRow(0, lw)+m.panelSepRow(1, rw))
	rows = append(rows, m.panelFooterRow(0, lw)+m.panelFooterRow(1, rw))
	rows = append(rows, m.panelBottomBorder(0, lw)+m.panelBottomBorder(1, rw))
	rows = append(rows, m.statusBarRow(w))
	rows = append(rows, m.keyBarRow(w, mainKeyBarSlots))

	// Composite open F9 pull-down menu and any active floating dialog
	// over the live panel screen with Turbo Vision drop shadows.
	m.compositeMenu(rows, w)
	m.compositeOverlay(rows, w)
	return strings.Join(rows, "\n")
}

// colLayout describes the resolved column widths for a panel at a
// given inner width. When brief is true, briefW holds the 3 equal-ish
// filename column widths; otherwise nameW/extW/sizeW/dateW/attrW hold
// the detailed column widths (0 = hidden).
type colLayout struct {
	ok     bool // false = narrow single-column fallback
	brief  bool
	briefW [briefCols]int
	nameW  int
	extW   int
	sizeW  int
	dateW  int
	attrW  int
}

// layout computes the panel's column widths for inner width iw.
func (p *panel) layout(iw int) colLayout {
	if p.viewMode == viewBrief {
		if iw < 14 {
			return colLayout{}
		}
		rem := iw - (briefCols - 1)
		c0 := rem / 3
		c1 := (rem - c0) / 2
		c2 := rem - c0 - c1
		return colLayout{ok: true, brief: true, briefW: [briefCols]int{c0, c1, c2}}
	}

	if iw < minColWidth {
		return colLayout{}
	}
	sizeW := p.sizeW
	if sizeW < minSizeW {
		sizeW = minSizeW
	}
	dateW := dateColW
	splitExt := p.viewMode == viewDetailedExt

	// Check whether POSIX Attr column fits without cramping Name/Ext.
	minExtNeed := 0
	if splitExt {
		minExtNeed = min(max(p.extW, minExtW), minExtCap) + 1
	}
	attrW := 0
	if p.showAttr && iw-sizeW-dateW-attrColW-3-minExtNeed >= minNameWithAttr {
		attrW = attrColW
	}

	fixed := sizeW + dateW + 2 // Size + Date + 2 dividers
	if attrW > 0 {
		fixed += attrW + 1 // Attr + 1 divider
	}

	if !splitExt {
		nameW := iw - fixed
		if nameW < 4 {
			return colLayout{}
		}
		return colLayout{ok: true, nameW: nameW, sizeW: sizeW, dateW: dateW, attrW: attrW}
	}

	fixed++ // divider for Ext
	extCap := iw - fixed - minNameWithExt
	if quarter := iw / 4; extCap > quarter {
		extCap = quarter
	}
	if extCap < minExtCap {
		extCap = minExtCap
	}
	if extCap > maxExtCap {
		extCap = maxExtCap
	}
	extW := p.extW
	if extW < minExtW {
		extW = minExtW
	}
	if extW > extCap {
		extW = extCap
	}
	nameW := iw - fixed - extW
	if nameW < 4 {
		return colLayout{}
	}
	return colLayout{ok: true, nameW: nameW, extW: extW, sizeW: sizeW, dateW: dateW, attrW: attrW}
}

// dividerOffsets returns the inner-column indices of vertical │ dividers
// so top border junctions (╤) and footer junctions (┴) stay in sync.
func (l colLayout) dividerOffsets() []int {
	if !l.ok {
		return nil
	}
	if l.brief {
		return []int{l.briefW[0], l.briefW[0] + 1 + l.briefW[1]}
	}
	divs := make([]int, 0, 4)
	x := l.nameW
	divs = append(divs, x)
	if l.extW > 0 {
		x += 1 + l.extW
		divs = append(divs, x)
	}
	x += 1 + l.sizeW
	divs = append(divs, x)
	if l.attrW > 0 {
		x += 1 + l.dateW
		divs = append(divs, x)
	}
	return divs
}

// netColLayout describes the column widths for the LAN Network Browser
// panel (net://local): IP │ .local │ DNS [│ Svc].
type netColLayout struct {
	ok     bool
	ipW    int
	localW int
	dnsW   int
	svcW   int
}

func (p *panel) netLayout(iw int) netColLayout {
	if iw < minColWidth {
		return netColLayout{}
	}
	ipW := 15
	svcW := 0
	rem := iw - ipW - 2 // 2 dividers for IP │ .local │ DNS
	if iw >= 50 {
		svcW = 5
		rem -= svcW + 1
	}
	localW := rem / 2
	dnsW := rem - localW
	if localW < 6 || dnsW < 6 {
		return netColLayout{}
	}
	return netColLayout{ok: true, ipW: ipW, localW: localW, dnsW: dnsW, svcW: svcW}
}

func (l netColLayout) dividerOffsets() []int {
	if !l.ok {
		return nil
	}
	divs := []int{l.ipW, l.ipW + 1 + l.localW}
	if l.svcW > 0 {
		divs = append(divs, l.ipW+1+l.localW+1+l.dnsW)
	}
	return divs
}

func (p *panel) activeDividerOffsets(iw int) []int {
	if p.netBrowse {
		return p.netLayout(iw).dividerOffsets()
	}
	return p.layout(iw).dividerOffsets()
}

// panelTopBorder draws ╔═══ /path ═══╗ for panel i (width pw).
// Column divider junctions (╤) appear along the border where not
// covered by the centered directory title. The active panel's title
// gets DN's inverted teal badge.
func (m *model) panelTopBorder(i, pw int) string {
	t := m.theme
	if pw < 4 {
		return t.Border + strings.Repeat(boxHoriz, max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	iw := pw - 2

	// Build base top border runes with ╤ junctions at column dividers.
	line := make([]rune, pw)
	line[0] = []rune(boxTopLeft)[0]
	for x := 1; x < pw-1; x++ {
		line[x] = []rune(boxHoriz)[0]
	}
	line[pw-1] = []rune(boxTopRight)[0]
	if divs := p.activeDividerOffsets(iw); len(divs) > 0 {
		junc := []rune(boxDoubleDownSingle)[0]
		for _, d := range divs {
			if j := 1 + d; j > 0 && j < pw-1 {
				line[j] = junc
			}
		}
	}

	// Fit the directory path centered inside the top border.
	maxTitle := pw - 4 // leave at least ╔═ and ═╗
	if maxTitle < 3 {
		return t.Border + string(line) + sgrReset
	}
	titleText := strings.TrimRight(fitLeft(p.displayPath(), maxTitle-2), " ")
	badge := " " + titleText + " "
	badgeW := runewidth.StringWidth(badge)
	if badgeW > maxTitle {
		badge = fit(badge, maxTitle)
		badgeW = maxTitle
	}
	start := (pw - badgeW) / 2
	leftSeg := string(line[:start])
	rightSeg := string(line[start+badgeW:])

	titleStyle := t.TitleInactive
	if i == m.active {
		titleStyle = t.TitleActive
	}
	return t.Border + leftSeg + titleStyle + badge + t.Border + rightSeg + sgrReset
}

// sortArrow returns the direction glyph for a panel sort mode
// (name/ext sort ascending; size/date sort descending).
func sortArrow(mode int) string {
	if mode == sortBySize || mode == sortByDate {
		return "▼"
	}
	return "▲"
}

// panelHeaderRow draws the column header row (Name │ [Ext │] Size │
// Date [│ Attr]) on the panel background with yellow DN headers, a
// compact sort direction arrow, and HeaderSort accent on the active
// panel's sorted column so it never merges with the title or cursor.
func (m *model) panelHeaderRow(i, pw int) string {
	t := m.theme
	if pw < 2 {
		return t.Border + strings.Repeat(" ", max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	iw := pw - 2
	if p.netBrowse {
		nl := p.netLayout(iw)
		if !nl.ok {
			return t.Border + boxVert + t.Header + fit(" IP / Host", iw) + t.Border + boxVert + sgrReset
		}
		cells := []string{
			fit("IP", nl.ipW),
			fit(".local", nl.localW),
			fit("DNS", nl.dnsW),
		}
		if nl.svcW > 0 {
			cells = append(cells, fit("Svc", nl.svcW))
		}
		div := t.Divider + boxSingleV
		var b strings.Builder
		b.WriteString(t.Border + boxVert)
		for c, cell := range cells {
			if c > 0 {
				b.WriteString(div)
			}
			b.WriteString(t.Header + cell)
		}
		b.WriteString(t.Border + boxVert + sgrReset)
		return b.String()
	}
	lay := p.layout(iw)
	if !lay.ok {
		return t.Border + boxVert + t.Header + fit(" Name", iw) + t.Border + boxVert + sgrReset
	}

	arrow := sortArrow(p.sortMode)
	cells := make([]string, 0, 5)
	hl := -1
	if lay.brief {
		firstHdr := "Name"
		if p.sortMode != sortByName {
			tag := "Name (" + sortModeNames[p.sortMode] + ")"
			switch {
			case runewidth.StringWidth(tag+" "+arrow) <= lay.briefW[0]:
				firstHdr = tag + " " + arrow
			case runewidth.StringWidth(tag+arrow) <= lay.briefW[0]:
				firstHdr = tag + arrow
			case runewidth.StringWidth(tag) <= lay.briefW[0]:
				firstHdr = tag
			case runewidth.StringWidth("Name "+arrow) <= lay.briefW[0]:
				firstHdr = "Name " + arrow
			}
		} else if runewidth.StringWidth("Name "+arrow) <= lay.briefW[0] {
			firstHdr = "Name " + arrow
		}
		cells = append(cells,
			fit(firstHdr, lay.briefW[0]),
			fit("Name", lay.briefW[1]),
			fit("Name", lay.briefW[2]),
		)
		if i == m.active {
			hl = 0
		}
	} else if lay.extW == 0 {
		nameHdr := "Name"
		sizeHdr := "Size"
		dateHdr := "Date"
		switch p.sortMode {
		case sortByName:
			if lay.nameW >= 6 {
				nameHdr = "Name " + arrow
			}
		case sortByExt:
			switch {
			case lay.nameW >= 12:
				nameHdr = "Name (ext) " + arrow
			case lay.nameW >= 10:
				nameHdr = "Name (ext)"
			case lay.nameW >= 6:
				nameHdr = "Name " + arrow
			}
		case sortBySize:
			if lay.sizeW >= 6 {
				sizeHdr = "Size " + arrow
			}
		case sortByDate:
			if lay.dateW >= 6 {
				dateHdr = "Date " + arrow
			}
		}
		cells = append(cells,
			fit(nameHdr, lay.nameW),
			fitRight(sizeHdr, lay.sizeW),
			fit(dateHdr, lay.dateW),
		)
		if i == m.active {
			switch p.sortMode {
			case sortByName, sortByExt:
				hl = 0
			case sortBySize:
				hl = 1
			case sortByDate:
				hl = 2
			}
		}
	} else {
		nameHdr := "Name"
		extHdr := "Ext"
		sizeHdr := "Size"
		dateHdr := "Date"
		switch p.sortMode {
		case sortByName:
			if lay.nameW >= 6 {
				nameHdr = "Name " + arrow
			}
		case sortByExt:
			if lay.extW >= 5 {
				extHdr = "Ext " + arrow
			} else if lay.extW >= 4 {
				extHdr = "Ext" + arrow
			}
		case sortBySize:
			if lay.sizeW >= 6 {
				sizeHdr = "Size " + arrow
			}
		case sortByDate:
			if lay.dateW >= 6 {
				dateHdr = "Date " + arrow
			}
		}
		cells = append(cells,
			fit(nameHdr, lay.nameW),
			fit(extHdr, lay.extW),
			fitRight(sizeHdr, lay.sizeW),
			fit(dateHdr, lay.dateW),
		)
		if i == m.active {
			hl = p.sortMode
		}
	}
	if lay.attrW > 0 {
		cells = append(cells, fit("Attr", lay.attrW))
	}

	div := t.Divider + boxSingleV
	var b strings.Builder
	b.WriteString(t.Border)
	b.WriteString(boxVert)
	for c, cell := range cells {
		if c > 0 {
			b.WriteString(div)
		}
		if c == hl {
			b.WriteString(t.HeaderSort)
			b.WriteString(cell)
		} else {
			b.WriteString(t.Header)
			b.WriteString(cell)
		}
	}
	b.WriteString(t.Border)
	b.WriteString(boxVert)
	b.WriteString(sgrReset)
	return b.String()
}

// scrollbarChar returns the right-border glyph for row within lh rows
// when a panel has more entries than fit in one visible page.
func (m *model) scrollbarChar(p *panel, row, lh int) string {
	t := m.theme
	n := len(p.entries)
	if n <= p.pageSize(lh) || lh <= 1 {
		return t.Border + boxVert
	}
	// Map cursor position proportionally onto [0, lh-1].
	thumb := p.cursor * (lh - 1) / (n - 1)
	if thumb < 0 {
		thumb = 0
	}
	if thumb >= lh {
		thumb = lh - 1
	}
	if row == thumb {
		return t.ScrollThumb + scrollThumbGlyph
	}
	return t.ScrollTrack + scrollTrackGlyph
}

// panelEntryRow renders one visible row inside panel i (width pw),
// framed by ║ on the left and ║ (or scrollbar) on the right.
func (m *model) panelEntryRow(i, row, pw, lh int) string {
	t := m.theme
	if pw < 2 {
		return t.Border + strings.Repeat(" ", max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	iw := pw - 2
	idx := p.offset + row
	rightEdge := m.scrollbarChar(p, row, lh)

	if p.netBrowse {
		return m.panelNetEntryRow(i, idx, iw, rightEdge)
	}

	lay := p.layout(iw)

	// DN 3-column Brief view: entries flow top-to-bottom down each
	// column, with only the single focused entry cell highlighted.
	if lay.ok && lay.brief {
		div := t.Divider + boxSingleV
		var b strings.Builder
		b.WriteString(t.Border + boxVert)
		for col := 0; col < briefCols; col++ {
			if col > 0 {
				b.WriteString(div)
			}
			cw := lay.briefW[col]
			cIdx := p.offset + col*lh + row
			if cIdx >= len(p.entries) {
				b.WriteString(t.PanelBase + strings.Repeat(" ", cw))
				continue
			}
			e := p.entries[cIdx]
			cell := fit(e.name, cw)
			isTagged := p.isTagged(e.name)
			if cIdx == p.cursor && i == m.active {
				curStyle := t.Cursor
				if isTagged {
					curStyle = t.CursorTagged
				}
				b.WriteString(curStyle + cell)
			} else {
				fg := t.entryFG(e)
				if isTagged {
					fg = t.TaggedFG
				}
				b.WriteString(t.PanelBG + colorFG(cell, fg))
			}
		}
		b.WriteString(rightEdge + sgrReset)
		return b.String()
	}

	// Empty row past end of listing: keep │ column dividers running
	// cleanly down to the footer separator (classic DN grid).
	if idx >= len(p.entries) {
		if !lay.ok {
			return t.Border + boxVert + t.PanelBase + strings.Repeat(" ", iw) + rightEdge + sgrReset
		}
		div := t.Divider + boxSingleV + t.PanelBase
		var b strings.Builder
		b.WriteString(t.Border + boxVert + t.PanelBase)
		b.WriteString(strings.Repeat(" ", lay.nameW))
		if lay.extW > 0 {
			b.WriteString(div + strings.Repeat(" ", lay.extW))
		}
		b.WriteString(div + strings.Repeat(" ", lay.sizeW))
		b.WriteString(div + strings.Repeat(" ", lay.dateW))
		if lay.attrW > 0 {
			b.WriteString(div + strings.Repeat(" ", lay.attrW))
		}
		b.WriteString(rightEdge + sgrReset)
		return b.String()
	}

	e := p.entries[idx]
	isCursor := idx == p.cursor && i == m.active
	isTagged := p.isTagged(e.name)
	fg := t.entryFG(e)
	if isTagged {
		fg = t.TaggedFG
	}
	curStyle := t.Cursor
	if isTagged {
		curStyle = t.CursorTagged
	}

	if !lay.ok {
		display := e.name
		if !e.isDir && e.size > 0 {
			display += " " + humanSize(e.size)
		}
		cell := fit(display, iw)
		if isCursor {
			return t.Border + boxVert + curStyle + cell + rightEdge + sgrReset
		}
		return t.Border + boxVert + t.PanelBG + colorFG(cell, fg) + rightEdge + sgrReset
	}

	cells := make([]string, 0, 5)
	if lay.extW == 0 {
		cells = append(cells, fit(e.name, lay.nameW))
	} else {
		stem, ext := splitNameExt(e.name, e.isDir)
		cells = append(cells, fit(stem, lay.nameW), fit(ext, lay.extW))
	}
	cells = append(cells, formatSizeCell(e, lay.sizeW))
	dateCell := strings.Repeat(" ", lay.dateW)
	if !e.modTime.IsZero() {
		dateCell = e.modTime.Format(dateColFmt)
	}
	cells = append(cells, dateCell)
	if lay.attrW > 0 {
		cells = append(cells, formatMode(e.mode, e.isParent))
	}

	if isCursor {
		return t.Border + boxVert + curStyle + strings.Join(cells, boxSingleV) + rightEdge + sgrReset
	}

	div := t.Divider + boxSingleV + t.PanelBG
	var b strings.Builder
	b.WriteString(t.Border + boxVert + t.PanelBG)
	for c, cell := range cells {
		if c > 0 {
			b.WriteString(div)
		}
		b.WriteString(colorFG(cell, fg))
	}
	b.WriteString(rightEdge + sgrReset)
	return b.String()
}

// panelSepRow draws ╟───┴───┴───╢ separating the file list from
// the per-panel info footer, aligning ┴ junctions to active columns.
func (m *model) panelSepRow(i, pw int) string {
	t := m.theme
	if pw < 2 {
		return t.Border + strings.Repeat(boxSingleH, max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	iw := pw - 2
	line := make([]rune, iw)
	hch := []rune(boxSingleH)[0]
	for x := range line {
		line[x] = hch
	}
	if divs := p.activeDividerOffsets(iw); len(divs) > 0 {
		upT := []rune(boxSingleUpT)[0]
		for _, j := range divs {
			if j >= 0 && j < iw {
				line[j] = upT
			}
		}
	}
	return t.Border + boxDoubleLeftSingle + t.Divider + string(line) + t.Border + boxDoubleRightSingl + sgrReset
}

// panelNetEntryRow renders one visible row of the LAN Network Browser
// (net://local) with IP │ .local │ DNS [│ Svc] columns.
func (m *model) panelNetEntryRow(i, idx, iw int, rightEdge string) string {
	t := m.theme
	p := m.panels[i]
	nl := p.netLayout(iw)

	if idx >= len(p.entries) {
		if !nl.ok {
			return t.Border + boxVert + t.PanelBase + strings.Repeat(" ", iw) + rightEdge + sgrReset
		}
		div := t.Divider + boxSingleV + t.PanelBase
		var b strings.Builder
		b.WriteString(t.Border + boxVert + t.PanelBase)
		b.WriteString(strings.Repeat(" ", nl.ipW))
		b.WriteString(div + strings.Repeat(" ", nl.localW))
		b.WriteString(div + strings.Repeat(" ", nl.dnsW))
		if nl.svcW > 0 {
			b.WriteString(div + strings.Repeat(" ", nl.svcW))
		}
		b.WriteString(rightEdge + sgrReset)
		return b.String()
	}

	e := p.entries[idx]
	isCursor := idx == p.cursor && i == m.active
	fg := t.PlainFG
	if e.isParent || (e.netHost != nil && e.netHost.HasSMB) {
		fg = t.DirFG
	}

	if !nl.ok {
		display := e.name
		if e.netHost != nil {
			if e.netHost.LocalName != "" {
				display += " " + e.netHost.LocalName
			} else if e.netHost.DNSName != "" {
				display += " " + e.netHost.DNSName
			}
		}
		cell := fit(display, iw)
		if isCursor {
			return t.Border + boxVert + t.Cursor + cell + rightEdge + sgrReset
		}
		return t.Border + boxVert + t.PanelBG + colorFG(cell, fg) + rightEdge + sgrReset
	}

	var cells []string
	if e.isParent {
		cells = []string{
			fit("..", nl.ipW),
			fit("<LOCAL>", nl.localW),
			fit("Exit network", nl.dnsW),
		}
		if nl.svcW > 0 {
			cells = append(cells, strings.Repeat(" ", nl.svcW))
		}
	} else {
		h := netHost{IP: e.name}
		if e.netHost != nil {
			h = *e.netHost
		}
		localCell := "-"
		if h.LocalName != "" {
			localCell = h.LocalName
		}
		dnsCell := "-"
		if h.DNSName != "" {
			dnsCell = h.DNSName
		}
		cells = []string{
			fit(h.IP, nl.ipW),
			fit(localCell, nl.localW),
			fit(dnsCell, nl.dnsW),
		}
		if nl.svcW > 0 {
			svc := ""
			if h.HasSMB {
				svc = "SMB"
			} else if len(h.Services) > 0 {
				svc = h.Services[0]
			}
			cells = append(cells, fit(svc, nl.svcW))
		}
	}

	if isCursor {
		return t.Border + boxVert + t.Cursor + strings.Join(cells, boxSingleV) + rightEdge + sgrReset
	}
	div := t.Divider + boxSingleV + t.PanelBG
	var b strings.Builder
	b.WriteString(t.Border + boxVert + t.PanelBG)
	for c, cell := range cells {
		if c > 0 {
			b.WriteString(div)
		}
		b.WriteString(colorFG(cell, fg))
	}
	b.WriteString(rightEdge + sgrReset)
	return b.String()
}

// panelFooterRow renders the DN mini-info row inside each panel:
// focused item's full (unsplit) filename on the left and its size/tag
// + date on the right.
func (m *model) panelFooterRow(i, pw int) string {
	t := m.theme
	if pw < 2 {
		return t.Border + strings.Repeat(" ", max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	iw := pw - 2

	if p.cursor < 0 || p.cursor >= len(p.entries) {
		return t.Border + boxVert + t.FooterBase + fit(" (empty)", iw) + t.Border + boxVert + sgrReset
	}
	e := p.entries[p.cursor]
	if p.netBrowse {
		var info string
		if e.isParent {
			info = " .. -> " + p.localPath
		} else if e.netHost != nil {
			h := e.netHost
			parts := []string{h.IP}
			if h.LocalName != "" {
				parts = append(parts, h.LocalName)
			}
			if h.DNSName != "" {
				parts = append(parts, h.DNSName)
			}
			if len(h.Services) > 0 {
				parts = append(parts, "["+strings.Join(h.Services, ",")+"]")
			}
			info = " " + strings.Join(parts, "  ")
		} else {
			info = " " + e.name
		}
		return t.Border + boxVert + t.FooterBase + fit(info, iw) + t.Border + boxVert + sgrReset
	}
	left := " " + e.name
	var meta string
	switch {
	case e.isParent:
		meta = "<UP--DIR> "
	case e.isShare:
		meta = "<SHARE> "
	case e.isDir:
		meta = "<SUB-DIR> "
	default:
		meta = fmt.Sprintf("%s ", humanSize(e.size))
	}
	if !e.modTime.IsZero() && iw >= 30 {
		meta += e.modTime.Format(dateColFmt) + " "
	}
	if !e.isParent && e.mode != 0 && iw >= 46 {
		meta += formatMode(e.mode, false) + " "
	}
	metaW := runewidth.StringWidth(meta)
	var inner string
	if metaW+4 < iw {
		inner = fit(left, iw-metaW) + meta
	} else {
		inner = fit(left, iw)
	}
	return t.Border + boxVert + t.FooterBase + inner + t.Border + boxVert + sgrReset
}

// panelBottomBorder draws ╚═══ summary ═══╝ with directory file/dir
// counts and total bytes centered in the bottom border.
func (m *model) panelBottomBorder(i, pw int) string {
	t := m.theme
	if pw < 4 {
		return t.Border + strings.Repeat(boxHoriz, max(0, pw)) + sgrReset
	}
	p := m.panels[i]
	maxW := pw - 4
	var summary string
	summaryStyle := t.FooterBase
	if selCount, selFiles, selBytes := p.tagStats(); selCount > 0 {
		summaryStyle = t.Header
		if selFiles > 0 {
			summary = fmt.Sprintf(" %d selected, %s ", selCount, humanSize(selBytes))
		} else {
			summary = fmt.Sprintf(" %d selected ", selCount)
		}
		if runewidth.StringWidth(summary) > maxW {
			summary = fmt.Sprintf(" %d sel ", selCount)
		}
	} else if p.netBrowse {
		smbN := 0
		for _, h := range p.netHosts {
			if h.HasSMB {
				smbN++
			}
		}
		modeTag := p.netScanMode
		if modeTag == "" {
			modeTag = "passive"
		}
		summary = fmt.Sprintf(" %d hosts (%d SMB) [%s] ", len(p.netHosts), smbN, modeTag)
		if runewidth.StringWidth(summary) > maxW {
			summary = fmt.Sprintf(" %d hosts [%s] ", len(p.netHosts), modeTag)
		}
		if runewidth.StringWidth(summary) > maxW {
			summary = fmt.Sprintf(" %d hosts ", len(p.netHosts))
		}
	} else if p.isSMBShares() {
		word := "shares"
		if len(p.smb.shares) == 1 {
			word = "share"
		}
		summary = fmt.Sprintf(" %d %s ", len(p.smb.shares), word)
	} else {
		fileWord := "files"
		if p.totalFiles == 1 {
			fileWord = "file"
		}
		dirWord := "dirs"
		if p.totalDirs == 1 {
			dirWord = "dir"
		}
		summary = fmt.Sprintf(" %d %s, %s ", p.totalFiles, fileWord, humanSize(p.totalBytes))
		if p.totalDirs > 0 {
			summary = fmt.Sprintf(" %d %s, %d %s, %s ", p.totalDirs, dirWord, p.totalFiles, fileWord, humanSize(p.totalBytes))
		}
		if runewidth.StringWidth(summary) > maxW {
			summary = fmt.Sprintf(" %d %s ", p.totalFiles, fileWord)
		}
	}
	if runewidth.StringWidth(summary) > maxW {
		summary = ""
	}
	if summary == "" {
		return t.Border + boxBottomLeft + strings.Repeat(boxHoriz, pw-2) + boxBottomRight + sgrReset
	}
	sw := runewidth.StringWidth(summary)
	rem := (pw - 2) - sw
	lPad := rem / 2
	rPad := rem - lPad
	return t.Border +
		boxBottomLeft + strings.Repeat(boxHoriz, lPad) +
		summaryStyle + summary +
		t.Border + strings.Repeat(boxHoriz, rPad) + boxBottomRight + sgrReset
}

// statusBarRow renders the command/status row between the panels and
// the DN F-key bar: interactive command prompt when focused, or active
// op progress, transient messages, or active path on the left; sort
// mode and cursor position on the right.
func (m *model) statusBarRow(w int) string {
	if m.cmd.focused {
		return m.renderCmdLineRow(w)
	}
	t := m.theme
	p := m.panels[m.active]
	var left string
	switch {
	case m.busy:
		left = " " + m.progressText()
	case m.message != "":
		left = " " + m.message
	default:
		left = " " + p.displayPath() + ">"
	}
	pos := 0
	if len(p.entries) > 0 {
		pos = p.cursor + 1
	}
	right := fmt.Sprintf(" sort:%s  %d/%d  [%s] ", sortModeNames[p.sortMode], pos, len(p.entries), t.Name)
	rw := runewidth.StringWidth(right)
	var line string
	if w > rw+2 {
		if !m.busy && m.message == "" {
			line = " " + fitLeft(p.displayPath()+">", w-rw-1) + right
		} else {
			line = fit(left, w-rw) + right
		}
	} else {
		line = fit(left+" "+right, w)
	}
	return t.StatusBar + line + sgrReset
}

// keySlot is one item on the classic DN bottom 10-key function bar.
type keySlot struct {
	num   string
	label string
}

var mainKeyBarSlots = []keySlot{
	{"1", "Help"},
	{"2", "Sort"},
	{"3", "View"},
	{"4", "Edit"},
	{"5", "Copy"},
	{"6", "RenMov"},
	{"7", "MkDir"},
	{"8", "Delete"},
	{"9", "Menu"},
	{"10", "Quit"},
}

var viewerKeyBarSlots = []keySlot{
	{"1", "Help"},
	{"2", ""},
	{"3", "Close"},
	{"4", ""},
	{"5", ""},
	{"6", "Prev"},
	{"7", "Search"},
	{"8", "Next"},
	{"9", ""},
	{"10", "Quit"},
}

var editorKeyBarSlots = []keySlot{
	{"1", "Help"},
	{"2", "Save"},
	{"3", "Close"},
	{"4", ""},
	{"5", ""},
	{"6", "Prev"},
	{"7", "Search"},
	{"8", "Next"},
	{"9", ""},
	{"10", "Quit"},
}

// keyBarRow renders the classic 10-slot DN bottom function-key bar
// spanning exactly w columns: bright numbers on black + black labels
// on cyan/teal.
func (m *model) keyBarRow(w int, slots []keySlot) string {
	t := m.theme
	if w <= 0 || len(slots) == 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	n := len(slots)
	for i, s := range slots {
		// Distribute remaining width evenly across remaining slots so
		// the bar fills exactly w columns with zero rounding drift.
		slotW := (w - used) / (n - i)
		if slotW <= 0 {
			break
		}
		numW := len(s.num)
		if numW >= slotW {
			b.WriteString(t.KeyNum)
			b.WriteString(fit(s.num, slotW))
			used += slotW
			continue
		}
		b.WriteString(t.KeyNum)
		b.WriteString(s.num)
		b.WriteString(t.KeyLabel)
		b.WriteString(fit(s.label, slotW-numW))
		used += slotW
	}
	if used < w {
		b.WriteString(t.KeyLabel)
		b.WriteString(strings.Repeat(" ", w-used))
	}
	b.WriteString(sgrReset)
	return b.String()
}
