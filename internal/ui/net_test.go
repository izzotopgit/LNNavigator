package ui

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/hirochachacha/go-smb2"
)

// --- Mock OS Keyring Store for Tests ---

type mockCredStore struct {
	mu      sync.Mutex
	secrets map[string]string
	setErr  error
	backend string
}

func newMockCredStore() *mockCredStore {
	return &mockCredStore{
		secrets: make(map[string]string),
		backend: "TestKeyring",
	}
}

func (s *mockCredStore) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.secrets[key]
	if !ok {
		return "", errors.New("not found")
	}
	return v, nil
}

func (s *mockCredStore) Set(key, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setErr != nil {
		return s.setErr
	}
	s.secrets[key] = password
	return nil
}

func (s *mockCredStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.secrets, key)
	return nil
}

func (s *mockCredStore) BackendName() string { return s.backend }

// --- Temp-dir-backed Fake SMB Session & Share for Full VFS Tests ---

type fakeSMBShare struct {
	root string
}

func (f *fakeSMBShare) realPath(name string) string {
	clean := strings.TrimPrefix(strings.ReplaceAll(name, "\\", "/"), "/")
	if clean == "" || clean == "." {
		return f.root
	}
	return filepath.Join(f.root, filepath.FromSlash(clean))
}

func (f *fakeSMBShare) Stat(name string) (os.FileInfo, error)  { return os.Stat(f.realPath(name)) }
func (f *fakeSMBShare) Lstat(name string) (os.FileInfo, error) { return os.Lstat(f.realPath(name)) }
func (f *fakeSMBShare) ReadDir(dirname string) ([]os.FileInfo, error) {
	entries, err := os.ReadDir(f.realPath(dirname))
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, de := range entries {
		if info, err := de.Info(); err == nil {
			out = append(out, info)
		}
	}
	return out, nil
}
func (f *fakeSMBShare) Open(name string) (io.ReadCloser, error) { return os.Open(f.realPath(name)) }
func (f *fakeSMBShare) OpenFile(name string, flag int, perm os.FileMode) (writeFileHandle, error) {
	return os.OpenFile(f.realPath(name), flag, perm)
}
func (f *fakeSMBShare) Mkdir(name string, perm os.FileMode) error {
	return os.Mkdir(f.realPath(name), perm)
}
func (f *fakeSMBShare) MkdirAll(p string, perm os.FileMode) error {
	return os.MkdirAll(f.realPath(p), perm)
}
func (f *fakeSMBShare) Remove(name string) error { return os.Remove(f.realPath(name)) }
func (f *fakeSMBShare) Rename(o, n string) error { return os.Rename(f.realPath(o), f.realPath(n)) }
func (f *fakeSMBShare) Readlink(name string) (string, error) {
	return os.Readlink(f.realPath(name))
}
func (f *fakeSMBShare) Symlink(target, linkpath string) error {
	return os.Symlink(target, f.realPath(linkpath))
}
func (f *fakeSMBShare) Chtimes(name string, a, m time.Time) error {
	return os.Chtimes(f.realPath(name), a, m)
}
func (f *fakeSMBShare) Umount() error { return nil }

type fakeSMBSession struct {
	shares map[string]string // shareName -> local root dir
	closed bool
}

func (s *fakeSMBSession) ListSharenames(_ context.Context) ([]string, error) {
	out := []string{"IPC$"}
	for name := range s.shares {
		out = append(out, name)
	}
	return out, nil
}

func (s *fakeSMBSession) Mount(_ context.Context, share string) (smbShareHandle, error) {
	dir, ok := s.shares[share]
	if !ok {
		return nil, &smb2.ResponseError{Code: ntStatusAccessDenied}
	}
	return &fakeSMBShare{root: dir}, nil
}

func (s *fakeSMBSession) Close() error {
	s.closed = true
	return nil
}

// --- Unit Tests for Discovery & Packet Parsing ---

