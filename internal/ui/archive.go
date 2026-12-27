package ui

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// archiveProgressStep throttles byte progress callbacks while
	// downloading or scanning large archives.
	archiveProgressStep = 64 << 10
)

// archiveKind identifies a supported stdlib archive container format.
type archiveKind int

const (
	archNone archiveKind = iota
	archZip
	archTar
	archTarGz
	archTarBz2
)

// detectArchiveKind inspects a filename's extension (case-insensitive)
// and returns its archiveKind, or archNone if not a supported archive.
func detectArchiveKind(name string) archiveKind {
	low := strings.ToLower(name)
	switch {
	case strings.HasSuffix(low, ".tar.gz"), strings.HasSuffix(low, ".tgz"):
		return archTarGz
	case strings.HasSuffix(low, ".tar.bz2"), strings.HasSuffix(low, ".tbz2"), strings.HasSuffix(low, ".tbz"):
		return archTarBz2
	case strings.HasSuffix(low, ".zip"):
		return archZip
	case strings.HasSuffix(low, ".tar"):
		return archTar
	default:
		return archNone
	}
}

// isArchivePath reports whether name has a supported browsable archive extension.
func isArchivePath(name string) bool {
	return detectArchiveKind(name) != archNone
}

// archiveExtSuffix returns the normalized extension suffix for name so
// temporary cache files preserve their archive format detection.
func archiveExtSuffix(name string) string {
	switch detectArchiveKind(name) {
	case archTarGz:
		return ".tar.gz"
	case archTarBz2:
		return ".tar.bz2"
	case archZip:
		return ".zip"
	case archTar:
		return ".tar"
	default:
		return ""
	}
}

// archiveEntry represents a single file, directory, or symlink inside an archive.
type archiveEntry struct {
	fullPath  string // normalized forward-slash path, e.g. "dir/sub/file.txt"
	name      string // base name, e.g. "file.txt"
	isDir     bool
	isSymlink bool
	linkName  string
	size      int64
	modTime   time.Time
	mode      os.FileMode
}

// archiveFS holds the indexed virtual directory tree of an archive file
// (.zip, .tar, .tar.gz/.tgz, .tar.bz2/.tbz2). For remote archives,
// filePath points to a temporary local cache file owned by this
// archiveFS and removed on Close(). It is TUI-free so it can be
// unit-tested independently of Bubble Tea.
type archiveFS struct {
	filePath    string
	displayRoot string // visible archive origin, e.g. "/dir/a.zip" or "sftp://host:/a.tar.gz"
	archiveName string // original archive filename, e.g. "a.tar.gz"
	tempFile    bool   // true if filePath is a temp cache file removed on Close()
	kind        archiveKind
	dirs        map[string][]archiveEntry // innerDir ("" = root) -> direct children
	byPath      map[string]archiveEntry   // fullPath -> metadata
	closeOnce   sync.Once
}

// displayPath returns the visible path for innerDir inside this archive
// (e.g. "sftp://prod:/var/app.tar.gz:/etc" or "/tmp/pack.zip:/").
func (afs *archiveFS) displayPath(innerDir string) string {
	root := afs.displayRoot
	if root == "" {
		root = afs.filePath
	}
	return root + ":/" + innerDir
}

// baseName returns the archive's original filename (never a temp cache name).
func (afs *archiveFS) baseName() string {
	if afs.archiveName != "" {
		return afs.archiveName
	}
	return filepath.Base(afs.filePath)
}

// Close removes the temporary local cache file backing a remote archive.
// Calling Close on a local archive or calling it more than once is a no-op.
func (afs *archiveFS) Close() error {
	if afs == nil || !afs.tempFile || afs.filePath == "" {
		return nil
	}
	var err error
	afs.closeOnce.Do(func() {
		err = os.Remove(afs.filePath)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	})
	return err
}

// ctxProgressReader wraps an io.Reader with context cancellation and
// throttled byte progress reporting for sequential archive scans.
type ctxProgressReader struct {
	ctx        context.Context
	r          io.Reader
	curSrc     string
	done       int64
	total      int64
	lastReport int64
	onProgress progressFunc
}

