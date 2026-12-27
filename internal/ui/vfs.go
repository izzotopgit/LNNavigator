package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// writeFileHandle is the minimal file-writer interface shared by
// *os.File (localFS) and *sftp.File (remoteFS).
type writeFileHandle interface {
	io.WriteCloser
	Sync() error
	Truncate(size int64) error
}

// fileSystem abstracts host OS and remote SFTP filesystems behind one
// cohesive interface so copy, move, delete, mkdir, archive extraction,
// and the F3/F4 viewer/editor work identically across local and remote
// panels.
type fileSystem interface {
	ID() string // "local" or "sftp:<n>"
	Join(elem ...string) string
	Dir(p string) string
	Base(p string) string
	Clean(p string) string
	IsAbs(p string) bool
	IsSubpath(src, dst string) bool
	SameFile(p1, p2 string, fi1, fi2 os.FileInfo) bool

	Stat(p string) (os.FileInfo, error)
	Lstat(p string) (os.FileInfo, error)
	ReadDir(p string) ([]os.FileInfo, error)
	Open(p string) (io.ReadCloser, error)
	OpenFile(p string, flag int, perm os.FileMode) (writeFileHandle, error)
	Mkdir(p string, perm os.FileMode) error
	MkdirAll(p string, perm os.FileMode) error
	Remove(p string) error
	Rename(oldpath, newpath string) error
	Readlink(p string) (string, error)
	Symlink(oldname, newname string) error
	Chtimes(p string, atime, mtime time.Time) error
}

// localFS implements fileSystem on top of the host OS.
type localFS struct{}

var hostFS fileSystem = localFS{}

func (localFS) ID() string                                { return "local" }
func (localFS) Join(elem ...string) string                { return filepath.Join(elem...) }
func (localFS) Dir(p string) string                       { return filepath.Dir(p) }
func (localFS) Base(p string) string                      { return filepath.Base(p) }
func (localFS) Clean(p string) string                     { return filepath.Clean(p) }
func (localFS) IsAbs(p string) bool                       { return filepath.IsAbs(p) }
func (localFS) IsSubpath(src, dst string) bool            { return isSubpath(src, dst) }
func (localFS) Stat(p string) (os.FileInfo, error)        { return os.Stat(p) }
func (localFS) Lstat(p string) (os.FileInfo, error)       { return os.Lstat(p) }
func (localFS) Mkdir(p string, perm os.FileMode) error    { return os.Mkdir(p, perm) }
func (localFS) MkdirAll(p string, perm os.FileMode) error { return os.MkdirAll(p, perm) }
func (localFS) Remove(p string) error                     { return os.Remove(p) }
func (localFS) Rename(o, n string) error                  { return os.Rename(o, n) }
func (localFS) Readlink(p string) (string, error)         { return os.Readlink(p) }
func (localFS) Symlink(o, n string) error                 { return os.Symlink(o, n) }
func (localFS) Chtimes(p string, a, m time.Time) error    { return os.Chtimes(p, a, m) }

func (localFS) SameFile(p1, p2 string, fi1, fi2 os.FileInfo) bool {
	return isSameEntry(p1, p2, fi1, fi2)
}

func (localFS) ReadDir(p string) ([]os.FileInfo, error) {
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(entries))
	for _, de := range entries {
		info, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	return out, nil
}

func (localFS) Open(p string) (io.ReadCloser, error) {
	return os.Open(p)
}

func (localFS) OpenFile(p string, flag int, perm os.FileMode) (writeFileHandle, error) {
	return os.OpenFile(p, flag, perm)
}

// remoteConnSeq assigns a unique ID to every live SFTP connection so
// two connections to the same host (or different hosts) are tracked
// cleanly.
var remoteConnSeq atomic.Uint64

// remoteFS wraps a live SSH + SFTP session and implements fileSystem
// using POSIX forward-slash paths.
type remoteFS struct {
	id         string
	scheme     string // "sftp" (default) or "cloud" (rclone serve sftp --stdio)
	alias      string // display label (from Host alias, host/IP, or rclone remote name)
	host       string
	user       string
	port       int
	homeDir    string // initial remote working directory
	sshClient  *ssh.Client
	sftpClient *sftp.Client
	closers    []io.Closer // extra connections (agent socket, ProxyJump hops, child process)
	saveWarn   string      // non-empty if connection succeeded but OS keyring save failed
	closeOnce  sync.Once
}

