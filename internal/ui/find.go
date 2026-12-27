package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	defaultFindMaxResults      = 5000
	defaultFindMaxContentBytes = 8 << 20 // 8 MiB per file when searching text content
	findBinarySniffBytes       = 4096
)

// findParams configures a recursive file search by filename mask and/or
// text content.
type findParams struct {
	NameMask        string
	Content         string
	Recursive       bool
	CaseSensitive   bool
	MaxResults      int
	MaxContentBytes int64
}

// findResult describes a single matched file or directory.
type findResult struct {
	relPath   string // forward-slash path relative to the search root
	fullPath  string // full path on fileSystem (or normalized inner archive path)
	parentDir string // containing directory (on fileSystem, or inner archive dir)
	name      string // base entry name
	isDir     bool
	isSymlink bool
	size      int64
	modTime   time.Time
	mode      os.FileMode
	matchLine int    // 1-based line number of first text match (0 for name-only search)
	matchText string // trimmed snippet around first text match
}

// findProgress reports live directory/file scan counters.
type findProgress struct {
	currentDir   string
	dirsScanned  int
	filesScanned int
}

// findStats summarizes a completed or stopped search run.
type findStats struct {
	progress  findProgress
	truncated bool // true when MaxResults cap was reached
	errCount  int  // count of unreadable dirs/files skipped
}

// findCallbacks receives live search matches and progress updates.
// Returning a non-nil error stops the search cleanly.
type findCallbacks struct {
	onMatch    func(res findResult) error
	onProgress func(p findProgress) error
}

// findNameToken is one compiled semicolon-separated filename rule.
// Patterns containing glob metacharacters (*, ?, [) use path.Match;
// plain patterns match as substrings so typing "config" matches
// "config.go" as well as "config".
type findNameToken struct {
	raw    string
	isGlob bool
}

type findNameMatcher struct {
	matchAll      bool
	caseSensitive bool
	tokens        []findNameToken
}

func compileFindMatcher(rawMask string, caseSensitive bool) (findNameMatcher, error) {
	trimmed := strings.TrimSpace(rawMask)
	if trimmed == "" || trimmed == "*" {
		return findNameMatcher{matchAll: true, caseSensitive: caseSensitive}, nil
	}
	parts := strings.Split(trimmed, ";")
	tokens := make([]findNameToken, 0, len(parts))
	for _, part := range parts {
		pat := strings.TrimSpace(part)
		if pat == "" {
			continue
		}
		if pat == "*" {
			return findNameMatcher{matchAll: true, caseSensitive: caseSensitive}, nil
		}
		isGlob := strings.ContainsAny(pat, "*?[")
		if isGlob {
			if _, err := path.Match(pat, ""); err != nil {
				return findNameMatcher{}, fmt.Errorf("invalid file mask %q: %w", pat, err)
			}
		}
		if !caseSensitive {
			pat = strings.ToLower(pat)
		}
		tokens = append(tokens, findNameToken{raw: pat, isGlob: isGlob})
	}
	if len(tokens) == 0 {
		return findNameMatcher{matchAll: true, caseSensitive: caseSensitive}, nil
	}
	return findNameMatcher{
		caseSensitive: caseSensitive,
		tokens:        tokens,
	}, nil
}

func (m findNameMatcher) match(name string) bool {
	if m.matchAll {
		return true
	}
	cand := name
	if !m.caseSensitive {
		cand = strings.ToLower(name)
	}
	for _, tok := range m.tokens {
		if tok.isGlob {
			if ok, _ := path.Match(tok.raw, cand); ok {
				return true
			}
		} else if strings.Contains(cand, tok.raw) {
			return true
		}
	}
	return false
}

// trimMatchSnippet extracts a clean single-line preview around matchIdx
// (byte offset within line), collapsing control characters into spaces.
func trimMatchSnippet(line string, matchIdx, maxRunes int) string {
	clean := strings.Map(func(r rune) rune {
		if r == '\t' || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line)
	trimmed := strings.TrimSpace(clean)
	if maxRunes <= 0 {
		maxRunes = 120
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}

	// Adjust matchIdx for any leading whitespace trimmed away.
	leadBytes := len(clean) - len(strings.TrimLeftFunc(clean, unicode.IsSpace))
	adjBytes := matchIdx - leadBytes
	if adjBytes < 0 {
		adjBytes = 0
	}
	if adjBytes > len(trimmed) {
		adjBytes = len(trimmed)
	}
	matchRune := len([]rune(trimmed[:adjBytes]))

	start := matchRune - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
	}
	snippet := string(runes[start:end])
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(runes) {
		snippet += "…"
	}
	return snippet
}

