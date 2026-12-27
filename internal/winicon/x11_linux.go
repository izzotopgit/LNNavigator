//go:build linux

package winicon

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	x11Timeout = 250 * time.Millisecond

	atomAnyPropertyType = uint32(0)
	atomCardinal        = uint32(6)
	atomWindow          = uint32(33)

	propModeReplace = byte(0)
	propModeAppend  = byte(2)

	maxSavedIconBytes = 4 << 20 // 4 MiB safety cap when backing up existing icon
	propChunkWords    = 16384   // 64 KiB per ChangeProperty chunk, well below X11 limits
)

// Apply sets the enclosing X11 terminal window's _NET_WM_ICON to lnn's
// embedded icon and returns a restore function that reverts it on exit.
// Outside a local X11 session (SSH, TTY, tmux, pure Wayland, or errors),
// Apply silently returns a no-op function.
func Apply() func() {
	noop := func() {}
	if !shouldSetX11Icon() {
		return noop
	}
	disp, ok := parseLocalDisplay(os.Getenv("DISPLAY"))
	if !ok {
		return noop
	}
	iconData, err := defaultIconData()
	if err != nil || len(iconData) == 0 {
		return noop
	}

	authName, authData := loadXAuth(disp.num)
	c, err := dialX11(disp, authName, authData)
	if err != nil {
		return noop
	}
	defer c.Close()

	win := c.resolveTargetWindow(os.Getenv("WINDOWID"), os.Getpid())
	if win == 0 {
		return noop
	}
	iconAtom, err := c.internAtom("_NET_WM_ICON", false)
	if err != nil || iconAtom == 0 {
		return noop
	}

	prev, prevErr := c.getFullProperty(win, iconAtom, atomAnyPropertyType)
	if err := c.setProperty32(win, iconAtom, atomCardinal, iconData); err != nil {
		return noop
	}
	_ = c.sync()

	// Reconnect briefly on exit instead of holding an idle X11 socket
	// open for the whole session.
	var once sync.Once
	return func() {
		once.Do(func() {
			if prevErr != nil {
				return
			}
			rc, err := dialX11(disp, authName, authData)
			if err != nil {
				return
			}
			defer rc.Close()

			if !prev.exists {
				_ = rc.deleteProperty(win, iconAtom)
			} else {
				_ = rc.setRawProperty(win, iconAtom, prev.typ, prev.format, prev.data)
			}
			_ = rc.sync()
		})
	}
}

func shouldSetX11Icon() bool {
	if os.Getenv("DISPLAY") == "" {
		return false
	}
	// Never mutate remote or multiplexed terminal windows.
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("TMUX") != "" {
		return false
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("WINDOWID") == "" {
		return false
	}
	return true
}

type localDisplay struct {
	num    string
	screen int
}

// parseLocalDisplay parses local X11 DISPLAY values (":0", ":0.0", "unix:0").
// Remote TCP displays ("host:0") are intentionally rejected.
func parseLocalDisplay(raw string) (localDisplay, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return localDisplay{}, false
	}
	raw = strings.TrimPrefix(raw, "unix")
	if !strings.HasPrefix(raw, ":") {
		return localDisplay{}, false
	}
	rest := raw[1:]
	numStr := rest
	screen := 0
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		numStr = rest[:dot]
		s, err := strconv.Atoi(rest[dot+1:])
		if err != nil || s < 0 {
			return localDisplay{}, false
		}
		screen = s
	}
	if numStr == "" {
		return localDisplay{}, false
	}
	if _, err := strconv.Atoi(numStr); err != nil {
		return localDisplay{}, false
	}
	return localDisplay{num: numStr, screen: screen}, true
}

func loadXAuth(displayNum string) (string, []byte) {
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", nil
		}
		path = filepath.Join(home, ".Xauthority")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	host, _ := os.Hostname()
	return parseXAuthority(raw, host, displayNum)
}

