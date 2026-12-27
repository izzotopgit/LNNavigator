package ui

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	ftpDialTimeout     = 15 * time.Second
	ftpCmdTimeout      = 30 * time.Second
	ftpAbortReplyWait  = 3 * time.Second
	ftpDirCacheTTL     = 3 * time.Second
	ftpDefaultAnonPass = "anonymous@"
)

// ftpReplyError represents a non-success FTP control response.
type ftpReplyError struct {
	Code int
	Msg  string
}

func (e *ftpReplyError) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("FTP %d", e.Code)
	}
	return fmt.Sprintf("FTP %d %s", e.Code, e.Msg)
}

// isFTPAuthError reports whether err indicates FTP authentication failed
// or credentials are required so the UI can prompt for username/password.
func isFTPAuthError(err error) bool {
	if err == nil {
		return false
	}
	var re *ftpReplyError
	if errors.As(err, &re) {
		switch re.Code {
		case 331, 332, 530:
			return true
		}
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "login incorrect") ||
		strings.Contains(low, "authentication failed") ||
		strings.Contains(low, "not logged in") ||
		strings.Contains(low, "530 ")
}

func isFTPConnDropped(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var re *ftpReplyError
	if errors.As(err, &re) && re.Code == 421 {
		return true
	}
	return false
}

// ftpFileInfo implements os.FileInfo for entries parsed from MLSD/MLST/LIST.
type ftpFileInfo struct {
	name       string
	size       int64
	mode       os.FileMode
	modTime    time.Time
	isDir      bool
	linkTarget string
}

func (fi ftpFileInfo) Name() string       { return fi.name }
func (fi ftpFileInfo) Size() int64        { return fi.size }
func (fi ftpFileInfo) Mode() os.FileMode  { return fi.mode }
func (fi ftpFileInfo) ModTime() time.Time { return fi.modTime }
func (fi ftpFileInfo) IsDir() bool        { return fi.isDir }
func (fi ftpFileInfo) Sys() any           { return nil }

// ftpConn holds one live FTP/FTPS control connection.
type ftpConn struct {
	rawConn   net.Conn
	tp        *textproto.Conn
	tlsCfg    *tls.Config
	tlsActive bool
	remoteIP  string
	features  map[string]bool
	noEPSV    bool
	noMLSD    bool
	broken    bool
}

func checkFTPArg(arg string) error {
	if strings.ContainsAny(arg, "\r\n") {
		return errors.New("invalid FTP argument containing newline")
	}
	return nil
}

func (c *ftpConn) close() error {
	if c == nil {
		return nil
	}
	if !c.broken && c.tp != nil {
		_ = c.rawConn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.tp.Cmd("QUIT")
	}
	if c.tp != nil {
		return c.tp.Close()
	}
	if c.rawConn != nil {
		return c.rawConn.Close()
	}
	return nil
}

func (c *ftpConn) readResp(timeout time.Duration) (int, string, error) {
	if timeout > 0 {
		_ = c.rawConn.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = c.rawConn.SetReadDeadline(time.Time{}) }()
	}
	code, msg, err := c.tp.ReadResponse(0)
	if err != nil {
		c.broken = true
		return 0, "", err
	}
	return code, msg, nil
}

func (c *ftpConn) cmd(format string, args ...any) (int, string, error) {
	line := fmt.Sprintf(format, args...)
	if err := checkFTPArg(line); err != nil {
		return 0, "", err
	}
	_ = c.rawConn.SetDeadline(time.Now().Add(ftpCmdTimeout))
	defer func() { _ = c.rawConn.SetDeadline(time.Time{}) }()

	if _, err := c.tp.Cmd("%s", line); err != nil {
		c.broken = true
		return 0, "", err
	}
	code, msg, err := c.tp.ReadResponse(0)
	if err != nil {
		c.broken = true
		return 0, "", err
	}
	return code, msg, nil
}

