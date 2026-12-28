# lnn

An orthodox file manager for the terminal inspired by DOS Navigator
(1991-1999, RIT Research Labs). Two panels, keyboard-driven, single Go binary.

## Features

- **Two-panel classic interface** — Classic Gray (default), Classic Blue, and
  custom JSON themes (`~/.config/lnn/themes/*.json`, supporting 256-color,
  `#rrggbb` truecolor, and ANSI names) via `F9 -> File -> Settings`, top menu
  bar with clock, double-line frames, scrollbars, per-panel footers, and
  floating Turbo Vision dialogs with drop shadows.
- **Persistent settings & file associations** — Configure theme, internal or
  external viewer (`F3`) and editor (`F4`), panel state persistence (local
  panel paths, view, sort, attrs — excluding remotes), auto-save on exit,
  executable launch, OS opener fallback, and archive thresholds via
  `F9 -> File -> Settings -> Edit settings...` (`~/.config/lnn/config.json`),
  and customize extension rules in `~/.config/lnn/associations.json`.
- **Panel views, navigation & mouse** — Detailed (`Name | Size | Date`), Detailed+Ext,
  and 3-column Brief views (`v`), optional POSIX permissions column (`a`),
  sort modes (`s` or column header click), directory history (`[`/`]` or mouse
  back/forward), `Alt+<char>` quick find, and full TUI mouse support (click,
  double-click, scroll wheel, scrollbar drag, menus, dialogs, keybar, and
  viewer/editor).
- **File operations & multi-file tagging** — Tag files and directories with
  `Insert` (`Ctrl+T` or right-click), select/unselect by wildcard mask (`+`/`-`,
  semicolon-separated patterns), invert selection (`*`), and run cancellable
  single or batch Copy (`F5`), Move/Rename (`F6`), Mkdir (`F7`), and Delete
  (`F8`) with combined progress bars and per-file overwrite/skip/append/refresh
  conflict dialogs.
- **File search** — Recursive search by filename glob/mask and/or text content
  (`Alt+F7` / `Ctrl+F` / `F9 -> File -> Find file...`) across local, SFTP, SMB,
  and archive panels with live streaming results, line-number previews, direct
  `F3`/`F4` view/edit, and one-key `Enter` jump-to-result.
- **Built-in or external viewer & editor** — Full-screen internal read-only
  viewer (`F3`) and text editor (`F4`, 1 MiB limit, in-file `F7`/`/` search,
  save prompt on close), or configure custom external viewer/editor paths or
  commands in `File -> Settings -> Edit settings...` (with automatic temp
  staging for archives and SHA-256 change sync-back for remote edits).
- **Archive VFS** — Browse `.zip`, `.tar`, `.tar.gz`/`.tgz`, `.tar.bz2`/`.tbz2`,
  `.7z`, and `.rar` archives (including password-protected archives) on local
  and remote panels, view members with `F3`, and extract with `F5`.
- **SSH/SFTP panels** — Browse, view, edit, and copy/move files over SFTP
  (`F9 -> Connections -> SSH`), reading `~/.ssh/config` (including `Include`
  and `ProxyJump`), saving bookmarks to `~/.ssh/lnn_config`, with optional OS
  keyring password storage.
- **FTP/FTPS panels** — Browse, view, edit, search, and copy/move files over
  FTP, Explicit TLS (FTPS), and Implicit TLS (`F9 -> Connections -> FTP`),
  supporting anonymous and authenticated logins, passive `EPSV`/`PASV`,
  `MLSD`/`LIST` parsing, bookmarks in `~/.config/lnn/ftp.json`, and OS keyring
  credential storage.
- **Native S3 panels** — Pure-Go S3-compatible object storage client
  (`F9 -> Connections -> S3`) supporting AWS S3, MinIO, Cloudflare R2,
  Backblaze B2, and Ceph with AWS SigV4 signing, path-style and
  virtual-hosted-style URLs, bucket listing or pinned-bucket mode, multipart
  uploads, server-side rename/copy, bookmarks in `~/.config/lnn/s3.json`, and
  OS keyring secret storage.
- **Cloud storage via rclone** — Browse, view, edit, search, and transfer files
  on Google Drive, iCloud Drive, Dropbox, OneDrive, S3, and 70+ other cloud
  backends (`F9 -> Connections -> Cloud (rclone)`) over `rclone serve sftp
  --stdio` (no FUSE mount or open ports), with built-in setup instructions and
  interactive `rclone config` / re-auth launch.
- **LAN browser & SMB2/SMB3 panels** — Passive mDNS/ARP/rDNS local network
  discovery (`F9 -> Connections -> Network -> Browse Local Network`) with
  opt-in `/24` SMB scan (`S`), full read/write SMB2/SMB3 share browsing, and
  OS keyring credential storage.

## Build & Run

```sh
make build           # produces bin/lnn
make test
make run
make install-desktop # installs .desktop launcher and hicolor icons to ~/.local/share
./bin/lnn [--version] [--theme <name>] [--config-dir <dir>] [leftDir [rightDir]]
```