func TestMDNSPacketEncodeDecodeAndCorrelate(t *testing.T) {
	q := buildMDNSQuery("_smb._tcp.local", dnsTypePTR, true)
	if len(q) < 16 {
		t.Fatalf("query too short: %d", len(q))
	}
	if qd := binary.BigEndian.Uint16(q[4:6]); qd != 1 {
		t.Fatalf("QDCOUNT = %d, want 1", qd)
	}
	qtype := binary.BigEndian.Uint16(q[len(q)-4 : len(q)-2])
	qclass := binary.BigEndian.Uint16(q[len(q)-2:])
	if qtype != dnsTypePTR || qclass != (1|0x8000) {
		t.Fatalf("qtype=%d qclass=0x%x, want PTR and QU|IN", qtype, qclass)
	}

	// Build a synthetic mDNS response with PTR, SRV, A, and reverse PTR records.
	var pkt bytes.Buffer
	var hdr [12]byte
	binary.BigEndian.PutUint16(hdr[6:8], 4) // ANCOUNT = 4
	pkt.Write(hdr[:])

	writeName := func(b *bytes.Buffer, name string) {
		for _, lbl := range strings.Split(name, ".") {
			b.WriteByte(byte(len(lbl)))
			b.WriteString(lbl)
		}
		b.WriteByte(0)
	}
	writeRR := func(name string, rtype uint16, rdata []byte) {
		writeName(&pkt, name)
		var meta [10]byte
		binary.BigEndian.PutUint16(meta[0:2], rtype)
		binary.BigEndian.PutUint16(meta[2:4], 1)
		binary.BigEndian.PutUint32(meta[4:8], 120)
		binary.BigEndian.PutUint16(meta[8:10], uint16(len(rdata)))
		pkt.Write(meta[:])
		pkt.Write(rdata)
	}

	// 1) PTR _smb._tcp.local -> NAS._smb._tcp.local
	var ptrData bytes.Buffer
	writeName(&ptrData, "NAS._smb._tcp.local")
	writeRR("_smb._tcp.local", dnsTypePTR, ptrData.Bytes())

	// 2) SRV NAS._smb._tcp.local -> nas.local:445
	var srvData bytes.Buffer
	srvData.Write([]byte{0, 0, 0, 0, 0x01, 0xBD}) // prio=0, weight=0, port=445
	writeName(&srvData, "nas.local")
	writeRR("NAS._smb._tcp.local", dnsTypeSRV, srvData.Bytes())

	// 3) A nas.local -> 192.168.1.50
	writeRR("nas.local", dnsTypeA, []byte{192, 168, 1, 50})

	// 4) Reverse PTR 51.1.168.192.in-addr.arpa -> macbook.local
	var revData bytes.Buffer
	writeName(&revData, "macbook.local")
	writeRR("51.1.168.192.in-addr.arpa", dnsTypePTR, revData.Bytes())

	recs := parseMDNSPacket(pkt.Bytes())
	if len(recs) != 4 {
		t.Fatalf("parsed %d records, want 4: %+v", len(recs), recs)
	}
	hosts := correlateMDNSRecords(recs)
	if len(hosts) != 2 {
		t.Fatalf("correlated %d hosts, want 2: %+v", len(hosts), hosts)
	}
	// SMB host sorts first.
	if hosts[0].IP != "192.168.1.50" || hosts[0].LocalName != "nas.local" || !hosts[0].HasSMB {
		t.Fatalf("hosts[0] = %+v, want 192.168.1.50 nas.local HasSMB=true", hosts[0])
	}
	if hosts[1].IP != "192.168.1.51" || hosts[1].LocalName != "macbook.local" || hosts[1].HasSMB {
		t.Fatalf("hosts[1] = %+v, want 192.168.1.51 macbook.local HasSMB=false", hosts[1])
	}
}

