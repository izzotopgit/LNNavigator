package ui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// generateTestKeyPair creates an Ed25519 SSH keypair (optionally
// encrypted with passphrase) and writes the private key + .pub file
// into dir/name.
func generateTestKeyPair(t *testing.T, dir, name, passphrase string) (privPath string, pubKey ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	privPath = filepath.Join(dir, name)
	if err := os.WriteFile(privPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write private key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh.NewPublicKey: %v", err)
	}
	if err := os.WriteFile(privPath+".pub", ssh.MarshalAuthorizedKey(sshPub), 0o644); err != nil {
		t.Fatalf("write pub key: %v", err)
	}
	return privPath, sshPub
}

// testSFTPServer is a real in-process SSH + SFTP server listening on
// 127.0.0.1:<ephemeral> and serving files from rootDir.
type testSFTPServer struct {
	addr     string
	host     string
	port     int
	rootDir  string
	hostKey  ssh.Signer
	listener net.Listener
	passMu   sync.Mutex
	wantPass string
	wg       sync.WaitGroup
}

func (s *testSFTPServer) setPassword(p string) {
	s.passMu.Lock()
	s.wantPass = p
	s.passMu.Unlock()
}

func startTestSFTPServer(t *testing.T, rootDir, wantUser, wantPass string, allowedKeys ...ssh.PublicKey) *testSFTPServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	return startTestSFTPServerWithHostKey(t, rootDir, wantUser, wantPass, hostSigner, allowedKeys...)
}

