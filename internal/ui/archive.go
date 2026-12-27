package ui

import (
	"archive/tar"
	"bytes"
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

	"github.com/bodgit/sevenzip"
	"github.com/nwaples/rardecode/v2"
	yzip "github.com/yeka/zip"
)

const (
	// archiveProgressStep throttles byte progress callbacks while
	// downloading or scanning large archives.
	archiveProgressStep = 64 << 10
)

var (
	errArchivePasswordRequired = errors.New("archive is password-protected")
	errArchiveWrongPassword    = errors.New("incorrect archive password")
)

// archivePasswordPrompter asks the user interactively for an archive
// password when opening encrypted headers or reading encrypted members.
// wrongPass is true on retries after an incorrect password.
type archivePasswordPrompter func(ctx context.Context, archiveName string, wrongPass bool) (string, error)

// archiveKind identifies a supported browsable archive container format.
type archiveKind int

const (
	archNone archiveKind = iota
	archZip
	archTar
	archTarGz
	archTarBz2
	arch7z
	archRar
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
	case strings.HasSuffix(low, ".7z"), strings.HasSuffix(low, ".7z.001"):
		return arch7z
	case strings.HasSuffix(low, ".rar"):
		return archRar
	default:
		return archNone
	}
}

// isArchivePath reports whether name has a supported browsable archive extension.
func isArchivePath(name string) bool {
	return detectArchiveKind(name) != archNone
}

// isMultiVolumeArchiveName reports whether name looks like a split
// multi-volume archive (.7z.001 or .partN.rar) that requires sibling
// volume files alongside it on disk.
func isMultiVolumeArchiveName(name string) bool {
	low := strings.ToLower(name)
	if strings.HasSuffix(low, ".7z.001") {
		return true
	}
	if strings.HasSuffix(low, ".rar") {
		stem := strings.TrimSuffix(low, ".rar")
		if idx := strings.LastIndex(stem, ".part"); idx > 0 {
			digits := stem[idx+len(".part"):]
			if len(digits) > 0 {
				allDigits := true
				for i := 0; i < len(digits); i++ {
					if digits[i] < '0' || digits[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					return true
				}
			}
		}
	}
	return false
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
	case arch7z:
		return ".7z"
	case archRar:
		return ".rar"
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
	encrypted bool
	linkName  string
	size      int64
	modTime   time.Time
	mode      os.FileMode
}

// archiveFS holds the indexed virtual directory tree of an archive file
// (.zip, .tar, .tar.gz/.tgz, .tar.bz2/.tbz2, .7z, .rar). For remote
// archives, filePath points to a temporary local cache file owned by
// this archiveFS and removed on Close(). It is TUI-free so it can be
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

	passMu      sync.RWMutex
	password    string // session-only password for encrypted entries (never persisted)
	hasPassword bool
}

func (afs *archiveFS) getPassword() (string, bool) {
	afs.passMu.RLock()
	defer afs.passMu.RUnlock()
	return afs.password, afs.hasPassword
}

func (afs *archiveFS) setPassword(pw string) {
	afs.passMu.Lock()
	afs.password = pw
	afs.hasPassword = true
	afs.passMu.Unlock()
}

func isArchivePasswordError(err error) bool {
	return errors.Is(err, errArchivePasswordRequired) || errors.Is(err, errArchiveWrongPassword)
}

func isZipPasswordErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, yzip.ErrPassword) || errors.Is(err, yzip.ErrDecryption) ||
		errors.Is(err, yzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "flate: corrupt input") ||
		strings.Contains(msg, "invalid password") ||
		strings.Contains(msg, "decryption")
}

func classifySevenZipErr(err error, hasPass bool) error {
	if err == nil {
		return nil
	}
	var rePtr *sevenzip.ReadError
	var reVal sevenzip.ReadError
	encrypted := (errors.As(err, &rePtr) && rePtr != nil && rePtr.Encrypted) ||
		(errors.As(err, &reVal) && reVal.Encrypted)
	if !encrypted && hasPass && strings.Contains(strings.ToLower(err.Error()), "checksum") {
		encrypted = true
	}
	if !encrypted {
		return err
	}
	if !hasPass {
		return errArchivePasswordRequired
	}
	return errArchiveWrongPassword
}

