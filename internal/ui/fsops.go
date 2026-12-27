package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// overwriteMode defines how copy/move operations handle existing
// destination files (matching classic DOS Navigator's Copy/Move dialog).
type overwriteMode int

const (
	owAsk       overwriteMode = iota // Prompt interactively on each conflict
	owOverwrite                      // Overwrite all existing files
	owSkip                           // Skip all existing files
	owRefresh                        // Overwrite only if source is newer than destination
	owAppend                         // Append source contents to existing destination files
)

// conflictAction is the user's answer to a single File Exists prompt.
type conflictAction int

const (
	actOverwrite    conflictAction = iota // Overwrite this file
	actOverwriteAll                       // Overwrite this and all remaining conflicts
	actSkip                               // Skip this file
	actSkipAll                            // Skip this and all remaining conflicts
	actAppend                             // Append source bytes to this destination file
	actRefresh                            // Refresh (overwrite if newer) this and remaining
	actCancel                             // Abort the entire operation
)

// conflictInfo describes a single source-vs-destination collision so
// the UI can display DN's comparison dialog (size + modification time).
type conflictInfo struct {
	srcPath   string
	dstPath   string
	relName   string
	srcSize   int64
	srcTime   time.Time
	dstSize   int64
	dstTime   time.Time
	isSymlink bool
}

// conflictResolver is called from a background file operation when
// mode == owAsk and a destination entry already exists. Returning an
// error (such as context.Canceled) aborts the operation.
type conflictResolver func(ctx context.Context, info conflictInfo) (conflictAction, error)

// opStats summarizes how many items were written, skipped, or appended.
type opStats struct {
	copied   int
	skipped  int
	appended int
}

// opProgress describes a point-in-time snapshot of a running file
// operation so the UI can display the active source/destination paths,
// per-file progress, overall progress, and item counts.
type opProgress struct {
	label      string // optional phase label override (e.g. "downloading" -> "opening")
	curSrc     string
	curDst     string
	fileDone   int64
	fileTotal  int64
	done       int64
	total      int64
	filesDone  int
	filesTotal int
}

// progressFunc receives detailed progress snapshots from a file op.
// Returning a non-nil error (such as context.Canceled) aborts the op.
type progressFunc func(opProgress) error

// copyOpts configures copy/move operations.
type copyOpts struct {
	mode       overwriteMode
	rep        reporter
	onProgress progressFunc
	onConflict conflictResolver
	onPassword archivePasswordPrompter
}

// reporter receives byte progress updates from a file operation:
// done bytes so far and the estimated total. Returning a non-nil
// error aborts the operation.
type reporter func(done, total int64) error

// opFunc is a background file operation. It must honour ctx for
// cancellation, report progress via prog, and resolve interactive
// overwrite conflicts via ask.
type opFunc func(ctx context.Context, prog progressFunc, ask conflictResolver) (opStats, error)

type displayPrefixer interface {
	displayPrefix() string
}

// displayFSPath formats a path for UI display, prefixing remote SFTP or
// SMB paths with their panel prefix (e.g. "sftp://host:/path").
func displayFSPath(fsys fileSystem, p string) string {
	if fsys != nil {
		if dp, ok := fsys.(displayPrefixer); ok {
			return dp.displayPrefix() + ":" + p
		}
	}
	return p
}

// isSubpath reports whether dst is equal to src or lies inside src on
// the local host filesystem.
func isSubpath(src, dst string) bool {
	s := filepath.Clean(src)
	d := filepath.Clean(dst)
	if s == d {
		return true
	}
	if !strings.HasSuffix(s, string(filepath.Separator)) {
		s += string(filepath.Separator)
	}
	return strings.HasPrefix(d, s)
}

// isSameEntry reports whether src and dst refer to the exact same path
// or local filesystem inode.
func isSameEntry(src, dst string, srcInfo, dstInfo os.FileInfo) bool {
	if filepath.Clean(src) == filepath.Clean(dst) {
		return true
	}
	if srcInfo != nil && dstInfo != nil && os.SameFile(srcInfo, dstInfo) {
		return true
	}
	return false
}

// copyTree copies local src (a file, symlink, or directory tree) to
// local dst, unconditionally overwriting existing destination files.
func copyTree(ctx context.Context, src, dst string, rep reporter) error {
	_, err := copyBetween(ctx, hostFS, src, hostFS, dst, copyOpts{mode: owOverwrite, rep: rep})
	return err
}

// copyTreeWithOpts copies local src to local dst applying the requested
// overwrite policy.
func copyTreeWithOpts(ctx context.Context, src, dst string, opts copyOpts) (opStats, error) {
	return copyBetween(ctx, hostFS, src, hostFS, dst, opts)
}