func startTestSFTPServerWithHostKey(t *testing.T, rootDir, wantUser, wantPass string, hostSigner ssh.Signer, allowedKeys ...ssh.PublicKey) *testSFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(pStr)

	srv := &testSFTPServer{
		addr:     ln.Addr().String(),
		host:     h,
		port:     port,
		rootDir:  rootDir,
		hostKey:  hostSigner,
		listener: ln,
		wantPass: wantPass,
	}
	cfg := &ssh.ServerConfig{}
	if wantPass != "" {
		cfg.PasswordCallback = func(conn ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			srv.passMu.Lock()
			curPass := srv.wantPass
			srv.passMu.Unlock()
			if conn.User() == wantUser && string(pass) == curPass {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid credentials")
		}
	}
	if len(allowedKeys) > 0 {
		cfg.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != wantUser {
				return nil, errors.New("wrong user")
			}
			got := string(key.Marshal())
			for _, ak := range allowedKeys {
				if got == string(ak.Marshal()) {
					return &ssh.Permissions{}, nil
				}
			}
			return nil, errors.New("key not authorized")
		}
	}
	cfg.AddHostKey(hostSigner)

	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.wg.Add(1)
			go func(c net.Conn) {
				defer srv.wg.Done()
				defer c.Close()
				sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unknown channel type")
						continue
					}
					ch, requests, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func(in <-chan *ssh.Request) {
						for req := range in {
							ok := false
							if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
								ok = true
							}
							_ = req.Reply(ok, nil)
						}
					}(requests)

					sftpSrv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(rootDir))
					if err != nil {
						_ = ch.Close()
						continue
					}
					_ = sftpSrv.Serve()
					_ = sftpSrv.Close()
				}
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func TestSSHConfigParsingSavingAndKeyScanning(t *testing.T) {
	sshDir := t.TempDir()
	incDir := filepath.Join(sshDir, "conf.d")
	if err := os.MkdirAll(incDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Generate two real private keys and some non-key noise files.
	keyA, _ := generateTestKeyPair(t, sshDir, "id_ed25519", "")
	keyB, _ := generateTestKeyPair(t, sshDir, "work_key", "secretpass")
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte("example.com ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "authorized_keys"), []byte("ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "notes.txt"), []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Included config file.
	incCfg := `
Host prod-db
    HostName 10.20.0.5
    User postgres
    Port 2222
    IdentityFile work_key
`
	if err := os.WriteFile(filepath.Join(incDir, "prod.conf"), []byte(incCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Main ~/.ssh/config with Include, wildcard inheritance, and concrete hosts.
	mainCfg := `
Include conf.d/*.conf

Host web-1
    HostName 192.168.10.1
    User deploy

Host shared-box
    HostName 10.0.0.1
    User olduser

Host *.prod !skip.prod
    User prodadmin
    Port 2200

Host app.prod
    HostName %h.internal

Host *
    User fallback
    IdentityFile id_ed25519
`
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(mainCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Save two entries into lnn_config (one new, one overriding shared-box).
	if err := saveSSHHost(sshDir, sshHostEntry{
		Name:          "lnn-box",
		HostName:      "10.1.2.3",
		User:          "sergey",
		Port:          2202,
		IdentityFiles: []string{keyA},
	}); err != nil {
		t.Fatalf("saveSSHHost lnn-box: %v", err)
	}
	if err := saveSSHHost(sshDir, sshHostEntry{
		Name:     "shared-box",
		HostName: "10.0.0.99",
		User:     "newuser",
		Port:     22,
	}); err != nil {
		t.Fatalf("saveSSHHost shared-box: %v", err)
	}
	// Update lnn-box in place — should replace rather than duplicate.
	if err := saveSSHHost(sshDir, sshHostEntry{
		Name:          "lnn-box",
		HostName:      "10.1.2.4",
		User:          "sergey",
		Port:          2222,
		IdentityFiles: []string{keyA},
	}); err != nil {
		t.Fatalf("update saveSSHHost lnn-box: %v", err)
	}

	// Verify lnn_config file permissions are 0600.
	info, err := os.Stat(filepath.Join(sshDir, lnnSSHConfigName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lnn_config perm = %o, want 0600", info.Mode().Perm())
	}

	hosts := loadSSHHosts(sshDir)
	byName := make(map[string]sshHostEntry)
	for _, h := range hosts {
		byName[h.Name] = h
	}
	// Should exclude wildcard "Host *" and "Host *.prod !skip.prod", and deduplicate shared-box + lnn-box.
	wantOrder := []string{"lnn-box", "shared-box", "prod-db", "web-1", "app.prod"}
	if len(hosts) != len(wantOrder) {
		t.Fatalf("got %d hosts %+v, want %v", len(hosts), hosts, wantOrder)
	}
	for i, w := range wantOrder {
		if hosts[i].Name != w {
			t.Errorf("hosts[%d].Name = %q, want %q", i, hosts[i].Name, w)
		}
	}

	if h := byName["lnn-box"]; h.HostName != "10.1.2.4" || h.Port != 2222 || h.Source != "lnn" {
		t.Errorf("lnn-box = %+v", h)
	}
	if h := byName["shared-box"]; h.HostName != "10.0.0.99" || h.User != "newuser" || h.Source != "lnn" {
		t.Errorf("shared-box override = %+v", h)
	}
	if h := byName["prod-db"]; h.HostName != "10.20.0.5" || h.User != "postgres" || h.Port != 2222 || len(h.IdentityFiles) == 0 || h.IdentityFiles[0] != keyB {
		t.Errorf("prod-db = %+v (want key %s)", h, keyB)
	}
	if h := byName["app.prod"]; h.HostName != "app.prod.internal" || h.User != "prodadmin" || h.Port != 2200 {
		t.Errorf("app.prod = %+v", h)
	}

	// Key scanner should find only the two private keys (sorted), not .pub or config/known_hosts.
	keys := listSSHKeys(sshDir)
	if len(keys) != 2 || keys[0] != "id_ed25519" || keys[1] != "work_key" {
		t.Fatalf("listSSHKeys = %v, want [id_ed25519 work_key]", keys)
	}

	// Quick host spec parsing.
	h, u, p := parseQuickHostSpec("admin@10.0.0.5:2222", "", 22)
	if h != "10.0.0.5" || u != "admin" || p != 2222 {
		t.Errorf("parseQuickHostSpec = (%q, %q, %d)", h, u, p)
	}
	h, u, p = parseQuickHostSpec("[::1]:2200", "root", 22)
	if h != "::1" || u != "root" || p != 2200 {
		t.Errorf("parseQuickHostSpec ipv6 = (%q, %q, %d)", h, u, p)
	}
}

func TestConnectionsMenuAndQuickConnectDialog(t *testing.T) {
	sshDir := t.TempDir()
	generateTestKeyPair(t, sshDir, "alpha_key", "")
	generateTestKeyPair(t, sshDir, "zeta_key", "")
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host staging\n    HostName 10.10.0.1\n    User ubuntu\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModel(t.TempDir()).(*model)
	m.sshDir = sshDir
	var dialed sshConnectRequest
	m.sshDial = func(_ context.Context, _ string, req sshConnectRequest, _ sshConnectCallbacks) (*remoteFS, error) {
		dialed = req
		return nil, errors.New("stub dial stopped")
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Open F9 -> navigate right 3 times to Connections (0:File, 1:Panel, 2:Ops, 3:Connections).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	if m.menu == nil || menuGroups[m.menu.barIdx].title != "Connections" {
		t.Fatalf("expected Connections menu, got %+v", m.menu)
	}
	// First item must be SSH with submenu indicator.
	plain := stripSGR(m.View())
	if !strings.Contains(plain, "SSH") || !strings.Contains(plain, menuSubArrow) {
		t.Fatalf("Connections dropdown missing SSH submenu indicator:\n%s", plain)
	}

	// First click (Enter) on SSH expands the cascading submenu.
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("Enter on SSH did not open cascading submenu")
	}
	if len(m.menu.subItems) != 3 { // Quick Connect, sep, staging
		t.Fatalf("subItems len = %d, want 3: %+v", len(m.menu.subItems), m.menu.subItems)
	}
	if m.menu.subItems[0].label != "Quick Connect..." || m.menu.subItems[2].label != "staging" {
		t.Fatalf("unexpected subItems: %+v", m.menu.subItems)
	}

	// Verify exact 80-col width with cascading submenu open.
	lines := strings.Split(m.View(), "\n")
	if len(lines) != 24 {
		t.Fatalf("submenu view height = %d, want 24", len(lines))
	}
	for i, ln := range lines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("submenu row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}

	// Esc collapses submenu back to Connections without closing menu.
	drive(m, keyType(tea.KeyEsc))
	if m.menu == nil || m.menu.subOpen {
		t.Fatal("Esc should collapse submenu back to Connections")
	}

	// Re-open SSH submenu via hotkey 's' and press Enter on Quick Connect...
	drive(m, keyRune('s'))
	if !m.menu.subOpen {
		t.Fatal("hotkey 's' should open SSH submenu")
	}
	drive(m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.menu != nil {
		t.Fatal("menu should close after activating Quick Connect")
	}
	if m.pop == nil || m.pop.kind != popQuickConnect || m.pop.qc == nil {
		t.Fatalf("Quick Connect dialog not opened: %+v", m.pop)
	}
	qc := m.pop.qc
	if len(qc.keys) != 3 || qc.keys[0] != qcNoKeyLabel || qc.keys[1] != "alpha_key" || qc.keys[2] != "zeta_key" {
		t.Fatalf("qc.keys = %v, want [(none / password) alpha_key zeta_key]", qc.keys)
	}
	if len(qc.jumps) != 2 || qc.jumps[0] != qcNoJumpLabel || qc.jumps[1] != "staging" {
		t.Fatalf("qc.jumps = %v, want [(none / direct) staging]", qc.jumps)
	}

	// Fill Name="mybox", Host="10.20.30.40", User="ops", Port="2222", select alpha_key via dropdown,
	// enter masked password, check Save connection, and verify 80-col rendering at each stage.
	typeText(m, "mybox")
	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Host
	typeText(m, "10.20.30.40")
	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // User
	for range 32 {
		drive(m, keyType(tea.KeyBackspace))
	}
	typeText(m, "ops")
	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Port
	drive(m, keyType(tea.KeyBackspace))
	drive(m, keyType(tea.KeyBackspace))
	typeText(m, "2222")
	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // SSH Key dropdown
	drive(m, keyType(tea.KeyEnter))        // expand key dropdown
	if !qc.keyOpen {
		t.Fatal("Enter on SSH Key did not expand dropdown")
	}
	// Verify exact 80-col width with key dropdown expanded!
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("quick connect key dropdown row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // alpha_key
	drive(m, keyType(tea.KeyEnter))         // confirm key
	if qc.keyOpen || qc.keyIdx != 1 {
		t.Fatalf("after selecting key: keyOpen=%v keyIdx=%d", qc.keyOpen, qc.keyIdx)
	}

	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // JumpHost dropdown
	drive(m, keyType(tea.KeyEnter))        // expand jump dropdown
	if !qc.jumpOpen {
		t.Fatal("Enter on JumpHost did not expand dropdown")
	}
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("quick connect jump dropdown row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // staging
	drive(m, keyType(tea.KeyEnter))         // confirm jump host
	if qc.jumpOpen || qc.jumpIdx != 1 {
		t.Fatalf("after selecting jump host: jumpOpen=%v jumpIdx=%d", qc.jumpOpen, qc.jumpIdx)
	}

	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Password
	typeText(m, "supersecret")
	// Password must NEVER appear in plaintext in View()!
	if strings.Contains(stripSGR(m.View()), "supersecret") {
		t.Fatal("plaintext password leaked into rendered Quick Connect view")
	}
	if !strings.Contains(stripSGR(m.View()), "•••••••••••") {
		t.Fatal("masked bullets missing from Quick Connect password field")
	}

	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Save connection checkbox
	drive(m, keyType(tea.KeySpace))
	if !qc.save {
		t.Fatal("Space did not toggle Save connection checkbox")
	}
	if qc.savePass {
		t.Fatal("Save password checkbox must default to false")
	}

	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Save password checkbox (left unchecked)
	drive(m, tea.KeyMsg{Type: tea.KeyTab}) // Buttons ([ Connect ])
	drive(m, keyType(tea.KeyEnter))        // Submit!

	// Verify connection was saved to ~/.ssh/lnn_config without storing the password.
	rawCfg, err := os.ReadFile(filepath.Join(sshDir, lnnSSHConfigName))
	if err != nil {
		t.Fatalf("read lnn_config: %v", err)
	}
	if strings.Contains(string(rawCfg), "supersecret") {
		t.Fatal("password must never be saved into lnn_config")
	}
	if !strings.Contains(string(rawCfg), "Host mybox") || !strings.Contains(string(rawCfg), "HostName 10.20.30.40") || !strings.Contains(string(rawCfg), "ProxyJump staging") {
		t.Fatalf("unexpected lnn_config content:\n%s", string(rawCfg))
	}

	// Verify dialer received the form parameters including ProxyJump.
	if dialed.Host.Name != "mybox" || dialed.Host.HostName != "10.20.30.40" || dialed.Host.User != "ops" || dialed.Host.Port != 2222 || dialed.Host.ProxyJump != "staging" || dialed.Password != "supersecret" {
		t.Fatalf("unexpected dialed request: %+v", dialed)
	}
	if resolved := resolveSSHHostByName(sshDir, "mybox"); resolved.ProxyJump != "staging" {
		t.Fatalf("reloaded mybox ProxyJump = %q, want staging", resolved.ProxyJump)
	}

	// Self-jump guard: selecting JumpHost equal to Name must show validation error.
	m.openQuickConnectDialog()
	qc2 := m.pop.qc
	qc2.name = []rune("staging")
	qc2.host = []rune("10.0.0.99")
	for i, j := range qc2.jumps {
		if j == "staging" {
			qc2.jumpIdx = i
			break
		}
	}
	qc2.focus = qcFocusButtons
	m.pop.sel = 0
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || !strings.Contains(qc2.errMsg, "same as Name") {
		t.Fatalf("expected self-jump validation error, got pop=%+v err=%q", m.pop, qc2.errMsg)
	}
	drive(m, keyType(tea.KeyEsc))
	if len(dialed.Host.IdentityFiles) != 1 || filepath.Base(dialed.Host.IdentityFiles[0]) != "alpha_key" {
		t.Fatalf("unexpected IdentityFiles: %v", dialed.Host.IdentityFiles)
	}

	// Re-open Connections -> SSH submenu and verify "mybox" now appears right under Quick Connect!
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('s'))
	if len(m.menu.subItems) != 4 || m.menu.subItems[2].label != "mybox" || m.menu.subItems[3].label != "staging" {
		t.Fatalf("saved host not listed in SSH submenu: %+v", m.menu.subItems)
	}
}

func TestLiveSFTPConnectBrowseEditAndFileOps(t *testing.T) {
	sshDir := t.TempDir()
	localDir := t.TempDir()
	remoteRoot := t.TempDir()

	// Seed remote and local directories.
	if err := os.MkdirAll(filepath.Join(remoteRoot, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteRoot, "hello.txt"), []byte("remote line 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteRoot, "subdir", "nested.txt"), []byte("deep remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "upload.txt"), []byte("from local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localDir, "updir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "updir", "child.txt"), []byte("tree payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Start real in-process SSH+SFTP server accepting our Ed25519 key.
	keyPath, pubKey := generateTestKeyPair(t, sshDir, "id_ed25519", "")
	srv := startTestSFTPServer(t, remoteRoot, "testuser", "testpass", pubKey)

	// Write ~/.ssh/config pointing "testbox" at our live loopback SSH server.
	cfgText := fmt.Sprintf("Host testbox\n    HostName %s\n    User testuser\n    Port %d\n    IdentityFile %s\n    IdentitiesOnly yes\n",
		srv.host, srv.port, keyPath)
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.sshDir = sshDir
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	t.Cleanup(func() { m.closeAllRemotes() })

	// 1) Connect panel 0 via Connections -> SSH -> testbox.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	drive(m, keyType(tea.KeyEnter))          // SSH submenu
	drive(m, tea.KeyMsg{Type: tea.KeyDown})  // skip sep -> testbox
	drive(m, keyType(tea.KeyEnter))          // starts async SSH connect -> pauses on Unknown Host Key!

	if m.pop == nil || m.pending.kind != "sshhostkey" {
		t.Fatalf("expected Unknown Host Key dialog, got pop=%+v pend=%+v msg=%q", m.pop, m.pending, m.message)
	}
	// Trust & Save via hotkey 't'.
	drive(m, keyRune('t'))

	p0 := m.panels[0]
	if !p0.isRemote() {
		t.Fatalf("panel 0 not connected after trusting host key: msg=%q", m.message)
	}
	if !strings.HasPrefix(p0.displayPath(), "sftp://testbox:") {
		t.Fatalf("panel 0 displayPath = %q, want sftp://testbox:...", p0.displayPath())
	}
	// Verify known_hosts was saved.
	khBytes, err := os.ReadFile(filepath.Join(sshDir, "known_hosts"))
	if err != nil || len(khBytes) == 0 {
		t.Fatalf("known_hosts not persisted: err=%v", err)
	}

	// 2) Browse remote directory: Enter subdir, check nested.txt, Backspace back up, check history [ / ].
	selectEntry(t, m, "subdir")
	drive(m, keyType(tea.KeyEnter))
	if filepath.Base(p0.path) != "subdir" {
		t.Fatalf("did not enter remote subdir: path=%q", p0.path)
	}
	if !hasEntry(p0, "nested.txt") {
		t.Fatalf("nested.txt missing in remote subdir: %+v", p0.entries)
	}
	drive(m, keyType(tea.KeyBackspace))
	if p0.entries[p0.cursor].name != "subdir" {
		t.Fatalf("Backspace should land cursor on exited subdir, got %q", p0.entries[p0.cursor].name)
	}
	drive(m, keyRune('['))
	if filepath.Base(p0.path) != "subdir" {
		t.Fatalf("history back '[' failed: path=%q", p0.path)
	}
	drive(m, keyRune(']'))
	if p0.path != remoteRoot {
		t.Fatalf("history fwd ']' failed: path=%q want %q", p0.path, remoteRoot)
	}

	// 3) F3 View and F4 Edit + Save on remote file hello.txt.
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.rw || m.viewer.lines[0] != "remote line 1" {
		t.Fatalf("F3 remote view failed: viewer=%+v", m.viewer)
	}
	drive(m, keyType(tea.KeyEsc))

	drive(m, keyType(tea.KeyF4))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("F4 remote edit failed: msg=%q", m.message)
	}
	typeText(m, "EDITED ")
	drive(m, keyType(tea.KeyF2)) // Save back to remote!
	if m.viewer.dirty {
		t.Fatalf("remote save failed: msg=%q", m.message)
	}
	drive(m, keyType(tea.KeyEsc))
	gotRemote, err := os.ReadFile(filepath.Join(remoteRoot, "hello.txt"))
	if err != nil || string(gotRemote) != "EDITED remote line 1\n" {
		t.Fatalf("remote edited file content = %q (err=%v)", string(gotRemote), err)
	}

	// 4) F7 MkDir on remote panel.
	drive(m, keyType(tea.KeyF7))
	typeText(m, "remdir")
	drive(m, keyType(tea.KeyEnter))
	if info, err := os.Stat(filepath.Join(remoteRoot, "remdir")); err != nil || !info.IsDir() {
		t.Fatalf("remote F7 mkdir failed: err=%v msg=%q", err, m.message)
	}

	// 5) F5 Download (Remote -> Local): copy hello.txt from panel 0 (remote) to panel 1 (local).
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	gotLocal, err := os.ReadFile(filepath.Join(localDir, "hello.txt"))
	if err != nil || string(gotLocal) != "EDITED remote line 1\n" {
		t.Fatalf("Remote->Local F5 copy failed: content=%q err=%v msg=%q", string(gotLocal), err, m.message)
	}

	// 6) F5 Upload (Local -> Remote): Tab to panel 1 (local), copy updir directory tree to panel 0 (remote).
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "updir")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	gotUp, err := os.ReadFile(filepath.Join(remoteRoot, "updir", "child.txt"))
	if err != nil || string(gotUp) != "tree payload" {
		t.Fatalf("Local->Remote F5 dir upload failed: content=%q err=%v msg=%q", string(gotUp), err, m.message)
	}

	// 7) F6 Move (Local -> Remote): move upload.txt from local panel 1 to remote panel 0.
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF6))
	drive(m, keyType(tea.KeyEnter))
	if _, err := os.Stat(filepath.Join(localDir, "upload.txt")); !os.IsNotExist(err) {
		t.Fatalf("local source should be removed after Local->Remote F6 move")
	}
	gotMoved, err := os.ReadFile(filepath.Join(remoteRoot, "upload.txt"))
	if err != nil || string(gotMoved) != "from local" {
		t.Fatalf("Local->Remote F6 move failed: content=%q err=%v", string(gotMoved), err)
	}

	// 8) F6 In-place rename on remote panel 0: rename upload.txt -> renamed.txt.
	drive(m, keyType(tea.KeyTab)) // back to remote panel 0
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF6))
	// Clear prefilled local path and enter remote destination path.
	for range 128 {
		drive(m, keyType(tea.KeyBackspace))
	}
	// Change dstFS? Notice F6 prefilled opposite panel (local). To rename on remote, connect or copy within same panel:
	// Cancel and test remote->remote rename by setting both panels to same remote or testing F8 delete first.
	drive(m, keyType(tea.KeyEsc))

	// Test remote-to-remote in-place rename when both panels view the same remote dir.
	m.panels[1].remote = p0.remote
	m.panels[1].path = p0.path
	m.panels[1].reloadFresh()
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF6))
	for range 32 {
		drive(m, keyType(tea.KeyBackspace))
	}
	typeText(m, "renamed.txt")
	drive(m, keyType(tea.KeyEnter))
	if _, err := os.Stat(filepath.Join(remoteRoot, "upload.txt")); !os.IsNotExist(err) {
		t.Fatalf("old remote name still exists after rename: msg=%q", m.message)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "renamed.txt")); err != nil {
		t.Fatalf("renamed remote file missing: err=%v msg=%q", err, m.message)
	}
	// Restore panel 1 back to localDir for clean Disconnect test.
	m.panels[1].remote = nil
	m.panels[1].path = localDir
	m.panels[1].reloadFresh()

	// 9) F8 Delete recursive directory tree on remote panel 0 (delete updir).
	selectEntry(t, m, "updir")
	drive(m, keyType(tea.KeyF8))
	drive(m, keyRune('y'))
	if _, err := os.Stat(filepath.Join(remoteRoot, "updir")); !os.IsNotExist(err) {
		t.Fatalf("remote F8 recursive delete failed: err=%v msg=%q", err, m.message)
	}

	// 10) Disconnect via Connections -> Disconnect returns panel 0 to localDir.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('d'))
	if p0.isRemote() {
		t.Fatal("panel 0 still remote after Disconnect")
	}
	if p0.path != localDir {
		t.Fatalf("after Disconnect panel 0 path = %q, want %q", p0.path, localDir)
	}
}

func TestLiveSFTPPasswordPromptAndHostKeyMismatch(t *testing.T) {
	sshDir := t.TempDir()
	remoteRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(remoteRoot, "secret.txt"), []byte("pw ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Start a password-only SSH+SFTP server.
	srv := startTestSFTPServer(t, remoteRoot, "alice", "hunter2")
	if err := saveSSHHost(sshDir, sshHostEntry{
		Name:           "pwbox",
		HostName:       srv.host,
		User:           "alice",
		Port:           srv.port,
		IdentitiesOnly: true,
	}); err != nil {
		t.Fatal(err)
	}

	m := NewModel(t.TempDir()).(*model)
	m.sshDir = sshDir
	m.sshCreds = newMockCredStore()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	t.Cleanup(func() { m.closeAllRemotes() })

	// Connect via Connections -> SSH -> pwbox (no password saved -> prompts for host key, then password).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyType(tea.KeyEnter))
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // pwbox
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pending.kind != "sshhostkey" {
		t.Fatalf("expected host key prompt first, got pop=%+v pend=%+v msg=%q", m.pop, m.pending, m.message)
	}
	drive(m, keyRune('t')) // Trust & Save

	if m.pop == nil || m.pop.kind != popPassword || m.pending.kind != "sshpassword" {
		t.Fatalf("expected password prompt, got pop=%+v pend=%+v msg=%q", m.pop, m.pending, m.message)
	}
	typeText(m, "hunter2")
	if strings.Contains(stripSGR(m.View()), "hunter2") {
		t.Fatal("password prompt leaked plaintext password")
	}
	drive(m, keyType(tea.KeyEnter))

	if !m.panels[0].isRemote() || !hasEntry(m.panels[0], "secret.txt") {
		t.Fatalf("password SFTP connect failed: remote=%v msg=%q", m.panels[0].isRemote(), m.message)
	}
	m.disconnectActivePanel()

	// Now start a DIFFERENT server with a NEW host key at the exact same address?
	// Instead, overwrite known_hosts with a mismatched key for srv.addr and verify refusal!
	_, fakePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fakeSigner, _ := ssh.NewSignerFromKey(fakePriv)
	badLine := fmt.Sprintf("[%s]:%d %s", srv.host, srv.port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(fakeSigner.PublicKey()))))
	if err := os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte(badLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Attempt to connect again — must fail with HOST KEY MISMATCH without prompting!
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyType(tea.KeyEnter))
	drive(m, tea.KeyMsg{Type: tea.KeyDown})
	drive(m, keyType(tea.KeyEnter))

	if m.panels[0].isRemote() {
		t.Fatal("should refuse connection on host key mismatch")
	}
	if !strings.Contains(m.message, "HOST KEY MISMATCH") {
		t.Fatalf("expected HOST KEY MISMATCH error, got msg=%q", m.message)
	}
}

