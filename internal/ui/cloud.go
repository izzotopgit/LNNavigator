package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// cloudRemote describes a configured rclone remote discovered via
// "rclone listremotes --long".
type cloudRemote struct {
	Name string // remote name without trailing colon (e.g. "gdrive")
	Type string // backend type reported by rclone (e.g. "drive", "iclouddrive", "dropbox", "onedrive", "s3")
}

// parseRcloneRemotes parses the output of "rclone listremotes --long".
// Each non-empty line has the form "<name>: <type>" (or "<name>:" when
// --long is omitted). Results are sorted case-insensitively by name.
func parseRcloneRemotes(out string) []cloudRemote {
	var remotes []cloudRemote
	seen := make(map[string]bool)
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:colon])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		typ := strings.TrimSpace(line[colon+1:])
		remotes = append(remotes, cloudRemote{
			Name: name,
			Type: typ,
		})
	}
	sort.Slice(remotes, func(i, j int) bool {
		li := strings.ToLower(remotes[i].Name)
		lj := strings.ToLower(remotes[j].Name)
		if li != lj {
			return li < lj
		}
		return remotes[i].Name < remotes[j].Name
	})
	return remotes
}

// listRcloneRemotes runs "rclone listremotes --long" and returns the
// configured remotes.
func listRcloneRemotes(ctx context.Context, bin string) ([]cloudRemote, error) {
	if strings.TrimSpace(bin) == "" {
		return nil, errors.New("rclone binary path is empty")
	}
	cmd := exec.CommandContext(ctx, bin, "listremotes", "--long")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, formatRcloneError("listremotes", err, stderr.String())
	}
	return parseRcloneRemotes(stdout.String()), nil
}

