package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hirochachacha/go-smb2"
)

// NTSTATUS codes indicating SMB authentication / authorization failure.
const (
	ntStatusAccessDenied        uint32 = 0xC0000022
	ntStatusNoSuchUser          uint32 = 0xC0000064
	ntStatusWrongPassword       uint32 = 0xC000006A
	ntStatusLogonFailure        uint32 = 0xC000006D
	ntStatusAccountRestriction  uint32 = 0xC000006E
	ntStatusInvalidLogonHours   uint32 = 0xC000006F
	ntStatusPasswordExpired     uint32 = 0xC0000071
	ntStatusAccountDisabled     uint32 = 0xC0000072
	ntStatusNetworkAccessDenied uint32 = 0xC00000CA
	ntStatusLogonNotGranted     uint32 = 0xC0000155
	ntStatusLogonTypeNotGranted uint32 = 0xC000015B
	ntStatusUserSessionDeleted  uint32 = 0xC0000203
	ntStatusAccountLockedOut    uint32 = 0xC0000234
)

// smbEffectiveUser maps an empty username to "Guest" because go-smb2's
// NTLMInitiator explicitly rejects User == "" ("Anonymous account is not
// supported yet. Use guest account instead").
func smbEffectiveUser(username string) string {
	u := strings.TrimSpace(username)
	if u == "" {
		return "Guest"
	}
	return u
}

// smbShareHandle is the minimal mounted-share interface backed by
// *smb2.Share in production and an in-memory/tempdir fake in tests.
type smbShareHandle interface {
	Stat(name string) (os.FileInfo, error)
	Lstat(name string) (os.FileInfo, error)
	ReadDir(dirname string) ([]os.FileInfo, error)
	Open(name string) (io.ReadCloser, error)
	OpenFile(name string, flag int, perm os.FileMode) (writeFileHandle, error)
	Mkdir(name string, perm os.FileMode) error
	MkdirAll(path string, perm os.FileMode) error
	Remove(name string) error
	Rename(oldpath, newpath string) error
	Readlink(name string) (string, error)
	Symlink(target, linkpath string) error
	Chtimes(name string, atime, mtime time.Time) error
	Umount() error
}

// smbSession abstracts an authenticated SMB2/SMB3 session for listing
// shares and mounting a share handle.
type smbSession interface {
	ListSharenames(ctx context.Context) ([]string, error)
	Mount(ctx context.Context, share string) (smbShareHandle, error)
	Close() error
}

// smb2ShareAdapter adapts *smb2.Share to smbShareHandle.
type smb2ShareAdapter struct {
	s *smb2.Share
}

func (a smb2ShareAdapter) Stat(name string) (os.FileInfo, error)         { return a.s.Stat(name) }
func (a smb2ShareAdapter) Lstat(name string) (os.FileInfo, error)        { return a.s.Lstat(name) }
func (a smb2ShareAdapter) ReadDir(dirname string) ([]os.FileInfo, error) { return a.s.ReadDir(dirname) }
func (a smb2ShareAdapter) Open(name string) (io.ReadCloser, error)       { return a.s.Open(name) }
func (a smb2ShareAdapter) Mkdir(name string, perm os.FileMode) error     { return a.s.Mkdir(name, perm) }
func (a smb2ShareAdapter) MkdirAll(p string, perm os.FileMode) error     { return a.s.MkdirAll(p, perm) }
func (a smb2ShareAdapter) Remove(name string) error                      { return a.s.Remove(name) }
func (a smb2ShareAdapter) Rename(o, n string) error                      { return a.s.Rename(o, n) }
func (a smb2ShareAdapter) Readlink(name string) (string, error)          { return a.s.Readlink(name) }
func (a smb2ShareAdapter) Symlink(target, linkpath string) error {
	return a.s.Symlink(target, linkpath)
}
func (a smb2ShareAdapter) Chtimes(name string, atime, mtime time.Time) error {
	return a.s.Chtimes(name, atime, mtime)
}
func (a smb2ShareAdapter) Umount() error { return a.s.Umount() }

