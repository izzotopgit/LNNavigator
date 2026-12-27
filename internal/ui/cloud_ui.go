package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
)

type cloudConnectDoneMsg struct {
	remote *remoteFS
	err    error
}

type cloudConfigDoneMsg struct {
	action   string
	exitCode int
	err      error
}

type cloudLookPathFunc func() (string, error)
type cloudListFunc func(ctx context.Context, bin string) ([]cloudRemote, error)
type cloudDialFunc func(ctx context.Context, bin string, remote cloudRemote) (*remoteFS, error)
type cloudConfigExecFunc func(bin string, args []string) tea.Cmd

func (m *model) findRcloneBin() (string, error) {
	if m.cloudLookPath != nil {
		return m.cloudLookPath()
	}
	return exec.LookPath("rclone")
}

func (m *model) listCloudRemotes(bin string) ([]cloudRemote, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if m.cloudList != nil {
		return m.cloudList(ctx, bin)
	}
	return listRcloneRemotes(ctx, bin)
}

// buildCloudSubmenu populates the cascading Connections -> Cloud (rclone)
// submenu with interactive rclone configuration, an in-app setup guide,
// optional re-auth for the active cloud remote, and all remotes returned
// by "rclone listremotes --long".
func (m *model) buildCloudSubmenu() []menuEntry {
	items := []menuEntry{
		{
			label:    "Configure remotes...",
			hotkey:   'c',
			shortcut: "rclone",
			run: func(m *model) (tea.Model, tea.Cmd) {
				return m, m.startCloudConfig()
			},
		},
	}

	if p := m.panels[m.active]; p != nil && p.remote != nil && p.remote.isCloud() {
		alias := p.remote.alias
		label := "Re-auth " + alias + "..."
		if runewidth.StringWidth(label) > 26 {
			label = strings.TrimRight(fit(label, 23), " ") + "..."
		}
		items = append(items, menuEntry{
			label:  label,
			hotkey: 'a',
			run: func(m *model) (tea.Model, tea.Cmd) {
				return m, m.startCloudReconnect(alias)
			},
		})
	}

	items = append(items, menuEntry{
		label:    "Setup guide / Help...",
		hotkey:   'h',
		shortcut: "?",
		run: func(m *model) (tea.Model, tea.Cmd) {
			m.openCloudHelpPopup(false)
			return m, nil
		},
	})

	bin, err := m.findRcloneBin()
	if err != nil {
		items = append(items,
			menuEntry{sep: true},
			menuEntry{
				label: "(rclone not installed)",
				run: func(m *model) (tea.Model, tea.Cmd) {
					m.openCloudHelpPopup(true)
					return m, nil
				},
			},
		)
		return items
	}

	remotes, err := m.listCloudRemotes(bin)
	if err != nil {
		errText := err.Error()
		items = append(items,
			menuEntry{sep: true},
			menuEntry{
				label: "(rclone error — view)",
				run: func(m *model) (tea.Model, tea.Cmd) {
					m.openErrorPopup("Cloud (rclone) Error", errText)
					return m, nil
				},
			},
		)
		return items
	}

	items = append(items, menuEntry{sep: true})
	if len(remotes) == 0 {
		items = append(items, menuEntry{
			label: "(no remotes — Configure...)",
			run: func(m *model) (tea.Model, tea.Cmd) {
				return m, m.startCloudConfig()
			},
		})
		return items
	}

	for _, r := range remotes {
		rem := r // capture loop value
		hint := rem.Type
		if runewidth.StringWidth(hint) > 16 {
			hint = strings.TrimRight(fit(hint, 16), " ")
		}
		items = append(items, menuEntry{
			label:    rem.Name,
			shortcut: hint,
			checked: func(m *model) bool {
				p := m.panels[m.active]
				return p.remote != nil && p.remote.isCloud() && p.remote.alias == rem.Name
			},
			run: func(m *model) (tea.Model, tea.Cmd) {
				return m, m.startCloudConnect(rem)
			},
		})
	}
	return items
}