func dialFTPConn(
	ctx context.Context,
	host string,
	port int,
	tlsMode string,
	skipVerify bool,
	username, password string,
) (*ftpConn, string, error) {
	tlsMode = normalizeFTPTLSMode(tlsMode)
	if port <= 0 {
		port = defaultFTPPort(tlsMode)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	var d net.Dialer
	d.Timeout = ftpDialTimeout
	rawConn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, "", err
	}

	// Abort a stalled handshake/login immediately if ctx cancels (Esc).
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rawConn.Close()
		case <-done:
		}
	}()
	finishDial := func() {
		close(done)
	}

	remoteIP := host
	if ta, ok := rawConn.RemoteAddr().(*net.TCPAddr); ok && ta.IP != nil {
		remoteIP = ta.IP.String()
	}

	tlsCfg := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: skipVerify,
		MinVersion:         tls.VersionTLS12,
		// FTPS servers (vsftpd, ProFTPD, FileZilla) commonly require
		// TLS session resumption on passive data connections.
		ClientSessionCache: tls.NewLRUClientSessionCache(16),
	}

	fc := &ftpConn{
		rawConn:  rawConn,
		tlsCfg:   tlsCfg,
		remoteIP: remoteIP,
		features: make(map[string]bool),
	}

	fail := func(err error) (*ftpConn, string, error) {
		finishDial()
		_ = rawConn.Close()
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", err
	}

	if tlsMode == ftpTLSImplicit {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fail(fmt.Errorf("FTPS handshake: %w", err))
		}
		fc.rawConn = tlsConn
		fc.tlsActive = true
	}

	fc.tp = textproto.NewConn(fc.rawConn)

	// Read initial 220 server greeting.
	code, msg, err := fc.readResp(ftpDialTimeout)
	if err != nil {
		return fail(err)
	}
	if code != 220 {
		return fail(&ftpReplyError{Code: code, Msg: msg})
	}

	// Explicit FTPS: upgrade control connection via AUTH TLS before USER/PASS.
	if tlsMode == ftpTLSExplicit {
		code, msg, err = fc.cmd("AUTH TLS")
		if err != nil {
			return fail(err)
		}
		if code != 234 {
			return fail(&ftpReplyError{Code: code, Msg: msg})
		}
		tlsConn := tls.Client(fc.rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fail(fmt.Errorf("FTPS AUTH TLS handshake: %w", err))
		}
		fc.rawConn = tlsConn
		fc.tp = textproto.NewConn(tlsConn)
		fc.tlsActive = true
	}

	// Protect data connections when using FTPS (RFC 4217).
	if fc.tlsActive {
		if code, msg, err := fc.cmd("PBSZ 0"); err != nil {
			return fail(err)
		} else if code != 200 {
			return fail(&ftpReplyError{Code: code, Msg: msg})
		}
		if code, msg, err := fc.cmd("PROT P"); err != nil {
			return fail(err)
		} else if code != 200 {
			return fail(&ftpReplyError{Code: code, Msg: msg})
		}
	}

	// Login (anonymous fallback when username is empty).
	effUser := strings.TrimSpace(username)
	effPass := password
	if effUser == "" {
		effUser = "anonymous"
		if effPass == "" {
			effPass = ftpDefaultAnonPass
		}
	}

	code, msg, err = fc.cmd("USER %s", effUser)
	if err != nil {
		return fail(err)
	}
	switch code {
	case 230:
		// Logged in without password.
	case 331:
		code, msg, err = fc.cmd("PASS %s", effPass)
		if err != nil {
			return fail(err)
		}
		if code != 230 && code != 202 {
			return fail(&ftpReplyError{Code: code, Msg: msg})
		}
	default:
		return fail(&ftpReplyError{Code: code, Msg: msg})
	}

	// Probe server extensions (best effort).
	if code, msg, err := fc.cmd("FEAT"); err == nil && code == 211 {
		for _, ln := range strings.Split(msg, "\n") {
			fields := strings.Fields(strings.TrimSpace(ln))
			if len(fields) > 0 {
				fc.features[strings.ToUpper(fields[0])] = true
			}
		}
	}
	if fc.features["UTF8"] {
		_, _, _ = fc.cmd("OPTS UTF8 ON")
	}

	// Switch to binary transfer mode so files are never altered.
	if code, msg, err := fc.cmd("TYPE I"); err != nil {
		return fail(err)
	} else if code != 200 {
		return fail(&ftpReplyError{Code: code, Msg: msg})
	}

	home := "/"
	if code, msg, err := fc.cmd("PWD"); err == nil && code == 257 {
		if parsed := parseFTPQuotedPath(msg); parsed != "" {
			home = path.Clean(parsed)
		}
	}

	finishDial()
	return fc, home, nil
}

// parseFTPQuotedPath extracts the quoted directory path from a 257 PWD
// or MKD reply (handling RFC 959 doubled quotes "" inside paths).
func parseFTPQuotedPath(msg string) string {
	start := strings.IndexByte(msg, '"')
	if start < 0 {
		return ""
	}
	var b strings.Builder
	for i := start + 1; i < len(msg); i++ {
		if msg[i] == '"' {
			if i+1 < len(msg) && msg[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			return b.String()
		}
		b.WriteByte(msg[i])
	}
	return b.String()
}

// openPassiveData dials a passive data TCP socket via EPSV (preferred,
// IPv6/NAT-safe) with PASV fallback. TLS upgrade on the data socket is
// performed by startDataTransfer AFTER the server accepts the command.
func (c *ftpConn) openPassiveData() (net.Conn, error) {
	if !c.noEPSV {
		code, msg, err := c.cmd("EPSV")
		if err != nil {
			return nil, err
		}
		if code == 229 {
			port, perr := parseEPSVPort(msg)
			if perr != nil {
				return nil, perr
			}
			return net.DialTimeout("tcp", net.JoinHostPort(c.remoteIP, strconv.Itoa(port)), ftpDialTimeout)
		}
		if code == 500 || code == 501 || code == 502 || code == 522 {
			c.noEPSV = true
		} else {
			return nil, &ftpReplyError{Code: code, Msg: msg}
		}
	}

	code, msg, err := c.cmd("PASV")
	if err != nil {
		return nil, err
	}
	if code != 227 {
		return nil, &ftpReplyError{Code: code, Msg: msg}
	}
	ip, port, err := parsePASVAddr(msg)
	if err != nil {
		return nil, err
	}
	targetIP := ip
	parsed := net.ParseIP(ip)
	ctrlIP := net.ParseIP(c.remoteIP)
	if parsed == nil || parsed.IsUnspecified() || (parsed.IsPrivate() && ctrlIP != nil && !ctrlIP.IsPrivate() && !ctrlIP.IsLoopback()) {
		targetIP = c.remoteIP
	}
	return net.DialTimeout("tcp", net.JoinHostPort(targetIP, strconv.Itoa(port)), ftpDialTimeout)
}

func parseEPSVPort(msg string) (int, error) {
	open := strings.IndexByte(msg, '(')
	closeIdx := strings.IndexByte(msg, ')')
	if open < 0 || closeIdx <= open+4 {
		return 0, fmt.Errorf("invalid EPSV reply: %q", msg)
	}
	inside := msg[open+1 : closeIdx]
	delim := inside[0]
	parts := strings.Split(inside, string(delim))
	if len(parts) < 5 {
		return 0, fmt.Errorf("invalid EPSV tuple: %q", inside)
	}
	port, err := strconv.Atoi(parts[3])
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("invalid EPSV port: %q", parts[3])
	}
	return port, nil
}

func parsePASVAddr(msg string) (string, int, error) {
	open := strings.IndexByte(msg, '(')
	closeIdx := strings.IndexByte(msg, ')')
	if open < 0 || closeIdx <= open {
		return "", 0, fmt.Errorf("invalid PASV reply: %q", msg)
	}
	parts := strings.Split(msg[open+1:closeIdx], ",")
	if len(parts) != 6 {
		return "", 0, fmt.Errorf("invalid PASV tuple: %q", msg)
	}
	var nums [6]int
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 0 || v > 255 {
			return "", 0, fmt.Errorf("invalid PASV number: %q", p)
		}
		nums[i] = v
	}
	ip := fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], nums[3])
	port := nums[4]*256 + nums[5]
	if port <= 0 || port > 65535 {
		return "", 0, fmt.Errorf("invalid PASV port: %d", port)
	}
	return ip, port, nil
}

