package ui

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// --- Minimal Loopback FTP / FTPS Test Server ---

type testFTPServerOpts struct {
	root        string
	allowAnon   bool
	validUser   string
	validPass   string
	disableMLSD bool
	disableEPSV bool
	tlsConfig   *tls.Config
	implicitTLS bool
}

type testFTPServer struct {
	opts testFTPServerOpts
	ln   net.Listener
	wg   sync.WaitGroup
}

func makeTestTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
}

func startTestFTPServer(t *testing.T, opts testFTPServerOpts) (*testFTPServer, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.implicitTLS && opts.tlsConfig != nil {
		ln = tls.NewListener(ln, opts.tlsConfig)
	}
	srv := &testFTPServer{opts: opts, ln: ln}
	srv.wg.Add(1)
	go srv.serve()
	t.Cleanup(func() {
		_ = srv.ln.Close()
		srv.wg.Wait()
	})
	ta := ln.Addr().(*net.TCPAddr)
	return srv, ta.IP.String(), ta.Port
}

func (s *testFTPServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.handleConn(c)
		}(conn)
	}
}

func (s *testFTPServer) handleConn(conn net.Conn) {
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	writeLine := func(format string, args ...any) {
		fmt.Fprintf(rw, format+"\r\n", args...)
		_ = rw.Flush()
	}

	writeLine("220 test-ftpd ready")

	cwd := "/"
	var pendingUser string
	authed := false
	tlsActive := s.opts.implicitTLS
	protP := false
	var rnfrPath string
	var dataLn net.Listener
	closeDataLn := func() {
		if dataLn != nil {
			_ = dataLn.Close()
			dataLn = nil
		}
	}
	defer closeDataLn()

	resolve := func(arg string) (string, string) {
		var vp string
		if arg == "" {
			vp = cwd
		} else if strings.HasPrefix(arg, "/") {
			vp = path.Clean(arg)
		} else {
			vp = path.Clean(path.Join(cwd, arg))
		}
		rel := strings.TrimPrefix(vp, "/")
		full := filepath.Join(s.opts.root, filepath.FromSlash(rel))
		return vp, full
	}

	acceptData := func() (net.Conn, error) {
		if dataLn == nil {
			return nil, fmt.Errorf("no passive listener")
		}
		if tl, ok := dataLn.(*net.TCPListener); ok {
			_ = tl.SetDeadline(time.Now().Add(5 * time.Second))
		}
		dc, err := dataLn.Accept()
		closeDataLn()
		if err != nil {
			return nil, err
		}
		if tlsActive && protP && s.opts.tlsConfig != nil {
			tdc := tls.Server(dc, s.opts.tlsConfig)
			if err := tdc.Handshake(); err != nil {
				_ = dc.Close()
				return nil, err
			}
			return tdc, nil
		}
		return dc, nil
	}

	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)

		switch verb {
		case "AUTH":
			if strings.EqualFold(arg, "TLS") && s.opts.tlsConfig != nil {
				writeLine("234 Proceed with negotiation")
				tlsConn := tls.Server(conn, s.opts.tlsConfig)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				conn = tlsConn
				rw = bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
				tlsActive = true
			} else {
				writeLine("504 Unsupported AUTH")
			}

		case "PBSZ":
			writeLine("200 PBSZ=0")

		case "PROT":
			if strings.EqualFold(arg, "P") {
				protP = true
				writeLine("200 Protection level P")
			} else {
				protP = false
				writeLine("200 Protection level C")
			}

		case "USER":
			pendingUser = arg
			if s.opts.allowAnon && isAnonymousFTPUser(arg) {
				writeLine("331 Guest login ok, send password")
			} else {
				writeLine("331 Password required")
			}

		case "PASS":
			if s.opts.allowAnon && isAnonymousFTPUser(pendingUser) {
				authed = true
				writeLine("230 Anonymous logged in")
			} else if pendingUser == s.opts.validUser && arg == s.opts.validPass {
				authed = true
				writeLine("230 User logged in")
			} else {
				authed = false
				writeLine("530 Login incorrect")
			}

		case "QUIT":
			writeLine("221 Goodbye")
			return

		case "FEAT":
			writeLine("211-Features:")
			if !s.opts.disableMLSD {
				writeLine(" MLST type*;size*;modify*;unix.mode*;")
			}
			writeLine(" UTF8")
			writeLine(" MFMT")
			writeLine("211 End")

		case "OPTS":
			writeLine("200 OK")

		case "TYPE":
			writeLine("200 Type set to I")

		case "NOOP":
			writeLine("200 NOOP ok")

		case "PWD":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			writeLine("257 \"%s\" is current directory", cwd)

		case "CWD":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			vp, full := resolve(arg)
			if info, err := os.Stat(full); err == nil && info.IsDir() {
				cwd = vp
				writeLine("250 Directory changed to %s", cwd)
			} else {
				writeLine("550 Failed to change directory")
			}

		case "EPSV":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			if s.opts.disableEPSV {
				writeLine("502 EPSV disabled")
				continue
			}
			closeDataLn()
			dl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				writeLine("425 Can't open passive connection")
				continue
			}
			dataLn = dl
			p := dl.Addr().(*net.TCPAddr).Port
			writeLine("229 Entering Extended Passive Mode (|||%d|)", p)

		case "PASV":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			closeDataLn()
			dl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				writeLine("425 Can't open passive connection")
				continue
			}
			dataLn = dl
			p := dl.Addr().(*net.TCPAddr).Port
			writeLine("227 Entering Passive Mode (127,0,0,1,%d,%d)", p/256, p%256)

		case "MLST":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			if s.opts.disableMLSD {
				writeLine("502 MLST disabled")
				continue
			}
			vp, full := resolve(arg)
			info, err := os.Lstat(full)
			if err != nil {
				writeLine("550 Not found")
				continue
			}
			writeLine("250-Listing %s", vp)
			writeLine(" %s", formatTestMLSD(info, info.Name()))
			writeLine("250 End")

		case "MLSD":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			if s.opts.disableMLSD {
				writeLine("502 MLSD disabled")
				continue
			}
			_, full := resolve(arg)
			entries, err := os.ReadDir(full)
			if err != nil {
				writeLine("550 Failed to open directory")
				continue
			}
			writeLine("150 Opening MLSD data connection")
			dc, err := acceptData()
			if err != nil {
				writeLine("425 Data connection failed")
				continue
			}
			for _, de := range entries {
				if info, ierr := de.Info(); ierr == nil {
					fmt.Fprintf(dc, "%s\r\n", formatTestMLSD(info, info.Name()))
				}
			}
			_ = dc.Close()
			writeLine("226 Transfer complete")

		case "LIST":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			entries, err := os.ReadDir(full)
			if err != nil {
				writeLine("550 Failed to open directory")
				continue
			}
			writeLine("150 Opening LIST data connection")
			dc, err := acceptData()
			if err != nil {
				writeLine("425 Data connection failed")
				continue
			}
			for _, de := range entries {
				if info, ierr := de.Info(); ierr == nil {
					mode := formatMode(info.Mode(), false)
					ts := info.ModTime().UTC().Format("Jan 02 15:04")
					fmt.Fprintf(dc, "%s 1 user group %d %s %s\r\n", mode, info.Size(), ts, info.Name())
				}
			}
			_ = dc.Close()
			writeLine("226 Transfer complete")

		case "RETR":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			f, err := os.Open(full)
			if err != nil {
				writeLine("550 File not found")
				continue
			}
			writeLine("150 Opening binary data connection")
			dc, err := acceptData()
			if err != nil {
				_ = f.Close()
				writeLine("425 Data connection failed")
				continue
			}
			_, cerr := io.Copy(dc, f)
			_ = f.Close()
			_ = dc.Close()
			if cerr != nil {
				writeLine("426 Connection closed; transfer aborted")
			} else {
				writeLine("226 Transfer complete")
			}

		case "STOR", "APPE":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			if verb == "APPE" {
				flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
			}
			f, err := os.OpenFile(full, flags, 0o644)
			if err != nil {
				writeLine("550 Cannot open file for write")
				continue
			}
			writeLine("150 Ok to send data")
			dc, err := acceptData()
			if err != nil {
				_ = f.Close()
				writeLine("425 Data connection failed")
				continue
			}
			_, cerr := io.Copy(f, dc)
			_ = dc.Close()
			_ = f.Close()
			if cerr != nil {
				writeLine("426 Write aborted")
			} else {
				writeLine("226 Transfer complete")
			}

		case "MKD":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			vp, full := resolve(arg)
			if err := os.Mkdir(full, 0o755); err != nil {
				writeLine("550 Create directory failed")
			} else {
				writeLine("257 \"%s\" created", vp)
			}

		case "RMD":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			if err := os.Remove(full); err != nil {
				writeLine("550 Remove directory failed")
			} else {
				writeLine("250 Directory removed")
			}

		case "DELE":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			if info, err := os.Lstat(full); err != nil || info.IsDir() {
				writeLine("550 Delete failed")
			} else if err := os.Remove(full); err != nil {
				writeLine("550 Delete failed")
			} else {
				writeLine("250 File deleted")
			}

		case "RNFR":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			_, full := resolve(arg)
			if _, err := os.Lstat(full); err != nil {
				writeLine("550 Source not found")
			} else {
				rnfrPath = full
				writeLine("350 Ready for RNTO")
			}

		case "RNTO":
			if !authed || rnfrPath == "" {
				writeLine("503 Bad sequence")
				continue
			}
			_, full := resolve(arg)
			err := os.Rename(rnfrPath, full)
			rnfrPath = ""
			if err != nil {
				writeLine("550 Rename failed")
			} else {
				writeLine("250 Rename successful")
			}

		case "MFMT":
			if !authed {
				writeLine("530 Not logged in")
				continue
			}
			ts, target, ok := strings.Cut(arg, " ")
			if !ok {
				writeLine("501 Syntax error")
				continue
			}
			tm, ok := parseFTPTime(ts)
			if !ok {
				writeLine("501 Bad timestamp")
				continue
			}
			_, full := resolve(target)
			if err := os.Chtimes(full, tm, tm); err != nil {
				writeLine("550 MFMT failed")
			} else {
				writeLine("213 Modify=%s; %s", ts, target)
			}

		default:
			writeLine("502 Command not implemented")
		}
	}
}