func TestARPParsersSubnetScanAndReverseDNS(t *testing.T) {
	linuxARP := strings.Join([]string{
		"IP address       HW type     Flags       HW address            Mask     Device",
		"192.168.1.1      0x1         0x2         aa:bb:cc:dd:ee:01     *        wlan0",
		"192.168.1.2      0x1         0x0         00:00:00:00:00:00     *        wlan0",
		"192.168.1.10     0x1         0x2         aa:bb:cc:dd:ee:10     *        wlan0",
		"224.0.0.251      0x1         0x2         01:00:5e:00:00:fb     *        wlan0",
	}, "\n")
	lh := parseLinuxARP(strings.NewReader(linuxARP))
	if len(lh) != 2 || lh[0].IP != "192.168.1.1" || lh[1].IP != "192.168.1.10" {
		t.Fatalf("parseLinuxARP = %+v", lh)
	}

	darwinARP := strings.Join([]string{
		"nas.local (192.168.1.50) at aa:bb:cc:dd:ee:50 on en0 ifscope [ethernet]",
		"router.home.arpa (192.168.1.1) at aa:bb:cc:dd:ee:01 on en0 ifscope [ethernet]",
		"? (192.168.1.99) at (incomplete) on en0 ifscope [ethernet]",
		"? (192.168.1.255) at ff:ff:ff:ff:ff:ff on en0 ifscope [ethernet]",
	}, "\n")
	dh := parseDarwinARP(strings.NewReader(darwinARP))
	if len(dh) != 2 {
		t.Fatalf("parseDarwinARP len = %d, want 2: %+v", len(dh), dh)
	}
	if dh[0].LocalName != "nas.local" || dh[1].DNSName != "router.home.arpa" {
		t.Fatalf("parseDarwinARP = %+v", dh)
	}

	// /16 must clamp to the local /24 (253 peer IPs, excluding net, bcast, self).
	ip16, net16, _ := net.ParseCIDR("10.20.30.40/16")
	ips16 := subnetScanIPs(net16, ip16)
	if len(ips16) != 253 {
		t.Fatalf("/16 clamped peer count = %d, want 253", len(ips16))
	}
	for _, ip := range ips16 {
		if ip == "10.20.30.40" || ip == "10.20.30.0" || ip == "10.20.30.255" {
			t.Fatalf("unexpected excluded IP %q in scan list", ip)
		}
	}

	// /29 has 6 usable host IPs minus self = 5 peers.
	ip29, net29, _ := net.ParseCIDR("192.168.5.10/29")
	ips29 := subnetScanIPs(net29, ip29)
	if len(ips29) != 5 {
		t.Fatalf("/29 peer count = %d, want 5: %v", len(ips29), ips29)
	}

	// Merge, reverse DNS enrichment, and natural IPv4 sorting.
	merged := mergeNetHosts(
		[]netHost{{IP: "192.168.1.10"}, {IP: "192.168.1.2"}},
		[]netHost{{IP: "192.168.1.10", HasSMB: true}},
	)
	enrichReverseDNS(context.Background(), merged, func(_ context.Context, addr string) ([]string, error) {
		switch addr {
		case "192.168.1.10":
			return []string{"fileserver.home.arpa."}, nil
		case "192.168.1.2":
			return []string{"printer.local."}, nil
		default:
			return nil, nil
		}
	})
	if merged[0].IP != "192.168.1.10" || !merged[0].HasSMB || merged[0].DNSName != "fileserver.home.arpa" {
		t.Fatalf("merged[0] = %+v", merged[0])
	}
	if merged[1].IP != "192.168.1.2" || merged[1].LocalName != "printer.local" || merged[1].DNSName != "" {
		t.Fatalf("merged[1] = %+v", merged[1])
	}
}

func TestSMBCredPersistenceStrictOSKeyring(t *testing.T) {
	cfgDir := t.TempDir()
	store := newMockCredStore()

	entry := smbHostEntry{
		Name:     "nas.local",
		Host:     "192.168.1.50",
		Port:     445,
		Share:    "media",
		Domain:   "WORKGROUP",
		Username: "sergey",
	}
	const secretPass = "SuperSecretSMB!42"

	if err := persistSMBCreds(cfgDir, store, entry, secretPass); err != nil {
		t.Fatalf("persistSMBCreds failed: %v", err)
	}

	// Verify smb.json has mode 0600 and NEVER contains the password.
	cfgPath := filepath.Join(cfgDir, smbConfigFileName)
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat smb.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("smb.json perm = %o, want 0600", perm)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secretPass) {
		t.Fatalf("SECURITY VIOLATION: password leaked into smb.json:\n%s", string(raw))
	}

	// Lookup must recover metadata from smb.json and password from OS keyring.
	got, pw, ok := lookupSavedSMBCreds(cfgDir, store, "192.168.1.50")
	if !ok || got.Username != "sergey" || got.Domain != "WORKGROUP" || pw != secretPass {
		t.Fatalf("lookupSavedSMBCreds = (%+v, %q, %v)", got, pw, ok)
	}

	// Strict OS Keyring: when keyring daemon is unavailable, refuse to write
	// password anywhere and return an error.
	badDir := t.TempDir()
	failingStore := newMockCredStore()
	failingStore.setErr = errors.New("dbus session unavailable")
	if err := persistSMBCreds(badDir, failingStore, entry, secretPass); err == nil {
		t.Fatal("expected error when OS keyring is unavailable")
	}
	entries, _ := os.ReadDir(badDir)
	if len(entries) != 0 {
		t.Fatalf("strict keyring failure must not write files to disk, found %d entries", len(entries))
	}
}

// --- End-to-End TUI Tests: Network Menu, Passive/Active Scan, SMB Auth & VFS ---