## Keys

```text
F1                 help dialog
F2 / s             cycle sort mode (name, ext, size, date)
v                  cycle panel view (detailed -> detailed+ext -> brief 3-col)
a                  toggle POSIX file attributes column (Attr)
left / right       jump column left / right in brief (3-col) view
F3                 view file (read-only)
F4                 edit file (F2 / Ctrl+S save, Esc close/confirm)
F5                 copy / extract to other panel
F6                 move to other panel (rename if same dir)
F7                 make directory
Alt+F7 / Ctrl+F    recursive file & text content search (jump/view/edit results)
F8                 delete (danger confirm, default No)
Insert / Ctrl+T    tag/untag focused item and move down (right-click also tags)
+ / - / *          select by mask / unselect by mask / invert file selection
F9                 open top pull-down menu (File / Panel / Ops / Connections / Help)
F10 / q / Esc      quit (Esc cancels a running file op)
Tab                switch panel
j/k or arrows      move cursor
PgUp/PgDown, Space page up / down
g / G, Home / End  first / last entry
Enter / l          open directory, archive, or share
Backspace / h      parent directory
[ / ]              directory history back / forward
Alt+<char>         quick find in panel (repeat cycles matches)
r / S              refresh / active /24 TCP:445 scan (in LAN browser)
Mouse              click/double-click, wheel, scrollbar drag, header sort, menu/dialogs/keybar
```

## Layout

```text
assets/                    SVG/PNG application icons and Linux .desktop entry
cmd/lnn                    entry point & CLI args
internal/appinfo           version, author, and license metadata
internal/winicon           pure-Go X11 _NET_WM_ICON setter/restorer
internal/ui/title.go       dynamic OSC 2 terminal window title syncing
internal/ui/model.go       Bubble Tea model, Update router, op lifecycle
internal/ui/mouse.go       TUI mouse hit-testing & handlers (panels, menus, dialogs, viewer)
internal/ui/panel.go       panel listing, sorting, history, quick find
internal/ui/render.go      DN menu bar, dual framed panels, F-key bar
internal/ui/borders.go     box-drawing glyphs & ANSI/runewidth helpers
internal/ui/theme.go       Classic Gray & Classic Blue 256-color palettes
internal/ui/theme_file.go  JSON theme parser, loader, and exporter
internal/ui/config.go      config.json persistence & startup options
internal/ui/settings_ui.go File -> Settings Turbo Vision dialog
internal/ui/associations.go extension launcher, local exec & read-only temp staging
internal/ui/external_tools.go external F3 viewer & F4 editor execution and remote sync-back
internal/ui/menu.go        F9 pull-down top menu & cascading submenus
internal/ui/popup.go       composited Turbo Vision dialogs & drop shadows
internal/ui/viewer.go      F3 viewer & F4 editor
internal/ui/viewer_search.go in-file F7 / '/' viewer & editor search engine
internal/ui/fsops.go       TUI-free cross-FS copy/move/delete with cancellation
internal/ui/find.go        TUI-free recursive name/glob & text content search engine
internal/ui/find_ui.go     Alt+F7 Find File criteria & live streaming results dialogs
internal/ui/archive.go     read-only zip/tar Archive VFS
internal/ui/vfs.go         fileSystem interface, localFS, and SFTP remoteFS
internal/ui/sshconfig.go   OpenSSH config parser, key scanner, lnn_config writer
internal/ui/ssh_ui.go      SSH Quick Connect, host-key & password dialogs
internal/ui/ftpconfig.go   FTP/FTPS bookmarks & OS keyring credential store
internal/ui/ftpfs.go       pure-Go FTP/FTPS client & fileSystem VFS
internal/ui/ftp_ui.go      FTP Quick Connect & interactive credentials dialogs
internal/ui/s3config.go    S3 profiles & OS keyring secret storage
internal/ui/s3fs.go        pure-Go S3 SigV4 client & fileSystem VFS
internal/ui/s3_ui.go       S3 Quick Connect & interactive credentials dialogs
internal/ui/cloud.go       rclone SFTP-stdio cloud bridge & remote parser
internal/ui/cloud_ui.go    Connections -> Cloud menu, setup guide, rclone config runner
internal/ui/ftp_ui.go      FTP Quick Connect & Credentials dialogs
internal/ui/netbrowse.go   passive mDNS/ARP/rDNS & active /24 SMB LAN scanner
internal/ui/smbconfig.go   SMB bookmarks & OS keyring credential store
internal/ui/smbfs.go       SMB2/SMB3 session & share VFS
internal/ui/net_ui.go      SMB Credentials & Quick Connect dialogs
```

## Author

Sergey Kudryavtsev ([@izzotopgit](https://github.com/izzotopgit))

## License

Copyright (c) 2026 Sergey Kudryavtsev (@izzotopgit).
Licensed under the [GNU General Public License v3.0](LICENSE).

Written in Go with [Bubble Tea](https://github.com/charmbracelet/bubbletea).