// boundedBuffer keeps the most recent cap bytes written to it so child
// process stderr never deadlocks or grows unbounded during long sessions.
type boundedBuffer struct {
	mu  sync.Mutex
	buf []byte
	cap int
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	if maxBytes <= 0 {
		maxBytes = 8192
	}
	return &boundedBuffer{cap: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.cap {
		b.buf = append(b.buf[:0], p[len(p)-b.cap:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.cap {
		drop := len(b.buf) + len(p) - b.cap
		b.buf = append(b.buf[:0], b.buf[drop:]...)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// rcloneProcessCloser reaps an rclone child process started for an SFTP
// stdio bridge. A single goroutine calls cmd.Wait so closing is race-free
// and never leaves zombie processes behind.
type rcloneProcessCloser struct {
	cmd       *exec.Cmd
	waitCh    <-chan error
	closeOnce sync.Once
	grace     time.Duration
}

func newRcloneProcessCloser(cmd *exec.Cmd) *rcloneProcessCloser {
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	return &rcloneProcessCloser{
		cmd:    cmd,
		waitCh: waitCh,
		grace:  2 * time.Second,
	}
}

func (c *rcloneProcessCloser) Close() error {
	var waitErr error
	c.closeOnce.Do(func() {
		if c.cmd == nil || c.cmd.Process == nil {
			return
		}
		grace := c.grace
		if grace <= 0 {
			grace = 2 * time.Second
		}
		select {
		case waitErr = <-c.waitCh:
			return
		case <-time.After(grace):
			_ = c.cmd.Process.Kill()
			waitErr = <-c.waitCh
		}
	})
	return waitErr
}

// dialRcloneRemote launches "rclone serve sftp --stdio --vfs-cache-mode writes <remote>:"
// and attaches pkg/sftp directly to its stdio pipes (no open TCP ports,
// no SSH handshake, no FUSE mount). The initial ReadDir("/") verifies
// backend credentials before returning the live remoteFS.
func dialRcloneRemote(ctx context.Context, bin string, remote cloudRemote) (*remoteFS, error) {
	name := strings.TrimSpace(remote.Name)
	if name == "" {
		return nil, errors.New("empty rclone remote name")
	}
	if strings.TrimSpace(bin) == "" {
		return nil, errors.New("rclone binary not found")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Do not bind cmd with exec.CommandContext: ctx is cancelled when
	// the connect operation finishes, which would kill a live session.
	// Instead, watch ctx during startup and kill only if cancelled before
	// the handshake completes.
	cmd := exec.Command(bin, "serve", "sftp", "--stdio", "--vfs-cache-mode", "writes", name+":")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("rclone stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("rclone stdout pipe: %w", err)
	}
	stderrBuf := newBoundedBuffer(8192)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start rclone: %w", err)
	}
	procCloser := newRcloneProcessCloser(cmd)

	handshakeDone := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-handshakeDone:
		}
	}()

	cleanup := func(cli *sftp.Client) {
		close(handshakeDone)
		<-cancelDone
		if cli != nil {
			_ = cli.Close()
		} else {
			_ = stdin.Close()
			_ = stdout.Close()
		}
		_ = procCloser.Close()
	}

	sftpCli, err := sftp.NewClientPipe(stdout, stdin)
	if err != nil {
		cleanup(nil)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, formatRcloneError(name, err, stderrBuf.String())
	}

	// Touch the root directory so expired OAuth tokens or unreachable
	// cloud backends fail fast during the "Connecting..." phase instead
	// of mounting an unreadable panel.
	home := "/"
	if wd, wdErr := sftpCli.Getwd(); wdErr == nil && wd != "" {
		home = path.Clean(wd)
	}
	if _, err := sftpCli.ReadDir(home); err != nil {
		cleanup(sftpCli)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, formatRcloneError(name, err, stderrBuf.String())
	}

	close(handshakeDone)
	<-cancelDone
	if err := ctx.Err(); err != nil {
		_ = sftpCli.Close()
		_ = procCloser.Close()
		return nil, err
	}

	return newCloudRemoteFS(name, sftpCli, procCloser), nil
}

// formatRcloneError turns an rclone stderr dump + transport error into
// a concise message suitable for the DN error popup, adding a reconnect
// hint when an expired token or auth failure is detected.
func formatRcloneError(target string, err error, stderr string) error {
	detail := extractRcloneStderrDetail(stderr)
	msg := ""
	if detail != "" {
		msg = detail
	} else if err != nil {
		msg = err.Error()
	} else {
		msg = "unknown error"
	}

	lower := strings.ToLower(msg + " " + stderr)
	if target != "" && target != "listremotes" && isRcloneAuthError(lower) {
		msg += fmt.Sprintf("\n\nTip: Re-authenticate via Connections -> Cloud -> Configure remotes... or run: rclone config reconnect %s:", target)
	}
	if target != "" && target != "listremotes" {
		return fmt.Errorf("%s: %s", target, msg)
	}
	return errors.New(msg)
}

func extractRcloneStderrDetail(stderr string) string {
	var fallback string
	for _, raw := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		cleaned := stripRcloneLogPrefix(line)
		if cleaned == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error :") || strings.Contains(lower, "failed to ") || strings.Contains(lower, "critical :") {
			return cleaned
		}
		fallback = cleaned
	}
	return fallback
}

// stripRcloneLogPrefix removes leading "YYYY/MM/DD HH:MM:SS LEVEL : "
// prefixes that rclone writes to stderr.
func stripRcloneLogPrefix(line string) string {
	// Typical rclone log line: "2026/12/27 23:30:00 ERROR : couldn't ..."
	if len(line) > 20 && line[4] == '/' && line[7] == '/' && line[10] == ' ' && line[13] == ':' && line[16] == ':' {
		rest := strings.TrimSpace(line[19:])
		if idx := strings.Index(rest, " : "); idx >= 0 && idx < 24 {
			return strings.TrimSpace(rest[idx+3:])
		}
		return rest
	}
	return line
}

func isRcloneAuthError(lower string) bool {
	for _, tok := range []string{
		"token",
		"oauth",
		"expired",
		"unauthorized",
		"invalid_grant",
		"unauthenticated",
		"401",
		"trust",
		"2fa",
		"reconnect",
		"didn't find section in config",
	} {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}