// parseXAuthority extracts the best matching MIT-MAGIC-COOKIE-1 entry
// from an Xauthority byte stream. Lengths in .Xauthority are big-endian.
func parseXAuthority(raw []byte, hostname, displayNum string) (string, []byte) {
	const (
		familyLocal = 256
		familyWild  = 65535
		cookieProto = "MIT-MAGIC-COOKIE-1"
	)

	readField := func(off int) ([]byte, int, bool) {
		if off+2 > len(raw) {
			return nil, off, false
		}
		n := int(binary.BigEndian.Uint16(raw[off : off+2]))
		off += 2
		if off+n > len(raw) {
			return nil, off, false
		}
		return raw[off : off+n], off + n, true
	}

	bestScore := 0
	var bestData []byte
	for off := 0; off+2 <= len(raw); {
		family := binary.BigEndian.Uint16(raw[off : off+2])
		off += 2
		addr, next, ok := readField(off)
		if !ok {
			break
		}
		num, next, ok := readField(next)
		if !ok {
			break
		}
		name, next, ok := readField(next)
		if !ok {
			break
		}
		data, next, ok := readField(next)
		if !ok {
			break
		}
		off = next

		if string(name) != cookieProto {
			continue
		}
		numStr := string(num)
		if numStr != "" && numStr != displayNum {
			continue
		}

		score := 0
		switch family {
		case familyLocal:
			if len(addr) == 0 || string(addr) == hostname {
				score = 2
			}
		case familyWild:
			score = 1
		}
		if score > 0 && numStr == displayNum {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			bestData = append([]byte(nil), data...)
		}
	}
	if bestScore == 0 {
		return "", nil
	}
	return cookieProto, bestData
}

type x11Conn struct {
	conn net.Conn
	root uint32
}

func dialX11(disp localDisplay, authName string, authData []byte) (*x11Conn, error) {
	sockPath := "/tmp/.X11-unix/X" + disp.num
	d := net.Dialer{Timeout: x11Timeout}
	conn, err := d.Dial("unix", sockPath)
	if err != nil {
		// Linux X servers may also bind the abstract Unix socket namespace.
		conn, err = d.Dial("unix", "@"+sockPath)
		if err != nil {
			return nil, err
		}
	}
	_ = conn.SetDeadline(time.Now().Add(x11Timeout))
	xc, err := newX11Conn(conn, disp.screen, authName, authData)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return xc, nil
}

func newX11Conn(conn net.Conn, screen int, authName string, authData []byte) (*x11Conn, error) {
	req := make([]byte, 12+pad4(len(authName))+pad4(len(authData)))
	req[0] = 'l' // LSB-first byte order
	binary.LittleEndian.PutUint16(req[2:4], 11)
	binary.LittleEndian.PutUint16(req[4:6], 0)
	binary.LittleEndian.PutUint16(req[6:8], uint16(len(authName)))
	binary.LittleEndian.PutUint16(req[8:10], uint16(len(authData)))
	copy(req[12:], authName)
	copy(req[12+pad4(len(authName)):], authData)

	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	var hdr [8]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 1 {
		return nil, fmt.Errorf("x11 setup rejected (status %d)", hdr[0])
	}
	extraBytes := int(binary.LittleEndian.Uint16(hdr[6:8])) * 4
	body := make([]byte, extraBytes)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	root, err := parseSetupRoot(body, screen)
	if err != nil {
		return nil, err
	}
	return &x11Conn{conn: conn, root: root}, nil
}

func (c *x11Conn) Close() error { return c.conn.Close() }

func parseSetupRoot(body []byte, screen int) (uint32, error) {
	if len(body) < 32 {
		return 0, errors.New("x11 setup body too short")
	}
	vendorLen := int(binary.LittleEndian.Uint16(body[16:18]))
	numScreens := int(body[20])
	numFormats := int(body[21])
	if screen < 0 || screen >= numScreens {
		screen = 0
	}
	if numScreens == 0 {
		return 0, errors.New("x11 setup has no screens")
	}

	off := 32 + pad4(vendorLen) + numFormats*8
	for i := 0; i < numScreens; i++ {
		if off+40 > len(body) {
			return 0, errors.New("x11 setup truncated in screen header")
		}
		root := binary.LittleEndian.Uint32(body[off : off+4])
		if i == screen {
			return root, nil
		}
		allowedDepths := int(body[off+39])
		off += 40
		for d := 0; d < allowedDepths; d++ {
			if off+8 > len(body) {
				return 0, errors.New("x11 setup truncated in depth header")
			}
			numVisuals := int(binary.LittleEndian.Uint16(body[off+2 : off+4]))
			off += 8 + numVisuals*24
		}
	}
	return 0, errors.New("x11 root window not found")
}