func formatTestMLSD(info os.FileInfo, name string) string {
	typ := "file"
	if info.IsDir() {
		typ = "dir"
	} else if info.Mode()&os.ModeSymlink != 0 {
		typ = "OS.unix=symlink"
	}
	return fmt.Sprintf("type=%s;size=%d;modify=%s;unix.mode=%04o; %s",
		typ, info.Size(), info.ModTime().UTC().Format("20060102150405"), info.Mode().Perm(), name)
}

// --- Unit Tests for FTP Parsers & Config ---

func TestFTPParsersAndHostSpec(t *testing.T) {
	// MLSD lines (files, dirs, spaces in name, cdir/pdir skipped).
	if _, ok := parseMLSDLine("type=cdir;modify=20261227120000; .", false); ok {
		t.Fatal("cdir should be skipped in MLSD")
	}
	fi, ok := parseMLSDLine("type=file;size=1234;modify=20261227153045;unix.mode=0755; my report final.txt", false)
	if !ok || fi.name != "my report final.txt" || fi.size != 1234 || fi.isDir || fi.mode.Perm() != 0o755 {
		t.Fatalf("MLSD file parse = %+v, ok=%v", fi, ok)
	}
	if fi.modTime.Year() != 2026 || fi.modTime.Month() != time.December || fi.modTime.Day() != 27 {
		t.Fatalf("MLSD modTime = %v", fi.modTime)
	}

	// Unix LIST lines (dir, symlink, file with spaces, group-less line).
	now := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)
	dirLine, ok := parseLISTLine("drwxr-xr-x 2 root wheel 4096 Dec 20 10:15 Public Folder", now)
	if !ok || !dirLine.isDir || dirLine.name != "Public Folder" || dirLine.mode.Perm() != 0o755 {
		t.Fatalf("Unix LIST dir = %+v, ok=%v", dirLine, ok)
	}
	symLine, ok := parseLISTLine("lrwxrwxrwx 1 user group 11 Jan 05  2025 current -> release-1.0", now)
	if !ok || symLine.name != "current" || symLine.linkTarget != "release-1.0" || symLine.mode&os.ModeSymlink == 0 {
		t.Fatalf("Unix LIST symlink = %+v, ok=%v", symLine, ok)
	}
	noGroup, ok := parseLISTLine("-rw-r--r-- 1 ftp 9876543210 Mar 14  2026 big.iso", now)
	if !ok || noGroup.name != "big.iso" || noGroup.size != 9876543210 {
		t.Fatalf("Unix LIST group-less 64-bit size = %+v, ok=%v", noGroup, ok)
	}

	// DOS/IIS LIST lines.
	dosDir, ok := parseLISTLine("12-27-26  03:45PM       <DIR>          Program Files", now)
	if !ok || !dosDir.isDir || dosDir.name != "Program Files" {
		t.Fatalf("DOS LIST dir = %+v, ok=%v", dosDir, ok)
	}
	dosFile, ok := parseLISTLine("12-27-26  09:10AM                54321 readme v2.txt", now)
	if !ok || dosFile.isDir || dosFile.size != 54321 || dosFile.name != "readme v2.txt" {
		t.Fatalf("DOS LIST file = %+v, ok=%v", dosFile, ok)
	}

	// EPSV / PASV / PWD parsers.
	if p, err := parseEPSVPort("Entering Extended Passive Mode (|||41234|)"); err != nil || p != 41234 {
		t.Fatalf("parseEPSVPort = %d, %v", p, err)
	}
	if ip, p, err := parsePASVAddr("Entering Passive Mode (192,168,1,50,195,80)"); err != nil || ip != "192.168.1.50" || p != 50000 {
		t.Fatalf("parsePASVAddr = %s:%d, %v", ip, p, err)
	}
	if pwd := parseFTPQuotedPath(`"/pub/my ""quoted"" dir" is current directory`); pwd != `/pub/my "quoted" dir` {
		t.Fatalf("parseFTPQuotedPath = %q", pwd)
	}

	// Host spec URL parsing.
	h, u, rp, port, tlsMode := parseFTPHostSpec("ftps://alice@files.example.com:2121/pub/docs", "", "", 21, ftpTLSPlain)
	if h != "files.example.com" || u != "alice" || rp != "/pub/docs" || port != 2121 || tlsMode != ftpTLSExplicit {
		t.Fatalf("parseFTPHostSpec = (%q, %q, %q, %d, %q)", h, u, rp, port, tlsMode)
	}
}