// copyBetween copies src on srcFS to dst on dstFS (local↔local,
// local↔remote, or remote↔remote) applying the requested overwrite
// policy (Ask / Overwrite / Skip / Refresh / Append) to every file.
func copyBetween(ctx context.Context, srcFS fileSystem, src string, dstFS fileSystem, dst string, opts copyOpts) (opStats, error) {
	info, err := srcFS.Lstat(src)
	if err != nil {
		return opStats{}, err
	}
	sameFS := srcFS.ID() == dstFS.ID()
	if sameFS && info.IsDir() && srcFS.IsSubpath(src, dst) {
		return opStats{}, fmt.Errorf("cannot copy directory into itself: %s", srcFS.Base(src))
	}
	dstInfo, dstErr := dstFS.Lstat(dst)
	if dstErr == nil && sameFS && srcFS.SameFile(src, dst, info, dstInfo) {
		return opStats{}, fmt.Errorf("source and destination are the same: %s", srcFS.Base(src))
	}
	if dstErr == nil {
		if info.IsDir() && !dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
		}
		if !info.IsDir() && dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
		}
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return opStats{}, dstErr
	}

	c := &copier{
		srcFS:      srcFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
	}
	if info.Mode()&os.ModeSymlink != 0 {
		c.filesTotal = 1
		err = c.copySymlink(ctx, src, dst, srcFS.Base(src), info)
		return c.stats, err
	}
	if !info.IsDir() {
		c.total = info.Size()
		c.filesTotal = 1
		err = c.copyFile(ctx, src, dst, srcFS.Base(src), info)
		return c.stats, err
	}
	c.total, c.filesTotal = measureTreeFS(ctx, srcFS, src)
	err = c.copyDir(ctx, src, dst, "")
	return c.stats, err
}

// moveTree moves local src to local dst, overwriting existing files.
func moveTree(ctx context.Context, src, dst string, rep reporter) error {
	_, err := moveBetween(ctx, hostFS, src, hostFS, dst, copyOpts{mode: owOverwrite, rep: rep})
	return err
}

// moveTreeWithOpts moves local src to local dst applying the requested
// overwrite policy.
func moveTreeWithOpts(ctx context.Context, src, dst string, opts copyOpts) (opStats, error) {
	return moveBetween(ctx, hostFS, src, hostFS, dst, opts)
}

// moveBetween moves src on srcFS to dst on dstFS. Same-filesystem moves
// use atomic Rename whenever safe; cross-FS moves (local↔remote or
// EXDEV) and directory merges proceed per-file and preserve any skipped
// source entries.
func moveBetween(ctx context.Context, srcFS fileSystem, src string, dstFS fileSystem, dst string, opts copyOpts) (opStats, error) {
	info, err := srcFS.Lstat(src)
	if err != nil {
		return opStats{}, err
	}
	sameFS := srcFS.ID() == dstFS.ID()
	if sameFS && info.IsDir() && srcFS.IsSubpath(src, dst) {
		return opStats{}, fmt.Errorf("cannot move directory into itself: %s", srcFS.Base(src))
	}
	dstInfo, dstErr := dstFS.Lstat(dst)
	if dstErr == nil && sameFS && srcFS.SameFile(src, dst, info, dstInfo) {
		return opStats{}, fmt.Errorf("source and destination are the same: %s", srcFS.Base(src))
	}
	if dstErr == nil {
		if info.IsDir() && !dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
		}
		if !info.IsDir() && dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
		}
	}

	c := &copier{
		srcFS:      srcFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
	}

	// Destination does not exist: fast atomic rename on the same FS,
	// otherwise copy + remove.
	if errors.Is(dstErr, os.ErrNotExist) {
		if sameFS {
			var sz int64
			if !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				sz = info.Size()
			}
			c.total = sz
			c.filesTotal = 1
			if err := c.beginFile(displayFSPath(srcFS, src), displayFSPath(dstFS, dst), sz); err != nil {
				return c.stats, err
			}
			if err := srcFS.Rename(src, dst); err == nil {
				c.stats.copied++
				c.filesDone = 1
				_ = c.report(sz)
				return c.stats, nil
			} else if !errors.Is(err, syscall.EXDEV) {
				return c.stats, err
			}
		}
		stats, err := copyBetween(ctx, srcFS, src, dstFS, dst, opts)
		if err != nil {
			return stats, err
		}
		if err := removeBetween(ctx, srcFS, src); err != nil {
			return stats, err
		}
		return stats, nil
	} else if dstErr != nil {
		return opStats{}, dstErr
	}

	// Destination already exists.
	if info.Mode()&os.ModeSymlink != 0 {
		c.filesTotal = 1
		_, err = c.moveSymlink(ctx, src, dst, srcFS.Base(src), info, dstInfo)
		return c.stats, err
	}
	if !info.IsDir() {
		c.total = info.Size()
		c.filesTotal = 1
		_, err = c.moveFile(ctx, src, dst, srcFS.Base(src), info, dstInfo)
		return c.stats, err
	}
	// Merging source directory into existing destination directory.
	c.total, c.filesTotal = measureTreeFS(ctx, srcFS, src)
	_, err = c.moveDir(ctx, src, dst, "")
	return c.stats, err
}