func hasEntry(p *panel, name string) bool {
	for _, e := range p.entries {
		if e.name == name {
			return true
		}
	}
	return false
}

func TestLiveSFTPEncryptedKeyConflictAndScrollSubmenu(t *testing.T) {
	sshDir := t.TempDir()
	localDir := t.TempDir()
	remoteRoot := t.TempDir()

	// Seed colliding file on both sides for Remote overwrite Ask + Append test.
	if err := os.WriteFile(filepath.Join(localDir, "dup.txt"), []byte("NEW"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteRoot, "dup.txt"), []byte("OLD-"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Encrypted Ed25519 key requiring passphrase.
	encKeyPath, pubKey := generateTestKeyPair(t, sshDir, "enc_ed25519", "keypass99")
	srv := startTestSFTPServer(t, remoteRoot, "dev", "", pubKey)

	// Write 25 hosts into ~/.ssh/config to exercise SSH submenu scrolling as well.
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "Host encbox\n    HostName %s\n    User dev\n    Port %d\n    IdentityFile %s\n    IdentitiesOnly yes\n\n",
		srv.host, srv.port, encKeyPath)
	for i := 1; i <= 24; i++ {
		fmt.Fprintf(&cfg, "Host extra-%02d\n    HostName 10.0.0.%d\n", i, i)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(cfg.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.sshDir = sshDir
	m.sshCreds = newMockCredStore()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	t.Cleanup(func() { m.closeAllRemotes() })

	// Open Connections -> SSH submenu and scroll down through 25 hosts.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyType(tea.KeyEnter))
	if !strings.Contains(stripSGR(m.View()), "▼") {
		t.Fatal("tall SSH submenu missing bottom scroll indicator ▼")
	}
	drive(m, keyType(tea.KeyEnd))
	if !strings.Contains(stripSGR(m.View()), "▲") {
		t.Fatal("scrolled SSH submenu missing top scroll indicator ▲")
	}
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("scrolled submenu row %d width = %d, want 80", i, vw)
		}
	}

	// Jump back to top, step down onto encbox, and connect.
	drive(m, keyType(tea.KeyHome))
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // encbox
	drive(m, keyType(tea.KeyEnter))

	// Encrypted key prompts for passphrase first (during auth method construction), then host key!
	if m.pop == nil || m.pop.kind != popPassword {
		t.Fatalf("expected passphrase prompt for encrypted key, got pop=%+v msg=%q", m.pop, m.message)
	}
	typeText(m, "keypass99")
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pending.kind != "sshhostkey" {
		t.Fatalf("expected Unknown Host Key prompt after passphrase, got pop=%+v msg=%q", m.pop, m.message)
	}
	drive(m, keyRune('t'))

	if !m.panels[0].isRemote() {
		t.Fatalf("panel 0 did not connect with encrypted key: msg=%q", m.message)
	}

	// Upload dup.txt from panel 1 (local) to panel 0 (remote) -> triggers DN File Exists Ask dialog -> Append!
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "dup.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter)) // default mode = Ask -> pauses on conflict!
	if m.pop == nil || m.pending.kind != "conflict" {
		t.Fatalf("expected File Exists conflict popup on remote upload, got pop=%+v msg=%q", m.pop, m.message)
	}
	drive(m, keyRune('p')) // Append!

	got, err := os.ReadFile(filepath.Join(remoteRoot, "dup.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "OLD-NEW" {
		t.Fatalf("after remote append content = %q, want %q", string(got), "OLD-NEW")
	}
}

func TestSSHOptionalKeyringPasswordSaveReconnectAndStaleFallback(t *testing.T) {
	remoteRoot := t.TempDir()
	localDir := t.TempDir()
	sshDir := t.TempDir()
	store := newMockCredStore()

	if err := os.WriteFile(filepath.Join(remoteRoot, "vault.txt"), []byte("keyring works"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := startTestSFTPServer(t, remoteRoot, "tester", "pass-v1")

	if err := saveSSHHost(sshDir, sshHostEntry{
		Name:     "krbox",
		HostName: srv.host,
		User:     "tester",
		Port:     srv.port,
	}); err != nil {
		t.Fatal(err)
	}

	m := NewModel(localDir).(*model)
	m.sshDir = sshDir
	m.sshCreds = store
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	defer m.closeAllRemotes()

	openKrbox := func() {
		drive(m, keyType(tea.KeyF9))
		drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
		drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
		drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
		drive(m, keyType(tea.KeyEnter))          // SSH submenu
		drive(m, tea.KeyMsg{Type: tea.KeyDown})  // krbox
		drive(m, keyType(tea.KeyEnter))
	}

	// 1) First connect WITHOUT toggling Save password -> keyring stays empty!
	openKrbox()
	if m.pop == nil || m.pending.kind != "sshhostkey" {
		t.Fatalf("expected host key prompt, got pop=%+v msg=%q", m.pop, m.message)
	}
	drive(m, keyRune('t')) // Trust & Save

	if m.pop == nil || m.pop.kind != popPassword || !m.pop.canSave || m.pop.saveChecked {
		t.Fatalf("expected popPassword with optional canSave=true saveChecked=false, got %+v", m.pop)
	}
	// Verify 80x24 layout of SSH Password dialog with optional Save checkbox.
	pwView := m.View()
	for i, ln := range strings.Split(pwView, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("SSH password popup row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	if !strings.Contains(stripSGR(pwView), "Save password (TestKeyring)") {
		t.Fatalf("SSH password popup missing Save password checkbox:\n%s", stripSGR(pwView))
	}

	typeText(m, "pass-v1")
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].isRemote() || !hasEntry(m.panels[0], "vault.txt") {
		t.Fatalf("connect without saving password failed: msg=%q", m.message)
	}
	if _, err := store.Get(sshCredKey(srv.host, srv.port, "tester")); err == nil {
		t.Fatal("password should NOT be saved in keyring when checkbox is unchecked")
	}

	// 2) Disconnect and reconnect; this time check [x] Save password via Tab+Space.
	m.disconnectActivePanel()
	openKrbox()
	if m.pop == nil || m.pop.kind != popPassword {
		t.Fatalf("expected password prompt on second connect, got pop=%+v msg=%q", m.pop, m.message)
	}
	typeText(m, "pass-v1")
	drive(m, keyType(tea.KeyTab))
	drive(m, keyType(tea.KeySpace))
	if !m.pop.saveChecked {
		t.Fatal("Tab+Space did not toggle Save password checkbox")
	}
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].isRemote() {
		t.Fatalf("connect with Save password failed: msg=%q", m.message)
	}
	if got, err := store.Get(sshCredKey(srv.host, srv.port, "tester")); err != nil || got != "pass-v1" {
		t.Fatalf("keyring password = %q err=%v, want pass-v1", got, err)
	}
	// Confirm password never touched lnn_config.
	rawCfg, _ := os.ReadFile(filepath.Join(sshDir, lnnSSHConfigName))
	if strings.Contains(string(rawCfg), "pass-v1") {
		t.Fatal("password must never be written to lnn_config")
	}

	// 3) Disconnect and reconnect -> authenticates silently from OS keyring with NO popup!
	m.disconnectActivePanel()
	openKrbox()
	if m.pop != nil || !m.panels[0].isRemote() {
		t.Fatalf("expected silent keyring reconnect, got pop=%+v remote=%v msg=%q", m.pop, m.panels[0].isRemote(), m.message)
	}

	// 4) Rotate server password -> stale keyring password falls back cleanly to interactive prompt.
	m.disconnectActivePanel()
	srv.setPassword("pass-v2")

	openKrbox()
	if m.pop == nil || m.pop.kind != popPassword {
		t.Fatalf("stale keyring password should fall back to interactive prompt, got pop=%+v msg=%q", m.pop, m.message)
	}
	typeText(m, "pass-v2")
	drive(m, keyType(tea.KeyTab))
	drive(m, keyType(tea.KeySpace)) // update saved password in keyring
	drive(m, keyType(tea.KeyEnter))
	if !m.panels[0].isRemote() {
		t.Fatalf("reconnect after password rotation failed: msg=%q", m.message)
	}
	if got, err := store.Get(sshCredKey(srv.host, srv.port, "tester")); err != nil || got != "pass-v2" {
		t.Fatalf("updated keyring password = %q err=%v, want pass-v2", got, err)
	}

	// 5) Quick Connect with Save password when OS keyring is unavailable -> still connects + warns.
	m.disconnectActivePanel()
	failStore := newMockCredStore()
	failStore.setErr = fmt.Errorf("keyring locked")
	m.sshCreds = failStore

	m.openQuickConnectDialog()
	// Verify 80x24 rendering of Quick Connect with both Save checkboxes.
	qcView := m.View()
	for i, ln := range strings.Split(qcView, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Quick Connect (SSH) row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	qc := m.pop.qc
	qc.name = []rune("qcbox")
	qc.host = []rune(srv.host)
	qc.user = []rune("tester")
	qc.port = []rune(fmt.Sprintf("%d", srv.port))
	qc.pass = []rune("pass-v2")
	qc.save = true
	qc.savePass = true
	qc.focus = qcFocusButtons
	m.pop.sel = 0
	drive(m, keyType(tea.KeyEnter))

	if !m.panels[0].isRemote() {
		t.Fatalf("Quick Connect with failing keyring should still connect: msg=%q", m.message)
	}
	if !strings.Contains(m.message, "password not saved:") {
		t.Fatalf("expected keyring warning in status message, got %q", m.message)
	}
	rawCfg, _ = os.ReadFile(filepath.Join(sshDir, lnnSSHConfigName))
	if strings.Contains(string(rawCfg), "pass-v2") {
		t.Fatal("password leaked into lnn_config when keyring failed")
	}
}

func typeText(m *model, s string) {
	for _, r := range s {
		if r == ' ' {
			drive(m, keyType(tea.KeySpace))
		} else {
			drive(m, keyRune(r))
		}
	}
}