func (a smb2ShareAdapter) OpenFile(name string, flag int, perm os.FileMode) (writeFileHandle, error) {
	return a.s.OpenFile(name, flag, perm)
}

// smb2SessionAdapter adapts a live *smb2.Session + TCP net.Conn to smbSession.
type smb2SessionAdapter struct {
	conn net.Conn
	sess *smb2.Session
}

func (a *smb2SessionAdapter) ListSharenames(ctx context.Context) ([]string, error) {
	return a.sess.WithContext(ctx).ListSharenames()
}

func (a *smb2SessionAdapter) Mount(ctx context.Context, share string) (smbShareHandle, error) {
	sh, err := a.sess.WithContext(ctx).Mount(share)
	if err != nil {
		return nil, err
	}
	return smb2ShareAdapter{s: sh}, nil
}

func (a *smb2SessionAdapter) Close() error {
	var firstErr error
	if a.sess != nil {
		if err := a.sess.Logoff(); err != nil {
			firstErr = err
		}
	}
	if a.conn != nil {
		if err := a.conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// smbOpenSessionFunc dials a raw SMB2/SMB3 session for host:port.
type smbOpenSessionFunc func(ctx context.Context, host string, port int, domain, username, password string) (smbSession, error)

// openSMB2Session opens a real SMB2/SMB3 session over TCP using NTLMv2.
func openSMB2Session(ctx context.Context, host string, port int, domain, username, password string) (smbSession, error) {
	if port <= 0 {
		port = 445
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var d net.Dialer
	d.Timeout = 10 * time.Second
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	// Abort a stalled SMB negotiate/auth immediately when ctx cancels.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	dialer := &smb2.Dialer{
		Initiator: &smb2.NTLMInitiator{
			User:     smbEffectiveUser(username),
			Password: password,
			Domain:   domain,
		},
	}
	sess, err := dialer.DialContext(ctx, conn)
	close(done)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &smb2SessionAdapter{conn: conn, sess: sess}, nil
}

var smbConnSeq atomic.Uint64

// smbClient wraps a live SMB session (either browsing the host's share
// list at smb://host or mounted on a specific share at smb://host/share)
// and implements fileSystem when a share is mounted.
type smbClient struct {
	seq       uint64
	alias     string // display label (e.g. nas.local or IP)
	host      string // dialed IP or hostname
	port      int
	domain    string
	username  string
	session   smbSession
	shareName string         // "" = host share listing, non-empty = mounted share
	share     smbShareHandle // non-nil when shareName != ""
	shares    []string       // visible share names on host
	fromNet   bool           // true if entered from net://local
	saveWarn  string         // non-empty if connection succeeded but keyring save failed
	mu        sync.Mutex
	closeOnce sync.Once
}

func newSMBClient(alias, host string, port int, domain, username string, sess smbSession, shares []string, fromNet bool) *smbClient {
	if alias == "" {
		alias = host
	}
	if port <= 0 {
		port = 445
	}
	return &smbClient{
		seq:      smbConnSeq.Add(1),
		alias:    alias,
		host:     host,
		port:     port,
		domain:   domain,
		username: username,
		session:  sess,
		shares:   filterVisibleShares(shares),
		fromNet:  fromNet,
	}
}

// currentShareName returns the mounted share name under c.mu so callers
// reading UI paths never race with background mountShare/unmountShare calls.
func (c *smbClient) currentShareName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shareName
}

// displayPrefix returns "smb://<alias>" when viewing the share list,
// or "smb://<alias>/<share>" when a share is mounted.
func (c *smbClient) displayPrefix() string {
	name := c.alias
	if name == "" {
		name = c.host
	}
	if share := c.currentShareName(); share != "" {
		return "smb://" + name + "/" + share
	}
	return "smb://" + name
}

// displayPathFor formats the full SMB panel path atomically with respect
// to background share mount transitions.
func (c *smbClient) displayPathFor(dir string) string {
	name := c.alias
	if name == "" {
		name = c.host
	}
	if share := c.currentShareName(); share != "" {
		return "smb://" + name + "/" + share + ":" + dir
	}
	return "smb://" + name
}

func (c *smbClient) mountShare(ctx context.Context, shareName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil {
		return errors.New("SMB session closed")
	}
	if c.share != nil {
		_ = c.share.Umount()
		c.share = nil
		c.shareName = ""
	}
	sh, err := c.session.Mount(ctx, shareName)
	if err != nil {
		return err
	}
	c.share = sh
	c.shareName = shareName
	return nil
}

func (c *smbClient) unmountShare() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.share != nil {
		_ = c.share.Umount()
		c.share = nil
	}
	c.shareName = ""
}