// copier carries shared endpoints, overwrite policy, stats, and
// progress counter across a recursive copy, move, or archive extract.
type copier struct {
	srcFS      fileSystem
	dstFS      fileSystem
	mode       overwriteMode
	rep        reporter
	onProgress progressFunc
	onConflict conflictResolver
	onPassword archivePasswordPrompter
	done       int64
	total      int64
	curSrc     string
	curDst     string
	fileDone   int64
	fileTotal  int64
	filesDone  int
	filesTotal int
	stats      opStats
}

func (c *copier) sameFS() bool {
	return c.srcFS != nil && c.dstFS != nil && c.srcFS.ID() == c.dstFS.ID()
}

func (c *copier) emitProgress() error {
	if c.onProgress != nil {
		return c.onProgress(opProgress{
			curSrc:     c.curSrc,
			curDst:     c.curDst,
			fileDone:   c.fileDone,
			fileTotal:  c.fileTotal,
			done:       c.done,
			total:      c.total,
			filesDone:  c.filesDone,
			filesTotal: c.filesTotal,
		})
	}
	if c.rep != nil {
		return c.rep(c.done, c.total)
	}
	return nil
}

// beginFile updates the active source/destination paths and resets the
// per-file byte counter before transferring a new entry.
func (c *copier) beginFile(src, dst string, size int64) error {
	c.curSrc = src
	c.curDst = dst
	c.fileDone = 0
	c.fileTotal = size
	return c.emitProgress()
}

// report adds n freshly processed bytes to both the current-file and
// running total counters and forwards the combined progress to the UI.
func (c *copier) report(n int64) error {
	c.done += n
	c.fileDone += n
	return c.emitProgress()
}

// finishFile marks the active entry completed and emits an updated snapshot.
func (c *copier) finishFile() error {
	c.filesDone++
	return c.emitProgress()
}

// fileDecision is the concrete action for a single colliding file after
// evaluating c.mode (and prompting the user when mode == owAsk).
type fileDecision int

const (
	decWrite fileDecision = iota
	decSkip
	decAppend
)

func (c *copier) resolveConflict(ctx context.Context, src, dst, relName string, srcInfo, dstInfo os.FileInfo) (fileDecision, error) {
	if err := ctx.Err(); err != nil {
		return decSkip, err
	}
	if c.sameFS() && c.srcFS.SameFile(src, dst, srcInfo, dstInfo) {
		return decSkip, fmt.Errorf("source and destination are the same: %s", relName)
	}
	if dstInfo.IsDir() {
		return decSkip, fmt.Errorf("cannot overwrite directory %q with file", relName)
	}

	switch c.mode {
	case owOverwrite:
		return decWrite, nil
	case owSkip:
		return decSkip, nil
	case owAppend:
		return decAppend, nil
	case owRefresh:
		if srcInfo.ModTime().After(dstInfo.ModTime()) {
			return decWrite, nil
		}
		return decSkip, nil
	}

	// owAsk: consult the interactive conflict callback.
	if c.onConflict == nil {
		return decWrite, nil
	}
	info := conflictInfo{
		srcPath:   src,
		dstPath:   dst,
		relName:   relName,
		srcSize:   srcInfo.Size(),
		srcTime:   srcInfo.ModTime(),
		dstSize:   dstInfo.Size(),
		dstTime:   dstInfo.ModTime(),
		isSymlink: srcInfo.Mode()&os.ModeSymlink != 0,
	}
	act, err := c.onConflict(ctx, info)
	if err != nil {
		return decSkip, err
	}
	switch act {
	case actOverwrite:
		return decWrite, nil
	case actOverwriteAll:
		c.mode = owOverwrite
		return decWrite, nil
	case actSkip:
		return decSkip, nil
	case actSkipAll:
		c.mode = owSkip
		return decSkip, nil
	case actAppend:
		return decAppend, nil
	case actRefresh:
		c.mode = owRefresh
		if srcInfo.ModTime().After(dstInfo.ModTime()) {
			return decWrite, nil
		}
		return decSkip, nil
	default: // actCancel
		return decSkip, context.Canceled
	}
}