// openCloudHelpPopup shows step-by-step instructions for installing
// rclone, configuring cloud remotes (Google Drive, iCloud, Dropbox,
// OneDrive, S3, etc.), and re-authenticating expired tokens.
// Sized to fit cleanly on an 80x24 terminal.
func (m *model) openCloudHelpPopup(missingNotice bool) {
	intro := "LN Navigator connects to cloud drives via rclone (no FUSE)."
	if missingNotice {
		intro = "rclone was not found in PATH — install it first:"
	}
	m.pop = &popup{
		kind:      popInfo,
		title:     "Cloud (rclone) — Setup Guide",
		alignLeft: true,
		body: []string{
			intro,
			"Works with Google Drive, iCloud, Dropbox, OneDrive, S3, +70 more.",
			"",
			"1. Install rclone:",
			"   Arch Linux:     sudo pacman -S rclone",
			"   Debian/Ubuntu:  sudo apt install rclone",
			"   macOS:          brew install rclone",
			"",
			"2. Add a cloud remote:",
			"   Open 'Configure remotes...' here (or run: rclone config).",
			"   Press 'n' (New remote), pick a name & provider (drive,",
			"   iclouddrive, dropbox, onedrive, s3), finish OAuth / 2FA,",
			"   then press 'q' to return — remotes appear in this menu.",
			"",
			"3. Expired login (e.g. iCloud 30-day token):",
			"   Use 'Re-auth <name>...' or run: rclone config reconnect <name>:",
		},
		buttons: []string{"OK"},
		sel:     0,
	}
}

// startCloudConnect connects to the selected rclone remote in the
// background while displaying the cancellable DN progress dialog.
func (m *model) startCloudConnect(remote cloudRemote) tea.Cmd {
	if m.busy {
		m.message = "another operation is in progress"
		return nil
	}
	bin, err := m.findRcloneBin()
	if err != nil {
		m.openCloudHelpPopup(true)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan tea.Msg, 4)
	m.busy = true
	m.opLabel = "connecting"
	m.opSubj = "cloud://" + remote.Name
	m.opSelectAfter = ""
	m.opClearTagsPanel = -1
	m.resetOpProgress()
	m.opStart = time.Now()
	m.opCh = ch
	m.opCancel = cancel
	m.message = ""

	dialFn := m.cloudDial
	if dialFn == nil {
		dialFn = dialRcloneRemote
	}

	go func() {
		defer close(ch)
		rfs, err := dialFn(ctx, bin, remote)
		ch <- cloudConnectDoneMsg{remote: rfs, err: err}
	}()
	return m.waitOp()
}

// finishCloudConnect attaches the live rclone SFTP-stdio session to the
// active panel or displays the error in a DN error popup.
func (m *model) finishCloudConnect(remote *remoteFS, err error) (tea.Model, tea.Cmd) {
	m.busy = false
	m.opCh = nil
	m.opCancel = nil
	m.conflictReply = nil
	m.hostKeyReply = nil
	m.passwordReply = nil
	m.opLabel, m.opSubj, m.opSelectAfter = "", "", ""
	m.resetOpProgress()

	if err != nil {
		if remote != nil {
			_ = remote.Close()
		}
		if errors.Is(err, context.Canceled) {
			m.message = "cancelled"
		} else {
			m.message = "cloud connect failed"
			m.openErrorPopup("Cloud (rclone) Error", err.Error())
		}
		return m, nil
	}

	p := m.panels[m.active]
	oldRemote := p.remote
	oldSMB := p.smb
	oldFTP := p.ftp
	oldS3 := p.s3
	if oldRemote == nil && oldSMB == nil && oldFTP == nil && oldS3 == nil && !p.netBrowse {
		p.localPath = p.path
	}
	p.archive = nil
	p.archDir = ""
	p.netBrowse = false
	p.smb = nil
	p.ftp = nil
	p.s3 = nil
	p.remote = remote
	p.path = remote.homeDir
	p.history = []panelLoc{p.currentLoc()}
	p.histIdx = 0
	p.reloadFresh()
	p.ensureVisible(m.listHeight())

	if oldRemote != nil && oldRemote != remote {
		m.closeUnusedRemote(oldRemote)
	}
	if oldSMB != nil {
		m.closeUnusedSMB(oldSMB)
	}
	if oldFTP != nil {
		m.closeUnusedFTP(oldFTP)
	}
	if oldS3 != nil {
		m.closeUnusedS3(oldS3)
	}
	m.message = "connected: " + remote.displayPrefix()
	return m, nil
}