func newRemoteFS(alias, host, user string, port int, sshCli *ssh.Client, sftpCli *sftp.Client, closers ...io.Closer) *remoteFS {
	home := "/"
	if wd, err := sftpCli.Getwd(); err == nil && wd != "" {
		home = path.Clean(wd)
	}
	seq := remoteConnSeq.Add(1)
	return &remoteFS{
		id:         fmt.Sprintf("sftp:%d", seq),
		scheme:     "sftp",
		alias:      alias,
		host:       host,
		user:       user,
		port:       port,
		homeDir:    home,
		sshClient:  sshCli,
		sftpClient: sftpCli,
		closers:    closers,
	}
}

func newCloudRemoteFS(alias string, sftpCli *sftp.Client, closers ...io.Closer) *remoteFS {
	home := "/"
	if wd, err := sftpCli.Getwd(); err == nil && wd != "" {
		home = path.Clean(wd)
	}
	seq := remoteConnSeq.Add(1)
	return &remoteFS{
		id:         fmt.Sprintf("cloud:%d", seq),
		scheme:     "cloud",
		alias:      alias,
		homeDir:    home,
		sftpClient: sftpCli,
		closers:    closers,
	}
}

func (r *remoteFS) isCloud() bool {
	return r != nil && r.scheme == "cloud"
}

// displayPrefix returns the scheme://alias header prefix shown in panel
// titles and the status bar, e.g. "sftp://prod-web" or "cloud://gdrive".
func (r *remoteFS) displayPrefix() string {
	scheme := r.scheme
	if scheme == "" {
		scheme = "sftp"
	}
	name := r.alias
	if name == "" {
		name = r.host
	}
	return scheme + "://" + name
}