func (c *copier) copySymlink(ctx context.Context, src, dst, relName string, srcInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.beginFile(displayFSPath(c.srcFS, src), displayFSPath(c.dstFS, dst), 0); err != nil {
		return err
	}
	if dstInfo, err := c.dstFS.Lstat(dst); err == nil {
		dec, rerr := c.resolveConflict(ctx, src, dst, relName, srcInfo, dstInfo)
		if rerr != nil {
			return rerr
		}
		switch dec {
		case decSkip:
			c.stats.skipped++
			return c.finishFile()
		case decAppend:
			return fmt.Errorf("cannot append symlink: %s", relName)
		}
		if err := c.dstFS.Remove(dst); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	target, err := c.srcFS.Readlink(src)
	if err != nil {
		return err
	}
	if err := c.dstFS.Symlink(target, dst); err != nil {
		return err
	}
	c.stats.copied++
	return c.finishFile()
}

func (c *copier) moveSymlink(ctx context.Context, src, dst, relName string, srcInfo, dstInfo os.FileInfo) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := c.beginFile(displayFSPath(c.srcFS, src), displayFSPath(c.dstFS, dst), 0); err != nil {
		return false, err
	}
	if dstInfo != nil {
		dec, rerr := c.resolveConflict(ctx, src, dst, relName, srcInfo, dstInfo)
		if rerr != nil {
			return false, rerr
		}
		switch dec {
		case decSkip:
			c.stats.skipped++
			return false, c.finishFile()
		case decAppend:
			return false, fmt.Errorf("cannot append symlink: %s", relName)
		}
	}
	if c.sameFS() {
		if err := c.srcFS.Rename(src, dst); err == nil {
			c.stats.copied++
			return true, c.finishFile()
		} else if !errors.Is(err, syscall.EXDEV) {
			return false, err
		}
	}
	// Cross-device or cross-FS symlink move.
	if dstInfo != nil {
		if err := c.dstFS.Remove(dst); err != nil {
			return false, err
		}
	}
	target, err := c.srcFS.Readlink(src)
	if err != nil {
		return false, err
	}
	if err := c.dstFS.Symlink(target, dst); err != nil {
		return false, err
	}
	if err := c.srcFS.Remove(src); err != nil {
		return false, err
	}
	c.stats.copied++
	return true, c.finishFile()
}

func (c *copier) copyFile(ctx context.Context, src, dst, relName string, srcInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.beginFile(displayFSPath(c.srcFS, src), displayFSPath(c.dstFS, dst), srcInfo.Size()); err != nil {
		return err
	}
	if dstInfo, err := c.dstFS.Lstat(dst); err == nil {
		dec, rerr := c.resolveConflict(ctx, src, dst, relName, srcInfo, dstInfo)
		if rerr != nil {
			return rerr
		}
		switch dec {
		case decSkip:
			c.stats.skipped++
			c.filesDone++
			return c.report(srcInfo.Size())
		case decAppend:
			if err := c.appendFile(ctx, src, dst, dstInfo); err != nil {
				return err
			}
			c.stats.appended++
			return c.finishFile()
		case decWrite:
			// If destination is a symlink, remove the link itself rather
			// than writing through it to its target.
			if dstInfo.Mode()&os.ModeSymlink != 0 {
				if err := c.dstFS.Remove(dst); err != nil {
					return err
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := c.writeFile(ctx, src, dst, srcInfo); err != nil {
		return err
	}
	c.stats.copied++
	return c.finishFile()
}

func (c *copier) moveFile(ctx context.Context, src, dst, relName string, srcInfo, dstInfo os.FileInfo) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := c.beginFile(displayFSPath(c.srcFS, src), displayFSPath(c.dstFS, dst), srcInfo.Size()); err != nil {
		return false, err
	}
	if dstInfo != nil {
		dec, rerr := c.resolveConflict(ctx, src, dst, relName, srcInfo, dstInfo)
		if rerr != nil {
			return false, rerr
		}
		switch dec {
		case decSkip:
			c.stats.skipped++
			c.filesDone++
			return false, c.report(srcInfo.Size())
		case decAppend:
			if err := c.appendFile(ctx, src, dst, dstInfo); err != nil {
				return false, err
			}
			if err := c.srcFS.Remove(src); err != nil {
				return false, err
			}
			c.stats.appended++
			return true, c.finishFile()
		}
	}
	if c.sameFS() {
		if err := c.srcFS.Rename(src, dst); err == nil {
			c.stats.copied++
			c.filesDone++
			return true, c.report(srcInfo.Size())
		} else if !errors.Is(err, syscall.EXDEV) {
			return false, err
		}
	}
	// Cross-device or cross-FS move: copy then delete source.
	if dstInfo != nil && dstInfo.Mode()&os.ModeSymlink != 0 {
		if err := c.dstFS.Remove(dst); err != nil {
			return false, err
		}
	}
	if err := c.writeFile(ctx, src, dst, srcInfo); err != nil {
		return false, err
	}
	if err := c.srcFS.Remove(src); err != nil {
		return false, err
	}
	c.stats.copied++
	return true, c.finishFile()
}

func (c *copier) writeFile(ctx context.Context, src, dst string, srcInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	in, err := c.srcFS.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	mode := os.FileMode(0o644)
	if srcInfo != nil && srcInfo.Mode().Perm() != 0 {
		mode = srcInfo.Mode().Perm()
	}
	out, err := c.dstFS.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	// A failed or cancelled copy must not leave a half-written file behind.
	ok := false
	closed := false
	defer func() {
		if !closed {
			out.Close()
		}
		if !ok {
			_ = c.dstFS.Remove(dst)
		}
	}()
	if _, err := io.Copy(&countingWriter{w: out, prog: c.report}, in); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		// Sync may fail on special filesystems; ignore EINVAL/EROFS.
		if !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.EROFS) {
			return err
		}
	}
	if err := out.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	ok = true
	// Preserve source modification time so DN's Refresh mode and
	// conflict comparison timestamps stay accurate (best-effort).
	if srcInfo != nil && !srcInfo.ModTime().IsZero() {
		_ = c.dstFS.Chtimes(dst, srcInfo.ModTime(), srcInfo.ModTime())
	}
	return nil
}

// appendFile appends src's bytes to the end of existing file dst.
// On error or cancellation, dst is truncated back to its original size.
func (c *copier) appendFile(ctx context.Context, src, dst string, dstInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dstInfo != nil && dstInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cannot append to symlink: %s", c.dstFS.Base(dst))
	}
	in, err := c.srcFS.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	origSize := int64(0)
	if dstInfo != nil {
		origSize = dstInfo.Size()
	}
	out, err := c.dstFS.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Truncate(origSize)
		}
		out.Close()
	}()
	if _, err := io.Copy(&countingWriter{w: out, prog: c.report}, in); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		if !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.EROFS) {
			return err
		}
	}
	ok = true
	return nil
}

