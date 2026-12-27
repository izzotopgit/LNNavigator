package ui

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
)

// entry is one row in a panel: a file, directory, symlink, share,
// discovered LAN host, or "..".
type entry struct {
	name      string
	isDir     bool // true for directories, "..", shares, LAN hosts, and symlinks to dirs
	isParent  bool // true only for synthetic ".." parent entry
	isSymlink bool // true when Lstat reports ModeSymlink
	isShare   bool // true for SMB share entries under smb://host
	netHost   *netHost
	size      int64
	modTime   time.Time
	mode      os.FileMode // permission bits, used for DN file-type coloring
}

// panelLoc captures a visited panel location for per-panel [ / ] history.
type panelLoc struct {
	path        string
	remote      *remoteFS
	smb         *smbClient
	smbShare    string
	ftp         *ftpFS
	s3          *s3FS
	netBrowse   bool
	archFile    string // local host archive file path (empty for remote temp caches)
	archDisplay string // visible archive root (matches p.archive.displayRoot while open)
	archDir     string
}

// panel is one file panel: a local, remote SFTP/SMB/FTP, network browser,
// or archive VFS listing with a cursor, directory history, sort mode,
// and column geometry.
type panel struct {
	path        string     // current directory on host OS or remote SFTP/SMB/FTP server
	localPath   string     // remembered local host directory while connected remotely/net
	remote      *remoteFS  // non-nil when connected to a remote SSH/SFTP host
	smb         *smbClient // non-nil when connected to an SMB host or mounted share
	ftp         *ftpFS     // non-nil when connected to an FTP/FTPS server
	s3          *s3FS      // non-nil when connected to an S3 endpoint/bucket
	netBrowse   bool       // true when browsing discovered LAN hosts (net://local)
	netHosts    []netHost  // discovered LAN hosts backing net://local
	netScanMode string     // "passive" or "active /24"
	archive     *archiveFS // non-nil when browsing inside a .zip/.tar/.tar.gz/.tar.bz2 archive
	archDir     string     // current directory inside archive ("" = archive root)
	entries     []entry
	cursor      int        // index into entries
	offset      int        // first visible row
	sortMode    int        // index into sortModeNames
	findCh      rune       // DN-style quick find: last typed character (0 = inactive)
	history     []panelLoc // visited locations; history[histIdx] is current
	histIdx     int
	extW        int             // widest extension in listing (floor minExtW), scaled responsively in layout()
	sizeW       int             // adaptive Size-column width, measured in reload()
	viewMode    int             // index into viewModeNames: detailed (default), detailed+ext, brief (3-col)
	showAttr    bool            // show POSIX Attr column when panel width allows (default true, toggle via "a")
	totalFiles  int             // real file count (excludes ".." and error rows)
	totalDirs   int             // real subdir count (excludes "..")
	totalBytes  int64           // sum of file sizes in this directory
	tagged      map[string]bool // tagged entry names in the current listing (never "..")
	taggedLoc   string          // displayPath() where tagged names belong
	lastErr     error           // last ReadDir error during reloadSelect, if any
}

// inArchive reports whether the panel is currently browsing inside an archive.
func (p *panel) inArchive() bool {
	return p.archive != nil
}

// closeArchive clears p.archive and deletes its temporary local cache
// file if it was downloaded from a remote filesystem. Local archives
// are never removed.
func (p *panel) closeArchive() {
	if p.archive != nil {
		_ = p.archive.Close()
		p.archive = nil
	}
	p.archDir = ""
}

// setArchive binds afs and innerDir to the panel, closing any prior
// different temp archive first.
func (p *panel) setArchive(afs *archiveFS, dir string) {
	if p.archive != nil && p.archive != afs {
		_ = p.archive.Close()
	}
	p.archive = afs
	p.archDir = dir
}

// isNetwork reports whether the panel is in LAN Network Browser mode.
func (p *panel) isNetwork() bool {
	return p.netBrowse
}

// isSMB reports whether the panel is connected to an SMB host or share.
func (p *panel) isSMB() bool {
	return p.smb != nil
}

// isFTP reports whether the panel is connected to an FTP/FTPS server.
func (p *panel) isFTP() bool {
	return p.ftp != nil
}

// isS3 reports whether the panel is connected to an S3 endpoint.
func (p *panel) isS3() bool {
	return p.s3 != nil
}

// isSMBShares reports whether the panel is listing shares on an SMB host
// (smb://host, before entering a specific share).
func (p *panel) isSMBShares() bool {
	return p.smb != nil && p.smb.currentShareName() == ""
}

// isVirtualBrowser reports whether the panel is showing a virtual host
// or share listing (net://local or smb://host) rather than files.
func (p *panel) isVirtualBrowser() bool {
	return p.netBrowse || p.isSMBShares()
}

// isRemote reports whether the panel is currently backed by a remote
// file-browsing session (SFTP, FTP/FTPS, S3, Cloud, or mounted SMB share).
func (p *panel) isRemote() bool {
	return p.remote != nil || p.ftp != nil || p.s3 != nil || (p.smb != nil && p.smb.currentShareName() != "")
}

// remotePrefix returns the protocol://host[/share] header prefix for
// active remote panels, or "" when local.
func (p *panel) remotePrefix() string {
	if p.remote != nil {
		return p.remote.displayPrefix()
	}
	if p.ftp != nil {
		return p.ftp.displayPrefix()
	}
	if p.s3 != nil {
		return p.s3.displayPrefix()
	}
	if p.smb != nil {
		return p.smb.displayPrefix()
	}
	return ""
}