func TestNetworkSubmenuBrowseAndActiveScan(t *testing.T) {
	localDir := t.TempDir()
	m := NewModel(localDir).(*model)
	m.smbConfigDir = t.TempDir()
	m.smbCreds = newMockCredStore()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	var scanCalls []bool
	m.netDiscover = func(_ context.Context, active bool, rep func(done, total int64)) ([]netHost, error) {
		scanCalls = append(scanCalls, active)
		if active {
			rep(10, 10)
			return []netHost{
				{IP: "192.168.1.50", LocalName: "nas.local", DNSName: "nas.home.arpa", HasSMB: true, Services: []string{"SMB"}},
				{IP: "192.168.1.60", DNSName: "winbox.home.arpa", HasSMB: true, Services: []string{"SMB"}},
			}, nil
		}
		return []netHost{
			{IP: "192.168.1.50", LocalName: "nas.local", DNSName: "nas.home.arpa", HasSMB: true, Services: []string{"SMB"}},
			{IP: "192.168.1.1", DNSName: "router.home.arpa"},
		}, nil
	}

	// 1) F9 -> Connections -> Network -> Browse Local Network (passive by default).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	drive(m, keyRune('n'))                   // Network submenu
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("Network cascading submenu did not open")
	}
	// Verify submenu renders cleanly at 80x24.
	subView := m.View()
	for i, ln := range strings.Split(subView, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Network submenu row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}

	drive(m, keyRune('b')) // Browse Local Network
	if len(scanCalls) != 1 || scanCalls[0] != false {
		t.Fatalf("initial scanCalls = %v, want [false] (passive)", scanCalls)
	}
	p0 := m.panels[0]
	if !p0.netBrowse || p0.displayPath() != "net://local" {
		t.Fatalf("panel 0 not in net://local: netBrowse=%v path=%q", p0.netBrowse, p0.displayPath())
	}
	plain := stripSGR(m.View())
	for _, want := range []string{"net://local", "192.168.1.50", "nas.local", "192.168.1.1", "passive"} {
		if !strings.Contains(plain, want) {
			t.Errorf("net://local view missing %q:\n%s", want, plain)
		}
	}
	// Check exact 80-col and 120-col row widths in net://local.
	for _, w := range []int{80, 120} {
		m.Update(tea.WindowSizeMsg{Width: w, Height: 24})
		lines := strings.Split(m.View(), "\n")
		if len(lines) != 24 {
			t.Fatalf("width %d height = %d, want 24", w, len(lines))
		}
		for i, ln := range lines {
			if vw := visWidth(ln); vw != w {
				t.Errorf("net://local width %d row %d = %d:\n%q", w, i, vw, stripSGR(ln))
			}
		}
	}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 2) 'r' re-runs passive refresh.
	drive(m, keyRune('r'))
	if len(scanCalls) != 2 || scanCalls[1] != false {
		t.Fatalf("after 'r' scanCalls = %v, want [false false]", scanCalls)
	}

	// 3) Uppercase 'S' runs active /24 SMB scan.
	drive(m, keyRune('S'))
	if len(scanCalls) != 3 || scanCalls[2] != true {
		t.Fatalf("after 'S' scanCalls = %v, want [false false true]", scanCalls)
	}
	if p0.netScanMode != "active /24" || !hasEntry(p0, "192.168.1.60") {
		t.Fatalf("active scan results missing: mode=%q entries=%+v", p0.netScanMode, p0.entries)
	}

	// 4) Backspace exits net://local back to localDir.
	drive(m, keyType(tea.KeyBackspace))
	if p0.netBrowse || p0.path != localDir {
		t.Fatalf("after Backspace: netBrowse=%v path=%q want %q", p0.netBrowse, p0.path, localDir)
	}
}