func (c *copier) copyDir(ctx context.Context, src, dst, relBase string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mode := os.FileMode(0o755)
	if info, err := c.srcFS.Lstat(src); err == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	if err := c.dstFS.MkdirAll(dst, mode); err != nil {
		return err
	}
	items, err := c.srcFS.ReadDir(src)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := it.Name()
		s := c.srcFS.Join(src, name)
		d := c.dstFS.Join(dst, name)
		rel := name
		if relBase != "" {
			rel = relBase + "/" + name
		}
		info, err := c.srcFS.Lstat(s)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if err := c.copySymlink(ctx, s, d, rel, info); err != nil {
				return err
			}
			continue
		}
		if info.IsDir() {
			if dstInfo, err := c.dstFS.Lstat(d); err == nil && !dstInfo.IsDir() {
				return fmt.Errorf("cannot overwrite non-directory %q with directory", rel)
			}
			if err := c.copyDir(ctx, s, d, rel); err != nil {
				return err
			}
			continue
		}
		if err := c.copyFile(ctx, s, d, rel, info); err != nil {
			return err
		}
	}
	return nil
}

// moveDir merges src into existing directory dst, honoring overwrite
// rules per file. Returns true if every entry under src was moved
// (and src itself was removed); returns false if any entry was skipped.
func (c *copier) moveDir(ctx context.Context, src, dst, relBase string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	mode := os.FileMode(0o755)
	if info, err := c.srcFS.Lstat(src); err == nil && info.Mode().Perm() != 0 {
		mode = info.Mode().Perm()
	}
	if err := c.dstFS.MkdirAll(dst, mode); err != nil {
		return false, err
	}
	items, err := c.srcFS.ReadDir(src)
	if err != nil {
		return false, err
	}
	allMoved := true
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		name := it.Name()
		s := c.srcFS.Join(src, name)
		d := c.dstFS.Join(dst, name)
		rel := name
		if relBase != "" {
			rel = relBase + "/" + name
		}
		info, err := c.srcFS.Lstat(s)
		if err != nil {
			return false, err
		}
		dstInfo, dstErr := c.dstFS.Lstat(d)
		if dstErr != nil && !errors.Is(dstErr, os.ErrNotExist) {
			return false, dstErr
		}
		if errors.Is(dstErr, os.ErrNotExist) {
			dstInfo = nil
		}

		if info.Mode()&os.ModeSymlink != 0 {
			moved, err := c.moveSymlink(ctx, s, d, rel, info, dstInfo)
			if err != nil {
				return false, err
			}
			if !moved {
				allMoved = false
			}
			continue
		}
		if info.IsDir() {
			if dstInfo == nil {
				if c.sameFS() {
					subBytes, subFiles := measureTreeFS(ctx, c.srcFS, s)
					if err := c.beginFile(displayFSPath(c.srcFS, s), displayFSPath(c.dstFS, d), subBytes); err != nil {
						return false, err
					}
					if err := c.srcFS.Rename(s, d); err == nil {
						c.stats.copied++
						c.filesDone += subFiles
						if err := c.report(subBytes); err != nil {
							return false, err
						}
						continue
					} else if !errors.Is(err, syscall.EXDEV) {
						return false, err
					}
				}
				if err := c.copyDir(ctx, s, d, rel); err != nil {
					return false, err
				}
				if err := removeBetween(ctx, c.srcFS, s); err != nil {
					return false, err
				}
				continue
			}
			if !dstInfo.IsDir() {
				return false, fmt.Errorf("cannot overwrite non-directory %q with directory", rel)
			}
			subMoved, err := c.moveDir(ctx, s, d, rel)
			if err != nil {
				return false, err
			}
			if !subMoved {
				allMoved = false
			}
			continue
		}
		moved, err := c.moveFile(ctx, s, d, rel, info, dstInfo)
		if err != nil {
			return false, err
		}
		if !moved {
			allMoved = false
		}
	}
	if allMoved {
		if err := c.srcFS.Remove(src); err != nil {
			return false, err
		}
	}
	return allMoved, nil
}