func (r *remoteFS) Close() error {
	var firstErr error
	r.closeOnce.Do(func() {
		if r.sftpClient != nil {
			if err := r.sftpClient.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if r.sshClient != nil {
			if err := r.sshClient.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		for _, c := range r.closers {
			if c != nil {
				if err := c.Close(); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
	})
	return firstErr
}

func (r *remoteFS) ID() string                 { return r.id }
func (r *remoteFS) Join(elem ...string) string { return path.Join(elem...) }
func (r *remoteFS) Dir(p string) string        { return path.Dir(p) }
func (r *remoteFS) Base(p string) string       { return path.Base(p) }
func (r *remoteFS) Clean(p string) string      { return path.Clean(p) }
func (r *remoteFS) IsAbs(p string) bool        { return path.IsAbs(p) }

func (r *remoteFS) IsSubpath(src, dst string) bool {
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

func (r *remoteFS) SameFile(p1, p2 string, _, _ os.FileInfo) bool {
	return path.Clean(p1) == path.Clean(p2)
}

func (r *remoteFS) Stat(p string) (os.FileInfo, error)  { return r.sftpClient.Stat(p) }
func (r *remoteFS) Lstat(p string) (os.FileInfo, error) { return r.sftpClient.Lstat(p) }

func (r *remoteFS) ReadDir(p string) ([]os.FileInfo, error) {
	return r.sftpClient.ReadDir(p)
}

func (r *remoteFS) Open(p string) (io.ReadCloser, error) {
	return r.sftpClient.Open(p)
}

type sftpWriteHandle struct {
	f *sftp.File
}

func (h sftpWriteHandle) Write(p []byte) (int, error) { return h.f.Write(p) }
func (h sftpWriteHandle) Close() error                { return h.f.Close() }
func (h sftpWriteHandle) Sync() error                 { return nil }
func (h sftpWriteHandle) Truncate(size int64) error   { return h.f.Truncate(size) }

func (r *remoteFS) OpenFile(p string, flag int, perm os.FileMode) (writeFileHandle, error) {
	f, err := r.sftpClient.OpenFile(p, flag)
	if err != nil {
		return nil, err
	}
	if flag&os.O_APPEND != 0 {
		if _, err := f.Seek(0, io.SeekEnd); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if flag&os.O_CREATE != 0 && perm != 0 {
		_ = r.sftpClient.Chmod(p, perm)
	}
	return sftpWriteHandle{f: f}, nil
}

func (r *remoteFS) Mkdir(p string, perm os.FileMode) error {
	if err := r.sftpClient.Mkdir(p); err != nil {
		return err
	}
	if perm != 0 {
		_ = r.sftpClient.Chmod(p, perm)
	}
	return nil
}

func (r *remoteFS) MkdirAll(p string, perm os.FileMode) error {
	if err := r.sftpClient.MkdirAll(p); err != nil {
		return err
	}
	if perm != 0 {
		_ = r.sftpClient.Chmod(p, perm)
	}
	return nil
}

func (r *remoteFS) Remove(p string) error {
	return r.sftpClient.Remove(p)
}

// Rename uses the POSIX atomic rename extension when supported by the
// SFTP server, falling back to Remove+Rename on SFTP v3 servers where
// Rename fails if newpath already exists.
func (r *remoteFS) Rename(oldpath, newpath string) error {
	if err := r.sftpClient.PosixRename(oldpath, newpath); err == nil {
		return nil
	}
	if err := r.sftpClient.Rename(oldpath, newpath); err == nil {
		return nil
	}
	// If destination exists and server lacks posix-rename, remove dst
	// first only when dst is not a directory.
	if info, serr := r.sftpClient.Lstat(newpath); serr == nil && !info.IsDir() {
		if rerr := r.sftpClient.Remove(newpath); rerr != nil {
			return rerr
		}
		return r.sftpClient.Rename(oldpath, newpath)
	}
	return r.sftpClient.Rename(oldpath, newpath)
}

func (r *remoteFS) Readlink(p string) (string, error) {
	return r.sftpClient.ReadLink(p)
}

func (r *remoteFS) Symlink(oldname, newname string) error {
	return r.sftpClient.Symlink(oldname, newname)
}

func (r *remoteFS) Chtimes(p string, atime, mtime time.Time) error {
	return r.sftpClient.Chtimes(p, atime, mtime)
}

// sshConnectRequest carries all parameters needed to establish an SSH
// + SFTP session.
type sshConnectRequest struct {
	Host         sshHostEntry
	Password     string       // optional explicit password or key passphrase (from Quick Connect)
	SavePassword bool         // optional: save SSH login password to OS keyring on success
	CredStore    smbCredStore // optional override for OS keyring (defaults to defaultSSHCredStore)
}

// hostKeyPromptInfo describes an unknown remote SSH host key presented
// to the user for trust-on-first-use verification.
type hostKeyPromptInfo struct {
	Host        string
	KeyType     string
	Fingerprint string
	KnownLine   string
}

// sshConnectCallbacks bridges interactive SSH prompts (unknown host key
// verification and password/passphrase queries) back to the Bubble Tea UI.
type sshConnectCallbacks struct {
	askHostKey  func(ctx context.Context, info hostKeyPromptInfo) (bool, error)
	askPassword func(ctx context.Context, title, prompt string, canSave bool) (password string, save bool, err error)
}

// dialSSH establishes an SSH + SFTP connection using host config,
// explicit/default keys, SSH agent, optional saved OS keyring password,
// and interactive password/passphrase fallback, verifying host keys
// against <sshDir>/known_hosts.
func dialSSH(ctx context.Context, sshDir string, req sshConnectRequest, cb sshConnectCallbacks) (*remoteFS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	store := req.CredStore
	if store == nil {
		store = defaultSSHCredStore
	}

	var extraClosers []io.Closer
	cleanupExtra := func() {
		for _, c := range extraClosers {
			_ = c.Close()
		}
	}

	// Optional ProxyJump support (single or comma-separated hop list).
	var dialTCP func(ctx context.Context, addr string) (net.Conn, error)
	dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		d.Timeout = 15 * time.Second
		return d.DialContext(ctx, "tcp", addr)
	}

	if jumpSpec := strings.TrimSpace(req.Host.ProxyJump); jumpSpec != "" {
		hops := strings.Split(jumpSpec, ",")
		for _, rawHop := range hops {
			rawHop = strings.TrimSpace(rawHop)
			if rawHop == "" {
				continue
			}
			hopEntry := resolveJumpHost(sshDir, rawHop)
			hopCli, hopClosers, _, _, err := dialSSHClient(ctx, sshDir, sshConnectRequest{Host: hopEntry, CredStore: store}, cb, dialTCP)
			if err != nil {
				cleanupExtra()
				return nil, fmt.Errorf("proxy jump %s: %w", rawHop, err)
			}
			extraClosers = append(extraClosers, hopClosers...)
			extraClosers = append(extraClosers, hopCli)
			prev := hopCli
			dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
				return prev.DialContext(ctx, "tcp", addr)
			}
		}
	}

	// Effective target host/port/user for optional OS keyring lookup/save.
	effHost := req.Host.HostName
	if effHost == "" {
		effHost = req.Host.Name
	}
	effPort := req.Host.Port
	if effPort <= 0 {
		effPort = 22
	}
	effUser := req.Host.User
	if effUser == "" {
		effUser = currentOSUser()
	}

	// If no explicit password was supplied, check OS keyring for a
	// previously saved password for this user@host:port.
	triedSaved := false
	dialReq := req
	if dialReq.Password == "" {
		if savedPW, err := store.Get(sshCredKey(effHost, effPort, effUser)); err == nil && savedPW != "" {
			dialReq.Password = savedPW
			triedSaved = true
		}
	}

	sshCli, cliClosers, usedPass, wantSave, err := dialSSHClient(ctx, sshDir, dialReq, cb, dialTCP)
	if err != nil && triedSaved && ctx.Err() == nil && cb.askPassword != nil {
		// Saved keyring password may be stale/rotated — fall back to interactive prompt.
		retryReq := req
		retryReq.Password = ""
		sshCli, cliClosers, usedPass, wantSave, err = dialSSHClient(ctx, sshDir, retryReq, cb, dialTCP)
	}
	if err != nil {
		cleanupExtra()
		return nil, err
	}
	extraClosers = append(extraClosers, cliClosers...)

	sftpCli, err := sftp.NewClient(sshCli)
	if err != nil {
		_ = sshCli.Close()
		cleanupExtra()
		return nil, fmt.Errorf("sftp subsystem: %w", err)
	}

	alias := req.Host.Name
	if alias == "" {
		alias = req.Host.HostName
	}
	rfs := newRemoteFS(alias, effHost, effUser, effPort, sshCli, sftpCli, extraClosers...)

	// Persist SSH login password strictly in OS keyring only when explicitly
	// opted in (via Quick Connect or interactive password popup checkbox).
	if (req.SavePassword || wantSave) && usedPass != "" {
		if serr := store.Set(sshCredKey(effHost, effPort, effUser), usedPass); serr != nil {
			rfs.saveWarn = formatKeyringError(serr).Error()
		}
	}
	return rfs, nil
}

func resolveJumpHost(sshDir, raw string) sshHostEntry {
	// If raw has user@ or :port, parse it directly; otherwise look up alias in config.
	if strings.ContainsAny(raw, "@:") {
		h, u, p := parseQuickHostSpec(raw, "", 22)
		e := resolveSSHHostByName(sshDir, h)
		if u != "" {
			e.User = u
		}
		if p > 0 {
			e.Port = p
		}
		return e
	}
	return resolveSSHHostByName(sshDir, raw)
}

type sshAuthTracker struct {
	mu       sync.Mutex
	usedPass string
	wantSave bool
}

func (t *sshAuthTracker) record(pw string, save bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usedPass = pw
	if save {
		t.wantSave = true
	}
}

func (t *sshAuthTracker) result() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usedPass, t.wantSave
}

func dialSSHClient(
	ctx context.Context,
	sshDir string,
	req sshConnectRequest,
	cb sshConnectCallbacks,
	dialTCP func(ctx context.Context, addr string) (net.Conn, error),
) (*ssh.Client, []io.Closer, string, bool, error) {
	host := req.Host
	if host.HostName == "" {
		host.HostName = host.Name
	}
	if host.Port <= 0 {
		host.Port = 22
	}
	if host.User == "" {
		host.User = currentOSUser()
	}

	tracker := &sshAuthTracker{}
	authMethods, closers, err := buildSSHAuthMethods(ctx, sshDir, req, cb, tracker)
	if err != nil {
		for _, c := range closers {
			_ = c.Close()
		}
		return nil, nil, "", false, err
	}

	addr := net.JoinHostPort(host.HostName, strconv.Itoa(host.Port))
	cfg := &ssh.ClientConfig{
		User:            host.User,
		Auth:            authMethods,
		HostKeyCallback: makeHostKeyCallback(ctx, sshDir, cb),
		Timeout:         15 * time.Second,
	}

	rawConn, err := dialTCP(ctx, addr)
	if err != nil {
		for _, c := range closers {
			_ = c.Close()
		}
		return nil, nil, "", false, err
	}

	// Ensure context cancellation (Esc) aborts a stalled SSH handshake immediately.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rawConn.Close()
		case <-done:
		}
	}()

	c, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	close(done)
	if err != nil {
		_ = rawConn.Close()
		for _, cl := range closers {
			_ = cl.Close()
		}
		if ctx.Err() != nil {
			return nil, nil, "", false, ctx.Err()
		}
		return nil, nil, "", false, err
	}
	usedPass, wantSave := tracker.result()
	return ssh.NewClient(c, chans, reqs), closers, usedPass, wantSave, nil
}

// buildSSHAuthMethods constructs SSH auth methods in standard OpenSSH
// order: explicit IdentityFiles -> SSH agent -> default ~/.ssh keys ->
// explicit or interactive password / keyboard-interactive.
func buildSSHAuthMethods(ctx context.Context, sshDir string, req sshConnectRequest, cb sshConnectCallbacks, tracker *sshAuthTracker) ([]ssh.AuthMethod, []io.Closer, error) {
	var methods []ssh.AuthMethod
	var closers []io.Closer

	var signers []ssh.Signer
	explicitKeys := len(req.Host.IdentityFiles) > 0

	// 1. Explicit IdentityFiles (from Quick Connect dropdown or ssh config).
	for _, keyPath := range req.Host.IdentityFiles {
		signer, err := loadSSHPrivateKey(ctx, keyPath, req.Password, cb)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, closers, err
			}
			// If the user explicitly chose a single key via Quick Connect
			// and it failed to load, surface the error when it's missing/invalid
			// only if no other auth method exists; otherwise skip unreadable candidate.
			continue
		}
		if signer != nil {
			signers = append(signers, signer)
		}
	}

	// 2. SSH agent (when SSH_AUTH_SOCK is available and not IdentitiesOnly with explicit keys).
	if !(req.Host.IdentitiesOnly && explicitKeys) {
		if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
			if agentConn, err := net.Dial("unix", sock); err == nil {
				ag := agent.NewClient(agentConn)
				closers = append(closers, agentConn)
				methods = append(methods, ssh.PublicKeysCallback(ag.Signers))
			}
		}
	}

	// 3. Default key files in sshDir if no explicit keys and not IdentitiesOnly.
	if !explicitKeys && !req.Host.IdentitiesOnly {
		for _, defName := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			keyPath := filepath.Join(sshDir, defName)
			if _, err := os.Stat(keyPath); err != nil {
				continue
			}
			// Skip encrypted default keys silently unless we have a passphrase,
			// so we don't nag with passphrase prompts when another key or password works.
			if raw, err := os.ReadFile(keyPath); err == nil {
				if signer, err := ssh.ParsePrivateKey(raw); err == nil {
					signers = append(signers, signer)
				}
			}
		}
	}

	if len(signers) > 0 {
		// Prepend explicit/default file signers before agent when explicit keys were chosen.
		if explicitKeys {
			methods = append([]ssh.AuthMethod{ssh.PublicKeys(signers...)}, methods...)
		} else {
			methods = append(methods, ssh.PublicKeys(signers...))
		}
	}

	// 4. Password & keyboard-interactive auth.
	if req.Password != "" {
		pw := req.Password
		methods = append(methods,
			ssh.PasswordCallback(func() (string, error) {
				if tracker != nil {
					tracker.record(pw, req.SavePassword)
				}
				return pw, nil
			}),
			ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				if tracker != nil {
					tracker.record(pw, req.SavePassword)
				}
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pw
				}
				return answers, nil
			}),
		)
	} else if cb.askPassword != nil {
		// Prompt interactively at most once if key/agent auth didn't succeed.
		var mu sync.Mutex
		var cached string
		var prompted bool
		getPassword := func(promptText string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if prompted {
				return cached, nil
			}
			prompted = true
			if promptText == "" {
				promptText = fmt.Sprintf("Password for %s@%s:", req.Host.User, req.Host.HostName)
			}
			pw, save, err := cb.askPassword(ctx, "SSH Password", promptText, true)
			if err != nil {
				return "", err
			}
			cached = pw
			if tracker != nil {
				tracker.record(pw, save)
			}
			return pw, nil
		}
		methods = append(methods,
			ssh.PasswordCallback(func() (string, error) {
				return getPassword("")
			}),
			ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				if len(questions) == 0 {
					return nil, nil
				}
				answers := make([]string, len(questions))
				for i, q := range questions {
					ans, err := getPassword(strings.TrimSpace(q))
					if err != nil {
						return nil, err
					}
					answers[i] = ans
				}
				return answers, nil
			}),
		)
	}

	return methods, closers, nil
}