// fs returns the active fileSystem for this panel (SFTP, FTP, S3, mounted SMB, or host OS).
func (p *panel) fs() fileSystem {
	if p.remote != nil {
		return p.remote
	}
	if p.ftp != nil {
		return p.ftp
	}
	if p.s3 != nil {
		return p.s3
	}
	if p.smb != nil && p.smb.currentShareName() != "" {
		return p.smb
	}
	return hostFS
}

func (p *panel) currentLoc() panelLoc {
	if p.netBrowse {
		return panelLoc{netBrowse: true}
	}
	loc := panelLoc{path: p.path}
	switch {
	case p.smb != nil:
		loc.smb = p.smb
		loc.smbShare = p.smb.currentShareName()
	case p.ftp != nil:
		loc.ftp = p.ftp
	case p.s3 != nil:
		loc.s3 = p.s3
	case p.remote != nil:
		loc.remote = p.remote
	}
	if p.archive != nil {
		loc.archDisplay = p.archive.displayRoot
		if loc.archDisplay == "" {
			loc.archDisplay = p.archive.filePath
		}
		if !p.archive.tempFile {
			loc.archFile = p.archive.filePath
		}
		loc.archDir = p.archDir
	}
	return loc
}

// displayPath returns the panel's visible path (host directory,
// "net://local", "smb://host[/share]:/path", "sftp://alias:/dir",
// "ftp[s]://alias:/dir", "s3://alias:/dir", or "<archive>:/sub/dir").
func (p *panel) displayPath() string {
	if p.netBrowse {
		return "net://local"
	}
	if p.archive != nil {
		return p.archive.displayPath(p.archDir)
	}
	if p.smb != nil {
		return p.smb.displayPathFor(p.path)
	}
	if p.ftp != nil {
		return p.ftp.displayPrefix() + ":" + p.path
	}
	if p.s3 != nil {
		return p.s3.displayPrefix() + ":" + p.path
	}
	if p.remote != nil {
		return p.remote.displayPrefix() + ":" + p.path
	}
	return p.path
}

// Sort modes cycled by the "s" key. ".." is always pinned first,
// followed by directories, then files ordered by the active sort mode.
const (
	sortByName = iota
	sortByExt
	sortBySize
	sortByDate
)

var sortModeNames = []string{"name", "ext", "size", "date"}

// Panel view modes cycled per-panel with the "v" key.
const (
	viewDetailed    = iota // default: Name │ Size │ Date [│ Attr]
	viewDetailedExt        // classic DN: Name │ Ext │ Size │ Date [│ Attr]
	viewBrief              // DN 3-column files-only: Name │ Name │ Name
)

var viewModeNames = []string{"detailed", "detailed+ext", "brief (3-col)"}

const briefCols = 3 // number of filename columns in DN Brief view

// DN column grid geometry. Panels default to Linux mode (Name │ Size │
// Date [│ Attr]) and toggle via "v" to classic DN mode with a
// responsive Ext column and via "a" to show/hide POSIX file attributes.
const (
	minColWidth     = 36           // inner panel width below which rows stay name-only
	minExtW         = 3            // always fits "Ext" header
	minExtCap       = 4            // Ext cap on narrow (80-col) panels
	maxExtCap       = 12           // Ext cap on wide terminals (.properties, .dockerfile)
	minNameWithExt  = 14           // minimum Name width reserved before Ext expands
	minNameWithAttr = 14           // minimum Name width required to display Attr column
	minSizeW        = 7            // fits "Size", "<DIR>", "<UPDIR>", "1023.9M"
	maxSizeW        = 9            // fits "<UP--DIR>" / "<SUB-DIR>"
	dateColFmt      = "02.01.2006" // DN-style date column format
	dateColW        = len(dateColFmt)
	attrColW        = 10 // POSIX ls-style mode string, e.g. drwxr-xr-x / -rw-r--r--
)

func newPanel(dirPath string) *panel {
	clean := filepath.Clean(dirPath)
	p := &panel{
		path:      clean,
		localPath: clean,
		history:   []panelLoc{{path: clean}},
		showAttr:  true,
	}
	p.reloadFresh()
	return p
}

// reload refreshes the panel listing while preserving the cursor on
// the currently focused entry name if it still exists (or clamping to
// the nearest row if it was removed).
func (p *panel) reload() {
	keep := ""
	if p.cursor >= 0 && p.cursor < len(p.entries) {
		keep = p.entries[p.cursor].name
	}
	p.reloadSelect(keep, true)
}

// reloadFresh loads a newly entered directory with cursor at index 0.
func (p *panel) reloadFresh() {
	p.reloadSelect("", false)
}