func TestFTPBookmarkAndKeyringStrictPersistence(t *testing.T) {
	cfgDir := t.TempDir()
	store := newMockCredStore()

	entry := ftpHostEntry{
		Name:       "archive-mirror",
		Host:       "ftp.example.internal",
		Port:       2121,
		TLSMode:    ftpTLSExplicit,
		Username:   "deploy",
		RemotePath: "/releases",
	}
	secret := "s3cr3t-ftp-pass"
	if err := persistFTPCreds(cfgDir, store, entry, secret); err != nil {
		t.Fatalf("persistFTPCreds: %v", err)
	}

	// Verify ftp.json is 0600 and NEVER contains the password.
	raw, err := os.ReadFile(filepath.Join(cfgDir, ftpConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("SECURITY VIOLATION: FTP password leaked into ftp.json")
	}
	if info, err := os.Stat(filepath.Join(cfgDir, ftpConfigFileName)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ftp.json mode = %v, want 0600", info.Mode().Perm())
	}

	loaded, pw, ok := lookupSavedFTPCreds(cfgDir, store, "archive-mirror")
	if !ok || loaded.Host != "ftp.example.internal" || loaded.Port != 2121 || loaded.TLSMode != ftpTLSExplicit || loaded.RemotePath != "/releases" || pw != secret {
		t.Fatalf("lookupSavedFTPCreds = (%+v, %q, %v)", loaded, pw, ok)
	}

	// Keyring error surfaces cleanly without writing password to disk.
	store.setErr = os.ErrPermission
	if err := persistFTPCreds(cfgDir, store, entry, "new-secret"); err == nil {
		t.Fatal("expected error when keyring Set fails")
	}
}

// --- Live Loopback FTP & FTPS VFS Integration Tests ---

func TestFTPLiveVFSAndCrossFSOps(t *testing.T) {
	ftpRoot := t.TempDir()
	localDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(ftpRoot, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ftpRoot, "docs", "note.txt"), []byte("hello from ftp\nline two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "upload.txt"), []byte("uploaded payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, host, port := startTestFTPServer(t, testFTPServerOpts{
		root:      ftpRoot,
		allowAnon: true,
	})

	ffs, err := dialFTP(context.Background(), t.TempDir(), newMockCredStore(), ftpDialRequest{
		Alias:   "local-ftp",
		Host:    host,
		Port:    port,
		TLSMode: ftpTLSPlain,
	}, ftpConnectCallbacks{})
	if err != nil {
		t.Fatalf("dialFTP: %v", err)
	}
	defer ffs.Close()

	if ffs.displayPrefix() != "ftp://local-ftp" {
		t.Fatalf("displayPrefix = %q, want ftp://local-ftp", ffs.displayPrefix())
	}

	// Copy local -> FTP (F5 upload).
	if _, err := copyBetween(context.Background(), hostFS, filepath.Join(localDir, "upload.txt"), ffs, "/upload.txt", copyOpts{mode: owOverwrite}); err != nil {
		t.Fatalf("upload copyBetween: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ftpRoot, "upload.txt"))
	if err != nil || string(got) != "uploaded payload" {
		t.Fatalf("uploaded content = %q, err=%v", got, err)
	}

	// Append local -> FTP (APPE).
	if _, err := copyBetween(context.Background(), hostFS, filepath.Join(localDir, "upload.txt"), ffs, "/upload.txt", copyOpts{mode: owAppend}); err != nil {
		t.Fatalf("append copyBetween: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(ftpRoot, "upload.txt"))
	if string(got) != "uploaded payloaduploaded payload" {
		t.Fatalf("appended content = %q", got)
	}

	// Same-server FTP -> FTP copy (exercises auxiliary connection so RETR+STOR don't deadlock).
	if _, err := copyBetween(context.Background(), ffs, "/docs/note.txt", ffs, "/docs/note-copy.txt", copyOpts{mode: owOverwrite}); err != nil {
		t.Fatalf("same-server FTP->FTP copy: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(ftpRoot, "docs", "note-copy.txt"))
	if err != nil || string(got) != "hello from ftp\nline two\n" {
		t.Fatalf("same-server copy = %q, err=%v", got, err)
	}

	// Download FTP -> local.
	dlDst := filepath.Join(localDir, "note-dl.txt")
	if _, err := copyBetween(context.Background(), ffs, "/docs/note.txt", hostFS, dlDst, copyOpts{mode: owOverwrite}); err != nil {
		t.Fatalf("download copyBetween: %v", err)
	}
	got, _ = os.ReadFile(dlDst)
	if string(got) != "hello from ftp\nline two\n" {
		t.Fatalf("downloaded content = %q", got)
	}

	// Mkdir, Rename, and recursive Delete.
	if err := ffs.Mkdir("/sub", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := ffs.Rename("/docs/note-copy.txt", "/sub/moved.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ftpRoot, "sub", "moved.txt")); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	if err := removeBetween(context.Background(), ffs, "/sub"); err != nil {
		t.Fatalf("removeBetween: %v", err)
	}
	if _, err := ffs.Lstat("/sub"); !os.IsNotExist(err) {
		t.Fatalf("Lstat deleted /sub err = %v, want ErrNotExist", err)
	}

	// Early-close partial read (simulates F3 1 MiB cap or Alt+F7 sniff) must keep control conn usable.
	bigData := bytes.Repeat([]byte("ABCDEFGH"), 256*1024) // 2 MiB
	if err := os.WriteFile(filepath.Join(ftpRoot, "big.bin"), bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	rc, err := ffs.Open("/big.bin")
	if err != nil {
		t.Fatalf("Open big.bin: %v", err)
	}
	head := make([]byte, 64)
	if _, err := io.ReadFull(rc, head); err != nil {
		t.Fatalf("ReadFull head: %v", err)
	}
	_ = rc.Close()

	// Subsequent ReadDir must still succeed cleanly on the session.
	if items, err := ffs.ReadDir("/"); err != nil || len(items) == 0 {
		t.Fatalf("ReadDir after early-close failed: items=%d err=%v", len(items), err)
	}
}

func TestFTPLiveFallbackLISTAndPASV(t *testing.T) {
	ftpRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(ftpRoot, "legacy file.txt"), []byte("classic list"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, host, port := startTestFTPServer(t, testFTPServerOpts{
		root:        ftpRoot,
		allowAnon:   true,
		disableMLSD: true,
		disableEPSV: true,
	})

	ffs, err := dialFTP(context.Background(), t.TempDir(), newMockCredStore(), ftpDialRequest{
		Alias:   "legacy",
		Host:    host,
		Port:    port,
		TLSMode: ftpTLSPlain,
	}, ftpConnectCallbacks{})
	if err != nil {
		t.Fatalf("dialFTP legacy: %v", err)
	}
	defer ffs.Close()

	entries, err := ffs.ReadDir("/")
	if err != nil {
		t.Fatalf("LIST ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "legacy file.txt" || entries[0].Size() != 12 {
		t.Fatalf("LIST entries = %+v", entries)
	}

	rc, err := ffs.Open("/legacy file.txt")
	if err != nil {
		t.Fatalf("PASV Open: %v", err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "classic list" {
		t.Fatalf("PASV read = %q, err=%v", data, err)
	}
}

func TestFTPSLiveExplicitAndImplicitTLS(t *testing.T) {
	tlsCfg := makeTestTLSConfig(t)

	for _, tc := range []struct {
		name        string
		tlsMode     string
		implicitTLS bool
	}{
		{"explicit-ftps", ftpTLSExplicit, false},
		{"implicit-ftps", ftpTLSImplicit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ftpRoot := t.TempDir()
			if err := os.WriteFile(filepath.Join(ftpRoot, "secret.txt"), []byte("encrypted payload"), 0o644); err != nil {
				t.Fatal(err)
			}

			_, host, port := startTestFTPServer(t, testFTPServerOpts{
				root:        ftpRoot,
				validUser:   "tlsuser",
				validPass:   "tlspass",
				tlsConfig:   tlsCfg,
				implicitTLS: tc.implicitTLS,
			})

			ffs, err := dialFTP(context.Background(), t.TempDir(), newMockCredStore(), ftpDialRequest{
				Alias:         tc.name,
				Host:          host,
				Port:          port,
				TLSMode:       tc.tlsMode,
				SkipTLSVerify: true,
				Username:      "tlsuser",
				Password:      "tlspass",
				ExplicitAuth:  true,
			}, ftpConnectCallbacks{})
			if err != nil {
				t.Fatalf("dialFTP %s: %v", tc.name, err)
			}
			defer ffs.Close()

			if ffs.displayPrefix() != "ftps://"+tc.name {
				t.Fatalf("displayPrefix = %q, want ftps://%s", ffs.displayPrefix(), tc.name)
			}

			rc, err := ffs.Open("/secret.txt")
			if err != nil {
				t.Fatalf("Open over FTPS: %v", err)
			}
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || string(got) != "encrypted payload" {
				t.Fatalf("FTPS read = %q, err=%v", got, err)
			}
		})
	}
}

// --- Full TUI / Menu / Dialog / Viewer / Search / Disconnect Tests ---

func TestFTPMenusQuickConnectAuthAndPanelLifecycle(t *testing.T) {
	ftpRoot := t.TempDir()
	localDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(ftpRoot, "pub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ftpRoot, "pub", "hello.txt"), []byte("ftp viewer test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, host, port := startTestFTPServer(t, testFTPServerOpts{
		root:      ftpRoot,
		validUser: "ftpadmin",
		validPass: "letmein",
	})

	cfgDir := t.TempDir()
	store := newMockCredStore()
	m := NewModelWithDirs(localDir, localDir).(*model)
	m.ftpConfigDir = cfgDir
	m.ftpCreds = store
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})

	// 1) F9 -> Connections (group 3) -> hotkey 'f' (FTP submenu) -> hotkey 'q' (Quick Connect).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	if menuGroups[m.menu.barIdx].title != "Connections" {
		t.Fatalf("barIdx = %d (%s), want Connections", m.menu.barIdx, menuGroups[m.menu.barIdx].title)
	}
	drive(m, keyRune('f'))
	if !m.menu.subOpen || len(m.menu.subItems) == 0 {
		t.Fatal("FTP submenu did not open")
	}
	if !strings.Contains(stripSGR(m.View()), "Quick Connect (FTP)...") {
		t.Fatalf("FTP submenu missing Quick Connect item:\n%s", stripSGR(m.View()))
	}
	drive(m, keyRune('q'))
	if m.pop == nil || m.pop.kind != popFTPQuickConnect || m.pop.fqc == nil {
		t.Fatalf("pop = %+v, want popFTPQuickConnect", m.pop)
	}

	// Check 80x24 layout geometry of Quick Connect (FTP) dialog.
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	qcLines := strings.Split(m.View(), "\n")
	if len(qcLines) != 24 {
		t.Fatalf("Quick Connect (FTP) view lines = %d, want 24", len(qcLines))
	}
	for i, ln := range qcLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Quick Connect (FTP) row %d width = %d, want 80", i, vw)
		}
	}

	// Verify TLS cycle automatically flips default port 21 -> 990 -> 21.
	fqc := m.pop.fqc
	fqc.focus = fqcFocusTLS
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Explicit TLS (still 21)
	if string(fqc.port) != "21" || ftpTLSModes[fqc.tlsIdx] != ftpTLSExplicit {
		t.Fatalf("after Explicit TLS: port=%q mode=%q", string(fqc.port), ftpTLSModes[fqc.tlsIdx])
	}
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Implicit TLS -> port 990
	if string(fqc.port) != "990" || ftpTLSModes[fqc.tlsIdx] != ftpTLSImplicit {
		t.Fatalf("after Implicit TLS: port=%q mode=%q", string(fqc.port), ftpTLSModes[fqc.tlsIdx])
	}
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Back to Plain -> port 21
	if string(fqc.port) != "21" || ftpTLSModes[fqc.tlsIdx] != ftpTLSPlain {
		t.Fatalf("back to Plain: port=%q mode=%q", string(fqc.port), ftpTLSModes[fqc.tlsIdx])
	}

	// Fill Quick Connect without credentials -> server returns 530 -> interactive FTP Credentials popup!
	fqc.name = []rune("my-ftp")
	fqc.host = []rune(host)
	fqc.port = []rune(fmt.Sprintf("%d", port))
	fqc.focus = fqcFocusHost
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})

	if m.pop == nil || m.pop.kind != popFTPCreds || m.pop.fc == nil {
		t.Fatalf("expected popFTPCreds after 530, got pop=%+v msg=%q", m.pop, m.message)
	}

	// Check 80x24 layout geometry of FTP Credentials dialog.
	credsLines := strings.Split(m.View(), "\n")
	if len(credsLines) != 24 {
		t.Fatalf("FTP Credentials view lines = %d, want 24", len(credsLines))
	}
	for i, ln := range credsLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("FTP Credentials row %d width = %d, want 80", i, vw)
		}
	}

	// Submit valid credentials + Save to keyring.
	m.pop.fc.user = []rune("ftpadmin")
	m.pop.fc.pass = []rune("letmein")
	m.pop.fc.save = true
	m.pop.fc.focus = fcFocusPass
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})

	if m.panels[0].ftp == nil {
		t.Fatalf("panel 0 not connected to FTP; msg=%q pop=%+v", m.message, m.pop)
	}
	if m.panels[0].displayPath() != "ftp://my-ftp:/" {
		t.Fatalf("displayPath = %q, want ftp://my-ftp:/", m.panels[0].displayPath())
	}
	if m.windowTitle() != "ftp://my-ftp:/" {
		t.Fatalf("windowTitle = %q, want ftp://my-ftp:/", m.windowTitle())
	}

	// Enter /pub directory, view hello.txt with F3, edit & save with F4!
	selectEntry(t, m, "pub")
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.panels[0].displayPath() != "ftp://my-ftp:/pub" {
		t.Fatalf("after entering pub: displayPath = %q", m.panels[0].displayPath())
	}

	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF4))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("F4 did not open editor on FTP file; msg=%q", m.message)
	}
	drive(m, keyRune('!'))
	drive(m, keyType(tea.KeyCtrlS))
	drive(m, keyType(tea.KeyEsc))

	savedBytes, err := os.ReadFile(filepath.Join(ftpRoot, "pub", "hello.txt"))
	if err != nil || !strings.HasPrefix(string(savedBytes), "!ftp viewer test") {
		t.Fatalf("F4 save back to FTP failed: %q, err=%v", savedBytes, err)
	}

	// Built-in `cd /` works on FTP panel.
	m.executeBuiltinCD("/", true)
	if m.panels[0].path != "/" {
		t.Fatalf("cd / on FTP panel left path = %q", m.panels[0].path)
	}

	// Disconnect via Connections -> Disconnect returns to localDir.
	m.disconnectActivePanel()
	if m.panels[0].ftp != nil || m.panels[0].path != localDir {
		t.Fatalf("after disconnect: ftp=%v path=%q want localDir=%q", m.panels[0].ftp, m.panels[0].path, localDir)
	}

	// Reconnect directly from the saved bookmark in Connections -> FTP submenu
	// without prompting for credentials again!
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('f'))
	// Submenu: [0] Quick Connect, [1] sep, [2] my-ftp
	drive(m, tea.KeyMsg{Type: tea.KeyDown})
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})

	if m.pop != nil {
		t.Fatalf("saved bookmark should reconnect without prompting; pop=%+v", m.pop)
	}
	if m.panels[0].ftp == nil || m.panels[0].displayPath() != "ftp://my-ftp:/" {
		t.Fatalf("bookmark reconnect failed: ftp=%v path=%q msg=%q", m.panels[0].ftp, m.panels[0].displayPath(), m.message)
	}
	m.closeAllRemotes()
}