// loadSSHPrivateKey parses a private key file, using passphrase if
// encrypted or prompting via cb.askPassword when needed.
func loadSSHPrivateKey(ctx context.Context, keyPath, passphrase string, cb sshConnectCallbacks) (ssh.Signer, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err == nil {
		return signer, nil
	}
	var passErr *ssh.PassphraseMissingError
	if !errors.As(err, &passErr) {
		return nil, err
	}
	if passphrase != "" {
		if s, perr := ssh.ParsePrivateKeyWithPassphrase(raw, []byte(passphrase)); perr == nil {
			return s, nil
		}
	}
	if cb.askPassword == nil {
		return nil, err
	}
	pw, _, perr := cb.askPassword(ctx, "SSH Key Passphrase", fmt.Sprintf("Passphrase for %s:", filepath.Base(keyPath)), false)
	if perr != nil {
		return nil, perr
	}
	return ssh.ParsePrivateKeyWithPassphrase(raw, []byte(pw))
}

// makeHostKeyCallback verifies the server's public key against
// <sshDir>/known_hosts. Unknown hosts invoke cb.askHostKey (and persist
// to known_hosts when trusted); mismatched keys are always rejected.
func makeHostKeyCallback(ctx context.Context, sshDir string, cb sshConnectCallbacks) ssh.HostKeyCallback {
	khPath := filepath.Join(sshDir, "known_hosts")
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		var checkErr error
		if _, statErr := os.Stat(khPath); statErr == nil {
			khCb, err := knownhosts.New(khPath)
			if err != nil {
				return fmt.Errorf("known_hosts: %w", err)
			}
			checkErr = khCb(hostname, remote, key)
			if checkErr == nil {
				return nil
			}
		} else {
			checkErr = &knownhosts.KeyError{}
		}

		var keyErr *knownhosts.KeyError
		if !errors.As(checkErr, &keyErr) {
			return checkErr
		}
		if len(keyErr.Want) > 0 {
			return fmt.Errorf("HOST KEY MISMATCH for %s (%s) — check %s", hostname, ssh.FingerprintSHA256(key), khPath)
		}

		// Unknown host: prompt user for trust-on-first-use confirmation.
		if cb.askHostKey == nil {
			return fmt.Errorf("unknown host key for %s (%s)", hostname, ssh.FingerprintSHA256(key))
		}
		info := hostKeyPromptInfo{
			Host:        hostname,
			KeyType:     key.Type(),
			Fingerprint: ssh.FingerprintSHA256(key),
			KnownLine:   knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key),
		}
		trusted, err := cb.askHostKey(ctx, info)
		if err != nil {
			return err
		}
		if !trusted {
			return context.Canceled
		}
		if err := appendKnownHost(sshDir, info.KnownLine); err != nil {
			return fmt.Errorf("save known_hosts: %w", err)
		}
		return nil
	}
}

func appendKnownHost(sshDir, line string) error {
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return err
	}
	khPath := filepath.Join(sshDir, "known_hosts")
	f, err := os.OpenFile(khPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}