// startDataTransfer opens a passive data connection, sends the FTP
// transfer command (e.g. RETR/STOR/APPE/MLSD/LIST), checks for 125/150,
// and upgrades the data socket to TLS when PROT P is active (RFC 4217).
func (c *ftpConn) startDataTransfer(format string, args ...any) (net.Conn, error) {
	dataConn, err := c.openPassiveData()
	if err != nil {
		return nil, err
	}
	code, msg, err := c.cmd(format, args...)
	if err != nil {
		_ = dataConn.Close()
		return nil, err
	}
	if code != 125 && code != 150 {
		_ = dataConn.Close()
		return nil, &ftpReplyError{Code: code, Msg: msg}
	}
	if c.tlsActive {
		tlsData := tls.Client(dataConn, c.tlsCfg)
		_ = dataConn.SetDeadline(time.Now().Add(ftpDialTimeout))
		if err := tlsData.Handshake(); err != nil {
			_ = dataConn.Close()
			c.broken = true
			return nil, fmt.Errorf("FTPS data handshake: %w", err)
		}
		_ = dataConn.SetDeadline(time.Time{})
		return tlsData, nil
	}
	return dataConn, nil
}

// listDir lists dir using MLSD when supported, falling back to CWD + LIST.
func (c *ftpConn) listDir(dir string) ([]ftpFileInfo, error) {
	dir = path.Clean("/" + dir)

	if c.features["MLST"] && !c.noMLSD {
		dc, err := c.startDataTransfer("MLSD %s", dir)
		if err == nil {
			raw, rerr := io.ReadAll(dc)
			_ = dc.Close()
			code, msg, cerr := c.readResp(ftpCmdTimeout)
			if rerr != nil {
				return nil, rerr
			}
			if cerr != nil {
				return nil, cerr
			}
			if code != 226 && code != 250 {
				return nil, &ftpReplyError{Code: code, Msg: msg}
			}
			return parseMLSDOutput(string(raw)), nil
		}
		var re *ftpReplyError
		if errors.As(err, &re) && (re.Code == 500 || re.Code == 501 || re.Code == 502) {
			c.noMLSD = true
		} else {
			return nil, err
		}
	}

	// Fallback: CWD <dir> + bare LIST (safe for directory names with spaces or leading '-').
	if code, msg, err := c.cmd("CWD %s", dir); err != nil {
		return nil, err
	} else if code != 250 {
		return nil, &ftpReplyError{Code: code, Msg: msg}
	}
	dc, err := c.startDataTransfer("LIST")
	if err != nil {
		return nil, err
	}
	raw, rerr := io.ReadAll(dc)
	_ = dc.Close()
	code, msg, cerr := c.readResp(ftpCmdTimeout)
	if rerr != nil {
		return nil, rerr
	}
	if cerr != nil {
		return nil, cerr
	}
	if code != 226 && code != 250 {
		return nil, &ftpReplyError{Code: code, Msg: msg}
	}
	return parseLISTOutput(string(raw), time.Now()), nil
}

func (c *ftpConn) mlstEntry(p string) (ftpFileInfo, bool, error) {
	if !c.features["MLST"] || c.noMLSD {
		return ftpFileInfo{}, false, nil
	}
	code, msg, err := c.cmd("MLST %s", p)
	if err != nil {
		return ftpFileInfo{}, false, err
	}
	if code == 500 || code == 501 || code == 502 {
		c.noMLSD = true
		return ftpFileInfo{}, false, nil
	}
	if code == 550 {
		return ftpFileInfo{}, false, &os.PathError{Op: "stat", Path: p, Err: os.ErrNotExist}
	}
	if code != 250 {
		return ftpFileInfo{}, false, &ftpReplyError{Code: code, Msg: msg}
	}
	for _, ln := range strings.Split(msg, "\n") {
		ln = strings.TrimRight(ln, "\r")
		if strings.HasPrefix(ln, " ") {
			ln = ln[1:]
		}
		if !strings.Contains(ln, "=") || !strings.Contains(ln, ";") {
			continue
		}
		if fi, ok := parseMLSDLine(ln, true); ok {
			fi.name = path.Base(p)
			return fi, true, nil
		}
	}
	return ftpFileInfo{}, false, nil
}

func parseMLSDOutput(raw string) []ftpFileInfo {
	var out []ftpFileInfo
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		if fi, ok := parseMLSDLine(sc.Text(), false); ok {
			out = append(out, fi)
		}
	}
	return out
}

// parseMLSDLine parses one RFC 3659 MLSD/MLST entry line:
// "type=file;size=42;modify=20261227120000;unix.mode=0644; hello world.txt".
func parseMLSDLine(line string, allowSelf bool) (ftpFileInfo, bool) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return ftpFileInfo{}, false
	}
	sp := strings.IndexByte(line, ' ')
	if sp < 0 || sp == len(line)-1 {
		return ftpFileInfo{}, false
	}
	factsStr := line[:sp]
	name := line[sp+1:]
	if !allowSelf && (name == "." || name == "..") {
		return ftpFileInfo{}, false
	}

	fi := ftpFileInfo{
		name: name,
		mode: 0o644,
	}
	var hasMode bool
	for _, part := range strings.Split(factsStr, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		k := strings.ToLower(part[:eq])
		v := part[eq+1:]
		switch k {
		case "type":
			lv := strings.ToLower(v)
			switch {
			case lv == "cdir" || lv == "pdir":
				if !allowSelf {
					return ftpFileInfo{}, false
				}
				fi.isDir = true
			case lv == "dir":
				fi.isDir = true
			case strings.HasPrefix(lv, "os.unix=symlink") || strings.HasPrefix(lv, "os.unix=slink"):
				fi.mode |= os.ModeSymlink
				if colon := strings.IndexByte(v, ':'); colon >= 0 && colon+1 < len(v) {
					fi.linkTarget = v[colon+1:]
				}
			}
		case "size", "sizd":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				fi.size = n
			}
		case "modify":
			if t, ok := parseFTPTime(v); ok {
				fi.modTime = t
			}
		case "unix.mode":
			if m, err := strconv.ParseUint(v, 8, 32); err == nil {
				fi.mode = (fi.mode &^ os.ModePerm) | os.FileMode(m&0o777)
				hasMode = true
			}
		}
	}
	if fi.isDir {
		if !hasMode {
			fi.mode = 0o755
		}
		fi.mode |= os.ModeDir
	} else if fi.mode&os.ModeSymlink != 0 && !hasMode {
		fi.mode = os.ModeSymlink | 0o777
	}
	return fi, true
}

