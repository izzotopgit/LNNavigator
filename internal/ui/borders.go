package ui

import (
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
)

// Classic DOS Navigator pseudographic (CP437 / Unicode box-drawing) glyphs.
const (
	boxTopLeft     = "╔"
	boxTopRight    = "╗"
	boxBottomLeft  = "╚"
	boxBottomRight = "╝"
	boxHoriz       = "═"
	boxVert        = "║"

	boxSingleH = "─"
	boxSingleV = "│"

	boxDoubleDownSingle = "╤"
	boxDoubleUpSingle   = "╧"
	boxDoubleLeftSingle = "╟"
	boxDoubleRightSingl = "╢"
	boxSingleUpT        = "┴"

	scrollTrackGlyph = "░"
	scrollThumbGlyph = "█"
)

// stripSGR removes ANSI SGR escape sequences (\x1b[...m) so visible
// widths and plain-text overlays can be computed accurately.
func stripSGR(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			if j < len(s) {
				i = j + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// visWidth returns the terminal cell width of s, ignoring ANSI SGR
// escape sequences and handling multi-column Unicode runes properly.
func visWidth(s string) int {
	return runewidth.StringWidth(stripSGR(s))
}

// fit pads or right-truncates a plain string s to exactly width
// terminal columns.
func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	sw := runewidth.StringWidth(s)
	if sw == width {
		return s
	}
	if sw < width {
		return s + strings.Repeat(" ", width-sw)
	}
	if width == 1 {
		return "…"
	}
	var b strings.Builder
	cur := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if cur+rw > width-1 {
			break
		}
		b.WriteRune(r)
		cur += rw
	}
	b.WriteRune('…')
	cur++
	if cur < width {
		b.WriteString(strings.Repeat(" ", width-cur))
	}
	return b.String()
}

// fitRight left-pads a plain string s to width terminal columns (or
// right-truncates if wider), using terminal display width rather than
// byte length so Unicode glyphs like ▲/▼ align accurately.
func fitRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	sw := runewidth.StringWidth(s)
	if sw == width {
		return s
	}
	if sw < width {
		return strings.Repeat(" ", width-sw) + s
	}
	return fit(s, width)
}

// fitLeft left-truncates a plain string s to width terminal columns,
// preserving the tail (so the leaf directory/filename stays visible),
// and right-pads with spaces when shorter.
func fitLeft(s string, width int) string {
	if width <= 0 {
		return ""
	}
	sw := runewidth.StringWidth(s)
	if sw <= width {
		return s + strings.Repeat(" ", width-sw)
	}
	if width == 1 {
		return "…"
	}
	runes := []rune(s)
	cur := 0
	start := len(runes)
	for start > 0 {
		rw := runewidth.RuneWidth(runes[start-1])
		if cur+rw > width-1 {
			break
		}
		cur += rw
		start--
	}
	out := "…" + string(runes[start:])
	if pad := width - (cur + 1); pad > 0 {
		out += strings.Repeat(" ", pad)
	}
	return out
}

// padVis right-pads an ANSI-styled string s with spaces to n visible columns.
func padVis(s string, n int) string {
	if vw := visWidth(s); vw < n {
		return s + strings.Repeat(" ", n-vw)
	}
	return s
}

// truncateVis truncates an ANSI-styled string s to n visible columns,
// appending an ellipsis when cut while preserving SGR sequences.
func truncateVis(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if visWidth(s) <= n {
		return s
	}
	if n == 1 {
		return "…" + sgrReset
	}
	var b strings.Builder
	vis := 0
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			if j < len(s) {
				b.WriteString(s[i : j+1])
				i = j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := runewidth.RuneWidth(r)
		if vis+rw > n-1 {
			break
		}
		b.WriteRune(r)
		vis += rw
		i += size
	}
	b.WriteRune('…')
	vis++
	if vis < n {
		b.WriteString(strings.Repeat(" ", n-vis))
	}
	b.WriteString(sgrReset)
	return b.String()
}

// centerVis centers an ANSI-styled string s within n visible columns.
func centerVis(s string, n int) string {
	pad := n - visWidth(s)
	if pad <= 0 {
		return s
	}
	l := pad / 2
	return strings.Repeat(" ", l) + s + strings.Repeat(" ", pad-l)
}

// sliceVisPrefix returns the first cols visible columns of an
// ANSI-styled string s (padded with spaces if shorter) followed by
// sgrReset. Used to preserve the left portion of panel rows behind a
// floating DN popup.
func sliceVisPrefix(s string, cols int) string {
	if cols <= 0 {
		return ""
	}
	var b strings.Builder
	vis := 0
	for i := 0; i < len(s) && vis < cols; {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			if j < len(s) {
				b.WriteString(s[i : j+1])
				i = j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := runewidth.RuneWidth(r)
		if vis+rw > cols {
			// Wide rune straddling the cut boundary: pad with space.
			b.WriteByte(' ')
			vis++
			break
		}
		b.WriteRune(r)
		vis += rw
		i += size
	}
	if vis < cols {
		b.WriteString(strings.Repeat(" ", cols-vis))
	}
	b.WriteString(sgrReset)
	return b.String()
}

// sliceVisSuffix returns the remainder of an ANSI-styled string s
// starting at visible column fromCol, replaying any SGR state active
// at the cut point so colors stay intact to the right of a popup.
func sliceVisSuffix(s string, fromCol int) string {
	if fromCol <= 0 {
		return s
	}
	var activeSGR strings.Builder
	vis := 0
	i := 0
	for i < len(s) && vis < fromCol {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && s[j] != 'm' {
				j++
			}
			if j < len(s) {
				seq := s[i : j+1]
				if seq == sgrReset {
					activeSGR.Reset()
				} else {
					activeSGR.WriteString(seq)
				}
				i = j + 1
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := runewidth.RuneWidth(r)
		if vis+rw > fromCol {
			// Wide rune straddling the cut boundary: consume it and
			// emit a leading space so columns stay aligned.
			i += size
			return activeSGR.String() + " " + s[i:]
		}
		vis += rw
		i += size
	}
	return activeSGR.String() + s[i:]
}

// plainSliceVis extracts exactly cols visible columns of plain text
// (all SGR stripped) starting at visible column fromCol. Used to
// render Turbo Vision / DN drop shadows that darken the real text
// underneath a floating dialog.
func plainSliceVis(s string, fromCol, cols int) string {
	if cols <= 0 {
		return ""
	}
	plain := stripSGR(s)
	var b strings.Builder
	vis := 0
	outW := 0
	for _, r := range plain {
		rw := runewidth.RuneWidth(r)
		if vis+rw <= fromCol {
			vis += rw
			continue
		}
		if vis < fromCol {
			// Wide rune straddles start boundary.
			b.WriteByte(' ')
			outW++
			vis += rw
			if outW >= cols {
				break
			}
			continue
		}
		if outW+rw > cols {
			b.WriteByte(' ')
			outW++
			break
		}
		b.WriteRune(r)
		outW += rw
		vis += rw
		if outW >= cols {
			break
		}
	}
	if outW < cols {
		b.WriteString(strings.Repeat(" ", cols-outW))
	}
	return b.String()
}