func (c *smbClient) Close() error {
	var firstErr error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		sh := c.share
		c.share = nil
		c.shareName = ""
		sess := c.session
		c.session = nil
		c.mu.Unlock()

		if sh != nil {
			if err := sh.Umount(); err != nil {
				firstErr = err
			}
		}
		if sess != nil {
			if err := sess.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

// smbRelPath translates a panel POSIX path ("/docs/a.txt" or "/") into
// the relative share path expected by go-smb2 ("docs/a.txt" or ".").
func smbRelPath(p string) string {
	clean := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" {
		return "."
	}
	return clean
}

// fileSystem implementation for a mounted SMB share.
func (c *smbClient) ID() string                 { return fmt.Sprintf("smb:%d/%s", c.seq, c.currentShareName()) }
func (c *smbClient) Join(elem ...string) string { return path.Join(elem...) }
func (c *smbClient) Dir(p string) string        { return path.Dir(p) }
func (c *smbClient) Base(p string) string       { return path.Base(p) }
func (c *smbClient) Clean(p string) string      { return path.Clean(p) }
func (c *smbClient) IsAbs(p string) bool        { return path.IsAbs(p) }

func (c *smbClient) IsSubpath(src, dst string) bool {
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

func (c *smbClient) SameFile(p1, p2 string, _, _ os.FileInfo) bool {
	return path.Clean(p1) == path.Clean(p2)
}

func (c *smbClient) activeShare() (smbShareHandle, error) {
	c.mu.Lock()
	sh := c.share
	c.mu.Unlock()
	if sh == nil {
		return nil, errors.New("no SMB share mounted")
	}
	return sh, nil
}

func (c *smbClient) Stat(p string) (os.FileInfo, error) {
	sh, err := c.activeShare()
	if err != nil {
		return nil, err
	}
	return sh.Stat(smbRelPath(p))
}

func (c *smbClient) Lstat(p string) (os.FileInfo, error) {
	sh, err := c.activeShare()
	if err != nil {
		return nil, err
	}
	return sh.Lstat(smbRelPath(p))
}

func (c *smbClient) ReadDir(p string) ([]os.FileInfo, error) {
	sh, err := c.activeShare()
	if err != nil {
		return nil, err
	}
	return sh.ReadDir(smbRelPath(p))
}

func (c *smbClient) Open(p string) (io.ReadCloser, error) {
	sh, err := c.activeShare()
	if err != nil {
		return nil, err
	}
	return sh.Open(smbRelPath(p))
}

func (c *smbClient) OpenFile(p string, flag int, perm os.FileMode) (writeFileHandle, error) {
	sh, err := c.activeShare()
	if err != nil {
		return nil, err
	}
	return sh.OpenFile(smbRelPath(p), flag, perm)
}

func (c *smbClient) Mkdir(p string, perm os.FileMode) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.Mkdir(smbRelPath(p), perm)
}

func (c *smbClient) MkdirAll(p string, perm os.FileMode) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.MkdirAll(smbRelPath(p), perm)
}

func (c *smbClient) Remove(p string) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.Remove(smbRelPath(p))
}

func (c *smbClient) Rename(oldpath, newpath string) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.Rename(smbRelPath(oldpath), smbRelPath(newpath))
}

