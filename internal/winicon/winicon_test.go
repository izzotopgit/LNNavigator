package winicon

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

func TestEncodeNetWMIcon(t *testing.T) {
	data, err := defaultIconData()
	if err != nil {
		t.Fatalf("defaultIconData() error: %v", err)
	}
	// Expect 32x32 + 48x48 icons packed back-to-back.
	wantLen := (2 + 32*32) + (2 + 48*48)
	if len(data) != wantLen {
		t.Fatalf("len(data) = %d, want %d", len(data), wantLen)
	}
	if data[0] != 32 || data[1] != 32 {
		t.Fatalf("first icon dimensions = %dx%d, want 32x32", data[0], data[1])
	}
	off2 := 2 + 32*32
	if data[off2] != 48 || data[off2+1] != 48 {
		t.Fatalf("second icon dimensions = %dx%d, want 48x48", data[off2], data[off2+1])
	}
	// Center pixel of the 32x32 icon should be opaque (alpha == 0xff).
	center := data[2+16*32+16]
	if center>>24 != 0xff {
		t.Fatalf("center pixel alpha = 0x%02x, want 0xff (argb=0x%08x)", center>>24, center)
	}
}

func TestParseLocalDisplay(t *testing.T) {
	good := []struct {
		in     string
		num    string
		screen int
	}{
		{":0", "0", 0},
		{":0.0", "0", 0},
		{":1.2", "1", 2},
		{"unix:0", "0", 0},
		{"unix:2.1", "2", 1},
	}
	for _, tc := range good {
		got, ok := parseLocalDisplay(tc.in)
		if !ok || got.num != tc.num || got.screen != tc.screen {
			t.Errorf("parseLocalDisplay(%q) = (%+v, %v), want ({%s %d}, true)", tc.in, got, ok, tc.num, tc.screen)
		}
	}

	bad := []string{"", "host:0", "127.0.0.1:0", ":abc", ":0.-1", "0"}
	for _, in := range bad {
		if got, ok := parseLocalDisplay(in); ok {
			t.Errorf("parseLocalDisplay(%q) = (%+v, true), want false", in, got)
		}
	}
}

func TestParseXAuthority(t *testing.T) {
	appendEntry := func(buf []byte, family uint16, addr, num, name string, data []byte) []byte {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], family)
		buf = append(buf, tmp[:]...)
		for _, f := range [][]byte{[]byte(addr), []byte(num), []byte(name), data} {
			binary.BigEndian.PutUint16(tmp[:], uint16(len(f)))
			buf = append(buf, tmp[:]...)
			buf = append(buf, f...)
		}
		return buf
	}

	var raw []byte
	raw = appendEntry(raw, 65535, "", "0", "MIT-MAGIC-COOKIE-1", []byte("wild-cookie"))
	raw = appendEntry(raw, 256, "otherhost", "0", "MIT-MAGIC-COOKIE-1", []byte("wrong-host"))
	raw = appendEntry(raw, 256, "workstation", "1", "MIT-MAGIC-COOKIE-1", []byte("wrong-disp"))
	raw = appendEntry(raw, 256, "workstation", "0", "MIT-MAGIC-COOKIE-1", []byte("exact-cookie"))

	name, data := parseXAuthority(raw, "workstation", "0")
	if name != "MIT-MAGIC-COOKIE-1" || string(data) != "exact-cookie" {
		t.Fatalf("got (%q, %q), want (MIT-MAGIC-COOKIE-1, exact-cookie)", name, string(data))
	}
	name, data = parseXAuthority(raw, "otherbox", "0")
	if name != "MIT-MAGIC-COOKIE-1" || string(data) != "wild-cookie" {
		t.Fatalf("fallback wildcard got (%q, %q), want wild-cookie", name, string(data))
	}
}