func TestSMBBrowseAuthPromptSaveAndFullFileOps(t *testing.T) {
	localDir := t.TempDir()
	shareRoot := t.TempDir()
	cfgDir := t.TempDir()
	store := newMockCredStore()

	if err := os.WriteFile(filepath.Join(shareRoot, "hello.txt"), []byte("hello from smb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "upload.txt"), []byte("local payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.smbConfigDir = cfgDir
	m.smbCreds = store
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 26})

	m.netDiscover = func(_ context.Context, _ bool, _ func(done, total int64)) ([]netHost, error) {
		return []netHost{
			{IP: "192.168.1.50", LocalName: "nas.local", DNSName: "nas.home.arpa", HasSMB: true, Services: []string{"SMB"}},
		}, nil
	}

	var dialAttempts int
	m.smbOpenSession = func(_ context.Context, host string, _ int, domain, username, password string) (smbSession, error) {
		dialAttempts++
		if host != "192.168.1.50" {
			return nil, errors.New("unexpected host: " + host)
		}
		if username == "sergey" && password == "s3cret" && domain == "HOME" {
			return &fakeSMBSession{shares: map[string]string{"public": shareRoot}}, nil
		}
		return nil, &smb2.ResponseError{Code: ntStatusLogonFailure}
	}

	// 1) Browse Local Network -> select 192.168.1.50 -> Enter.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('n'))
	drive(m, keyRune('b'))

	selectEntry(t, m, "192.168.1.50")
	drive(m, keyType(tea.KeyEnter))

	// Guest attempt fails with NT_STATUS_LOGON_FAILURE -> SMB Credentials popup opens!
	if m.pop == nil || m.pop.kind != popSMBCreds {
		t.Fatalf("expected popSMBCreds dialog, got pop=%+v msg=%q", m.pop, m.message)
	}
	// Verify popup renders cleanly with exact width 90.
	credsView := m.View()
	for i, ln := range strings.Split(credsView, "\n") {
		if vw := visWidth(ln); vw != 90 {
			t.Errorf("SMB creds dialog row %d width = %d, want 90:\n%q", i, vw, stripSGR(ln))
		}
	}
	if !strings.Contains(stripSGR(credsView), "Save credentials (TestKeyring)") {
		t.Fatalf("SMB creds dialog missing backend label:\n%s", stripSGR(credsView))
	}

	// 2) Fill Domain=HOME, Username=sergey, Password=s3cret, check Save, submit.
	sc := m.pop.sc
	sc.focus = scFocusDomain
	for _, r := range "HOME" {
		drive(m, keyRune(r))
	}
	sc.user = nil
	sc.focus = scFocusUser
	for _, r := range "sergey" {
		drive(m, keyRune(r))
	}
	sc.focus = scFocusPass
	for _, r := range "s3cret" {
		drive(m, keyRune(r))
	}
	// Tab to Save checkbox and toggle it on.
	drive(m, keyType(tea.KeyTab))
	if sc.focus != scFocusSave {
		t.Fatalf("expected focus on Save checkbox, got %d", sc.focus)
	}
	drive(m, tea.KeyMsg{Type: tea.KeySpace})
	if !sc.save {
		t.Fatal("Space did not toggle Save credentials checkbox")
	}
	// Tab to Connect button and press Enter.
	drive(m, keyType(tea.KeyTab))
	drive(m, keyType(tea.KeyEnter))

	p0 := m.panels[0]
	if p0.smb == nil || !p0.isSMBShares() || p0.displayPath() != "smb://nas.local" {
		t.Fatalf("expected smb://nas.local share list, got smb=%+v path=%q msg=%q", p0.smb, p0.displayPath(), m.message)
	}
	if hasEntry(p0, "IPC$") {
		t.Fatal("IPC$ should be filtered out of visible share list")
	}
	if !hasEntry(p0, "public") {
		t.Fatalf("public share missing: %+v", p0.entries)
	}

	// Password must be in OS keyring and NOT in smb.json.
	if pw, err := store.Get(smbCredKey("192.168.1.50", "HOME", "sergey")); err != nil || pw != "s3cret" {
		t.Fatalf("keyring secret = %q err=%v, want s3cret", pw, err)
	}
	rawJSON, err := os.ReadFile(filepath.Join(cfgDir, smbConfigFileName))
	if err != nil {
		t.Fatalf("smb.json not written: %v", err)
	}
	if strings.Contains(string(rawJSON), "s3cret") {
		t.Fatalf("password leaked into smb.json: %s", string(rawJSON))
	}

	// 3) Enter "public" share -> mounts smb://nas.local/public:/
	selectEntry(t, m, "public")
	drive(m, keyType(tea.KeyEnter))
	if p0.isSMBShares() || p0.displayPath() != "smb://nas.local/public:/" {
		t.Fatalf("share mount failed: path=%q msg=%q", p0.displayPath(), m.message)
	}
	if !hasEntry(p0, "hello.txt") {
		t.Fatalf("hello.txt missing from mounted share: %+v", p0.entries)
	}

	// 4) F3 View on SMB file.
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || !strings.Contains(strings.Join(m.viewer.lines, "\n"), "hello from smb") {
		t.Fatalf("F3 on SMB file failed: viewer=%+v msg=%q", m.viewer, m.message)
	}
	drive(m, keyType(tea.KeyEsc))

	// 5) F4 Edit + Ctrl+S Save on SMB file.
	drive(m, keyType(tea.KeyF4))
	if m.viewer == nil || !m.viewer.rw {
		t.Fatalf("F4 on SMB file failed: msg=%q", m.message)
	}
	drive(m, keyRune('!'))
	drive(m, keyType(tea.KeyCtrlS))
	drive(m, keyType(tea.KeyEsc))
	edited, _ := os.ReadFile(filepath.Join(shareRoot, "hello.txt"))
	if !strings.HasPrefix(string(edited), "!hello from smb") {
		t.Fatalf("F4 save to SMB share did not persist: %q", string(edited))
	}

	// 6) F7 MkDir on SMB share.
	drive(m, keyType(tea.KeyF7))
	for _, r := range "docs" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyEnter))
	if info, err := os.Stat(filepath.Join(shareRoot, "docs")); err != nil || !info.IsDir() {
		t.Fatalf("F7 mkdir on SMB failed: err=%v msg=%q", err, m.message)
	}

	// 7) F5 Copy SMB -> Local (panel 0 -> panel 1).
	selectEntry(t, m, "hello.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, err := os.ReadFile(filepath.Join(localDir, "hello.txt")); err != nil || !strings.HasPrefix(string(got), "!hello from smb") {
		t.Fatalf("F5 SMB->Local copy failed: err=%v got=%q msg=%q", err, string(got), m.message)
	}

	// 8) Switch to panel 1 (local) and F5 Copy Local -> SMB.
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, err := os.ReadFile(filepath.Join(shareRoot, "upload.txt")); err != nil || string(got) != "local payload" {
		t.Fatalf("F5 Local->SMB copy failed: err=%v got=%q msg=%q", err, string(got), m.message)
	}

	// 9) Switch back to panel 0 (SMB) and F8 Delete upload.txt.
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "upload.txt")
	drive(m, keyType(tea.KeyF8))
	drive(m, keyRune('y'))
	if _, err := os.Stat(filepath.Join(shareRoot, "upload.txt")); !os.IsNotExist(err) {
		t.Fatalf("F8 delete on SMB failed: err=%v msg=%q", err, m.message)
	}

	// 10) Backspace at share root "/" unmounts share -> back to smb://nas.local landing on "public".
	drive(m, keyType(tea.KeyBackspace))
	if !p0.isSMBShares() || p0.entries[p0.cursor].name != "public" {
		t.Fatalf("Backspace at share root did not return to share list: path=%q cursor=%v", p0.displayPath(), p0.entries[p0.cursor].name)
	}

	// 11) Backspace at smb://nas.local returns to net://local landing on 192.168.1.50.
	drive(m, keyType(tea.KeyBackspace))
	if !p0.netBrowse || p0.entries[p0.cursor].name != "192.168.1.50" {
		t.Fatalf("Backspace at smb://host did not return to net://local: netBrowse=%v cursor=%v", p0.netBrowse, p0.entries[p0.cursor].name)
	}

	// 12) Re-enter 192.168.1.50 -> uses saved keyring creds automatically with NO popup!
	prevAttempts := dialAttempts
	drive(m, keyType(tea.KeyEnter))
	if m.pop != nil {
		t.Fatalf("expected silent reconnect using saved keyring creds, got popup=%+v", m.pop)
	}
	if p0.smb == nil || dialAttempts != prevAttempts+1 {
		t.Fatalf("auto-reconnect with saved creds failed: smb=%v attempts=%d msg=%q", p0.smb, dialAttempts, m.message)
	}

	// 13) Connections -> Network submenu now lists saved "nas.local" bookmark, and Disconnect returns to localDir.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('n'))
	if !strings.Contains(stripSGR(m.View()), "nas.local") {
		t.Fatalf("Network submenu missing saved SMB bookmark:\n%s", stripSGR(m.View()))
	}
	drive(m, keyType(tea.KeyEsc)) // close submenu
	drive(m, keyRune('d'))        // Disconnect
	if p0.smb != nil || p0.netBrowse || p0.path != localDir {
		t.Fatalf("Disconnect did not restore localDir: smb=%v net=%v path=%q", p0.smb, p0.netBrowse, p0.path)
	}
}