// countingWriter wraps a destination writer and reports the byte delta
// of each Write call to prog (never cumulative, so copier.done counts
// each byte exactly once).
type countingWriter struct {
	w    io.Writer
	prog func(delta int64) error
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	if n > 0 {
		if perr := cw.prog(int64(n)); perr != nil {
			return n, perr
		}
	}
	return n, err
}

// removeTree deletes a local file, symlink, or directory tree while
// honoring ctx cancellation on every entry.
func removeTree(ctx context.Context, path string) error {
	return removeBetween(ctx, hostFS, path)
}

// removeBetween deletes a file, symlink, or directory tree on fsys
// while honoring ctx cancellation on every entry. Symlinks are removed
// as links, never followed.
func removeBetween(ctx context.Context, fsys fileSystem, target string) error {
	return removeBetweenWithProgress(ctx, fsys, target, nil)
}

// removeBetweenWithProgress deletes target on fsys while reporting the
// active entry path and item count via prog.
func removeBetweenWithProgress(ctx context.Context, fsys fileSystem, target string, prog progressFunc) error {
	var total int64
	if prog != nil {
		total = countDeleteEntriesFS(ctx, fsys, target)
	}
	var done int64
	return removeBetweenWalk(ctx, fsys, target, &done, total, prog)
}

func removeBetweenWalk(ctx context.Context, fsys fileSystem, target string, done *int64, total int64, prog progressFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := fsys.Lstat(target)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if prog != nil {
			if err := prog(opProgress{
				curSrc:     displayFSPath(fsys, target),
				done:       *done,
				total:      total,
				filesDone:  int(*done),
				filesTotal: int(total),
			}); err != nil {
				return err
			}
		}
		if err := fsys.Remove(target); err != nil {
			return err
		}
		*done++
		if prog != nil {
			return prog(opProgress{
				curSrc:     displayFSPath(fsys, target),
				done:       *done,
				total:      total,
				filesDone:  int(*done),
				filesTotal: int(total),
			})
		}
		return nil
	}
	items, err := fsys.ReadDir(target)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := removeBetweenWalk(ctx, fsys, fsys.Join(target, it.Name()), done, total, prog); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if prog != nil {
		if err := prog(opProgress{
			curSrc:     displayFSPath(fsys, target),
			done:       *done,
			total:      total,
			filesDone:  int(*done),
			filesTotal: int(total),
		}); err != nil {
			return err
		}
	}
	if err := fsys.Remove(target); err != nil {
		return err
	}
	*done++
	if prog != nil {
		return prog(opProgress{
			curSrc:     displayFSPath(fsys, target),
			done:       *done,
			total:      total,
			filesDone:  int(*done),
			filesTotal: int(total),
		})
	}
	return nil
}