func (cr *ctxProgressReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := cr.r.Read(p)
	if n > 0 {
		cr.done += int64(n)
		if cr.onProgress != nil && (cr.done-cr.lastReport >= archiveProgressStep || (cr.total > 0 && cr.done >= cr.total)) {
			cr.lastReport = cr.done
			if perr := cr.onProgress(opProgress{
				curSrc: cr.curSrc,
				done:   cr.done,
				total:  cr.total,
			}); perr != nil {
				return n, perr
			}
		}
	}
	if err != nil {
		return n, err
	}
	return n, cr.ctx.Err()
}

// ctxProgressWriter wraps an io.Writer with context cancellation and
// throttled byte progress reporting for remote archive downloads.
type ctxProgressWriter struct {
	ctx        context.Context
	w          io.Writer
	curSrc     string
	done       int64
	total      int64
	lastReport int64
	onProgress progressFunc
}

func (cw *ctxProgressWriter) Write(p []byte) (int, error) {
	if err := cw.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := cw.w.Write(p)
	if n > 0 {
		cw.done += int64(n)
		if cw.onProgress != nil && (cw.done-cw.lastReport >= archiveProgressStep || (cw.total > 0 && cw.done >= cw.total)) {
			cw.lastReport = cw.done
			if perr := cw.onProgress(opProgress{
				curSrc: cw.curSrc,
				done:   cw.done,
				total:  cw.total,
			}); perr != nil {
				return n, perr
			}
		}
	}
	if err != nil {
		return n, err
	}
	return n, cw.ctx.Err()
}