func parseFTPTime(s string) (time.Time, bool) {
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		s = s[:dot]
	}
	if len(s) < 14 {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102150405", s[:14])
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func parseLISTOutput(raw string, now time.Time) []ftpFileInfo {
	var out []ftpFileInfo
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		if fi, ok := parseLISTLine(sc.Text(), now); ok {
			out = append(out, fi)
		}
	}
	return out
}

var listMonths = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March,
	"apr": time.April, "may": time.May, "jun": time.June,
	"jul": time.July, "aug": time.August, "sep": time.September,
	"oct": time.October, "nov": time.November, "dec": time.December,
}

// parseLISTLine parses both Unix "ls -l" and DOS/IIS LIST output lines
// while preserving spaces inside filenames and symlink targets.
func parseLISTLine(line string, now time.Time) (ftpFileInfo, bool) {
	line = strings.TrimRight(line, "\r\n")
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "total ") {
		return ftpFileInfo{}, false
	}
	if fi, ok := parseUnixLISTLine(trimmed, now); ok {
		return fi, true
	}
	return parseDOSLISTLine(trimmed)
}

type fieldSpan struct {
	text  string
	start int
	end   int
}

func scanFields(s string) []fieldSpan {
	var spans []fieldSpan
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		st := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		spans = append(spans, fieldSpan{text: s[st:i], start: st, end: i})
	}
	return spans
}

func parseUnixLISTLine(line string, now time.Time) (ftpFileInfo, bool) {
	spans := scanFields(line)
	if len(spans) < 7 {
		return ftpFileInfo{}, false
	}
	permStr := spans[0].text
	if len(permStr) < 10 {
		return ftpFileInfo{}, false
	}
	mode, isDir, ok := parseUnixMode(permStr)
	if !ok {
		return ftpFileInfo{}, false
	}

	// Locate the month token (handles standard 8-field and group-less 7-field ls -l).
	monthIdx := -1
	var month time.Month
	for idx := 3; idx < len(spans)-3 && idx <= 6; idx++ {
		if m, ok := listMonths[strings.ToLower(spans[idx].text)]; ok {
			if _, err := strconv.ParseInt(spans[idx-1].text, 10, 64); err == nil {
				monthIdx = idx
				month = m
				break
			}
		}
	}
	if monthIdx < 0 || monthIdx+3 >= len(spans) {
		return ftpFileInfo{}, false
	}

	size, err := strconv.ParseInt(spans[monthIdx-1].text, 10, 64)
	if err != nil {
		return ftpFileInfo{}, false
	}
	day, err := strconv.Atoi(spans[monthIdx+1].text)
	if err != nil || day < 1 || day > 31 {
		return ftpFileInfo{}, false
	}
	timeOrYear := spans[monthIdx+2].text
	var modTime time.Time
	if strings.Contains(timeOrYear, ":") {
		parts := strings.SplitN(timeOrYear, ":", 2)
		hh, err1 := strconv.Atoi(parts[0])
		mm, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			yr := now.Year()
			t := time.Date(yr, month, day, hh, mm, 0, 0, time.UTC)
			if t.After(now.Add(48 * time.Hour)) {
				t = time.Date(yr-1, month, day, hh, mm, 0, 0, time.UTC)
			}
			modTime = t
		}
	} else if yr, err := strconv.Atoi(timeOrYear); err == nil {
		modTime = time.Date(yr, month, day, 0, 0, 0, 0, time.UTC)
	}

	// Preserve exact spaces in filename starting right after timeOrYear + one space.
	nameStart := spans[monthIdx+2].end
	if nameStart < len(line) && (line[nameStart] == ' ' || line[nameStart] == '\t') {
		nameStart++
	}
	rawName := line[nameStart:]
	linkTarget := ""
	if mode&os.ModeSymlink != 0 {
		if arrow := strings.Index(rawName, " -> "); arrow >= 0 {
			linkTarget = rawName[arrow+4:]
			rawName = rawName[:arrow]
		}
	}
	if rawName == "" || rawName == "." || rawName == ".." {
		return ftpFileInfo{}, false
	}
	return ftpFileInfo{
		name:       rawName,
		size:       size,
		mode:       mode,
		modTime:    modTime,
		isDir:      isDir,
		linkTarget: linkTarget,
	}, true
}

func parseUnixMode(s string) (os.FileMode, bool, bool) {
	var mode os.FileMode
	var isDir bool
	switch s[0] {
	case 'd':
		mode |= os.ModeDir
		isDir = true
	case 'l':
		mode |= os.ModeSymlink
	case '-':
	case 'p':
		mode |= os.ModeNamedPipe
	case 's':
		mode |= os.ModeSocket
	case 'c':
		mode |= os.ModeCharDevice | os.ModeDevice
	case 'b':
		mode |= os.ModeDevice
	default:
		return 0, false, false
	}
	for i := 0; i < 9; i++ {
		ch := s[1+i]
		bit := os.FileMode(1 << uint(8-i))
		switch ch {
		case 'r', 'w', 'x':
			mode |= bit
		case 's':
			mode |= bit
			if i == 2 {
				mode |= os.ModeSetuid
			} else if i == 5 {
				mode |= os.ModeSetgid
			}
		case 'S':
			if i == 2 {
				mode |= os.ModeSetuid
			} else if i == 5 {
				mode |= os.ModeSetgid
			}
		case 't':
			mode |= bit | os.ModeSticky
		case 'T':
			mode |= os.ModeSticky
		case '-':
		default:
			return 0, false, false
		}
	}
	return mode, isDir, true
}