// copyManyBetween copies multiple entries from srcFS into dstDir on
// dstFS using a single shared copier so overwrite-all/skip-all choices
// and byte progress span the entire batch.
func copyManyBetween(ctx context.Context, srcFS fileSystem, srcs []string, dstFS fileSystem, dstDir string, opts copyOpts) (opStats, error) {
	if len(srcs) == 0 {
		return opStats{}, nil
	}
	if dstDirInfo, err := dstFS.Stat(dstDir); err == nil && !dstDirInfo.IsDir() {
		return opStats{}, fmt.Errorf("destination %q is not a directory", dstFS.Base(dstDir))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return opStats{}, err
	}

	sameFS := srcFS.ID() == dstFS.ID()
	infos := make([]os.FileInfo, len(srcs))
	dsts := make([]string, len(srcs))
	var total int64
	totalFiles := 0
	for i, src := range srcs {
		if err := ctx.Err(); err != nil {
			return opStats{}, err
		}
		info, err := srcFS.Lstat(src)
		if err != nil {
			return opStats{}, err
		}
		dst := dstFS.Join(dstDir, srcFS.Base(src))
		if sameFS && info.IsDir() && srcFS.IsSubpath(src, dst) {
			return opStats{}, fmt.Errorf("cannot copy directory into itself: %s", srcFS.Base(src))
		}
		if dstInfo, dstErr := dstFS.Lstat(dst); dstErr == nil {
			if sameFS && srcFS.SameFile(src, dst, info, dstInfo) {
				return opStats{}, fmt.Errorf("source and destination are the same: %s", srcFS.Base(src))
			}
			if info.IsDir() && !dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
			}
			if !info.IsDir() && dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
			}
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return opStats{}, dstErr
		}
		infos[i] = info
		dsts[i] = dst
		if info.Mode()&os.ModeSymlink != 0 {
			totalFiles++
		} else if info.IsDir() {
			b, n := measureTreeFS(ctx, srcFS, src)
			total += b
			totalFiles += n
		} else {
			total += info.Size()
			totalFiles++
		}
	}

	if err := dstFS.MkdirAll(dstDir, 0o755); err != nil {
		return opStats{}, err
	}

	c := &copier{
		srcFS:      srcFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
		total:      total,
		filesTotal: totalFiles,
	}
	for i, src := range srcs {
		if err := ctx.Err(); err != nil {
			return c.stats, err
		}
		info := infos[i]
		dst := dsts[i]
		base := srcFS.Base(src)
		if info.Mode()&os.ModeSymlink != 0 {
			if err := c.copySymlink(ctx, src, dst, base, info); err != nil {
				return c.stats, err
			}
			continue
		}
		if !info.IsDir() {
			if err := c.copyFile(ctx, src, dst, base, info); err != nil {
				return c.stats, err
			}
			continue
		}
		if err := c.copyDir(ctx, src, dst, base); err != nil {
			return c.stats, err
		}
	}
	return c.stats, nil
}