func classifyRarErr(err error, hasPass, entryEncrypted bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, rardecode.ErrArchiveEncrypted) || errors.Is(err, rardecode.ErrArchivedFileEncrypted) {
		if hasPass {
			return errArchiveWrongPassword
		}
		return errArchivePasswordRequired
	}
	if errors.Is(err, rardecode.ErrBadPassword) {
		return errArchiveWrongPassword
	}
	if entryEncrypted {
		if !hasPass {
			return errArchivePasswordRequired
		}
		// RAR4 wrong passwords often surface as corrupt/checksum decode errors.
		return errArchiveWrongPassword
	}
	return err
}

// probeEncryptedReader reads a small prefix from r before creating a
// destination file so wrong passwords fail cleanly without clobbering
// existing destination files.
func probeEncryptedReader(r io.Reader) (io.Reader, error) {
	var buf [512]byte
	n, err := r.Read(buf[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if errors.Is(err, io.EOF) {
		return bytes.NewReader(buf[:n]), nil
	}
	return io.MultiReader(bytes.NewReader(buf[:n]), r), nil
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
	return openArchiveInteractive(ctx, filePath, onProgress, nil)
}

// openArchiveInteractive parses a local archive with context
// cancellation, optional progress reporting, and an optional
// interactive password prompter for encrypted-header archives.
func openArchiveInteractive(ctx context.Context, filePath string, onProgress progressFunc, askPass archivePasswordPrompter) (*archiveFS, error) {
	clean := filepath.Clean(filePath)
	return openLocalArchiveWithDisplay(ctx, clean, clean, filepath.Base(clean), onProgress, askPass)
}

func openLocalArchiveWithDisplay(ctx context.Context, filePath, displayRoot, archiveName string, onProgress progressFunc, askPass archivePasswordPrompter) (*archiveFS, error) {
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

	for {
		afs.dirs = make(map[string][]archiveEntry)
		afs.byPath = make(map[string]archiveEntry)

		var err error
		switch kind {
		case archZip:
			err = afs.indexZip(ctx)
		case arch7z:
			err = afs.index7z(ctx)
		case archRar:
			err = afs.indexRar(ctx)
		default:
			err = afs.indexTar(ctx, onProgress)
		}
		if err == nil {
			break
		}
		if isArchivePasswordError(err) && askPass != nil {
			pw, perr := askPass(ctx, archiveName, errors.Is(err, errArchiveWrongPassword))
			if perr != nil {
				return nil, perr
			}
			afs.setPassword(pw)
			continue
		}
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
	return openRemoteArchiveInteractive(ctx, fsys, remotePath, displayRoot, knownSize, onProgress, nil)
}

// openRemoteArchiveInteractive is openRemoteArchive with an optional
// interactive password prompter for encrypted-header archives (prompting
// after download so wrong passwords never re-download the archive).
func openRemoteArchiveInteractive(ctx context.Context, fsys fileSystem, remotePath, displayRoot string, knownSize int64, onProgress progressFunc, askPass archivePasswordPrompter) (*archiveFS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fsys == nil {
		return nil, errors.New("remote filesystem is nil")
	}
	baseName := fsys.Base(remotePath)
	kind := detectArchiveKind(baseName)
	if kind == archNone {
		return nil, fmt.Errorf("unsupported archive format: %s", baseName)
	}
	if isMultiVolumeArchiveName(baseName) {
		return nil, errors.New("multi-volume remote archives require copying all parts locally with F5")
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
	isTarKind := kind == archTar || kind == archTarGz || kind == archTarBz2
	if onProgress != nil && isTarKind {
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

	afs, err := openLocalArchiveWithDisplay(ctx, tmpPath, displayRoot, baseName, indexProg, askPass)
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
	zr, err := yzip.OpenReader(afs.filePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	pw, hasPass := afs.getPassword()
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
		encrypted := f.IsEncrypted()
		linkName := ""
		if isSym && (!encrypted || hasPass) {
			if encrypted {
				f.SetPassword(pw)
			}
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
			encrypted: encrypted,
			linkName:  linkName,
			size:      int64(f.UncompressedSize64),
			modTime:   f.ModTime(),
			mode:      mode,
		})
	}
	return nil
}

func (afs *archiveFS) index7z(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pw, hasPass := afs.getPassword()
	zr, err := sevenzip.OpenReaderWithPassword(afs.filePath, pw)
	if err != nil {
		return classifySevenZipErr(err, hasPass)
	}
	defer zr.Close()

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi := f.FileInfo()
		isDir := fi.IsDir() || strings.HasSuffix(f.Name, "/")
		norm, ok := normalizeArchivePath(f.Name)
		if !ok {
			continue
		}
		mode := fi.Mode()
		isSym := mode&os.ModeSymlink != 0
		if isDir {
			mode |= os.ModeDir
			if mode.Perm() == 0 {
				mode |= 0o755
			}
		} else if !isSym && mode.Perm() == 0 {
			mode |= 0o644
		}
		linkName := ""
		if isSym {
			if rc, oerr := f.Open(); oerr == nil {
				if b, rerr := io.ReadAll(io.LimitReader(rc, 4096)); rerr == nil {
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
			size:      fi.Size(),
			modTime:   fi.ModTime(),
			mode:      mode,
		})
	}
	return nil
}

func (afs *archiveFS) indexRar(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pw, hasPass := afs.getPassword()
	var opts []rardecode.Option
	if hasPass {
		opts = append(opts, rardecode.Password(pw))
	}
	files, err := rardecode.List(afs.filePath, opts...)
	if err != nil {
		return classifyRarErr(err, hasPass, false)
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		isDir := f.IsDir || strings.HasSuffix(f.Name, "/")
		norm, ok := normalizeArchivePath(f.Name)
		if !ok {
			continue
		}
		mode := f.Mode()
		isSym := mode&os.ModeSymlink != 0 || f.LinkTarget != ""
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
			encrypted: f.Encrypted || f.HeaderEncrypted,
			linkName:  f.LinkTarget,
			size:      f.UnPackedSize,
			modTime:   f.ModificationTime,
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
// the archive. Returns (data, truncated, error). Encrypted entries
// without a matching password return errArchivePasswordRequired or
// errArchiveWrongPassword.
func (afs *archiveFS) readEntry(innerPath string, limit int64) ([]byte, bool, error) {
	switch afs.kind {
	case archZip:
		return afs.readZipEntry(innerPath, limit)
	case arch7z:
		return afs.read7zEntry(innerPath, limit)
	case archRar:
		return afs.readRarEntry(innerPath, limit)
	default:
		return afs.readTarEntry(innerPath, limit)
	}
}

func (afs *archiveFS) readZipEntry(innerPath string, limit int64) ([]byte, bool, error) {
	zr, err := yzip.OpenReader(afs.filePath)
	if err != nil {
		return nil, false, err
	}
	defer zr.Close()

	pw, hasPass := afs.getPassword()
	// Scan backwards so the last duplicate member wins (matching byPath).
	for i := len(zr.File) - 1; i >= 0; i-- {
		f := zr.File[i]
		norm, ok := normalizeArchivePath(f.Name)
		if !ok || norm != innerPath {
			continue
		}
		encrypted := f.IsEncrypted()
		if encrypted {
			if !hasPass {
				return nil, false, errArchivePasswordRequired
			}
			f.SetPassword(pw)
		}
		rc, err := f.Open()
		if err != nil {
			if encrypted && isZipPasswordErr(err) {
				return nil, false, errArchiveWrongPassword
			}
			return nil, false, err
		}
		data, err := io.ReadAll(io.LimitReader(rc, limit+1))
		_ = rc.Close()
		if err != nil {
			if encrypted && isZipPasswordErr(err) {
				return nil, false, errArchiveWrongPassword
			}
			return nil, false, err
		}
		if int64(len(data)) > limit {
			return data[:limit], true, nil
		}
		return data, false, nil
	}
	return nil, false, fmt.Errorf("entry not found in archive: %s", innerPath)
}

func (afs *archiveFS) read7zEntry(innerPath string, limit int64) ([]byte, bool, error) {
	pw, hasPass := afs.getPassword()
	zr, err := sevenzip.OpenReaderWithPassword(afs.filePath, pw)
	if err != nil {
		return nil, false, classifySevenZipErr(err, hasPass)
	}
	defer zr.Close()

	for i := len(zr.File) - 1; i >= 0; i-- {
		f := zr.File[i]
		norm, ok := normalizeArchivePath(f.Name)
		if !ok || norm != innerPath {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, false, classifySevenZipErr(err, hasPass)
		}
		data, err := io.ReadAll(io.LimitReader(rc, limit+1))
		_ = rc.Close()
		if err != nil {
			return nil, false, classifySevenZipErr(err, hasPass)
		}
		if int64(len(data)) > limit {
			return data[:limit], true, nil
		}
		return data, false, nil
	}
	return nil, false, fmt.Errorf("entry not found in archive: %s", innerPath)
}

func (afs *archiveFS) readRarEntry(innerPath string, limit int64) ([]byte, bool, error) {
	pw, hasPass := afs.getPassword()
	var opts []rardecode.Option
	if hasPass {
		opts = append(opts, rardecode.Password(pw))
	}
	rc, err := rardecode.OpenReader(afs.filePath, opts...)
	if err != nil {
		return nil, false, classifyRarErr(err, hasPass, false)
	}
	defer rc.Close()

	var found bool
	var out []byte
	var trunc bool
	for {
		hdr, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, classifyRarErr(err, hasPass, false)
		}
		norm, ok := normalizeArchivePath(hdr.Name)
		if !ok || norm != innerPath {
			continue
		}
		if hdr.Encrypted && !hasPass {
			return nil, false, errArchivePasswordRequired
		}
		data, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			return nil, false, classifyRarErr(err, hasPass, hdr.Encrypted)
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

func (afs *archiveFS) readTarEntry(innerPath string, limit int64) ([]byte, bool, error) {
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
		onPassword: opts.onPassword,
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

	err := c.extractRoot(ctx, afs, rootEntry, dst)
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
		onPassword: opts.onPassword,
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
		if err := c.extractRoot(ctx, afs, rootEntry, dst); err != nil {
			return c.stats, err
		}
	}
	return c.stats, nil
}

func (c *copier) extractRoot(ctx context.Context, afs *archiveFS, root archiveEntry, dst string) error {
	switch afs.kind {
	case archZip:
		return c.extractZip(ctx, afs, root, dst)
	case arch7z:
		return c.extract7z(ctx, afs, root, dst)
	case archRar:
		return c.extractRar(ctx, afs, root, dst)
	default:
		return c.extractTar(ctx, afs, root, dst)
	}
}

func (c *copier) askArchivePassword(ctx context.Context, afs *archiveFS, wrongPass bool) error {
	if c.onPassword == nil {
		if wrongPass {
			return errArchiveWrongPassword
		}
		return errArchivePasswordRequired
	}
	pw, err := c.onPassword(ctx, afs.baseName(), wrongPass)
	if err != nil {
		return err
	}
	afs.setPassword(pw)
	return nil
}

func (c *copier) ensureSynthesizedDirs(afs *archiveFS, root archiveEntry, dst string) error {
	if !root.isDir {
		return nil
	}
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
	return nil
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
	zr, err := yzip.OpenReader(afs.filePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if err := c.ensureSynthesizedDirs(afs, root, dst); err != nil {
		return err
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
				fullPath:  norm,
				name:      path.Base(norm),
				encrypted: f.IsEncrypted(),
				size:      int64(f.UncompressedSize64),
				modTime:   f.ModTime(),
				mode:      f.Mode(),
			}
		}
		srcDisplay := afs.baseName() + ":/" + entry.fullPath
		encrypted := f.IsEncrypted()
		if entry.isSymlink {
			if entry.linkName == "" && encrypted {
				for {
					pw, hasPass := afs.getPassword()
					if !hasPass {
						if err := c.askArchivePassword(ctx, afs, false); err != nil {
							return err
						}
						continue
					}
					f.SetPassword(pw)
					rc, oerr := f.Open()
					if oerr != nil {
						if isZipPasswordErr(oerr) {
							if err := c.askArchivePassword(ctx, afs, true); err != nil {
								return err
							}
							continue
						}
						return oerr
					}
					b, rerr := io.ReadAll(io.LimitReader(rc, 4096))
					_ = rc.Close()
					if rerr != nil {
						if isZipPasswordErr(rerr) {
							if err := c.askArchivePassword(ctx, afs, true); err != nil {
								return err
							}
							continue
						}
						return rerr
					}
					entry.linkName = string(b)
					break
				}
			}
			if err := c.extractSymlink(ctx, entry, srcDisplay, hostDst, relName); err != nil {
				return err
			}
			continue
		}

		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			if encrypted {
				pw, hasPass := afs.getPassword()
				if !hasPass {
					if err := c.askArchivePassword(ctx, afs, false); err != nil {
						return err
					}
					continue
				}
				f.SetPassword(pw)
			}
			rc, oerr := f.Open()
			if oerr != nil {
				if encrypted && isZipPasswordErr(oerr) {
					if err := c.askArchivePassword(ctx, afs, true); err != nil {
						return err
					}
					continue
				}
				return oerr
			}
			var reader io.Reader = rc
			if encrypted {
				probed, perr := probeEncryptedReader(rc)
				if perr != nil {
					_ = rc.Close()
					if isZipPasswordErr(perr) {
						if err := c.askArchivePassword(ctx, afs, true); err != nil {
							return err
						}
						continue
					}
					return perr
				}
				reader = probed
			}
			prevDone, prevFileDone := c.done, c.fileDone
			err = c.extractStream(ctx, reader, entry, srcDisplay, hostDst, relName)
			_ = rc.Close()
			if err != nil {
				if encrypted && isZipPasswordErr(err) {
					c.done, c.fileDone = prevDone, prevFileDone
					if perr := c.askArchivePassword(ctx, afs, true); perr != nil {
						return perr
					}
					continue
				}
				return err
			}
			break
		}
	}
	return nil
}

func (c *copier) extract7z(ctx context.Context, afs *archiveFS, root archiveEntry, dst string) error {
	if err := c.ensureSynthesizedDirs(afs, root, dst); err != nil {
		return err
	}
	startIdx := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pw, hasPass := afs.getPassword()
		zr, err := sevenzip.OpenReaderWithPassword(afs.filePath, pw)
		if err != nil {
			cerr := classifySevenZipErr(err, hasPass)
			if isArchivePasswordError(cerr) {
				if perr := c.askArchivePassword(ctx, afs, errors.Is(cerr, errArchiveWrongPassword)); perr != nil {
					return perr
				}
				continue
			}
			return cerr
		}

		needRetry := false
		wrongPass := false
		for i := startIdx; i < len(zr.File); i++ {
			if err := ctx.Err(); err != nil {
				_ = zr.Close()
				return err
			}
			f := zr.File[i]
			norm, ok := normalizeArchivePath(f.Name)
			if !ok {
				startIdx = i + 1
				continue
			}
			hostDst, relName, match := mapArchiveTarget(c.dstFS, root, norm, dst)
			if !match {
				startIdx = i + 1
				continue
			}
			fi := f.FileInfo()
			isDir := fi.IsDir() || strings.HasSuffix(f.Name, "/")
			if isDir {
				if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil && !dstInfo.IsDir() {
					_ = zr.Close()
					return fmt.Errorf("cannot overwrite non-directory %q with directory", relName)
				}
				mode := fi.Mode().Perm()
				if mode == 0 {
					mode = 0o755
				}
				if err := c.dstFS.MkdirAll(hostDst, mode); err != nil {
					_ = zr.Close()
					return err
				}
				startIdx = i + 1
				continue
			}
			if err := c.dstFS.MkdirAll(c.dstFS.Dir(hostDst), 0o755); err != nil {
				_ = zr.Close()
				return err
			}
			entry, exists := afs.byPath[norm]
			if !exists {
				entry = archiveEntry{
					fullPath: norm,
					name:     path.Base(norm),
					size:     fi.Size(),
					modTime:  fi.ModTime(),
					mode:     fi.Mode(),
				}
			}
			srcDisplay := afs.baseName() + ":/" + entry.fullPath
			if entry.isSymlink {
				if err := c.extractSymlink(ctx, entry, srcDisplay, hostDst, relName); err != nil {
					_ = zr.Close()
					return err
				}
				startIdx = i + 1
				continue
			}

			rc, oerr := f.Open()
			if oerr != nil {
				cerr := classifySevenZipErr(oerr, hasPass)
				if isArchivePasswordError(cerr) {
					needRetry = true
					wrongPass = errors.Is(cerr, errArchiveWrongPassword)
					break
				}
				_ = zr.Close()
				return cerr
			}
			probed, perr := probeEncryptedReader(rc)
			if perr != nil {
				_ = rc.Close()
				cerr := classifySevenZipErr(perr, hasPass)
				if isArchivePasswordError(cerr) {
					needRetry = true
					wrongPass = errors.Is(cerr, errArchiveWrongPassword)
					break
				}
				_ = zr.Close()
				return cerr
			}
			prevDone, prevFileDone := c.done, c.fileDone
			err = c.extractStream(ctx, probed, entry, srcDisplay, hostDst, relName)
			_ = rc.Close()
			if err != nil {
				cerr := classifySevenZipErr(err, hasPass)
				if isArchivePasswordError(cerr) {
					c.done, c.fileDone = prevDone, prevFileDone
					needRetry = true
					wrongPass = errors.Is(cerr, errArchiveWrongPassword)
					break
				}
				_ = zr.Close()
				return cerr
			}
			startIdx = i + 1
		}
		_ = zr.Close()
		if needRetry {
			if perr := c.askArchivePassword(ctx, afs, wrongPass); perr != nil {
				return perr
			}
			continue
		}
		return nil
	}
}

func (c *copier) extractRar(ctx context.Context, afs *archiveFS, root archiveEntry, dst string) error {
	if err := c.ensureSynthesizedDirs(afs, root, dst); err != nil {
		return err
	}
	extracted := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pw, hasPass := afs.getPassword()
		var opts []rardecode.Option
		if hasPass {
			opts = append(opts, rardecode.Password(pw))
		}
		rc, err := rardecode.OpenReader(afs.filePath, opts...)
		if err != nil {
			cerr := classifyRarErr(err, hasPass, false)
			if isArchivePasswordError(cerr) {
				if perr := c.askArchivePassword(ctx, afs, errors.Is(cerr, errArchiveWrongPassword)); perr != nil {
					return perr
				}
				continue
			}
			return cerr
		}

		needRetry := false
		wrongPass := false
		for {
			if err := ctx.Err(); err != nil {
				_ = rc.Close()
				return err
			}
			hdr, nerr := rc.Next()
			if errors.Is(nerr, io.EOF) {
				break
			}
			if nerr != nil {
				cerr := classifyRarErr(nerr, hasPass, false)
				if isArchivePasswordError(cerr) {
					needRetry = true
					wrongPass = errors.Is(cerr, errArchiveWrongPassword)
					break
				}
				_ = rc.Close()
				return cerr
			}
			norm, ok := normalizeArchivePath(hdr.Name)
			if !ok || extracted[norm] {
				continue
			}
			hostDst, relName, match := mapArchiveTarget(c.dstFS, root, norm, dst)
			if !match {
				continue
			}
			isDir := hdr.IsDir || strings.HasSuffix(hdr.Name, "/")
			if isDir {
				if dstInfo, err := c.dstFS.Lstat(hostDst); err == nil && !dstInfo.IsDir() {
					_ = rc.Close()
					return fmt.Errorf("cannot overwrite non-directory %q with directory", relName)
				}
				mode := hdr.Mode().Perm()
				if mode == 0 {
					mode = 0o755
				}
				if err := c.dstFS.MkdirAll(hostDst, mode); err != nil {
					_ = rc.Close()
					return err
				}
				extracted[norm] = true
				continue
			}
			if err := c.dstFS.MkdirAll(c.dstFS.Dir(hostDst), 0o755); err != nil {
				_ = rc.Close()
				return err
			}
			entry := archiveEntry{
				fullPath:  norm,
				name:      path.Base(norm),
				isSymlink: hdr.Mode()&os.ModeSymlink != 0 || hdr.LinkTarget != "",
				encrypted: hdr.Encrypted || hdr.HeaderEncrypted,
				linkName:  hdr.LinkTarget,
				size:      hdr.UnPackedSize,
				modTime:   hdr.ModificationTime,
				mode:      hdr.Mode(),
			}
			srcDisplay := afs.baseName() + ":/" + entry.fullPath
			if entry.isSymlink {
				entry.mode |= os.ModeSymlink
				if err := c.extractSymlink(ctx, entry, srcDisplay, hostDst, relName); err != nil {
					_ = rc.Close()
					return err
				}
				extracted[norm] = true
				continue
			}
			if hdr.Encrypted && !hasPass {
				needRetry = true
				wrongPass = false
				break
			}
			var reader io.Reader = rc
			if hdr.Encrypted {
				probed, perr := probeEncryptedReader(rc)
				if perr != nil {
					cerr := classifyRarErr(perr, hasPass, true)
					if isArchivePasswordError(cerr) {
						needRetry = true
						wrongPass = errors.Is(cerr, errArchiveWrongPassword)
						break
					}
					_ = rc.Close()
					return cerr
				}
				reader = probed
			}
			prevDone, prevFileDone := c.done, c.fileDone
			if err := c.extractStream(ctx, reader, entry, srcDisplay, hostDst, relName); err != nil {
				cerr := classifyRarErr(err, hasPass, hdr.Encrypted)
				if isArchivePasswordError(cerr) {
					c.done, c.fileDone = prevDone, prevFileDone
					needRetry = true
					wrongPass = errors.Is(cerr, errArchiveWrongPassword)
					break
				}
				_ = rc.Close()
				return cerr
			}
			extracted[norm] = true
		}
		_ = rc.Close()
		if needRetry {
			if perr := c.askArchivePassword(ctx, afs, wrongPass); perr != nil {
				return perr
			}
			continue
		}
		return nil
	}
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