func parseDOSLISTLine(line string) (ftpFileInfo, bool) {
	spans := scanFields(line)
	if len(spans) < 4 {
		return ftpFileInfo{}, false
	}
	var modTime time.Time
	dateTimeStr := spans[0].text + " " + strings.ToUpper(spans[1].text)
	for _, layout := range []string{"01-02-06 03:04PM", "01-02-2006 03:04PM", "01-02-06 15:04", "01-02-2006 15:04"} {
		if t, err := time.Parse(layout, dateTimeStr); err == nil {
			modTime = t
			break
		}
	}
	if modTime.IsZero() {
		return ftpFileInfo{}, false
	}

	var isDir bool
	var size int64
	mode := os.FileMode(0o644)
	if strings.EqualFold(spans[2].text, "<DIR>") {
		isDir = true
		mode = os.ModeDir | 0o755
	} else {
		n, err := strconv.ParseInt(spans[2].text, 10, 64)
		if err != nil {
			return ftpFileInfo{}, false
		}
		size = n
	}

	nameStart := spans[2].end
	for nameStart < len(line) && (line[nameStart] == ' ' || line[nameStart] == '\t') {
		nameStart++
	}
	name := line[nameStart:]
	if name == "" || name == "." || name == ".." {
		return ftpFileInfo{}, false
	}
	return ftpFileInfo{
		name:    name,
		size:    size,
		mode:    mode,
		modTime: modTime,
		isDir:   isDir,
	}, true
}

var ftpConnSeq atomic.Uint64

type ftpDirCacheEntry struct {
	at      time.Time
	entries []ftpFileInfo
}

// ftpFS wraps a live FTP/FTPS session and implements fileSystem using
// POSIX forward-slash paths. Control commands are serialized under mu,
// idle drops transparently reconnect once, and concurrent streams on
// the same FTP host (e.g. FTP-to-FTP duplicate/copy) automatically open
// a short-lived auxiliary connection so transfers never deadlock.
type ftpFS struct {
	id         string
	alias      string
	host       string
	port       int
	tlsMode    string
	skipVerify bool
	username   string
	password   string
	homeDir    string
	saveWarn   string

	mu             sync.Mutex
	conn           *ftpConn
	transferActive bool
	closed         bool
	dirCache       map[string]ftpDirCacheEntry
	closeOnce      sync.Once
}

func newFTPFS(alias, host string, port int, tlsMode string, skipVerify bool, username, password, homeDir string, conn *ftpConn) *ftpFS {
	if alias == "" {
		alias = host
	}
	tlsMode = normalizeFTPTLSMode(tlsMode)
	if port <= 0 {
		port = defaultFTPPort(tlsMode)
	}
	if homeDir == "" {
		homeDir = "/"
	}
	return &ftpFS{
		id:         fmt.Sprintf("ftp:%d", ftpConnSeq.Add(1)),
		alias:      alias,
		host:       host,
		port:       port,
		tlsMode:    tlsMode,
		skipVerify: skipVerify,
		username:   username,
		password:   password,
		homeDir:    path.Clean(homeDir),
		conn:       conn,
		dirCache:   make(map[string]ftpDirCacheEntry),
	}
}

func (f *ftpFS) displayPrefix() string {
	scheme := "ftp://"
	if f.tlsMode != ftpTLSPlain {
		scheme = "ftps://"
	}
	name := f.alias
	if name == "" {
		name = f.host
	}
	return scheme + name
}

func (f *ftpFS) Close() error {
	var firstErr error
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		c := f.conn
		f.conn = nil
		f.dirCache = nil
		f.mu.Unlock()
		if c != nil {
			firstErr = c.close()
		}
	})
	return firstErr
}

func (f *ftpFS) clearCache() {
	f.mu.Lock()
	if f.dirCache != nil {
		clear(f.dirCache)
	}
	f.mu.Unlock()
}

func (f *ftpFS) cacheDir(dir string, entries []ftpFileInfo) {
	f.mu.Lock()
	if f.dirCache != nil {
		cp := make([]ftpFileInfo, len(entries))
		copy(cp, entries)
		f.dirCache[path.Clean("/"+dir)] = ftpDirCacheEntry{at: time.Now(), entries: cp}
	}
	f.mu.Unlock()
}

func (f *ftpFS) lookupCached(p string) (ftpFileInfo, bool) {
	parent := path.Dir(p)
	base := path.Base(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirCache == nil {
		return ftpFileInfo{}, false
	}
	ce, ok := f.dirCache[parent]
	if !ok || time.Since(ce.at) > ftpDirCacheTTL {
		return ftpFileInfo{}, false
	}
	for _, e := range ce.entries {
		if e.name == base {
			return e, true
		}
	}
	return ftpFileInfo{}, false
}

// withConn runs fn against a live control connection, transparently
// reconnecting once if the server dropped an idle control socket, or
// opening an auxiliary connection if a data stream currently holds the
// primary connection.
func (f *ftpFS) withConn(fn func(c *ftpConn) error) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return errors.New("FTP session closed")
	}
	if f.transferActive {
		// Primary connection is busy with an open stream; use a short-lived aux conn.
		f.mu.Unlock()
		aux, _, err := dialFTPConn(context.Background(), f.host, f.port, f.tlsMode, f.skipVerify, f.username, f.password)
		if err != nil {
			return err
		}
		defer aux.close()
		return fn(aux)
	}
	defer f.mu.Unlock()

	ensureConn := func() error {
		if f.conn != nil && !f.conn.broken {
			return nil
		}
		if f.conn != nil {
			_ = f.conn.close()
			f.conn = nil
		}
		nc, _, err := dialFTPConn(context.Background(), f.host, f.port, f.tlsMode, f.skipVerify, f.username, f.password)
		if err != nil {
			return err
		}
		f.conn = nc
		return nil
	}

	if err := ensureConn(); err != nil {
		return err
	}
	err := fn(f.conn)
	if err != nil && isFTPConnDropped(err) && !f.closed {
		_ = f.conn.close()
		f.conn = nil
		if rerr := ensureConn(); rerr != nil {
			return err
		}
		err = fn(f.conn)
	}
	return err
}