// normalizeArchivePath cleans an archive member path into a safe
// forward-slash relative path without leading/trailing slashes.
// Returns ("", false) for empty, root ".", or traversal ("../...") paths.
func normalizeArchivePath(raw string) (string, bool) {
	s := strings.ReplaceAll(raw, "\\", "/")
	for strings.HasPrefix(s, "/") {
		s = s[1:]
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "", false
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// openArchive parses a local archive's directory index into memory.
func openArchive(filePath string) (*archiveFS, error) {
	return openArchiveContext(context.Background(), filePath, nil)
}

// openArchiveContext parses a local archive's directory index into memory
// with context cancellation and optional progress reporting.
func openArchiveContext(ctx context.Context, filePath string, onProgress progressFunc) (*archiveFS, error) {
	clean := filepath.Clean(filePath)
	return openLocalArchiveWithDisplay(ctx, clean, clean, filepath.Base(clean), onProgress)
}

func openLocalArchiveWithDisplay(ctx context.Context, filePath, displayRoot, archiveName string, onProgress progressFunc) (*archiveFS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	kind := detectArchiveKind(archiveName)
	if kind == archNone {
		kind = detectArchiveKind(filePath)
	}
	if kind == archNone {
		return nil, fmt.Errorf("unsupported archive format: %s", archiveName)
	}
	afs := &archiveFS{
		filePath:    filepath.Clean(filePath),
		displayRoot: displayRoot,
		archiveName: archiveName,
		kind:        kind,
		dirs:        make(map[string][]archiveEntry),
		byPath:      make(map[string]archiveEntry),
	}

	var err error
	if kind == archZip {
		err = afs.indexZip(ctx)
	} else {
		err = afs.indexTar(ctx, onProgress)
	}
	if err != nil {
		return nil, err
	}
	afs.rebuildDirs()
	return afs, nil
}

// openRemoteArchive streams a remote archive into a private temporary
// cache file (0600), reporting download progress and honoring context
// cancellation immediately, then indexes it into an archiveFS whose
// Close() deletes the temporary file.
func openRemoteArchive(ctx context.Context, fsys fileSystem, remotePath, displayRoot string, knownSize int64, onProgress progressFunc) (*archiveFS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fsys == nil {
		return nil, errors.New("remote filesystem is nil")
	}
	baseName := fsys.Base(remotePath)
	if detectArchiveKind(baseName) == archNone {
		return nil, fmt.Errorf("unsupported archive format: %s", baseName)
	}
	if displayRoot == "" {
		displayRoot = displayFSPath(fsys, remotePath)
	}
	totalSize := knownSize
	if totalSize <= 0 {
		if info, err := fsys.Stat(remotePath); err == nil && info != nil {
			totalSize = info.Size()
		}
	}

	tmp, err := os.CreateTemp("", "lnn-arch-*"+archiveExtSuffix(baseName))
	if err != nil {
		return nil, fmt.Errorf("create temp cache: %w", err)
	}
	tmpPath := tmp.Name()
	tmpClosed := false
	ok := false
	defer func() {
		if !tmpClosed {
			_ = tmp.Close()
		}
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()

	if onProgress != nil {
		if err := onProgress(opProgress{
			curSrc: displayRoot,
			done:   0,
			total:  totalSize,
		}); err != nil {
			return nil, err
		}
	}

	rc, err := fsys.Open(remotePath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	// Close the remote reader immediately when ctx is canceled so slow or
	// stalled network reads unblock without waiting for server timeouts.
	doneCopy := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rc.Close()
		case <-doneCopy:
		}
	}()

	cw := &ctxProgressWriter{
		ctx:        ctx,
		w:          tmp,
		curSrc:     displayRoot,
		total:      totalSize,
		onProgress: onProgress,
	}
	_, copyErr := io.Copy(cw, rc)
	close(doneCopy)
	closeErr := rc.Close()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if copyErr != nil {
		return nil, copyErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return nil, err
	}
	tmpClosed = true

	var indexProg progressFunc
	if onProgress != nil && detectArchiveKind(baseName) != archZip {
		indexProg = func(pr opProgress) error {
			pr.label = "opening"
			return onProgress(pr)
		}
		var fileSize int64
		if info, statErr := os.Stat(tmpPath); statErr == nil {
			fileSize = info.Size()
		}
		if err := indexProg(opProgress{
			curSrc: displayRoot,
			done:   0,
			total:  fileSize,
		}); err != nil {
			return nil, err
		}
	}

	afs, err := openLocalArchiveWithDisplay(ctx, tmpPath, displayRoot, baseName, indexProg)
	if err != nil {
		return nil, err
	}
	afs.tempFile = true
	ok = true
	return afs, nil
}

// addEntry records an entry in afs.byPath and synthesizes any missing
// ancestor directory nodes (many archives omit explicit dir headers).
func (afs *archiveFS) addEntry(e archiveEntry) {
	// Ensure every ancestor directory exists as a virtual directory node.
	dir := path.Dir(e.fullPath)
	for dir != "." && dir != "" {
		if _, exists := afs.byPath[dir]; !exists {
			afs.byPath[dir] = archiveEntry{
				fullPath: dir,
				name:     path.Base(dir),
				isDir:    true,
				mode:     os.ModeDir | 0o755,
			}
		}
		parent := path.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// If an explicit directory header arrives for an already-synthesized
	// directory, upgrade its metadata (mtime/mode). Never let a non-dir
	// overwrite a synthesized dir that already has children.
	if prev, exists := afs.byPath[e.fullPath]; exists && prev.isDir && !e.isDir {
		return
	}
	afs.byPath[e.fullPath] = e
}

// rebuildDirs populates afs.dirs[parentDir] from afs.byPath.
func (afs *archiveFS) rebuildDirs() {
	afs.dirs = make(map[string][]archiveEntry)
	for _, e := range afs.byPath {
		parent := path.Dir(e.fullPath)
		if parent == "." {
			parent = ""
		}
		afs.dirs[parent] = append(afs.dirs[parent], e)
	}
}

func (afs *archiveFS) indexZip(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	zr, err := zip.OpenReader(afs.filePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/")
		norm, ok := normalizeArchivePath(f.Name)
		if !ok {
			continue
		}
		mode := f.Mode()
		isSym := mode&os.ModeSymlink != 0
		if isDir {
			mode |= os.ModeDir
			if mode.Perm() == 0 {
				mode |= 0o755
			}
		} else if mode.Perm() == 0 {
			mode |= 0o644
		}
		linkName := ""
		if isSym {
			if rc, err := f.Open(); err == nil {
				if b, err := io.ReadAll(io.LimitReader(rc, 4096)); err == nil {
					linkName = string(b)
				}
				rc.Close()
			}
		}
		afs.addEntry(archiveEntry{
			fullPath:  norm,
			name:      path.Base(norm),
			isDir:     isDir,
			isSymlink: isSym,
			linkName:  linkName,
			size:      int64(f.UncompressedSize64),
			modTime:   f.Modified,
			mode:      mode,
		})
	}
	return nil
}

// openTarStream opens the underlying file and wraps it in gzip/bzip2
// decompression when needed, returning a tar.Reader and a closer.
func (afs *archiveFS) openTarStream() (*tar.Reader, func() error, error) {
	return afs.openTarStreamContext(context.Background(), nil)
}

func (afs *archiveFS) openTarStreamContext(ctx context.Context, onProgress progressFunc) (*tar.Reader, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(afs.filePath)
	if err != nil {
		return nil, nil, err
	}
	var total int64
	if info, statErr := f.Stat(); statErr == nil {
		total = info.Size()
	}
	var r io.Reader = &ctxProgressReader{
		ctx:        ctx,
		r:          f,
		curSrc:     afs.displayRoot,
		total:      total,
		onProgress: onProgress,
	}
	closers := []io.Closer{f}

	switch afs.kind {
	case archTarGz:
		gz, err := gzip.NewReader(r)
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		r = gz
		closers = append([]io.Closer{gz}, closers...)
	case archTarBz2:
		r = bzip2.NewReader(r)
	}

	cleanup := func() error {
		var firstErr error
		for _, c := range closers {
			if err := c.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	return tar.NewReader(r), cleanup, nil
}

func (afs *archiveFS) indexTar(ctx context.Context, onProgress progressFunc) error {
	tr, closeStream, err := afs.openTarStreamContext(ctx, onProgress)
	if err != nil {
		return err
	}
	defer closeStream()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		// Skip PAX extended headers and GNU metadata pseudo-entries.
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader ||
			hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		isDir := hdr.Typeflag == tar.TypeDir || strings.HasSuffix(hdr.Name, "/")
		norm, ok := normalizeArchivePath(hdr.Name)
		if !ok {
			continue
		}
		info := hdr.FileInfo()
		mode := info.Mode()
		isSym := hdr.Typeflag == tar.TypeSymlink
		if isSym {
			mode |= os.ModeSymlink
		} else if isDir {
			mode |= os.ModeDir
			if mode.Perm() == 0 {
				mode |= 0o755
			}
		} else if mode.Perm() == 0 {
			mode |= 0o644
		}
		afs.addEntry(archiveEntry{
			fullPath:  norm,
			name:      path.Base(norm),
			isDir:     isDir,
			isSymlink: isSym,
			linkName:  hdr.Linkname,
			size:      hdr.Size,
			modTime:   hdr.ModTime,
			mode:      mode,
		})
	}
	return nil
}

// listDir returns the direct children of innerDir ("" = archive root).
func (afs *archiveFS) listDir(innerDir string) []archiveEntry {
	return afs.dirs[innerDir]
}

// stat looks up a single archive entry by normalized inner path.
func (afs *archiveFS) stat(innerPath string) (archiveEntry, bool) {
	e, ok := afs.byPath[innerPath]
	return e, ok
}

// joinInner joins an archive directory and entry name using forward slashes.
func joinInner(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// readEntry reads up to limit bytes of the named regular file inside
// the archive. Returns (data, truncated, error).
func (afs *archiveFS) readEntry(innerPath string, limit int64) ([]byte, bool, error) {
	if afs.kind == archZip {
		zr, err := zip.OpenReader(afs.filePath)
		if err != nil {
			return nil, false, err
		}
		defer zr.Close()

		// Scan backwards so the last duplicate member wins (matching byPath).
		for i := len(zr.File) - 1; i >= 0; i-- {
			f := zr.File[i]
			norm, ok := normalizeArchivePath(f.Name)
			if !ok || norm != innerPath {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, false, err
			}
			defer rc.Close()
			data, err := io.ReadAll(io.LimitReader(rc, limit+1))
			if err != nil {
				return nil, false, err
			}
			if int64(len(data)) > limit {
				return data[:limit], true, nil
			}
			return data, false, nil
		}
		return nil, false, fmt.Errorf("entry not found in archive: %s", innerPath)
	}

	tr, closeStream, err := afs.openTarStream()
	if err != nil {
		return nil, false, err
	}
	defer closeStream()

	var found bool
	var out []byte
	var trunc bool
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		norm, ok := normalizeArchivePath(hdr.Name)
		if !ok || norm != innerPath {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, limit+1))
		if err != nil {
			return nil, false, err
		}
		found = true
		if int64(len(data)) > limit {
			out = data[:limit]
			trunc = true
		} else {
			out = data
			trunc = false
		}
	}
	if !found {
		return nil, false, fmt.Errorf("entry not found in archive: %s", innerPath)
	}
	return out, trunc, nil
}

// virtualFileInfo implements os.FileInfo for an archiveEntry so archive
// extraction reuses copier.resolveConflict identically to host copies.
type virtualFileInfo struct {
	e archiveEntry
}

func (v virtualFileInfo) Name() string       { return v.e.name }
func (v virtualFileInfo) Size() int64        { return v.e.size }
func (v virtualFileInfo) Mode() os.FileMode  { return v.e.mode }
func (v virtualFileInfo) ModTime() time.Time { return v.e.modTime }
func (v virtualFileInfo) IsDir() bool        { return v.e.isDir }
func (v virtualFileInfo) Sys() any           { return nil }

// subtreeStats returns the total uncompressed byte size and file/symlink
// count under innerPath.
func (afs *archiveFS) subtreeStats(innerPath string) (int64, int) {
	e, ok := afs.byPath[innerPath]
	if !ok {
		return 0, 0
	}
	if !e.isDir {
		if e.isSymlink {
			return 0, 1
		}
		return e.size, 1
	}
	prefix := innerPath + "/"
	var total int64
	count := 0
	for p, item := range afs.byPath {
		if !item.isDir && strings.HasPrefix(p, prefix) {
			count++
			if !item.isSymlink {
				total += item.size
			}
		}
	}
	return total, count
}

// extractArchiveEntry extracts innerPath from afs to a local host path dst.
func extractArchiveEntry(ctx context.Context, afs *archiveFS, innerPath, dst string, opts copyOpts) (opStats, error) {
	return extractArchiveToFS(ctx, afs, innerPath, hostFS, dst, opts)
}

// extractArchiveToFS extracts innerPath (a single file, symlink, or
// directory subtree) from afs to dst on dstFS (local host or remote
// SFTP), honoring full DN overwrite modes, progress reporting, and
// context cancellation.
func extractArchiveToFS(ctx context.Context, afs *archiveFS, innerPath string, dstFS fileSystem, dst string, opts copyOpts) (opStats, error) {
	if err := ctx.Err(); err != nil {
		return opStats{}, err
	}
	rootEntry, ok := afs.stat(innerPath)
	if !ok {
		return opStats{}, fmt.Errorf("entry not found in archive: %s", innerPath)
	}

	if dstInfo, dstErr := dstFS.Lstat(dst); dstErr == nil {
		if rootEntry.isDir && !dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
		}
		if !rootEntry.isDir && dstInfo.IsDir() {
			return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
		}
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return opStats{}, dstErr
	}

	totalBytes, totalFiles := afs.subtreeStats(innerPath)
	c := &copier{
		srcFS:      hostFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
		total:      totalBytes,
		filesTotal: totalFiles,
	}

	if rootEntry.isDir {
		mode := rootEntry.mode.Perm()
		if mode == 0 {
			mode = 0o755
		}
		if err := dstFS.MkdirAll(dst, mode); err != nil {
			return c.stats, err
		}
	}

	var err error
	if afs.kind == archZip {
		err = c.extractZip(ctx, afs, rootEntry, dst)
	} else {
		err = c.extractTar(ctx, afs, rootEntry, dst)
	}
	return c.stats, err
}

// extractManyArchiveToFS extracts multiple archive entries into dstDir
// on dstFS using a single shared copier so overwrite-all/skip-all
// choices and byte progress span the entire batch.
func extractManyArchiveToFS(ctx context.Context, afs *archiveFS, innerPaths []string, dstFS fileSystem, dstDir string, opts copyOpts) (opStats, error) {
	if len(innerPaths) == 0 {
		return opStats{}, nil
	}
	if err := ctx.Err(); err != nil {
		return opStats{}, err
	}
	if dstDirInfo, err := dstFS.Stat(dstDir); err == nil && !dstDirInfo.IsDir() {
		return opStats{}, fmt.Errorf("destination %q is not a directory", dstFS.Base(dstDir))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return opStats{}, err
	}

	roots := make([]archiveEntry, len(innerPaths))
	dsts := make([]string, len(innerPaths))
	var total int64
	totalFiles := 0
	for i, inner := range innerPaths {
		rootEntry, ok := afs.stat(inner)
		if !ok {
			return opStats{}, fmt.Errorf("entry not found in archive: %s", inner)
		}
		dst := dstFS.Join(dstDir, rootEntry.name)
		if dstInfo, dstErr := dstFS.Lstat(dst); dstErr == nil {
			if rootEntry.isDir && !dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite non-directory %q with directory", dstFS.Base(dst))
			}
			if !rootEntry.isDir && dstInfo.IsDir() {
				return opStats{}, fmt.Errorf("cannot overwrite directory %q with file", dstFS.Base(dst))
			}
		} else if !errors.Is(dstErr, os.ErrNotExist) {
			return opStats{}, dstErr
		}
		roots[i] = rootEntry
		dsts[i] = dst
		b, n := afs.subtreeStats(inner)
		total += b
		totalFiles += n
	}

	if err := dstFS.MkdirAll(dstDir, 0o755); err != nil {
		return opStats{}, err
	}

	c := &copier{
		srcFS:      hostFS,
		dstFS:      dstFS,
		mode:       opts.mode,
		rep:        opts.rep,
		onProgress: opts.onProgress,
		onConflict: opts.onConflict,
		total:      total,
		filesTotal: totalFiles,
	}
	for i, rootEntry := range roots {
		if err := ctx.Err(); err != nil {
			return c.stats, err
		}
		dst := dsts[i]
		if rootEntry.isDir {
			mode := rootEntry.mode.Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := dstFS.MkdirAll(dst, mode); err != nil {
				return c.stats, err
			}
		}
		var err error
		if afs.kind == archZip {
			err = c.extractZip(ctx, afs, rootEntry, dst)
		} else {
			err = c.extractTar(ctx, afs, rootEntry, dst)
		}
		if err != nil {
			return c.stats, err
		}
	}
	return c.stats, nil
}

// mapArchiveTarget maps a member's normalized archive path to its
// destination path on dstFS and display relative name, ensuring Zip-Slip safety.
func mapArchiveTarget(dstFS fileSystem, root archiveEntry, memberPath, dst string) (hostDst, relName string, ok bool) {
	if !root.isDir {
		if memberPath != root.fullPath {
			return "", "", false
		}
		return dst, root.name, true
	}
	prefix := root.fullPath + "/"
	if !strings.HasPrefix(memberPath, prefix) {
		return "", "", false
	}
	rel := strings.TrimPrefix(memberPath, prefix)
	if rel == "" {
		return "", "", false
	}
	var target string
	if dstFS.ID() == hostFS.ID() {
		target = filepath.Join(dst, filepath.FromSlash(rel))
	} else {
		target = dstFS.Join(dst, rel)
	}
	if !dstFS.IsSubpath(dst, target) {
		return "", "", false
	}
	return target, rel, true
}

func (c *copier) extractZip(ctx context.Context, afs *archiveFS, root archiveEntry, dst string) error {
	zr, err := zip.OpenReader(afs.filePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	// Ensure any synthesized intermediate directories under root exist.
	if root.isDir {
		prefix := root.fullPath + "/"
		for p, item := range afs.byPath {
			if item.isDir && strings.HasPrefix(p, prefix) {
				if host, _, ok := mapArchiveTarget(c.dstFS, root, p, dst); ok {
					mode := item.mode.Perm()
					if mode == 0 {
						mode = 0o755
					}
					if err := c.dstFS.MkdirAll(host, mode); err != nil {
						return err
					}
				}
			}
		}
	}

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		norm, ok := normalizeArchivePath(f.Name)
		if !ok {
			continue
		}
		hostDst, relName, match := mapArchiveTarget(c.dstFS, root, norm, dst)
		if !match {
			continue
		}
		isDir := f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/")
		if isDir {
			if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil && !dstInfo.IsDir() {
				return fmt.Errorf("cannot overwrite non-directory %q with directory", relName)
			}
			mode := f.Mode().Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := c.dstFS.MkdirAll(hostDst, mode); err != nil {
				return err
			}
			continue
		}
		if err := c.dstFS.MkdirAll(c.dstFS.Dir(hostDst), 0o755); err != nil {
			return err
		}
		entry, exists := afs.byPath[norm]
		if !exists {
			entry = archiveEntry{
				fullPath: norm,
				name:     path.Base(norm),
				size:     int64(f.UncompressedSize64),
				modTime:  f.Modified,
				mode:     f.Mode(),
			}
		}
		srcDisplay := afs.baseName() + ":/" + entry.fullPath
		if entry.isSymlink {
			if err := c.extractSymlink(ctx, entry, srcDisplay, hostDst, relName); err != nil {
				return err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = c.extractStream(ctx, rc, entry, srcDisplay, hostDst, relName)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *copier) extractTar(ctx context.Context, afs *archiveFS, root archiveEntry, dst string) error {
	tr, closeStream, err := afs.openTarStream()
	if err != nil {
		return err
	}
	defer closeStream()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader ||
			hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		norm, ok := normalizeArchivePath(hdr.Name)
		if !ok {
			continue
		}
		hostDst, relName, match := mapArchiveTarget(c.dstFS, root, norm, dst)
		if !match {
			continue
		}
		isDir := hdr.Typeflag == tar.TypeDir || strings.HasSuffix(hdr.Name, "/")
		if isDir {
			if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil && !dstInfo.IsDir() {
				return fmt.Errorf("cannot overwrite non-directory %q with directory", relName)
			}
			mode := hdr.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := c.dstFS.MkdirAll(hostDst, mode); err != nil {
				return err
			}
			continue
		}
		if err := c.dstFS.MkdirAll(c.dstFS.Dir(hostDst), 0o755); err != nil {
			return err
		}
		entry := archiveEntry{
			fullPath:  norm,
			name:      path.Base(norm),
			isSymlink: hdr.Typeflag == tar.TypeSymlink,
			linkName:  hdr.Linkname,
			size:      hdr.Size,
			modTime:   hdr.ModTime,
			mode:      hdr.FileInfo().Mode(),
		}
		srcDisplay := afs.baseName() + ":/" + entry.fullPath
		if entry.isSymlink {
			entry.mode |= os.ModeSymlink
			if err := c.extractSymlink(ctx, entry, srcDisplay, hostDst, relName); err != nil {
				return err
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		if err := c.extractStream(ctx, tr, entry, srcDisplay, hostDst, relName); err != nil {
			return err
		}
	}
	return nil
}

func (c *copier) extractSymlink(ctx context.Context, e archiveEntry, srcDisplay, hostDst, relName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.beginFile(srcDisplay, displayFSPath(c.dstFS, hostDst), 0); err != nil {
		return err
	}
	if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil {
		dec, rerr := c.resolveConflict(ctx, e.fullPath, hostDst, relName, virtualFileInfo{e}, dstInfo)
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
		if err := c.dstFS.Remove(hostDst); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := c.dstFS.Symlink(e.linkName, hostDst); err != nil {
		return err
	}
	c.stats.copied++
	return c.finishFile()
}

// extractStream writes an archive member reader to hostDst, applying
// full DN overwrite conflict resolution (Write / Skip / Append).
func (c *copier) extractStream(ctx context.Context, r io.Reader, e archiveEntry, srcDisplay, hostDst, relName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.beginFile(srcDisplay, displayFSPath(c.dstFS, hostDst), e.size); err != nil {
		return err
	}
	srcInfo := virtualFileInfo{e}
	if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil {
		dec, rerr := c.resolveConflict(ctx, e.fullPath, hostDst, relName, srcInfo, dstInfo)
		if rerr != nil {
			return rerr
		}
		switch dec {
		case decSkip:
			c.stats.skipped++
			c.filesDone++
			return c.report(e.size)
		case decAppend:
			if err := c.appendFromReader(ctx, r, hostDst, dstInfo); err != nil {
				return err
			}
			c.stats.appended++
			return c.finishFile()
		case decWrite:
			if dstInfo.Mode()&os.ModeSymlink != 0 {
				if err := c.dstFS.Remove(hostDst); err != nil {
					return err
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	mode := e.mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	out, err := c.dstFS.OpenFile(hostDst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	ok := false
	closed := false
	defer func() {
		if !closed {
			out.Close()
		}
		if !ok {
			_ = c.dstFS.Remove(hostDst)
		}
	}()
	if _, err := io.Copy(&countingWriter{w: out, prog: c.report}, r); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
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
	if !e.modTime.IsZero() {
		_ = c.dstFS.Chtimes(hostDst, e.modTime, e.modTime)
	}
	c.stats.copied++
	return c.finishFile()
}

// appendFromReader appends bytes from r onto existing file dst,
// rolling back to origSize if an error or cancellation occurs.
func (c *copier) appendFromReader(ctx context.Context, r io.Reader, dst string, dstInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dstInfo != nil && dstInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cannot append to symlink: %s", c.dstFS.Base(dst))
	}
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
	if _, err := io.Copy(&countingWriter{w: out, prog: c.report}, r); err != nil {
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