// reloadSelect reloads p.path and optionally positions the cursor on
// targetName. keepIdx preserves the prior cursor index when targetName
// is gone (e.g. after deleting a file).
func (p *panel) reloadSelect(targetName string, keepIdx bool) {
	prevCursor := p.cursor
	prevOffset := p.offset

	p.entries = nil
	p.findCh = 0
	p.totalFiles = 0
	p.totalDirs = 0
	p.totalBytes = 0
	p.lastErr = nil

	if p.netBrowse {
		p.entries = append(p.entries, entry{
			name:     "..",
			isDir:    true,
			isParent: true,
		})
		for i := range p.netHosts {
			h := p.netHosts[i]
			p.entries = append(p.entries, entry{
				name:    h.IP,
				isDir:   true,
				netHost: &h,
			})
			p.totalDirs++
		}
		p.syncTags()
		p.measureColumns()
		p.restoreCursor(targetName, keepIdx, prevCursor, prevOffset)
		return
	} else if p.isSMBShares() {
		p.entries = append(p.entries, entry{
			name:     "..",
			isDir:    true,
			isParent: true,
		})
		for _, sh := range p.smb.shares {
			p.entries = append(p.entries, entry{
				name:    sh,
				isDir:   true,
				isShare: true,
			})
			p.totalDirs++
		}
		p.syncTags()
		p.measureColumns()
		p.restoreCursor(targetName, keepIdx, prevCursor, prevOffset)
		return
	} else if p.archive != nil {
		p.entries = append(p.entries, entry{
			name:     "..",
			isDir:    true,
			isParent: true,
		})
		for _, ae := range p.archive.listDir(p.archDir) {
			e := entry{
				name:      ae.name,
				isDir:     ae.isDir,
				isSymlink: ae.isSymlink,
				size:      ae.size,
				modTime:   ae.modTime,
				mode:      ae.mode,
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	} else if p.smb != nil && p.smb.currentShareName() != "" {
		// Always show ".." inside a mounted SMB share so root "/" steps back
		// to the host share list (smb://host).
		p.entries = append(p.entries, entry{
			name:     "..",
			isDir:    true,
			isParent: true,
		})
		items, err := p.smb.ReadDir(p.path)
		if err != nil {
			p.lastErr = err
			p.entries = append(p.entries, entry{name: "error: " + err.Error()})
			p.cursor = 0
			p.offset = 0
			p.measureColumns()
			return
		}
		for _, info := range items {
			name := info.Name()
			if name == "." || name == ".." {
				continue
			}
			isSym := info.Mode()&os.ModeSymlink != 0
			e := entry{
				name:      name,
				isDir:     info.IsDir(),
				isSymlink: isSym,
				size:      info.Size(),
				modTime:   info.ModTime(),
				mode:      info.Mode(),
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	} else if p.ftp != nil {
		hasParent := p.ftp.Dir(p.path) != p.path
		if hasParent {
			p.entries = append(p.entries, entry{
				name:     "..",
				isDir:    true,
				isParent: true,
			})
		}
		items, err := p.ftp.ReadDir(p.path)
		if err != nil {
			p.lastErr = err
			p.entries = append(p.entries, entry{name: "error: " + err.Error()})
			p.cursor = 0
			p.offset = 0
			p.measureColumns()
			return
		}
		for _, info := range items {
			isSym := info.Mode()&os.ModeSymlink != 0
			e := entry{
				name:      info.Name(),
				isDir:     info.IsDir(),
				isSymlink: isSym,
				size:      info.Size(),
				modTime:   info.ModTime(),
				mode:      info.Mode(),
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	} else if p.s3 != nil {
		hasParent := p.s3.Dir(p.path) != p.path
		if hasParent {
			p.entries = append(p.entries, entry{
				name:     "..",
				isDir:    true,
				isParent: true,
			})
		}
		items, err := p.s3.ReadDir(p.path)
		if err != nil {
			p.lastErr = err
			p.entries = append(p.entries, entry{name: "error: " + err.Error()})
			p.cursor = 0
			p.offset = 0
			p.measureColumns()
			return
		}
		for _, info := range items {
			e := entry{
				name:    info.Name(),
				isDir:   info.IsDir(),
				size:    info.Size(),
				modTime: info.ModTime(),
				mode:    info.Mode(),
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	} else if p.remote != nil {
		hasParent := p.remote.Dir(p.path) != p.path
		if hasParent {
			p.entries = append(p.entries, entry{
				name:     "..",
				isDir:    true,
				isParent: true,
			})
		}
		items, err := p.remote.ReadDir(p.path)
		if err != nil {
			p.lastErr = err
			p.entries = append(p.entries, entry{name: "error: " + err.Error()})
			p.cursor = 0
			p.offset = 0
			p.measureColumns()
			return
		}
		for _, info := range items {
			isSym := info.Mode()&os.ModeSymlink != 0
			e := entry{
				name:      info.Name(),
				isDir:     info.IsDir(),
				isSymlink: isSym,
				size:      info.Size(),
				modTime:   info.ModTime(),
				mode:      info.Mode(),
			}
			if isSym {
				if targetInfo, err := p.remote.Stat(p.remote.Join(p.path, e.name)); err == nil && targetInfo.IsDir() {
					e.isDir = true
				}
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	} else {
		hasParent := filepath.Dir(p.path) != p.path
		if hasParent {
			p.entries = append(p.entries, entry{
				name:     "..",
				isDir:    true,
				isParent: true,
			})
		}

		items, err := os.ReadDir(p.path)
		if err != nil {
			p.lastErr = err
			p.entries = append(p.entries, entry{name: "error: " + err.Error()})
			p.cursor = 0
			p.offset = 0
			p.measureColumns()
			return
		}

		for _, it := range items {
			isSym := it.Type()&os.ModeSymlink != 0
			e := entry{
				name:      it.Name(),
				isDir:     it.IsDir(),
				isSymlink: isSym,
			}
			if info, err := it.Info(); err == nil {
				e.size = info.Size()
				e.modTime = info.ModTime()
				e.mode = info.Mode()
			}
			// Resolve symlink targets so symlinks to directories can be
			// entered with Enter just like in DN / Midnight Commander.
			if isSym {
				if targetInfo, err := os.Stat(filepath.Join(p.path, e.name)); err == nil && targetInfo.IsDir() {
					e.isDir = true
				}
			}
			if e.isDir {
				p.totalDirs++
			} else {
				p.totalFiles++
				p.totalBytes += e.size
			}
			p.entries = append(p.entries, e)
		}
	}
	sortEntries(p.entries, p.sortMode)
	p.syncTags()
	p.measureColumns()
	p.restoreCursor(targetName, keepIdx, prevCursor, prevOffset)
}

// canTag reports whether the current panel listing supports multi-file tagging.
// Works on local, SFTP, mounted SMB shares, and inside archives (for batch extract).
func (p *panel) canTag() bool {
	return !p.isVirtualBrowser()
}

// isTaggable reports whether e can be tagged as a batch operation target.
func (p *panel) isTaggable(e entry) bool {
	return !e.isParent && !e.isShare && e.netHost == nil && !strings.HasPrefix(e.name, "error: ")
}

// isTagged reports whether the named entry is currently tagged.
func (p *panel) isTagged(name string) bool {
	return len(p.tagged) > 0 && p.tagged[name]
}

// clearTags removes all tags on the panel.
func (p *panel) clearTags() {
	p.tagged = nil
}

// syncTags drops tags when the panel moves to a different location and
// prunes any tagged names that no longer exist in the current listing.
func (p *panel) syncTags() {
	loc := p.displayPath()
	if !p.canTag() || p.taggedLoc != loc {
		p.tagged = nil
		p.taggedLoc = loc
		return
	}
	if len(p.tagged) == 0 {
		return
	}
	present := make(map[string]struct{}, len(p.entries))
	for _, e := range p.entries {
		if p.isTaggable(e) {
			present[e.name] = struct{}{}
		}
	}
	for name := range p.tagged {
		if _, ok := present[name]; !ok {
			delete(p.tagged, name)
		}
	}
	if len(p.tagged) == 0 {
		p.tagged = nil
	}
}

// toggleTagAt flips the tag state of entry idx without moving the cursor.
func (p *panel) toggleTagAt(idx int) bool {
	if !p.canTag() || idx < 0 || idx >= len(p.entries) {
		return false
	}
	e := p.entries[idx]
	if !p.isTaggable(e) {
		return false
	}
	p.taggedLoc = p.displayPath()
	if p.tagged[e.name] {
		delete(p.tagged, e.name)
		if len(p.tagged) == 0 {
			p.tagged = nil
		}
	} else {
		if p.tagged == nil {
			p.tagged = make(map[string]bool)
		}
		p.tagged[e.name] = true
	}
	return true
}

// toggleTagAtCursor toggles the focused entry's tag and advances the
// cursor by one row (classic DN/NC/MC Insert behavior).
func (p *panel) toggleTagAtCursor(height int) bool {
	if !p.canTag() || len(p.entries) == 0 {
		return false
	}
	toggled := p.toggleTagAt(p.cursor)
	p.move(1, height)
	return toggled
}

// taggedEntries returns all currently tagged entries in panel display order.
func (p *panel) taggedEntries() []entry {
	if len(p.tagged) == 0 {
		return nil
	}
	out := make([]entry, 0, len(p.tagged))
	for _, e := range p.entries {
		if p.isTaggable(e) && p.tagged[e.name] {
			out = append(out, e)
		}
	}
	return out
}

// tagStats returns the number of tagged entries, how many of those are
// files (non-directories), and the combined byte size of tagged files.
func (p *panel) tagStats() (count, files int, totalBytes int64) {
	if len(p.tagged) == 0 {
		return 0, 0, 0
	}
	for _, e := range p.entries {
		if p.isTaggable(e) && p.tagged[e.name] {
			count++
			if !e.isDir {
				files++
				totalBytes += e.size
			}
		}
	}
	return count, files, totalBytes
}

// parseMaskPatterns splits a DN mask expression on ';' into validated
// glob patterns. A trailing '/' marks a pattern as explicitly matching
// directories as well.
type maskPattern struct {
	glob     string
	matchDir bool
}

func parseMaskPatterns(raw string) ([]maskPattern, error) {
	parts := strings.Split(raw, ";")
	out := make([]maskPattern, 0, len(parts))
	for _, part := range parts {
		pat := strings.TrimSpace(part)
		if pat == "" {
			continue
		}
		matchDir := strings.HasSuffix(pat, "/")
		if matchDir {
			pat = strings.TrimRight(pat, "/")
			if pat == "" {
				continue
			}
		}
		if _, err := path.Match(pat, ""); err != nil {
			return nil, fmt.Errorf("invalid mask %q: %w", pat, err)
		}
		out = append(out, maskPattern{glob: pat, matchDir: matchDir})
	}
	if len(out) == 0 {
		return nil, errors.New("mask is empty")
	}
	return out, nil
}

// selectByMask tags (selectMode=true) or untags (selectMode=false)
// entries matching one or more semicolon-separated glob patterns.
// Selecting defaults to files only unless includeDirs is true or a
// pattern ends with '/'; unselecting matches tagged files and dirs alike.
func (p *panel) selectByMask(mask string, selectMode, includeDirs bool) (int, error) {
	if !p.canTag() {
		return 0, errors.New("cannot tag items here")
	}
	patterns, err := parseMaskPatterns(mask)
	if err != nil {
		return 0, err
	}
	p.taggedLoc = p.displayPath()
	matched := 0
	for _, e := range p.entries {
		if !p.isTaggable(e) {
			continue
		}
		if !selectMode && !p.tagged[e.name] {
			continue
		}
		hit := false
		for _, mp := range patterns {
			if selectMode && e.isDir && !includeDirs && !mp.matchDir {
				continue
			}
			ok, _ := path.Match(mp.glob, e.name)
			if ok {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		matched++
		if selectMode {
			if p.tagged == nil {
				p.tagged = make(map[string]bool)
			}
			p.tagged[e.name] = true
		} else {
			delete(p.tagged, e.name)
		}
	}
	if len(p.tagged) == 0 {
		p.tagged = nil
	}
	return matched, nil
}

// invertSelection flips tag state on all regular files in the panel
// (leaving ".." and directories untouched, matching DN/MC behavior).
func (p *panel) invertSelection() int {
	if !p.canTag() {
		return 0
	}
	p.taggedLoc = p.displayPath()
	for _, e := range p.entries {
		if !p.isTaggable(e) || e.isDir {
			continue
		}
		if p.tagged[e.name] {
			delete(p.tagged, e.name)
		} else {
			if p.tagged == nil {
				p.tagged = make(map[string]bool)
			}
			p.tagged[e.name] = true
		}
	}
	if len(p.tagged) == 0 {
		p.tagged = nil
	}
	return len(p.tagged)
}

func (p *panel) restoreCursor(targetName string, keepIdx bool, prevCursor, prevOffset int) {
	p.cursor = 0
	p.offset = 0
	if targetName != "" {
		found := false
		for i, e := range p.entries {
			if e.name == targetName {
				p.cursor = i
				found = true
				break
			}
		}
		if found {
			p.offset = prevOffset
			if p.offset > p.cursor {
				p.offset = p.cursor
			}
			return
		}
	}
	if keepIdx && len(p.entries) > 0 {
		p.cursor = min(prevCursor, len(p.entries)-1)
		p.offset = min(prevOffset, p.cursor)
	}
}

// splitNameExt splits a filename into (stem, ext) for the DN Name│Ext
// columns. Directories and dotfiles (e.g. ".bashrc") keep their full
// name in stem with an empty ext so dotfiles don't break column widths.
func splitNameExt(name string, isDir bool) (stem, ext string) {
	if isDir {
		return name, ""
	}
	idx := strings.LastIndexByte(name, '.')
	if idx <= 0 || idx == len(name)-1 {
		return name, ""
	}
	return name[:idx], name[idx+1:]
}

// measureColumns records the directory's widest extension (up to
// maxExtCap; colWidths scales it down further on narrow terminals) and
// bounded Size width so headers and dir tags never overflow.
func (p *panel) measureColumns() {
	extW := minExtW
	sizeW := minSizeW
	for _, e := range p.entries {
		_, ext := splitNameExt(e.name, e.isDir)
		if w := runewidth.StringWidth(ext); w > extW {
			extW = w
		}
		if !e.isDir {
			if w := runewidth.StringWidth(humanSize(e.size)); w > sizeW {
				sizeW = w
			}
		}
	}
	if extW > maxExtCap {
		extW = maxExtCap
	}
	if sizeW > maxSizeW {
		sizeW = maxSizeW
	}
	p.extW, p.sizeW = extW, sizeW
}

// formatMode formats os.FileMode as a standard 10-character POSIX
// attribute string (e.g. "drwxr-xr-x", "-rw-r--r--", "lrwxrwxrwx"),
// including setuid/setgid/sticky bits. Synthetic ".." rows return spaces.
func formatMode(mode os.FileMode, isParent bool) string {
	if isParent || mode == 0 {
		return strings.Repeat(" ", attrColW)
	}
	var buf [attrColW]byte
	switch {
	case mode&os.ModeSymlink != 0:
		buf[0] = 'l'
	case mode.IsDir():
		buf[0] = 'd'
	case mode&os.ModeNamedPipe != 0:
		buf[0] = 'p'
	case mode&os.ModeSocket != 0:
		buf[0] = 's'
	case mode&os.ModeCharDevice != 0:
		buf[0] = 'c'
	case mode&os.ModeDevice != 0:
		buf[0] = 'b'
	default:
		buf[0] = '-'
	}
	const rwx = "rwxrwxrwx"
	perm := mode.Perm()
	for i := 0; i < 9; i++ {
		if perm&(1<<uint(8-i)) != 0 {
			buf[1+i] = rwx[i]
		} else {
			buf[1+i] = '-'
		}
	}
	if mode&os.ModeSetuid != 0 {
		if buf[3] == 'x' {
			buf[3] = 's'
		} else {
			buf[3] = 'S'
		}
	}
	if mode&os.ModeSetgid != 0 {
		if buf[6] == 'x' {
			buf[6] = 's'
		} else {
			buf[6] = 'S'
		}
	}
	if mode&os.ModeSticky != 0 {
		if buf[9] == 'x' {
			buf[9] = 't'
		} else {
			buf[9] = 'T'
		}
	}
	return string(buf[:])
}

// formatSizeCell returns the fixed-width Size cell text for entry e.
func formatSizeCell(e entry, sizeW int) string {
	switch {
	case e.isParent:
		tag := "<UPDIR>"
		if sizeW >= 9 {
			tag = "<UP--DIR>"
		}
		return fmt.Sprintf("%*s", sizeW, tag)
	case e.isShare:
		return fmt.Sprintf("%*s", sizeW, "<SHARE>")
	case e.isDir:
		tag := "<DIR>"
		if sizeW >= 9 {
			tag = "<SUB-DIR>"
		}
		return fmt.Sprintf("%*s", sizeW, tag)
	default:
		return fmt.Sprintf("%*s", sizeW, humanSize(e.size))
	}
}

// sortEntries orders a listing: ".." always first, then directories,
// then files ordered by mode (size descending, date newest first).
func sortEntries(entries []entry, mode int) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].isParent != entries[j].isParent {
			return entries[i].isParent
		}
		if entries[i].isDir != entries[j].isDir {
			return entries[i].isDir
		}
		return lessEntry(entries[i], entries[j], mode)
	})
}

func lessEntry(a, b entry, mode int) bool {
	switch mode {
	case sortByExt:
		_, ea := splitNameExt(a.name, a.isDir)
		_, eb := splitNameExt(b.name, b.isDir)
		lea, leb := strings.ToLower(ea), strings.ToLower(eb)
		if lea != leb {
			return lea < leb
		}
		return strings.ToLower(a.name) < strings.ToLower(b.name)
	case sortBySize:
		if a.size != b.size {
			return a.size > b.size
		}
		return strings.ToLower(a.name) < strings.ToLower(b.name)
	case sortByDate:
		if !a.modTime.Equal(b.modTime) {
			return a.modTime.After(b.modTime)
		}
		return strings.ToLower(a.name) < strings.ToLower(b.name)
	default: // sortByName
		return strings.ToLower(a.name) < strings.ToLower(b.name)
	}
}

// chdir moves the panel into the directory or archive under the cursor
// (or up on ".."). Returns (newDisplayPath, nil) on success, ("", nil)
// on a regular non-archive file, or ("", err) when opening an archive fails.
func (p *panel) chdir(height int) (string, error) {
	if p.cursor < 0 || p.cursor >= len(p.entries) {
		return "", nil
	}
	e := p.entries[p.cursor]
	if e.isParent {
		p.chdirUp(height)
		return p.displayPath(), nil
	}
	if p.archive != nil {
		if e.isDir {
			p.archDir = joinInner(p.archDir, e.name)
			p.pushHistory(p.currentLoc())
			p.reloadFresh()
			return p.displayPath(), nil
		}
		if isArchivePath(e.name) {
			return "", errors.New("nested archives not supported (extract with F5 first)")
		}
		return "", nil
	}
	if p.smb != nil && p.smb.currentShareName() != "" {
		if !e.isDir {
			return "", nil
		}
		target := p.smb.Join(p.path, e.name)
		info, err := p.smb.Stat(target)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", nil
		}
		prevPath := p.path
		p.path = p.smb.Clean(target)
		p.reloadFresh()
		if p.lastErr != nil {
			readErr := p.lastErr
			p.path = prevPath
			p.reloadSelect(e.name, false)
			return "", readErr
		}
		p.pushHistory(p.currentLoc())
		return p.displayPath(), nil
	}
	if p.ftp != nil {
		if !e.isDir && !e.isSymlink {
			return "", nil
		}
		target := p.ftp.Join(p.path, e.name)
		info, err := p.ftp.Stat(target)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", nil
		}
		prevPath := p.path
		p.path = p.ftp.Clean(target)
		p.reloadFresh()
		if p.lastErr != nil {
			readErr := p.lastErr
			p.path = prevPath
			p.reloadSelect(e.name, false)
			return "", readErr
		}
		p.pushHistory(p.currentLoc())
		return p.displayPath(), nil
	}
	if p.s3 != nil {
		if !e.isDir {
			return "", nil
		}
		target := p.s3.Join(p.path, e.name)
		prevPath := p.path
		p.path = p.s3.Clean(target)
		p.reloadFresh()
		if p.lastErr != nil {
			readErr := p.lastErr
			p.path = prevPath
			p.reloadSelect(e.name, false)
			return "", readErr
		}
		p.pushHistory(p.currentLoc())
		return p.displayPath(), nil
	}
	if p.remote != nil {
		if !e.isDir {
			return "", nil
		}
		target := p.remote.Join(p.path, e.name)
		info, err := p.remote.Stat(target)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", nil
		}
		prevPath := p.path
		p.path = p.remote.Clean(target)
		p.reloadFresh()
		if p.lastErr != nil {
			readErr := p.lastErr
			p.path = prevPath
			p.reloadSelect(e.name, false)
			return "", readErr
		}
		p.pushHistory(p.currentLoc())
		return p.displayPath(), nil
	}
	if !e.isDir {
		return "", nil
	}
	target := filepath.Join(p.path, e.name)
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", nil
	}
	prevPath := p.path
	prevLocal := p.localPath
	clean := filepath.Clean(target)
	p.closeArchive()
	p.path = clean
	p.localPath = clean
	p.reloadFresh()
	if p.lastErr != nil {
		readErr := p.lastErr
		p.path = prevPath
		p.localPath = prevLocal
		p.reloadSelect(e.name, false)
		return "", readErr
	}
	p.pushHistory(p.currentLoc())
	return p.displayPath(), nil
}

// chdirUp moves the panel to the parent directory (or exits an archive
// when at the archive root) and lands the cursor back on the exited
// directory or archive file (classic DN behaviour).
func (p *panel) chdirUp(height int) {
	if p.archive != nil {
		if p.archDir != "" {
			exited := path.Base(p.archDir)
			parent := path.Dir(p.archDir)
			if parent == "." {
				parent = ""
			}
			p.archDir = parent
			p.pushHistory(p.currentLoc())
			p.reloadSelect(exited, false)
			p.ensureVisible(height)
			return
		}
		// Exit archive back to its containing local or remote directory.
		archName := p.archive.baseName()
		p.closeArchive()
		p.pushHistory(p.currentLoc())
		p.reloadSelect(archName, false)
		p.ensureVisible(height)
		return
	}
	if p.smb != nil && p.smb.currentShareName() != "" {
		parent := p.smb.Dir(p.path)
		if parent == p.path {
			// At share root "/": unmount share and return to smb://host share list.
			exitedShare := p.smb.currentShareName()
			p.smb.unmountShare()
			p.path = "/"
			p.pushHistory(p.currentLoc())
			p.reloadSelect(exitedShare, false)
			p.ensureVisible(height)
			return
		}
		exited := p.smb.Base(p.path)
		p.path = parent
		p.pushHistory(p.currentLoc())
		p.reloadSelect(exited, false)
		p.ensureVisible(height)
		return
	}
	if p.ftp != nil {
		parent := p.ftp.Dir(p.path)
		if parent == p.path {
			return // already at remote root "/"
		}
		exited := p.ftp.Base(p.path)
		p.path = parent
		p.pushHistory(p.currentLoc())
		p.reloadSelect(exited, false)
		p.ensureVisible(height)
		return
	}
	if p.s3 != nil {
		parent := p.s3.Dir(p.path)
		if parent == p.path {
			return // already at S3 root "/"
		}
		exited := p.s3.Base(p.path)
		p.path = parent
		p.pushHistory(p.currentLoc())
		p.reloadSelect(exited, false)
		p.ensureVisible(height)
		return
	}
	if p.remote != nil {
		parent := p.remote.Dir(p.path)
		if parent == p.path {
			return // already at remote root "/"
		}
		exited := p.remote.Base(p.path)
		p.path = parent
		p.pushHistory(p.currentLoc())
		p.reloadSelect(exited, false)
		p.ensureVisible(height)
		return
	}
	parent := filepath.Dir(p.path)
	if parent == p.path {
		return // already at filesystem root
	}
	exited := filepath.Base(p.path)
	p.path = parent
	p.localPath = parent
	p.pushHistory(p.currentLoc())
	p.reloadSelect(exited, false)
	p.ensureVisible(height)
}

// gotoDir moves the panel to a host directory and records it in history.
func (p *panel) gotoDir(dirPath string) {
	clean := filepath.Clean(dirPath)
	p.closeArchive()
	p.path = clean
	p.localPath = clean
	p.pushHistory(p.currentLoc())
	p.reloadFresh()
}

// gotoRemoteDir moves an SFTP panel to a remote directory and records it in history.
func (p *panel) gotoRemoteDir(dirPath string) {
	clean := p.remote.Clean(dirPath)
	p.closeArchive()
	p.path = clean
	p.pushHistory(p.currentLoc())
	p.reloadFresh()
}

// jumpToDirSelect moves a local, SFTP, or mounted SMB panel to dirPath
// and places the cursor on name, recording the move in history (unless
// already in dirPath) and rolling back cleanly if dirPath is unreadable.
func (p *panel) jumpToDirSelect(dirPath, name string, height int) error {
	fsys := p.fs()
	clean := fsys.Clean(dirPath)
	if p.smb != nil && p.smb.currentShareName() != "" && (clean == "." || clean == "") {
		clean = "/"
	}
	prevPath := p.path
	prevLocal := p.localPath
	prevArch := p.archive
	prevArchDir := p.archDir
	sameDir := prevArch == nil && fsys.Clean(prevPath) == clean

	p.archive = nil
	p.archDir = ""
	p.path = clean
	if !p.isRemote() {
		p.localPath = clean
	}
	p.reloadSelect(name, false)
	if p.lastErr != nil {
		err := p.lastErr
		p.path = prevPath
		p.localPath = prevLocal
		p.archive = prevArch
		p.archDir = prevArchDir
		p.reload()
		p.ensureVisible(height)
		return err
	}
	if prevArch != nil {
		_ = prevArch.Close()
	}
	if !sameDir {
		p.pushHistory(p.currentLoc())
	}
	p.ensureVisible(height)
	return nil
}

// jumpToArchiveSelect navigates the panel to innerDir inside afs and
// places the cursor on name, updating panel directory history.
func (p *panel) jumpToArchiveSelect(afs *archiveFS, innerDir, name string, height int) error {
	if afs == nil {
		return errors.New("archive is not open")
	}
	sameLoc := p.archive == afs && p.archDir == innerDir
	p.setArchive(afs, innerDir)
	p.reloadSelect(name, false)
	if !sameLoc {
		p.pushHistory(p.currentLoc())
	}
	p.ensureVisible(height)
	return nil
}

// pushHistory appends loc to the directory history stack, truncating
// any forward entries after histIdx (browser-style).
func (p *panel) pushHistory(loc panelLoc) {
	if p.histIdx < len(p.history)-1 {
		p.history = p.history[:p.histIdx+1]
	}
	p.history = append(p.history, loc)
	p.histIdx = len(p.history) - 1
}

// applyHistoryLoc restores a host, remote, or archive location from history.
func (p *panel) applyHistoryLoc(loc panelLoc) bool {
	if loc.netBrowse {
		p.closeArchive()
		p.netBrowse = true
		p.remote = nil
		p.smb = nil
		p.ftp = nil
		p.s3 = nil
		p.reloadFresh()
		return true
	}
	if loc.archDisplay != "" || loc.archFile != "" {
		// Moving within the currently open archive (local or remote).
		if p.archive != nil && ((loc.archDisplay != "" && p.archive.displayRoot == loc.archDisplay) || (loc.archFile != "" && p.archive.filePath == loc.archFile)) {
			p.archDir = loc.archDir
			p.reloadFresh()
			return true
		}
		// Re-opening a local archive from history; remote temp caches are
		// removed on exit so we never block the UI re-downloading them.
		if loc.archFile == "" {
			return false
		}
		afs, err := openArchive(loc.archFile)
		if err != nil {
			return false
		}
		p.netBrowse = false
		p.smb = nil
		p.ftp = nil
		p.s3 = nil
		p.remote = nil
		p.path = filepath.Dir(loc.archFile)
		p.setArchive(afs, loc.archDir)
		p.reloadFresh()
		return true
	}
	if loc.smb != nil {
		if loc.smbShare != "" && loc.smb.currentShareName() != loc.smbShare {
			return false
		}
		p.closeArchive()
		p.netBrowse = false
		p.remote = nil
		p.ftp = nil
		p.s3 = nil
		p.smb = loc.smb
		if loc.smbShare == "" {
			p.smb.unmountShare()
			p.path = "/"
		} else {
			p.path = loc.path
		}
		p.reloadFresh()
		return true
	}
	if loc.ftp != nil {
		p.closeArchive()
		p.netBrowse = false
		p.smb = nil
		p.remote = nil
		p.s3 = nil
		p.ftp = loc.ftp
		p.path = loc.path
		p.reloadFresh()
		return true
	}
	if loc.s3 != nil {
		p.closeArchive()
		p.netBrowse = false
		p.smb = nil
		p.remote = nil
		p.ftp = nil
		p.s3 = loc.s3
		p.path = loc.path
		p.reloadFresh()
		return true
	}
	if loc.remote != nil {
		p.closeArchive()
		p.netBrowse = false
		p.smb = nil
		p.ftp = nil
		p.s3 = nil
		p.remote = loc.remote
		p.path = loc.path
		p.reloadFresh()
		return true
	}
	p.closeArchive()
	p.netBrowse = false
	p.smb = nil
	p.ftp = nil
	p.s3 = nil
	p.remote = nil
	p.path = loc.path
	p.localPath = loc.path
	p.reloadFresh()
	return true
}

// histBack/histFwd walk the directory history, skipping closed remote
// archive temp entries that can no longer be restored synchronously.
func (p *panel) histBack() bool {
	if p.histIdx == 0 {
		return false
	}
	cur := p.currentLoc()
	skippedClosed := false
	for idx := p.histIdx - 1; idx >= 0; idx-- {
		loc := p.history[idx]
		if skippedClosed && loc == cur {
			continue
		}
		if p.applyHistoryLoc(loc) {
			p.histIdx = idx
			return true
		}
		if loc.archDisplay != "" && loc.archFile == "" {
			skippedClosed = true
			continue
		}
		return false
	}
	return false
}

func (p *panel) histFwd() bool {
	if p.histIdx >= len(p.history)-1 {
		return false
	}
	cur := p.currentLoc()
	skippedClosed := false
	for idx := p.histIdx + 1; idx < len(p.history); idx++ {
		loc := p.history[idx]
		if skippedClosed && loc == cur {
			continue
		}
		if p.applyHistoryLoc(loc) {
			p.histIdx = idx
			return true
		}
		if loc.archDisplay != "" && loc.archFile == "" {
			skippedClosed = true
			continue
		}
		return false
	}
	return false
}

// pageSize returns how many entries fit in one visible panel page.
func (p *panel) pageSize(height int) int {
	if height < 1 {
		height = 1
	}
	if p.viewMode == viewBrief {
		return briefCols * height
	}
	return height
}

// ensureVisible adjusts offset so cursor is always within the visible
// viewport (single column in detailed views, 3 newspaper-style columns
// scrolling in column increments in DN Brief view).
func (p *panel) ensureVisible(height int) {
	if p.cursor < 0 {
		p.cursor = 0
	}
	if len(p.entries) == 0 {
		p.cursor = 0
		p.offset = 0
		return
	}
	if p.cursor >= len(p.entries) {
		p.cursor = len(p.entries) - 1
	}
	if height <= 0 {
		return
	}
	if p.viewMode == viewBrief {
		page := briefCols * height
		if p.cursor < p.offset {
			p.offset = (p.cursor / height) * height
		}
		if p.cursor >= p.offset+page {
			col := p.cursor / height
			p.offset = max(0, (col-(briefCols-1))*height)
		}
		if p.offset < 0 {
			p.offset = 0
		}
		return
	}
	if p.cursor < p.offset {
		p.offset = p.cursor
	}
	if p.cursor >= p.offset+height {
		p.offset = p.cursor - height + 1
	}
	if p.offset < 0 {
		p.offset = 0
	}
}

func (p *panel) move(delta int, height int) {
	if len(p.entries) == 0 {
		return
	}
	p.cursor += delta
	p.ensureVisible(height)
}

func (p *panel) jumpTop() {
	p.cursor = 0
	p.offset = 0
}

func (p *panel) jumpBottom(height int) {
	if len(p.entries) == 0 {
		p.cursor = 0
		p.offset = 0
		return
	}
	p.cursor = len(p.entries) - 1
	p.ensureVisible(height)
}

// quickFind is DN-style Alt+<char> type-ahead search. Decodes UTF-8
// runes properly and skips synthetic ".." entries.
func (p *panel) quickFind(r rune) bool {
	repeat := p.findCh == r
	p.findCh = r
	if len(p.entries) == 0 {
		return false
	}
	lr := unicode.ToLower(r)
	start := 0
	if repeat {
		start = p.cursor + 1
	}
	n := len(p.entries)
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		e := p.entries[idx]
		if e.isParent || len(e.name) == 0 {
			continue
		}
		first, _ := utf8.DecodeRuneInString(e.name)
		if unicode.ToLower(first) == lr {
			p.cursor = idx
			return true
		}
	}
	return false
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(n)/float64(div), "KMGTPE"[exp])
}