// searchReaderContent scans r (up to maxBytes) line-by-line for needle,
// skipping binary files (NUL byte in the initial sniff window). Returns
// the 1-based line number and a trimmed snippet of the first match.
func searchReaderContent(ctx context.Context, r io.Reader, needle string, caseSensitive bool, maxBytes int64) (bool, int, string, error) {
	if needle == "" {
		return true, 0, "", nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultFindMaxContentBytes
	}
	limited := io.LimitReader(r, maxBytes)

	sniffBuf := make([]byte, findBinarySniffBytes)
	n, sniffErr := io.ReadFull(limited, sniffBuf)
	if sniffErr != nil && !errors.Is(sniffErr, io.EOF) && !errors.Is(sniffErr, io.ErrUnexpectedEOF) {
		return false, 0, "", sniffErr
	}
	sniff := sniffBuf[:n]
	if n == 0 {
		return false, 0, "", nil
	}
	if bytes.IndexByte(sniff, 0) >= 0 {
		return false, 0, "", nil
	}

	query := needle
	if !caseSensitive {
		query = strings.ToLower(needle)
	}

	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(sniff), limited), 32*1024)
	lineNo := 0
	for {
		lineNo++
		if lineNo%64 == 0 {
			if err := ctx.Err(); err != nil {
				return false, 0, "", err
			}
		}
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false, 0, "", err
		}
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			hay := line
			if !caseSensitive {
				hay = strings.ToLower(line)
			}
			if idx := strings.Index(hay, query); idx >= 0 {
				return true, lineNo, trimMatchSnippet(line, idx, 120), nil
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return false, 0, "", nil
}

// runFindFS searches rootDir on fsys matching params, emitting results
// and progress updates through cb. Unreadable subdirectories or files
// are skipped and tallied in stats.errCount rather than aborting.
func runFindFS(ctx context.Context, fsys fileSystem, rootDir string, params findParams, cb findCallbacks) (findStats, error) {
	if fsys == nil {
		fsys = hostFS
	}
	matcher, err := compileFindMatcher(params.NameMask, params.CaseSensitive)
	if err != nil {
		return findStats{}, err
	}
	maxResults := params.MaxResults
	if maxResults <= 0 {
		maxResults = defaultFindMaxResults
	}
	maxContentBytes := params.MaxContentBytes
	if maxContentBytes <= 0 {
		maxContentBytes = defaultFindMaxContentBytes
	}

	rootClean := fsys.Clean(rootDir)
	var stats findStats
	foundCount := 0
	wantContent := params.Content != ""

	var walk func(dir, relPrefix string) error
	walk = func(dir, relPrefix string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stats.progress.dirsScanned++
		stats.progress.currentDir = relPrefix
		if relPrefix == "" {
			stats.progress.currentDir = "."
		}
		if cb.onProgress != nil {
			if err := cb.onProgress(stats.progress); err != nil {
				return err
			}
		}

		items, err := fsys.ReadDir(dir)
		if err != nil {
			stats.errCount++
			return nil
		}

		sort.Slice(items, func(i, j int) bool {
			return strings.ToLower(items[i].Name()) < strings.ToLower(items[j].Name())
		})

		var subdirs []struct {
			full string
			rel  string
		}

		for _, info := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := info.Name()
			if name == "." || name == ".." {
				continue
			}

			isSym := info.Mode()&os.ModeSymlink != 0
			isDir := info.IsDir() && !isSym
			full := fsys.Join(dir, name)
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}

			if isDir {
				if params.Recursive {
					subdirs = append(subdirs, struct {
						full string
						rel  string
					}{full: full, rel: rel})
				}
			} else {
				stats.progress.filesScanned++
			}

			if !matcher.match(name) {
				continue
			}

			var matchLine int
			var matchText string
			if wantContent {
				// Content search only matches regular non-symlink files.
				if isDir || isSym || !info.Mode().IsRegular() {
					continue
				}
				rc, err := fsys.Open(full)
				if err != nil {
					stats.errCount++
					continue
				}
				ok, ln, snippet, serr := searchReaderContent(ctx, rc, params.Content, params.CaseSensitive, maxContentBytes)
				_ = rc.Close()
				if serr != nil {
					if errors.Is(serr, context.Canceled) || errors.Is(serr, context.DeadlineExceeded) {
						return serr
					}
					stats.errCount++
					continue
				}
				if !ok {
					continue
				}
				matchLine = ln
				matchText = snippet
			}

			res := findResult{
				relPath:   rel,
				fullPath:  full,
				parentDir: dir,
				name:      name,
				isDir:     isDir,
				isSymlink: isSym,
				size:      info.Size(),
				modTime:   info.ModTime(),
				mode:      info.Mode(),
				matchLine: matchLine,
				matchText: matchText,
			}
			foundCount++
			if cb.onMatch != nil {
				if err := cb.onMatch(res); err != nil {
					return err
				}
			}
			if foundCount >= maxResults {
				stats.truncated = true
				return nil
			}
		}

		if params.Recursive && !stats.truncated {
			for _, sub := range subdirs {
				if err := walk(sub.full, sub.rel); err != nil {
					return err
				}
				if stats.truncated {
					return nil
				}
			}
		}
		return nil
	}

	if err := walk(rootClean, ""); err != nil {
		return stats, err
	}
	return stats, nil
}