func (f *ftpFS) acquireStreamConn() (*ftpConn, bool, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, false, errors.New("FTP session closed")
	}
	if !f.transferActive {
		if f.conn == nil || f.conn.broken {
			if f.conn != nil {
				_ = f.conn.close()
				f.conn = nil
			}
			nc, _, err := dialFTPConn(context.Background(), f.host, f.port, f.tlsMode, f.skipVerify, f.username, f.password)
			if err != nil {
				f.mu.Unlock()
				return nil, false, err
			}
			f.conn = nc
		}
		f.transferActive = true
		c := f.conn
		f.mu.Unlock()
		return c, false, nil
	}
	f.mu.Unlock()

	aux, _, err := dialFTPConn(context.Background(), f.host, f.port, f.tlsMode, f.skipVerify, f.username, f.password)
	if err != nil {
		return nil, false, err
	}
	return aux, true, nil
}

func (f *ftpFS) releaseStreamConn(c *ftpConn, isAux bool) {
	if isAux {
		_ = c.close()
		return
	}
	f.mu.Lock()
	if c != nil && c.broken {
		_ = c.close()
		if f.conn == c {
			f.conn = nil
		}
	}
	f.transferActive = false
	f.mu.Unlock()
}

// fileSystem path methods.
func (f *ftpFS) ID() string                 { return f.id }
func (f *ftpFS) Join(elem ...string) string { return path.Join(elem...) }
func (f *ftpFS) Dir(p string) string        { return path.Dir(p) }
func (f *ftpFS) Base(p string) string       { return path.Base(p) }
func (f *ftpFS) Clean(p string) string      { return path.Clean(p) }
func (f *ftpFS) IsAbs(p string) bool        { return path.IsAbs(p) }

func (f *ftpFS) IsSubpath(src, dst string) bool {
	s := path.Clean(src)
	d := path.Clean(dst)
	if s == d {
		return true
	}
	if !strings.HasSuffix(s, "/") {
		s += "/"
	}
	return strings.HasPrefix(d, s)
}

func (f *ftpFS) SameFile(p1, p2 string, _, _ os.FileInfo) bool {
	return path.Clean(p1) == path.Clean(p2)
}

func (f *ftpFS) ReadDir(p string) ([]os.FileInfo, error) {
	clean := path.Clean("/" + p)
	var entries []ftpFileInfo
	err := f.withConn(func(c *ftpConn) error {
		var lerr error
		entries, lerr = c.listDir(clean)
		return lerr
	})
	if err != nil {
		return nil, err
	}
	f.cacheDir(clean, entries)
	out := make([]os.FileInfo, len(entries))
	for i := range entries {
		out[i] = entries[i]
	}
	return out, nil
}

func (f *ftpFS) lstatInfo(p string) (ftpFileInfo, error) {
	clean := path.Clean("/" + p)
	if clean == "/" {
		return ftpFileInfo{name: "/", isDir: true, mode: os.ModeDir | 0o755}, nil
	}
	if fi, ok := f.lookupCached(clean); ok {
		return fi, nil
	}

	var found ftpFileInfo
	var ok bool
	err := f.withConn(func(c *ftpConn) error {
		fi, mlstOK, merr := c.mlstEntry(clean)
		if merr != nil {
			return merr
		}
		if mlstOK {
			found = fi
			ok = true
			return nil
		}
		return nil
	})
	if err != nil {
		return ftpFileInfo{}, err
	}
	if ok {
		return found, nil
	}

	// Fallback: list parent directory (also refreshes cache) and look up base.
	parent := path.Dir(clean)
	base := path.Base(clean)
	var entries []ftpFileInfo
	err = f.withConn(func(c *ftpConn) error {
		var lerr error
		entries, lerr = c.listDir(parent)
		return lerr
	})
	if err != nil {
		var re *ftpReplyError
		if errors.As(err, &re) && re.Code == 550 {
			return ftpFileInfo{}, &os.PathError{Op: "stat", Path: clean, Err: os.ErrNotExist}
		}
		return ftpFileInfo{}, err
	}
	f.cacheDir(parent, entries)
	for _, e := range entries {
		if e.name == base {
			return e, nil
		}
	}
	return ftpFileInfo{}, &os.PathError{Op: "stat", Path: clean, Err: os.ErrNotExist}
}

func (f *ftpFS) Lstat(p string) (os.FileInfo, error) {
	return f.lstatInfo(p)
}

func (f *ftpFS) Stat(p string) (os.FileInfo, error) {
	fi, err := f.lstatInfo(p)
	if err != nil {
		return nil, err
	}
	// Resolve symlinks to directories (using CWD probe) so symlinks to
	// directories can be entered with Enter just like on local/SFTP panels.
	if fi.mode&os.ModeSymlink != 0 && !fi.isDir {
		clean := path.Clean("/" + p)
		var isTargetDir bool
		_ = f.withConn(func(c *ftpConn) error {
			if code, _, err := c.cmd("CWD %s", clean); err == nil && code == 250 {
				isTargetDir = true
			}
			return nil
		})
		if isTargetDir {
			fi.isDir = true
			fi.mode |= os.ModeDir
		}
	}
	return fi, nil
}

type ftpReadHandle struct {
	fs        *ftpFS
	conn      *ftpConn
	isAux     bool
	data      net.Conn
	eofSeen   bool
	closeOnce sync.Once
	closeErr  error
}

func (h *ftpReadHandle) Read(p []byte) (int, error) {
	n, err := h.data.Read(p)
	if errors.Is(err, io.EOF) {
		h.eofSeen = true
	}
	return n, err
}

func (h *ftpReadHandle) Close() error {
	h.closeOnce.Do(func() {
		_ = h.data.Close()
		wait := ftpCmdTimeout
		if !h.eofSeen {
			// Early close (e.g. F3 1 MiB cap or binary sniff): use a short
			// deadline to consume the server's 426/226 reply; if it stalls,
			// mark the control conn broken so the next op reconnects cleanly.
			wait = ftpAbortReplyWait
		}
		code, msg, err := h.conn.readResp(wait)
		if err != nil {
			h.conn.broken = true
			if h.eofSeen {
				h.closeErr = err
			}
		} else if code != 226 && code != 250 {
			if h.eofSeen || (code != 426 && code != 450) {
				h.closeErr = &ftpReplyError{Code: code, Msg: msg}
			}
		}
		h.fs.releaseStreamConn(h.conn, h.isAux)
	})
	return h.closeErr
}