func TestFTPQuickConnectMouseAndErrorPopup(t *testing.T) {
	m := NewModel(t.TempDir()).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.openFTPQuickConnectDialog()

	// Click the TLS row and Skip TLS Verify checkbox via mouse.
	_, _, hit := m.buildFTPQuickConnectBoxLayout(m.pop, 80)
	top := max(0, (24-hit.outerH)/2)
	left := max(0, (80-hit.outerW)/2)

	for _, fr := range hit.formRows {
		if fr.focus == fqcFocusTLS || fr.focus == fqcFocusSkipVerify || fr.focus == fqcFocusSave {
			m.Update(tea.MouseMsg{
				X:      left + 5,
				Y:      top + fr.boxRow,
				Action: tea.MouseActionPress,
				Button: tea.MouseButtonLeft,
			})
		}
	}
	if ftpTLSModes[m.pop.fqc.tlsIdx] != ftpTLSExplicit || !m.pop.fqc.skipVerify || !m.pop.fqc.save {
		t.Fatalf("mouse clicks on FTP Quick Connect did not toggle controls: tls=%s skip=%v save=%v",
			ftpTLSModes[m.pop.fqc.tlsIdx], m.pop.fqc.skipVerify, m.pop.fqc.save)
	}

	// Failed FTP connection raises red DN Error dialog popup.
	m.closePopup()
	m.ftpDial = func(_ context.Context, _ string, _ smbCredStore, _ ftpDialRequest, _ ftpConnectCallbacks) (*ftpFS, error) {
		return nil, fmt.Errorf("dial tcp: connection refused")
	}
	cmd := m.startFTPConnect(ftpDialRequest{Host: "127.0.0.1", Port: 1})
	for cmd != nil {
		msg := cmd()
		if msg == nil {
			break
		}
		_, cmd = m.Update(msg)
	}
	if m.pop == nil || m.pop.kind != popInfo || !m.pop.danger || m.pop.title != "FTP Connection Error" {
		t.Fatalf("expected red FTP Connection Error popup, got %+v", m.pop)
	}
}