// runFindArchive searches an indexed archive starting at startInnerDir
// ("" = archive root) matching params.
func runFindArchive(ctx context.Context, afs *archiveFS, startInnerDir string, params findParams, cb findCallbacks) (findStats, error) {
	if afs == nil {
		return findStats{}, errors.New("archive is not open")
	}
	matcher, err := compileFindMatcher(params.NameMask, params.CaseSensitive)
	if err != nil {
		return findStats{}, err
	}
	maxResults := params.MaxResults
	if maxResults <= 0 {
		maxResults = defaultFindMaxResults
	}
	maxContentBytes := params.MaxContentBytes
	if maxContentBytes <= 0 {
		maxContentBytes = defaultFindMaxContentBytes
	}

	var stats findStats
	foundCount := 0
	wantContent := params.Content != ""

	var walk func(innerDir, relPrefix string) error
	walk = func(innerDir, relPrefix string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		stats.progress.dirsScanned++
		stats.progress.currentDir = relPrefix
		if relPrefix == "" {
			stats.progress.currentDir = "."
		}
		if cb.onProgress != nil {
			if err := cb.onProgress(stats.progress); err != nil {
				return err
			}
		}

		children := append([]archiveEntry(nil), afs.listDir(innerDir)...)
		sort.Slice(children, func(i, j int) bool {
			return strings.ToLower(children[i].name) < strings.ToLower(children[j].name)
		})

		var subdirs []struct {
			inner string
			rel   string
		}

		for _, e := range children {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := e.name
			if relPrefix != "" {
				rel = relPrefix + "/" + e.name
			}
			if e.isDir {
				if params.Recursive {
					subdirs = append(subdirs, struct {
						inner string
						rel   string
					}{inner: e.fullPath, rel: rel})
				}
			} else {
				stats.progress.filesScanned++
			}

			if !matcher.match(e.name) {
				continue
			}

			var matchLine int
			var matchText string
			if wantContent {
				if e.isDir || e.isSymlink {
					continue
				}
				data, _, rerr := afs.readEntry(e.fullPath, maxContentBytes)
				if rerr != nil {
					stats.errCount++
					continue
				}
				ok, ln, snippet, serr := searchReaderContent(ctx, bytes.NewReader(data), params.Content, params.CaseSensitive, maxContentBytes)
				if serr != nil {
					if errors.Is(serr, context.Canceled) || errors.Is(serr, context.DeadlineExceeded) {
						return serr
					}
					stats.errCount++
					continue
				}
				if !ok {
					continue
				}
				matchLine = ln
				matchText = snippet
			}

			res := findResult{
				relPath:   rel,
				fullPath:  e.fullPath,
				parentDir: innerDir,
				name:      e.name,
				isDir:     e.isDir,
				isSymlink: e.isSymlink,
				size:      e.size,
				modTime:   e.modTime,
				mode:      e.mode,
				matchLine: matchLine,
				matchText: matchText,
			}
			foundCount++
			if cb.onMatch != nil {
				if err := cb.onMatch(res); err != nil {
					return err
				}
			}
			if foundCount >= maxResults {
				stats.truncated = true
				return nil
			}
		}

		if params.Recursive && !stats.truncated {
			for _, sub := range subdirs {
				if err := walk(sub.inner, sub.rel); err != nil {
					return err
				}
				if stats.truncated {
					return nil
				}
			}
		}
		return nil
	}

	if err := walk(startInnerDir, ""); err != nil {
		return stats, err
	}
	return stats, nil
}