func (f *ftpFS) Open(p string) (io.ReadCloser, error) {
	clean := path.Clean("/" + p)
	c, isAux, err := f.acquireStreamConn()
	if err != nil {
		return nil, err
	}
	dc, err := c.startDataTransfer("RETR %s", clean)
	if err != nil && !isAux && isFTPConnDropped(err) {
		c.broken = true
		f.releaseStreamConn(c, false)
		c, isAux, err = f.acquireStreamConn()
		if err != nil {
			return nil, err
		}
		dc, err = c.startDataTransfer("RETR %s", clean)
	}
	if err != nil {
		f.releaseStreamConn(c, isAux)
		var re *ftpReplyError
		if errors.As(err, &re) && re.Code == 550 {
			return nil, &os.PathError{Op: "open", Path: clean, Err: os.ErrNotExist}
		}
		return nil, err
	}
	return &ftpReadHandle{fs: f, conn: c, isAux: isAux, data: dc}, nil
}

type ftpWriteHandle struct {
	fs        *ftpFS
	conn      *ftpConn
	isAux     bool
	data      net.Conn
	written   int64
	closeOnce sync.Once
	closeErr  error
}

func (h *ftpWriteHandle) Write(p []byte) (int, error) {
	n, err := h.data.Write(p)
	h.written += int64(n)
	return n, err
}

func (h *ftpWriteHandle) Sync() error { return nil }

func (h *ftpWriteHandle) Truncate(size int64) error {
	if size == 0 && h.written == 0 {
		return nil
	}
	return errors.New("truncate is not supported over FTP")
}

func (h *ftpWriteHandle) Close() error {
	h.closeOnce.Do(func() {
		derr := h.data.Close()
		code, msg, cerr := h.conn.readResp(ftpCmdTimeout)
		if cerr != nil {
			h.conn.broken = true
			h.closeErr = cerr
		} else if code != 226 && code != 250 {
			h.closeErr = &ftpReplyError{Code: code, Msg: msg}
		} else if derr != nil {
			h.closeErr = derr
		}
		h.fs.releaseStreamConn(h.conn, h.isAux)
		h.fs.clearCache()
	})
	return h.closeErr
}

func (f *ftpFS) OpenFile(p string, flag int, _ os.FileMode) (writeFileHandle, error) {
	clean := path.Clean("/" + p)
	verb := "STOR"
	if flag&os.O_APPEND != 0 {
		verb = "APPE"
	}
	c, isAux, err := f.acquireStreamConn()
	if err != nil {
		return nil, err
	}
	dc, err := c.startDataTransfer("%s %s", verb, clean)
	if err != nil && !isAux && isFTPConnDropped(err) {
		c.broken = true
		f.releaseStreamConn(c, false)
		c, isAux, err = f.acquireStreamConn()
		if err != nil {
			return nil, err
		}
		dc, err = c.startDataTransfer("%s %s", verb, clean)
	}
	if err != nil {
		f.releaseStreamConn(c, isAux)
		return nil, err
	}
	return &ftpWriteHandle{fs: f, conn: c, isAux: isAux, data: dc}, nil
}

func (f *ftpFS) Mkdir(p string, _ os.FileMode) error {
	clean := path.Clean("/" + p)
	err := f.withConn(func(c *ftpConn) error {
		code, msg, err := c.cmd("MKD %s", clean)
		if err != nil {
			return err
		}
		if code != 257 && code != 250 {
			return &ftpReplyError{Code: code, Msg: msg}
		}
		return nil
	})
	if err == nil {
		f.clearCache()
	}
	return err
}

func (f *ftpFS) MkdirAll(p string, perm os.FileMode) error {
	clean := path.Clean("/" + p)
	if clean == "/" || clean == "." {
		return nil
	}
	if info, err := f.Stat(clean); err == nil {
		if info.IsDir() {
			return nil
		}
		return fmt.Errorf("ftp mkdir %s: file exists", clean)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur += "/" + part
		if err := f.Mkdir(cur, perm); err != nil {
			// Ignore "already exists" errors when walking parent directories.
			if info, serr := f.Stat(cur); serr == nil && info.IsDir() {
				continue
			}
			return err
		}
	}
	return nil
}

func (f *ftpFS) Remove(p string) error {
	clean := path.Clean("/" + p)
	info, _ := f.lstatInfo(clean)
	err := f.withConn(func(c *ftpConn) error {
		if info.isDir && info.mode&os.ModeSymlink == 0 {
			code, msg, err := c.cmd("RMD %s", clean)
			if err != nil {
				return err
			}
			if code == 250 {
				return nil
			}
			return &ftpReplyError{Code: code, Msg: msg}
		}
		code, msg, err := c.cmd("DELE %s", clean)
		if err != nil {
			return err
		}
		if code == 250 {
			return nil
		}
		// Some servers need RMD when lstatInfo couldn't distinguish a directory.
		if code == 550 {
			rcode, _, rerr := c.cmd("RMD %s", clean)
			if rerr == nil && rcode == 250 {
				return nil
			}
		}
		return &ftpReplyError{Code: code, Msg: msg}
	})
	if err == nil {
		f.clearCache()
	}
	return err
}

func (f *ftpFS) Rename(oldpath, newpath string) error {
	oldClean := path.Clean("/" + oldpath)
	newClean := path.Clean("/" + newpath)
	doRename := func(c *ftpConn) error {
		code, msg, err := c.cmd("RNFR %s", oldClean)
		if err != nil {
			return err
		}
		if code != 350 {
			return &ftpReplyError{Code: code, Msg: msg}
		}
		code, msg, err = c.cmd("RNTO %s", newClean)
		if err != nil {
			return err
		}
		if code != 250 {
			return &ftpReplyError{Code: code, Msg: msg}
		}
		return nil
	}

	err := f.withConn(doRename)
	if err != nil {
		// Some FTP servers refuse RNTO over an existing file; remove non-dir dst and retry.
		if dstInfo, serr := f.lstatInfo(newClean); serr == nil && !dstInfo.isDir {
			if rerr := f.Remove(newClean); rerr == nil {
				err = f.withConn(doRename)
			}
		}
	}
	if err == nil {
		f.clearCache()
	}
	return err
}

func (f *ftpFS) Readlink(p string) (string, error) {
	fi, err := f.lstatInfo(p)
	if err != nil {
		return "", err
	}
	if fi.linkTarget != "" {
		return fi.linkTarget, nil
	}
	return "", errors.New("reading symlink target is not supported over FTP")
}