func TestParseProcStatPPID(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"4200 (lnn) S 4100 4200 4100 0 -1", 4100, true},
		{"4200 (my (weird) term) S 999 4200 999 0 -1", 999, true},
		{"malformed", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseProcStatPPID(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseProcStatPPID(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// fakeX11Server implements just enough of the X11 Core Protocol over a
// net.Conn to verify handshake, InternAtom, Get/Change/DeleteProperty,
// GetInputFocus, and _NET_CLIENT_LIST / _NET_WM_PID window discovery.
type fakeX11Server struct {
	root    uint32
	atoms   map[string]uint32
	props   map[[2]uint32]rawProperty
	deleted [][2]uint32
}

func newFakeX11Server() *fakeX11Server {
	return &fakeX11Server{
		root: 0x00000100,
		atoms: map[string]uint32{
			"_NET_WM_ICON":     300,
			"_NET_CLIENT_LIST": 301,
			"_NET_WM_PID":      302,
		},
		props: make(map[[2]uint32]rawProperty),
	}
}

func (s *fakeX11Server) setProp32(win, atom, typ uint32, vals ...uint32) {
	b := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(b[i*4:i*4+4], v)
	}
	s.props[[2]uint32{win, atom}] = rawProperty{exists: true, typ: typ, format: 32, data: b}
}

func (s *fakeX11Server) serve(conn net.Conn) {
	defer conn.Close()

	// 1. Handshake
	var hs [12]byte
	if _, err := io.ReadFull(conn, hs[:]); err != nil {
		return
	}
	nAuth := int(binary.LittleEndian.Uint16(hs[6:8]))
	dAuth := int(binary.LittleEndian.Uint16(hs[8:10]))
	authBuf := make([]byte, pad4(nAuth)+pad4(dAuth))
	if _, err := io.ReadFull(conn, authBuf); err != nil {
		return
	}

	// Setup success reply: 32-byte fixed body + 40-byte single screen.
	body := make([]byte, 32+40)
	body[20] = 1 // 1 screen
	body[21] = 0 // 0 formats
	binary.LittleEndian.PutUint32(body[32:36], s.root)
	var replyHdr [8]byte
	replyHdr[0] = 1
	binary.LittleEndian.PutUint16(replyHdr[6:8], uint16(len(body)/4))
	_, _ = conn.Write(replyHdr[:])
	_, _ = conn.Write(body)

	// 2. Request loop
	var seq uint16
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		seq++
		op := hdr[0]
		reqWords := int(binary.LittleEndian.Uint16(hdr[2:4]))
		payload := make([]byte, (reqWords-1)*4)
		if len(payload) > 0 {
			if _, err := io.ReadFull(conn, payload); err != nil {
				return
			}
		}

		switch op {
		case 16: // InternAtom
			nameLen := int(binary.LittleEndian.Uint16(payload[0:2]))
			name := string(payload[4 : 4+nameLen])
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			binary.LittleEndian.PutUint32(rep[8:12], s.atoms[name])
			_, _ = conn.Write(rep[:])

		case 18: // ChangeProperty
			mode := hdr[1]
			win := binary.LittleEndian.Uint32(payload[0:4])
			prop := binary.LittleEndian.Uint32(payload[4:8])
			typ := binary.LittleEndian.Uint32(payload[8:12])
			format := payload[12]
			nItems := int(binary.LittleEndian.Uint32(payload[16:20]))
			data := append([]byte(nil), payload[20:20+nItems*(int(format)/8)]...)
			key := [2]uint32{win, prop}
			if mode == propModeAppend {
				cur := s.props[key]
				cur.data = append(cur.data, data...)
				s.props[key] = cur
			} else {
				s.props[key] = rawProperty{exists: true, typ: typ, format: format, data: data}
			}

		case 19: // DeleteProperty
			win := binary.LittleEndian.Uint32(payload[0:4])
			prop := binary.LittleEndian.Uint32(payload[4:8])
			key := [2]uint32{win, prop}
			delete(s.props, key)
			s.deleted = append(s.deleted, key)

		case 20: // GetProperty
			win := binary.LittleEndian.Uint32(payload[0:4])
			prop := binary.LittleEndian.Uint32(payload[4:8])
			longOff := int(binary.LittleEndian.Uint32(payload[12:16]))
			longLen := int(binary.LittleEndian.Uint32(payload[16:20]))
			p, ok := s.props[[2]uint32{win, prop}]
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			if !ok || !p.exists {
				_, _ = conn.Write(rep[:])
				continue
			}
			start := longOff * 4
			if start > len(p.data) {
				start = len(p.data)
			}
			end := start + longLen*4
			if end > len(p.data) {
				end = len(p.data)
			}
			chunk := p.data[start:end]
			padded := make([]byte, pad4(len(chunk)))
			copy(padded, chunk)
			rep[1] = p.format
			binary.LittleEndian.PutUint32(rep[4:8], uint32(len(padded)/4))
			binary.LittleEndian.PutUint32(rep[8:12], p.typ)
			binary.LittleEndian.PutUint32(rep[12:16], uint32(len(p.data)-end))
			binary.LittleEndian.PutUint32(rep[16:20], uint32(len(chunk)/(int(p.format)/8)))
			_, _ = conn.Write(rep[:])
			if len(padded) > 0 {
				_, _ = conn.Write(padded)
			}

		case 43: // GetInputFocus (sync barrier)
			var rep [32]byte
			rep[0] = 1
			binary.LittleEndian.PutUint16(rep[2:4], seq)
			_, _ = conn.Write(rep[:])
		}
	}
}

func TestX11SetRestoreAndWindowDiscovery(t *testing.T) {
	srv := newFakeX11Server()
	const termWin uint32 = 0x00400001
	const otherWin uint32 = 0x00400002
	const iconAtom uint32 = 300

	// Populate _NET_CLIENT_LIST and _NET_WM_PID for PID fallback discovery.
	srv.setProp32(srv.root, 301, atomWindow, otherWin, termWin)
	srv.setProp32(otherWin, 302, atomCardinal, 9999)
	srv.setProp32(termWin, 302, atomCardinal, 1234)
	// Existing terminal icon to verify backup + restore.
	origIcon := []uint32{1, 1, 0xff112233}
	srv.setProp32(termWin, iconAtom, atomCardinal, origIcon...)

	c1, s1 := net.Pipe()
	go srv.serve(s1)
	xc, err := newX11Conn(c1, 0, "MIT-MAGIC-COOKIE-1", []byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("newX11Conn error: %v", err)
	}

	// Verify fallback discovery picks the nearest ancestor PID match.
	found := xc.findWindowByAncestorPID([]int{5555, 1234, 9999})
	if found != termWin {
		t.Fatalf("findWindowByAncestorPID = 0x%x, want 0x%x", found, termWin)
	}

	prev, err := xc.getFullProperty(termWin, iconAtom, atomAnyPropertyType)
	if err != nil || !prev.exists {
		t.Fatalf("getFullProperty failed: prev=%+v err=%v", prev, err)
	}
	newIcon := []uint32{2, 2, 0xff00afaf, 0xff00afaf, 0xff00afaf, 0xff00afaf}
	if err := xc.setProperty32(termWin, iconAtom, atomCardinal, newIcon); err != nil {
		t.Fatalf("setProperty32 error: %v", err)
	}
	if err := xc.sync(); err != nil {
		t.Fatalf("sync error: %v", err)
	}

	gotProp := srv.props[[2]uint32{termWin, iconAtom}]
	if len(gotProp.data) != len(newIcon)*4 {
		t.Fatalf("stored icon bytes = %d, want %d", len(gotProp.data), len(newIcon)*4)
	}

	// Restore original icon and verify exact bytes match.
	if err := xc.setRawProperty(termWin, iconAtom, prev.typ, prev.format, prev.data); err != nil {
		t.Fatalf("restore setRawProperty error: %v", err)
	}
	if err := xc.sync(); err != nil {
		t.Fatalf("restore sync error: %v", err)
	}
	restored := srv.props[[2]uint32{termWin, iconAtom}]
	if len(restored.data) != len(origIcon)*4 || binary.LittleEndian.Uint32(restored.data[8:12]) != 0xff112233 {
		t.Fatalf("restored icon mismatch: %x", restored.data)
	}

	// Verify DeleteProperty when a window previously had no icon.
	if err := xc.deleteProperty(otherWin, iconAtom); err != nil {
		t.Fatalf("deleteProperty error: %v", err)
	}
	if err := xc.sync(); err != nil {
		t.Fatalf("delete sync error: %v", err)
	}
	_ = xc.Close()
	if len(srv.deleted) != 1 || srv.deleted[0] != [2]uint32{otherWin, iconAtom} {
		t.Fatalf("deleted = %v, want [[0x%x 300]]", srv.deleted, otherWin)
	}
}