func (c *smbClient) Readlink(p string) (string, error) {
	sh, err := c.activeShare()
	if err != nil {
		return "", err
	}
	return sh.Readlink(smbRelPath(p))
}

func (c *smbClient) Symlink(oldname, newname string) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.Symlink(oldname, smbRelPath(newname))
}

func (c *smbClient) Chtimes(p string, atime, mtime time.Time) error {
	sh, err := c.activeShare()
	if err != nil {
		return err
	}
	return sh.Chtimes(smbRelPath(p), atime, mtime)
}

// filterVisibleShares strips IPC$ (virtual RPC pipe share) and orders
// regular user shares alphabetically ahead of hidden administrative
// shares ending in '$'.
func filterVisibleShares(raw []string) []string {
	var regular, admin []string
	seen := make(map[string]bool, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" || strings.EqualFold(s, "IPC$") {
			continue
		}
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		if strings.HasSuffix(s, "$") {
			admin = append(admin, s)
		} else {
			regular = append(regular, s)
		}
	}
	sort.Slice(regular, func(i, j int) bool { return strings.ToLower(regular[i]) < strings.ToLower(regular[j]) })
	sort.Slice(admin, func(i, j int) bool { return strings.ToLower(admin[i]) < strings.ToLower(admin[j]) })
	return append(regular, admin...)
}

// isSMBAuthError reports whether err indicates SMB authentication or
// authorization failed so the UI can prompt for username/password.
func isSMBAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	var respErr *smb2.ResponseError
	if errors.As(err, &respErr) {
		switch respErr.Code {
		case ntStatusAccessDenied,
			ntStatusNoSuchUser,
			ntStatusWrongPassword,
			ntStatusLogonFailure,
			ntStatusAccountRestriction,
			ntStatusInvalidLogonHours,
			ntStatusPasswordExpired,
			ntStatusAccountDisabled,
			ntStatusNetworkAccessDenied,
			ntStatusLogonNotGranted,
			ntStatusLogonTypeNotGranted,
			ntStatusUserSessionDeleted,
			ntStatusAccountLockedOut:
			return true
		}
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "logon") ||
		strings.Contains(low, "access is denied") ||
		strings.Contains(low, "access denied") ||
		strings.Contains(low, "authentication") ||
		strings.Contains(low, "permission denied") ||
		strings.Contains(low, "wrong password") ||
		strings.Contains(low, "anonymous account")
}

// smbDialRequest carries parameters for connecting to an SMB host/share.
type smbDialRequest struct {
	Alias        string   // display label (e.g. nas.local)
	Host         string   // IP or DNS/.local hostname to dial
	Candidates   []string // extra names (IP, .local, DNS) used to look up saved creds
	Port         int      // default 445
	Share        string   // optional share to mount immediately after auth
	Domain       string
	Username     string
	Password     string
	ExplicitAuth bool // true when credentials came from Quick Connect / user input
	SaveCreds    bool // persist metadata + keyring password on success
	FromNet      bool // true when launched from net://local
}

// smbCredsPromptInfo describes the prompt shown when SMB requires auth.
type smbCredsPromptInfo struct {
	Host     string
	Alias    string
	Share    string
	Domain   string
	Username string
	Reason   string // e.g. "Authentication required" or "Login failed — try again"
}

// smbCredsReply carries the user's answer from the SMB Credentials popup.
type smbCredsReply struct {
	Domain   string
	Username string
	Password string
	Save     bool
	OK       bool
}

// smbConnectCallbacks bridges interactive SMB credential prompts back
// to the Bubble Tea UI.
type smbConnectCallbacks struct {
	askCreds func(ctx context.Context, info smbCredsPromptInfo) (smbCredsReply, error)
}