// startCloudConfig launches interactive "rclone config" on the terminal
// via tea.Exec so the user can add or edit cloud remotes without leaving lnn.
func (m *model) startCloudConfig() tea.Cmd {
	return m.runRcloneInteractive("rclone config", []string{"config"})
}

// startCloudReconnect launches interactive "rclone config reconnect <name>:"
// to refresh expired OAuth or iCloud 2FA tokens for an existing remote.
func (m *model) startCloudReconnect(name string) tea.Cmd {
	target := strings.TrimSpace(name)
	if target == "" {
		return m.startCloudConfig()
	}
	return m.runRcloneInteractive("rclone reconnect "+target, []string{"config", "reconnect", target + ":"})
}

func (m *model) runRcloneInteractive(action string, args []string) tea.Cmd {
	bin, err := m.findRcloneBin()
	if err != nil {
		m.openCloudHelpPopup(true)
		return nil
	}
	if m.cloudConfigExec != nil {
		return m.cloudConfigExec(bin, args)
	}
	runner := &rcloneExecRunner{
		bin:    bin,
		args:   args,
		action: action,
	}
	return tea.Exec(runner, func(err error) tea.Msg {
		return cloudConfigDoneMsg{
			action:   action,
			exitCode: runner.exitCode,
			err:      err,
		}
	})
}

// finishCloudConfig restores mouse reporting and window title after
// interactive rclone config / reconnect returns.
func (m *model) finishCloudConfig(msg cloudConfigDoneMsg) (tea.Model, tea.Cmd) {
	for _, p := range m.panels {
		p.reload()
		p.ensureVisible(m.listHeight())
	}
	if msg.err != nil {
		m.message = "rclone error"
		m.openErrorPopup("Cloud (rclone) Error", msg.err.Error())
	} else if msg.exitCode != 0 {
		m.message = fmt.Sprintf("%s exited (%d)", msg.action, msg.exitCode)
	} else {
		m.message = fmt.Sprintf("%s finished — open F9 -> Connections -> Cloud", msg.action)
	}
	m.lastTitle = ""
	return m, tea.EnableMouseCellMotion
}

// rcloneExecRunner implements tea.ExecCommand to run "rclone config" or
// "rclone config reconnect <name>:" interactively on the user's terminal.
type rcloneExecRunner struct {
	bin      string
	args     []string
	action   string
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	exitCode int
}

func (c *rcloneExecRunner) SetStdin(r io.Reader)  { c.stdin = r }
func (c *rcloneExecRunner) SetStdout(w io.Writer) { c.stdout = w }
func (c *rcloneExecRunner) SetStderr(w io.Writer) { c.stderr = w }

func (c *rcloneExecRunner) Run() error {
	out := c.stdout
	if out == nil {
		out = os.Stdout
	}
	errOut := c.stderr
	if errOut == nil {
		errOut = os.Stderr
	}
	in := c.stdin
	if in == nil {
		in = os.Stdin
	}

	_, _ = fmt.Fprintf(out, "\n\x1b[1;36m[lnn: %s — press 'q' when done to return]\x1b[0m\n", c.action)
	cmd := exec.Command(c.bin, c.args...)
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			c.exitCode = exitErr.ExitCode()
			return nil
		}
		c.exitCode = 1
		return err
	}
	c.exitCode = 0
	return nil
}