func (c *x11Conn) readReply() ([32]byte, []byte, error) {
	for {
		var hdr [32]byte
		if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
			return hdr, nil, err
		}
		switch hdr[0] {
		case 0: // X11 Error packet
			return hdr, nil, fmt.Errorf("x11 error code %d (opcode %d)", hdr[1], hdr[10])
		case 1: // X11 Reply packet
			extraWords := binary.LittleEndian.Uint32(hdr[4:8])
			if extraWords > (maxSavedIconBytes / 4) {
				return hdr, nil, errors.New("x11 reply exceeds size limit")
			}
			var extra []byte
			if extraWords > 0 {
				extra = make([]byte, extraWords*4)
				if _, err := io.ReadFull(c.conn, extra); err != nil {
					return hdr, nil, err
				}
			}
			return hdr, extra, nil
		default:
			// Unsolicited 32-byte X11 event packet; discard and keep reading.
			continue
		}
	}
}

func (c *x11Conn) internAtom(name string, onlyIfExists bool) (uint32, error) {
	reqLen := 8 + pad4(len(name))
	req := make([]byte, reqLen)
	req[0] = 16 // InternAtom
	if onlyIfExists {
		req[1] = 1
	}
	binary.LittleEndian.PutUint16(req[2:4], uint16(reqLen/4))
	binary.LittleEndian.PutUint16(req[4:6], uint16(len(name)))
	copy(req[8:], name)

	if _, err := c.conn.Write(req); err != nil {
		return 0, err
	}
	hdr, _, err := c.readReply()
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(hdr[8:12]), nil
}

type rawProperty struct {
	exists bool
	typ    uint32
	format byte
	data   []byte
}

func (c *x11Conn) getPropertyChunk(win, prop, typ, longOffset, longLen uint32) (rawProperty, uint32, error) {
	var req [24]byte
	req[0] = 20 // GetProperty
	binary.LittleEndian.PutUint16(req[2:4], 6)
	binary.LittleEndian.PutUint32(req[4:8], win)
	binary.LittleEndian.PutUint32(req[8:12], prop)
	binary.LittleEndian.PutUint32(req[12:16], typ)
	binary.LittleEndian.PutUint32(req[16:20], longOffset)
	binary.LittleEndian.PutUint32(req[20:24], longLen)

	if _, err := c.conn.Write(req[:]); err != nil {
		return rawProperty{}, 0, err
	}
	hdr, extra, err := c.readReply()
	if err != nil {
		return rawProperty{}, 0, err
	}
	format := hdr[1]
	actualType := binary.LittleEndian.Uint32(hdr[8:12])
	bytesAfter := binary.LittleEndian.Uint32(hdr[12:16])
	valLen := binary.LittleEndian.Uint32(hdr[16:20])
	if format == 0 || actualType == 0 {
		return rawProperty{exists: false}, 0, nil
	}
	itemBytes := int(format) / 8
	byteCount := int(valLen) * itemBytes
	if byteCount > len(extra) {
		byteCount = len(extra)
	}
	return rawProperty{
		exists: true,
		typ:    actualType,
		format: format,
		data:   extra[:byteCount],
	}, bytesAfter, nil
}

func (c *x11Conn) getFullProperty(win, prop, typ uint32) (rawProperty, error) {
	var out rawProperty
	var longOff uint32
	for {
		chunk, after, err := c.getPropertyChunk(win, prop, typ, longOff, propChunkWords)
		if err != nil {
			return rawProperty{}, err
		}
		if !chunk.exists {
			return rawProperty{exists: false}, nil
		}
		if !out.exists {
			out.exists = true
			out.typ = chunk.typ
			out.format = chunk.format
		}
		if len(out.data)+len(chunk.data) > maxSavedIconBytes {
			return rawProperty{}, errors.New("property exceeds size limit")
		}
		out.data = append(out.data, chunk.data...)
		if after == 0 || len(chunk.data) == 0 {
			return out, nil
		}
		longOff += uint32(len(chunk.data) / 4)
	}
}

func (c *x11Conn) setProperty32(win, prop, typ uint32, vals []uint32) error {
	raw := make([]byte, len(vals)*4)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(raw[i*4:i*4+4], v)
	}
	return c.setRawProperty(win, prop, typ, 32, raw)
}