// dialSMB establishes an SMB2/SMB3 session, lists shares (and mounts
// req.Share if specified), trying saved credentials or guest first and
// prompting via cb.askCreds whenever authentication is required.
func dialSMB(
	ctx context.Context,
	configDir string,
	store smbCredStore,
	req smbDialRequest,
	cb smbConnectCallbacks,
	openSess smbOpenSessionFunc,
) (*smbClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if openSess == nil {
		openSess = openSMB2Session
	}
	if store == nil {
		store = defaultSMBCredStore
	}
	host := strings.TrimSpace(req.Host)
	if host == "" {
		return nil, errors.New("SMB host is required")
	}
	port := req.Port
	if port <= 0 {
		port = 445
	}
	alias := strings.TrimSpace(req.Alias)
	if alias == "" {
		alias = host
	}
	share := strings.Trim(strings.TrimSpace(req.Share), "/\\")

	domain := strings.TrimSpace(req.Domain)
	username := strings.TrimSpace(req.Username)
	password := req.Password
	saveCreds := req.SaveCreds

	// Look up saved credentials (metadata from smb.json + password from
	// OS keyring) when not explicitly provided by the caller.
	var savedFound bool
	if !req.ExplicitAuth && username == "" && password == "" {
		cands := append([]string{host, alias}, req.Candidates...)
		if saved, pw, ok := lookupSavedSMBCreds(configDir, store, cands...); ok {
			savedFound = true
			if domain == "" {
				domain = saved.Domain
			}
			username = saved.Username
			password = pw
			if share == "" && saved.Share != "" && !req.FromNet {
				share = saved.Share
			}
		}
	}

	attemptConnect := func(dom, usr, pw string) (*smbClient, error) {
		wireUser := smbEffectiveUser(usr)
		sess, err := openSess(ctx, host, port, dom, wireUser, pw)
		if err != nil {
			return nil, err
		}
		shares, listErr := sess.ListSharenames(ctx)
		if share != "" {
			cli := newSMBClient(alias, host, port, dom, usr, sess, shares, req.FromNet)
			if merr := cli.mountShare(ctx, share); merr != nil {
				_ = cli.Close()
				return nil, merr
			}
			return cli, nil
		}
		if listErr != nil {
			_ = sess.Close()
			return nil, listErr
		}
		return newSMBClient(alias, host, port, dom, usr, sess, shares, req.FromNet), nil
	}

	// First attempt: saved credentials (if any), explicit creds, or guest.
	cli, err := attemptConnect(domain, username, password)
	if err == nil {
		if saveCreds {
			if serr := persistSMBCreds(configDir, store, smbHostEntry{
				Name:     alias,
				Host:     host,
				Port:     port,
				Share:    share,
				Domain:   domain,
				Username: username,
			}, password); serr != nil {
				cli.saveWarn = serr.Error()
			}
		}
		return cli, nil
	}

	// Non-auth errors (connection refused, timeout, cancelled) fail immediately.
	if !isSMBAuthError(err) || cb.askCreds == nil {
		return nil, err
	}

	reason := "Authentication required for SMB access"
	if req.ExplicitAuth || savedFound {
		reason = "Login failed — enter username and password"
	}
	defUser := username
	if defUser == "" {
		defUser = currentOSUser()
	}

	for attempts := 0; attempts < 5; attempts++ {
		ans, perr := cb.askCreds(ctx, smbCredsPromptInfo{
			Host:     host,
			Alias:    alias,
			Share:    share,
			Domain:   domain,
			Username: defUser,
			Reason:   reason,
		})
		if perr != nil {
			return nil, perr
		}
		if !ans.OK {
			return nil, context.Canceled
		}
		domain = strings.TrimSpace(ans.Domain)
		username = strings.TrimSpace(ans.Username)
		password = ans.Password
		defUser = username

		cli, err = attemptConnect(domain, username, password)
		if err == nil {
			if ans.Save {
				if serr := persistSMBCreds(configDir, store, smbHostEntry{
					Name:     alias,
					Host:     host,
					Port:     port,
					Share:    share,
					Domain:   domain,
					Username: username,
				}, password); serr != nil {
					cli.saveWarn = serr.Error()
				}
			}
			return cli, nil
		}
		if !isSMBAuthError(err) {
			return nil, err
		}
		reason = "Login failed — check username and password"
	}
	return nil, err
}