func (f *ftpFS) Symlink(_, _ string) error {
	return errors.New("creating symlinks is not supported over FTP")
}

func (f *ftpFS) Chtimes(p string, _, mtime time.Time) error {
	clean := path.Clean("/" + p)
	ts := mtime.UTC().Format("20060102150405")
	err := f.withConn(func(c *ftpConn) error {
		if !c.features["MFMT"] {
			return nil
		}
		code, msg, err := c.cmd("MFMT %s %s", ts, clean)
		if err != nil {
			return err
		}
		if code == 213 || code == 500 || code == 501 || code == 502 {
			return nil
		}
		return &ftpReplyError{Code: code, Msg: msg}
	})
	if err == nil {
		f.clearCache()
	}
	return err
}

// ftpDialRequest carries parameters for connecting to an FTP/FTPS server.
type ftpDialRequest struct {
	Alias         string
	Host          string
	Port          int
	TLSMode       string // "plain", "explicit", "implicit"
	SkipTLSVerify bool
	Username      string // "" -> anonymous
	Password      string
	RemotePath    string
	ExplicitAuth  bool // true when credentials came from Quick Connect
	SaveCreds     bool
}

// ftpCredsPromptInfo describes the prompt shown when FTP requires auth.
type ftpCredsPromptInfo struct {
	Host     string
	Alias    string
	Port     int
	TLSMode  string
	Username string
	Reason   string
}

// ftpCredsReply carries the user's answer from the FTP Credentials popup.
type ftpCredsReply struct {
	Username string
	Password string
	Save     bool
	OK       bool
}

// ftpConnectCallbacks bridges interactive FTP credential prompts back to the UI.
type ftpConnectCallbacks struct {
	askCreds func(ctx context.Context, info ftpCredsPromptInfo) (ftpCredsReply, error)
}

type ftpDialFunc func(ctx context.Context, configDir string, store smbCredStore, req ftpDialRequest, cb ftpConnectCallbacks) (*ftpFS, error)

// dialFTP establishes an FTP or FTPS session, trying saved credentials,
// explicit credentials, or anonymous login first and prompting via
// cb.askCreds whenever the server rejects authentication (530).
func dialFTP(
	ctx context.Context,
	configDir string,
	store smbCredStore,
	req ftpDialRequest,
	cb ftpConnectCallbacks,
) (*ftpFS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store == nil {
		store = defaultFTPCredStore
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		return nil, errors.New("FTP host is required")
	}
	tlsMode := normalizeFTPTLSMode(req.TLSMode)
	port := req.Port
	if port <= 0 {
		port = defaultFTPPort(tlsMode)
	}
	alias := strings.TrimSpace(req.Alias)
	if alias == "" {
		alias = host
	}
	remotePath := strings.TrimSpace(req.RemotePath)
	username := strings.TrimSpace(req.Username)
	password := req.Password
	skipVerify := req.SkipTLSVerify
	saveCreds := req.SaveCreds

	// Look up saved credentials from ftp.json + OS keyring when connecting
	// via bookmark or without explicit password.
	var savedFound bool
	if !req.ExplicitAuth && password == "" {
		if saved, pw, ok := lookupSavedFTPCreds(configDir, store, alias, host); ok {
			savedFound = true
			if username == "" {
				username = saved.Username
			}
			password = pw
			if remotePath == "" {
				remotePath = saved.RemotePath
			}
		} else if username != "" && !isAnonymousFTPUser(username) {
			if pw, err := store.Get(ftpCredKey(host, port, username)); err == nil && pw != "" {
				savedFound = true
				password = pw
			}
		}
	}

	attemptConnect := func(usr, pw string) (*ftpFS, error) {
		fc, home, err := dialFTPConn(ctx, host, port, tlsMode, skipVerify, usr, pw)
		if err != nil {
			return nil, err
		}
		if remotePath != "" {
			cleanTarget := path.Clean("/" + remotePath)
			if code, _, cerr := fc.cmd("CWD %s", cleanTarget); cerr == nil && code == 250 {
				home = cleanTarget
			}
		}
		return newFTPFS(alias, host, port, tlsMode, skipVerify, usr, pw, home, fc), nil
	}

	ffs, err := attemptConnect(username, password)
	if err == nil {
		if saveCreds {
			if serr := persistFTPCreds(configDir, store, ftpHostEntry{
				Name:          alias,
				Host:          host,
				Port:          port,
				TLSMode:       tlsMode,
				SkipTLSVerify: skipVerify,
				Username:      username,
				RemotePath:    remotePath,
			}, password); serr != nil {
				ffs.saveWarn = serr.Error()
			}
		}
		return ffs, nil
	}

	if !isFTPAuthError(err) || cb.askCreds == nil {
		return nil, err
	}

	reason := "Authentication required for FTP access"
	if req.ExplicitAuth || savedFound {
		reason = "Login failed — enter username and password"
	}
	defUser := username
	if defUser == "" {
		defUser = currentOSUser()
	}

	for attempts := 0; attempts < 5; attempts++ {
		ans, perr := cb.askCreds(ctx, ftpCredsPromptInfo{
			Host:     host,
			Alias:    alias,
			Port:     port,
			TLSMode:  tlsMode,
			Username: defUser,
			Reason:   reason,
		})
		if perr != nil {
			return nil, perr
		}
		if !ans.OK {
			return nil, context.Canceled
		}
		username = strings.TrimSpace(ans.Username)
		password = ans.Password
		defUser = username

		ffs, err = attemptConnect(username, password)
		if err == nil {
			if ans.Save {
				if serr := persistFTPCreds(configDir, store, ftpHostEntry{
					Name:          alias,
					Host:          host,
					Port:          port,
					TLSMode:       tlsMode,
					SkipTLSVerify: skipVerify,
					Username:      username,
					RemotePath:    remotePath,
				}, password); serr != nil {
					ffs.saveWarn = serr.Error()
				}
			}
			return ffs, nil
		}
		if !isFTPAuthError(err) {
			return nil, err
		}
		reason = "Login failed — check username and password"
	}
	return nil, err
}