func (c *x11Conn) setRawProperty(win, prop, typ uint32, format byte, data []byte) error {
	if format != 8 && format != 16 && format != 32 {
		return fmt.Errorf("invalid x11 property format %d", format)
	}
	itemBytes := int(format) / 8
	maxChunkBytes := propChunkWords * 4
	maxChunkBytes -= maxChunkBytes % itemBytes

	mode := propModeReplace
	for off := 0; off < len(data) || (len(data) == 0 && mode == propModeReplace); {
		end := off + maxChunkBytes
		if end > len(data) {
			end = len(data)
		}
		chunk := data[off:end]
		reqLen := 24 + pad4(len(chunk))
		req := make([]byte, reqLen)
		req[0] = 18 // ChangeProperty
		req[1] = mode
		binary.LittleEndian.PutUint16(req[2:4], uint16(reqLen/4))
		binary.LittleEndian.PutUint32(req[4:8], win)
		binary.LittleEndian.PutUint32(req[8:12], prop)
		binary.LittleEndian.PutUint32(req[12:16], typ)
		req[16] = format
		binary.LittleEndian.PutUint32(req[20:24], uint32(len(chunk)/itemBytes))
		copy(req[24:], chunk)

		if _, err := c.conn.Write(req); err != nil {
			return err
		}
		if len(data) == 0 {
			break
		}
		off = end
		mode = propModeAppend
	}
	return nil
}

func (c *x11Conn) deleteProperty(win, prop uint32) error {
	var req [12]byte
	req[0] = 19 // DeleteProperty
	binary.LittleEndian.PutUint16(req[2:4], 3)
	binary.LittleEndian.PutUint32(req[4:8], win)
	binary.LittleEndian.PutUint32(req[8:12], prop)
	_, err := c.conn.Write(req[:])
	return err
}

// sync performs a GetInputFocus round-trip so queued ChangeProperty /
// DeleteProperty requests are guaranteed processed before socket close.
func (c *x11Conn) sync() error {
	req := [4]byte{43, 0, 1, 0} // GetInputFocus
	if _, err := c.conn.Write(req[:]); err != nil {
		return err
	}
	_, _, err := c.readReply()
	return err
}

func (c *x11Conn) resolveTargetWindow(windowIDEnv string, pid int) uint32 {
	if s := strings.TrimSpace(windowIDEnv); s != "" {
		if id, err := strconv.ParseUint(s, 0, 32); err == nil && id != 0 {
			return uint32(id)
		}
	}
	return c.findWindowByAncestorPID(ancestorPIDs(pid))
}

func (c *x11Conn) findWindowByAncestorPID(pids []int) uint32 {
	if len(pids) == 0 || c.root == 0 {
		return 0
	}
	clientListAtom, err := c.internAtom("_NET_CLIENT_LIST", true)
	if err != nil || clientListAtom == 0 {
		return 0
	}
	pidAtom, err := c.internAtom("_NET_WM_PID", true)
	if err != nil || pidAtom == 0 {
		return 0
	}
	listProp, err := c.getFullProperty(c.root, clientListAtom, atomWindow)
	if err != nil || !listProp.exists || listProp.format != 32 {
		return 0
	}

	pidRank := make(map[uint32]int, len(pids))
	for i, p := range pids {
		if p > 0 {
			pidRank[uint32(p)] = i
		}
	}

	var bestWin uint32
	bestRank := len(pids) + 1
	for off := 0; off+4 <= len(listProp.data); off += 4 {
		w := binary.LittleEndian.Uint32(listProp.data[off : off+4])
		prop, err := c.getFullProperty(w, pidAtom, atomCardinal)
		if err != nil || !prop.exists || prop.format != 32 || len(prop.data) < 4 {
			continue
		}
		wpid := binary.LittleEndian.Uint32(prop.data[:4])
		if rank, ok := pidRank[wpid]; ok && rank < bestRank {
			bestRank = rank
			bestWin = w
		}
	}
	return bestWin
}

func ancestorPIDs(pid int) []int {
	var out []int
	seen := make(map[int]bool)
	for cur := pid; cur > 1 && !seen[cur] && len(out) < 32; {
		seen[cur] = true
		out = append(out, cur)
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cur))
		if err != nil {
			break
		}
		ppid, ok := parseProcStatPPID(string(raw))
		if !ok || ppid <= 1 {
			break
		}
		cur = ppid
	}
	return out
}

// parseProcStatPPID extracts the PPid (field 4) from /proc/<pid>/stat,
// splitting after the last ')' because comm names may contain spaces or ')'.
func parseProcStatPPID(stat string) (int, bool) {
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 || idx+2 >= len(stat) {
		return 0, false
	}
	fields := strings.Fields(stat[idx+1:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func pad4(n int) int {
	return (n + 3) &^ 3
}