// moveManyBetween moves multiple entries from srcFS into dstDir on
// dstFS using a single shared copier so overwrite-all/skip-all choices,
// skipped-source preservation, and progress span the entire batch.
func moveManyBetween(ctx context.Context, srcFS fileSystem, srcs []string, dstFS fileSystem, dstDir string, opts copyOpts) (opStats, error) {
	if len(srcs) == 0 {
		return opStats{}, nil
	}
	if dstDirInfo, err := dstFS.Stat(dstDir); err == nil && !dstDirInfo.IsDir() {
		return opStats{}, fmt.Errorf("destination %q is not a directory", dstFS.Base(dstDir))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return opStats{}, err
	}

	sameFS := srcFS.ID() == dstFS.ID()
	infos := make([]os.FileInfo, len(srcs))
	dsts := make([]string, len(srcs))
	itemSizes := make([]int64, len(srcs))
	itemCounts := make([]int, len(srcs))
	var total int64
	totalFiles := 0
	for i, src := range srcs {
		if err := ctx.Err(); err != nil {
			return opStats{}, err
		}
		info, err := srcFS.Lstat(src)
		if err != nil {
			return opStats{}, err
		}
		dst := dstFS.Join(dstDir, srcFS.Base(src))
		if sameFS && info.IsDir() && srcFS.IsSubpath(src, dst) {
			return opStats{}, fmt.Errorf("cannot move directory into itself: %s", srcFS.Base(src))
		}
		if dstInfo, dstErr := dstFS.Lstat(dst); dstErr == nil {
			if sameFS && srcFS.SameFile(src, dst, info, dstInfo) {
				return opStats{}, fmt.Errorf("source and destination are the same: %s", srcFS.Base(src))
			}
			if info.IsDir() && !dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
			}
			if !info.IsDir() && dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
			}
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return opStats{}, dstErr
		}
		infos[i] = info
		dsts[i] = dst
		if info.Mode()&os.ModeSymlink != 0 {
			itemCounts[i] = 1
		} else if info.IsDir() {
			itemSizes[i], itemCounts[i] = measureTreeFS(ctx, srcFS, src)
		} else {
			itemSizes[i] = info.Size()
			itemCounts[i] = 1
		}
		total += itemSizes[i]
		totalFiles += itemCounts[i]
	}

	if err := dstFS.MkdirAll(dstDir, 0o755); err != nil {
		return opStats{}, err
	}

	c := &copier{
		srcFS:      srcFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
		total:      total,
		filesTotal: totalFiles,
	}
	for i, src := range srcs {
		if err := ctx.Err(); err != nil {
			return c.stats, err
		}
		info := infos[i]
		dst := dsts[i]
		base := srcFS.Base(src)
		dstInfo, dstErr := dstFS.Lstat(dst)
		if errors.Is(dstErr, os.ErrNotExist) {
			if sameFS {
				if err := c.beginFile(displayFSPath(srcFS, src), displayFSPath(dstFS, dst), itemSizes[i]); err != nil {
					return c.stats, err
				}
				if err := srcFS.Rename(src, dst); err == nil {
					c.stats.copied++
					c.filesDone += itemCounts[i]
					if err := c.report(itemSizes[i]); err != nil {
						return c.stats, err
					}
					continue
				} else if !errors.Is(err, syscall.EXDEV) {
					return c.stats, err
				}
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if err := c.copySymlink(ctx, src, dst, base, info); err != nil {
					return c.stats, err
				}
			} else if !info.IsDir() {
				if err := c.copyFile(ctx, src, dst, base, info); err != nil {
					return c.stats, err
				}
			} else {
				if err := c.copyDir(ctx, src, dst, base); err != nil {
					return c.stats, err
				}
			}
			if err := removeBetween(ctx, srcFS, src); err != nil {
				return c.stats, err
			}
			continue
		} else if dstErr != nil {
			return c.stats, dstErr
		}

		if info.Mode()&os.ModeSymlink != 0 {
			if _, err := c.moveSymlink(ctx, src, dst, base, info, dstInfo); err != nil {
				return c.stats, err
			}
			continue
		}
		if !info.IsDir() {
			if _, err := c.moveFile(ctx, src, dst, base, info, dstInfo); err != nil {
				return c.stats, err
			}
			continue
		}
		if _, err := c.moveDir(ctx, src, dst, base); err != nil {
			return c.stats, err
		}
	}
	return c.stats, nil
}

// removeManyBetween deletes multiple targets on fsys, reporting each
// entry path and item progress via prog while honoring ctx cancellation.
func removeManyBetween(ctx context.Context, fsys fileSystem, targets []string, prog progressFunc) error {
	var total int64
	if prog != nil {
		for _, target := range targets {
			if err := ctx.Err(); err != nil {
				return err
			}
			total += countDeleteEntriesFS(ctx, fsys, target)
		}
	}
	var done int64
	for _, target := range targets {
		if err := removeBetweenWalk(ctx, fsys, target, &done, total, prog); err != nil {
			return err
		}
	}
	return nil
}

// measureTreeFS returns the total byte size and count of files/symlinks
// under root on fsys. Individual read errors are skipped, not fatal.
func measureTreeFS(ctx context.Context, fsys fileSystem, root string) (int64, int) {
	if ctx.Err() != nil {
		return 0, 0
	}
	info, err := fsys.Lstat(root)
	if err != nil {
		return 0, 0
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, 1
	}
	if info.Mode().IsRegular() {
		return info.Size(), 1
	}
	if !info.IsDir() {
		return 0, 0
	}
	items, err := fsys.ReadDir(root)
	if err != nil {
		return 0, 0
	}
	var total int64
	count := 0
	for _, it := range items {
		if ctx.Err() != nil {
			return total, count
		}
		if it.Mode()&os.ModeSymlink != 0 {
			count++
		} else if it.Mode().IsRegular() {
			total += it.Size()
			count++
		} else if it.IsDir() {
			b, n := measureTreeFS(ctx, fsys, fsys.Join(root, it.Name()))
			total += b
			count += n
		}
	}
	return total, count
}

// countDeleteEntriesFS counts all files, symlinks, and directories
// under root (inclusive) that removeBetweenWalk will remove.
func countDeleteEntriesFS(ctx context.Context, fsys fileSystem, root string) int64 {
	if ctx.Err() != nil {
		return 0
	}
	info, err := fsys.Lstat(root)
	if err != nil {
		return 0
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 1
	}
	items, err := fsys.ReadDir(root)
	if err != nil {
		return 1
	}
	var count int64 = 1
	for _, it := range items {
		if ctx.Err() != nil {
			return count
		}
		if it.IsDir() && it.Mode()&os.ModeSymlink == 0 {
			count += countDeleteEntriesFS(ctx, fsys, fsys.Join(root, it.Name()))
		} else {
			count++
		}
	}
	return count
}