func TestSMBQuickConnectDialogAndKeyringUnavailableWarning(t *testing.T) {
	localDir := t.TempDir()
	shareRoot := t.TempDir()
	cfgDir := t.TempDir()

	failingStore := newMockCredStore()
	failingStore.setErr = errors.New("secret service offline")

	m := NewModel(localDir).(*model)
	m.smbConfigDir = cfgDir
	m.smbCreds = failingStore
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	m.smbOpenSession = func(_ context.Context, host string, port int, domain, username, password string) (smbSession, error) {
		if host == "10.0.0.9" && port == 445 && username == "admin" && password == "pw" {
			return &fakeSMBSession{shares: map[string]string{"data": shareRoot}}, nil
		}
		return nil, &smb2.ResponseError{Code: ntStatusLogonFailure}
	}

	// Open Connections -> Network -> Quick Connect (SMB)...
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('n'))
	drive(m, keyRune('q'))

	if m.pop == nil || m.pop.kind != popSMBQuickConnect {
		t.Fatalf("expected popSMBQuickConnect, got %+v", m.pop)
	}
	// Verify 80x24 rendering of Quick Connect (SMB).
	qcView := m.View()
	for i, ln := range strings.Split(qcView, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("SMB Quick Connect row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}

	sqc := m.pop.sqc
	sqc.host = []rune("10.0.0.9/data")
	sqc.user = []rune("admin")
	sqc.pass = []rune("pw")
	sqc.save = true
	sqc.focus = sqcFocusButtons
	m.pop.sel = 0
	drive(m, keyType(tea.KeyEnter))

	p0 := m.panels[0]
	if p0.smb == nil || p0.displayPath() != "smb://10.0.0.9/data:/" {
		t.Fatalf("Quick Connect SMB failed: path=%q msg=%q", p0.displayPath(), m.message)
	}
	// Connection must succeed, status must clearly warn credentials were NOT saved,
	// and NO plaintext credentials file may exist.
	if !strings.Contains(m.message, "not saved:") {
		t.Fatalf("expected keyring-unavailable warning in status message, got %q", m.message)
	}
	if entries, _ := os.ReadDir(cfgDir); len(entries) != 0 {
		t.Fatalf("expected no files written when keyring fails, found %d", len(entries))
	}
}

func TestSMBGuestFallbackInsteadOfAnonymous(t *testing.T) {
	if got := smbEffectiveUser(""); got != "Guest" {
		t.Fatalf("smbEffectiveUser(\"\") = %q, want Guest", got)
	}
	if got := smbEffectiveUser("pi"); got != "pi" {
		t.Fatalf("smbEffectiveUser(\"pi\") = %q, want pi", got)
	}
	if !isSMBAuthError(&smb2.ResponseError{Code: ntStatusNoSuchUser}) {
		t.Fatal("expected STATUS_NO_SUCH_USER to be treated as auth error")
	}
	if !isSMBAuthError(&smb2.InternalError{Message: "Anonymous account is not supported yet. Use guest account instead"}) {
		t.Fatal("expected go-smb2 Anonymous account error to trigger auth prompt")
	}

	var seenUsers []string
	openFn := func(_ context.Context, _ string, _ int, _, username, password string) (smbSession, error) {
		seenUsers = append(seenUsers, username)
		if username == "" {
			return nil, &smb2.InternalError{Message: "Anonymous account is not supported yet. Use guest account instead"}
		}
		if username == "pi" && password == "raspberry" {
			return &fakeSMBSession{shares: map[string]string{"home": t.TempDir()}}, nil
		}
		return nil, &smb2.ResponseError{Code: ntStatusLogonFailure}
	}

	cli, err := dialSMB(context.Background(), t.TempDir(), newMockCredStore(), smbDialRequest{
		Alias:   "raspberrypi.local",
		Host:    "192.168.1.42",
		FromNet: true,
	}, smbConnectCallbacks{
		askCreds: func(_ context.Context, info smbCredsPromptInfo) (smbCredsReply, error) {
			if info.Username == "Guest" {
				t.Errorf("credentials prompt should not prefill Guest, got %q", info.Username)
			}
			return smbCredsReply{Username: "pi", Password: "raspberry", OK: true}, nil
		},
	}, openFn)
	if err != nil {
		t.Fatalf("dialSMB failed: %v", err)
	}
	defer cli.Close()

	if len(seenUsers) != 2 || seenUsers[0] != "Guest" || seenUsers[1] != "pi" {
		t.Fatalf("dialed usernames = %v, want [Guest pi]", seenUsers)
	}
}

func TestSMBErrorShowsDialogPopup(t *testing.T) {
	localDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "media-unmounted") // deliberately does not exist

	m := NewModel(localDir).(*model)
	m.smbConfigDir = t.TempDir()
	m.smbCreds = newMockCredStore()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// 1) Connection error (e.g. connection refused) opens red DN Error popup.
	m.smbOpenSession = func(_ context.Context, _ string, _ int, _, _, _ string) (smbSession, error) {
		return nil, errors.New("dial tcp 192.168.1.42:445: connect: connection refused")
	}
	cmd := m.startSMBConnect(smbDialRequest{Alias: "nas.local", Host: "192.168.1.42"})
	for cmd != nil {
		var nm tea.Model
		nm, cmd = m.Update(cmd())
		m = nm.(*model)
	}
	if m.pop == nil || m.pop.kind != popInfo || !m.pop.danger || m.pop.title != "SMB Connection Error" {
		t.Fatalf("expected red SMB Connection Error popup, got pop=%+v", m.pop)
	}
	view := m.View()
	plain := stripSGR(view)
	if !strings.Contains(plain, "connection refused") {
		t.Fatalf("error popup missing error text:\n%s", plain)
	}
	for i, ln := range strings.Split(view, "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("SMB error popup row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	drive(m, keyType(tea.KeyEnter)) // dismiss
	if m.pop != nil {
		t.Fatal("Enter did not dismiss SMB error popup")
	}

	// 2) Share mounts on protocol level, but ReadDir fails (e.g. unmounted share):
	// panel must stay cleanly on smb://nas.local (no fake "error:" row!)
	// and raise red SMB Share Error popup with the full error text.
	m.smbOpenSession = func(_ context.Context, _ string, _ int, _, _, _ string) (smbSession, error) {
		return &fakeSMBSession{shares: map[string]string{"MediaShare": missingDir}}, nil
	}
	cmd = m.startSMBConnect(smbDialRequest{Alias: "nas.local", Host: "192.168.1.42"})
	for cmd != nil {
		var nm tea.Model
		nm, cmd = m.Update(cmd())
		m = nm.(*model)
	}
	if m.pop != nil || !m.panels[0].isSMBShares() {
		t.Fatalf("expected share list, got pop=%+v path=%q", m.pop, m.panels[0].displayPath())
	}

	selectEntry(t, m, "MediaShare")
	drive(m, keyType(tea.KeyEnter))
	if m.pop == nil || m.pop.kind != popInfo || !m.pop.danger || m.pop.title != "SMB Share Error" {
		t.Fatalf("expected red SMB Share Error popup on unreadable share, got pop=%+v msg=%q", m.pop, m.message)
	}
	if !m.panels[0].isSMBShares() {
		t.Fatalf("panel should revert cleanly to smb://host share list, got path=%q", m.panels[0].displayPath())
	}
	for _, e := range m.panels[0].entries {
		if strings.HasPrefix(e.name, "error: ") {
			t.Fatalf("panel should not show fake error row: %+v", e)
		}
	}
	errPlain := stripSGR(m.View())
	if !strings.Contains(errPlain, "MediaShare") || !strings.Contains(errPlain, "no such file") {
		t.Fatalf("SMB Share Error popup missing full error detail:\n%s", errPlain)
	}
	drive(m, keyType(tea.KeyEsc))
	if m.pop != nil {
		t.Fatal("Esc did not dismiss SMB Share Error popup")
	}
}

func TestUnreadableLocalMountDirShowsErrorPopup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 directory permissions")
	}
	base := t.TempDir()
	badMount := filepath.Join(base, "MediaShare")
	if err := os.Mkdir(badMount, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badMount, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(badMount, 0o755) })

	m := NewModel(base).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	selectEntry(t, m, "MediaShare")
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pop.kind != popInfo || !m.pop.danger || m.pop.title != "Directory Error" {
		t.Fatalf("expected red Directory Error popup, got pop=%+v msg=%q", m.pop, m.message)
	}
	// Panel must stay cleanly in base with cursor still on MediaShare and no fake error row.
	if m.panels[0].path != base {
		t.Fatalf("panel entered broken dir: path=%q want %q", m.panels[0].path, base)
	}
	for _, e := range m.panels[0].entries {
		if strings.HasPrefix(e.name, "error: ") {
			t.Fatalf("panel showed fake error row: %+v", e)
		}
	}
	if m.panels[0].entries[m.panels[0].cursor].name != "MediaShare" {
		t.Fatalf("cursor = %q, want MediaShare", m.panels[0].entries[m.panels[0].cursor].name)
	}
	if !strings.Contains(stripSGR(m.View()), "MediaShare") {
		t.Fatalf("error popup missing directory name:\n%s", stripSGR(m.View()))
	}
}
