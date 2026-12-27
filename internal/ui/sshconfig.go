package ui

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/zalando/go-keyring"
)

const (
	lnnSSHConfigName  = "lnn_config"
	sshKeyringService = "lnn-ssh"
)

// osSSHKeyringStore stores optional SSH login passwords strictly in the
// host OS keyring (macOS Keychain / Linux D-Bus Secret Service) under
// service "lnn-ssh". Passwords are never written to ~/.ssh/lnn_config.
type osSSHKeyringStore struct{}

func (osSSHKeyringStore) Get(key string) (string, error) {
	return keyring.Get(sshKeyringService, key)
}

func (osSSHKeyringStore) Set(key, password string) error {
	return keyring.Set(sshKeyringService, key, password)
}

func (osSSHKeyringStore) Delete(key string) error {
	return keyring.Delete(sshKeyringService, key)
}

func (osSSHKeyringStore) BackendName() string {
	return osKeyringStore{}.BackendName()
}

var defaultSSHCredStore smbCredStore = osSSHKeyringStore{}

// sshCredKey builds a canonical OS keyring account key for an SSH host.
func sshCredKey(host string, port int, username string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	u := strings.ToLower(strings.TrimSpace(username))
	if port <= 0 {
		port = 22
	}
	return fmt.Sprintf("%s@%s:%d", u, h, port)
}

// sshHostEntry holds the resolved OpenSSH configuration for one
// selectable host alias from ~/.ssh/config or ~/.ssh/lnn_config.
type sshHostEntry struct {
	Name           string   // Host alias shown in the SSH submenu
	HostName       string   // Remote IP or DNS name (defaults to Name)
	User           string   // Login username (defaults to current OS user)
	Port           int      // TCP port (default 22)
	IdentityFiles  []string // Expanded paths to candidate private keys
	IdentitiesOnly bool     // True if IdentitiesOnly yes
	ProxyJump      string   // Optional jump host alias or user@host:port
	Source         string   // "lnn" (from lnn_config) or "ssh" (from config)
}

// defaultSSHDir returns ~/.ssh for the current user.
func defaultSSHDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".ssh"
	}
	return filepath.Join(home, ".ssh")
}

// currentOSUser returns the current OS login name as a sensible default.
func currentOSUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return "root"
}

// sshConfigBlock represents one Host section from an OpenSSH config file.
type sshConfigBlock struct {
	patterns       []string
	hostName       string
	user           string
	port           int
	identityFiles  []string
	identitiesOnly *bool
	proxyJump      string
	source         string
}

// loadSSHHosts reads both ~/.ssh/lnn_config and ~/.ssh/config (honoring
// Include directives and wildcard fallback blocks like Host *) and
// returns concrete selectable host entries. Entries saved in lnn_config
// appear first and take precedence over duplicate aliases in config.
func loadSSHHosts(sshDir string) []sshHostEntry {
	lnnPath := filepath.Join(sshDir, lnnSSHConfigName)
	sysPath := filepath.Join(sshDir, "config")

	var blocks []sshConfigBlock
	visited := make(map[string]bool)
	blocks = append(blocks, parseSSHConfigFile(lnnPath, sshDir, "lnn", visited)...)
	blocks = append(blocks, parseSSHConfigFile(sysPath, sshDir, "ssh", visited)...)

	type hostOrigin struct {
		name   string
		source string
	}
	var ordered []hostOrigin
	seen := make(map[string]bool)
	for _, blk := range blocks {
		for _, pat := range blk.patterns {
			if !isConcreteHostPattern(pat) {
				continue
			}
			if !seen[pat] {
				seen[pat] = true
				ordered = append(ordered, hostOrigin{name: pat, source: blk.source})
			}
		}
	}

	out := make([]sshHostEntry, 0, len(ordered))
	for _, ho := range ordered {
		out = append(out, resolveSSHHost(ho.name, ho.source, sshDir, blocks))
	}
	return out
}

// resolveSSHHostByName resolves a single alias or raw host spec against
// ~/.ssh/lnn_config and ~/.ssh/config (used for ProxyJump targets too).
func resolveSSHHostByName(sshDir, alias string) sshHostEntry {
	var blocks []sshConfigBlock
	visited := make(map[string]bool)
	blocks = append(blocks, parseSSHConfigFile(filepath.Join(sshDir, lnnSSHConfigName), sshDir, "lnn", visited)...)
	blocks = append(blocks, parseSSHConfigFile(filepath.Join(sshDir, "config"), sshDir, "ssh", visited)...)
	return resolveSSHHost(alias, "ssh", sshDir, blocks)
}

// isConcreteHostPattern reports whether a Host pattern names a specific
// host alias rather than a wildcard or negation rule.
func isConcreteHostPattern(pat string) bool {
	if pat == "" || strings.HasPrefix(pat, "!") {
		return false
	}
	return !strings.ContainsAny(pat, "*?")
}

// resolveSSHHost applies OpenSSH first-match-wins option semantics
// across all blocks whose Host patterns match alias.
func resolveSSHHost(alias, source, sshDir string, blocks []sshConfigBlock) sshHostEntry {
	entry := sshHostEntry{
		Name:   alias,
		Source: source,
	}
	var idOnlySet bool
	seenKey := make(map[string]bool)

	for _, blk := range blocks {
		if !matchHostPatterns(alias, blk.patterns) {
			continue
		}
		if entry.HostName == "" && blk.hostName != "" {
			entry.HostName = strings.ReplaceAll(blk.hostName, "%h", alias)
		}
		if entry.User == "" && blk.user != "" {
			entry.User = blk.user
		}
		if entry.Port == 0 && blk.port > 0 {
			entry.Port = blk.port
		}
		if !idOnlySet && blk.identitiesOnly != nil {
			entry.IdentitiesOnly = *blk.identitiesOnly
			idOnlySet = true
		}
		if entry.ProxyJump == "" && blk.proxyJump != "" {
			if !strings.EqualFold(blk.proxyJump, "none") {
				entry.ProxyJump = blk.proxyJump
			}
		}
		for _, idf := range blk.identityFiles {
			expanded := expandSSHPath(idf, sshDir)
			if expanded != "" && !seenKey[expanded] {
				seenKey[expanded] = true
				entry.IdentityFiles = append(entry.IdentityFiles, expanded)
			}
		}
	}

	if entry.HostName == "" {
		entry.HostName = alias
	}
	if entry.Port <= 0 {
		entry.Port = 22
	}
	if entry.User == "" {
		entry.User = currentOSUser()
	}
	return entry
}

// matchHostPatterns implements OpenSSH Host pattern matching:
// at least one positive pattern must match and no negated (!pat) pattern
// may match.
func matchHostPatterns(name string, patterns []string) bool {
	matched := false
	for _, pat := range patterns {
		if strings.HasPrefix(pat, "!") {
			if wildcardMatch(pat[1:], name) {
				return false
			}
			continue
		}
		if wildcardMatch(pat, name) {
			matched = true
		}
	}
	return matched
}

// wildcardMatch matches OpenSSH '*' (zero or more chars) and '?' (one
// char) globs against s (case-insensitive, matching OpenSSH Host rules).
func wildcardMatch(pattern, s string) bool {
	p := []rune(strings.ToLower(pattern))
	t := []rune(strings.ToLower(s))
	pi, ti := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(t) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]) {
			pi++
			ti++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// parseSSHConfigFile parses an OpenSSH config file into Host blocks,
// expanding Include directives relative to sshDir with cycle protection.
func parseSSHConfigFile(filePath, sshDir, source string, visited map[string]bool) []sshConfigBlock {
	clean := filepath.Clean(filePath)
	if visited[clean] {
		return nil
	}
	f, err := os.Open(clean)
	if err != nil {
		return nil
	}
	defer f.Close()
	visited[clean] = true

	var blocks []sshConfigBlock
	var cur *sshConfigBlock
	inMatch := false

	flush := func() {
		if cur != nil && len(cur.patterns) > 0 {
			blocks = append(blocks, *cur)
		}
		cur = nil
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val := splitSSHDirective(line)
		if key == "" {
			continue
		}
		lkey := strings.ToLower(key)
		switch lkey {
		case "include":
			flush()
			inMatch = false
			for _, tok := range splitSSHTokens(val) {
				globPat := expandIncludePath(tok, sshDir)
				matches, err := filepath.Glob(globPat)
				if err != nil {
					continue
				}
				sort.Strings(matches)
				for _, mpath := range matches {
					info, err := os.Stat(mpath)
					if err != nil || info.IsDir() {
						continue
					}
					blocks = append(blocks, parseSSHConfigFile(mpath, sshDir, source, visited)...)
				}
			}
			continue
		case "match":
			flush()
			inMatch = true
			continue
		case "host":
			flush()
			inMatch = false
			pats := splitSSHTokens(val)
			if len(pats) > 0 {
				cur = &sshConfigBlock{patterns: pats, source: source}
			}
			continue
		}
		if inMatch {
			continue
		}
		if cur == nil {
			// Directives before any Host block apply globally (like Host *).
			cur = &sshConfigBlock{patterns: []string{"*"}, source: source}
		}
		switch lkey {
		case "hostname":
			if cur.hostName == "" {
				cur.hostName = unquoteSSHValue(val)
			}
		case "user":
			if cur.user == "" {
				cur.user = unquoteSSHValue(val)
			}
		case "port":
			if cur.port == 0 {
				if p, err := strconv.Atoi(unquoteSSHValue(val)); err == nil && p > 0 && p <= 65535 {
					cur.port = p
				}
			}
		case "identityfile":
			if v := unquoteSSHValue(val); v != "" {
				cur.identityFiles = append(cur.identityFiles, v)
			}
		case "identitiesonly":
			if cur.identitiesOnly == nil {
				b := strings.EqualFold(unquoteSSHValue(val), "yes")
				cur.identitiesOnly = &b
			}
		case "proxyjump":
			if cur.proxyJump == "" {
				cur.proxyJump = unquoteSSHValue(val)
			}
		}
	}
	flush()
	return blocks
}

// splitSSHDirective splits "Key Value" or "Key=Value" (preserving
// quoted strings and stripping trailing inline comments outside quotes).
func splitSSHDirective(line string) (key, val string) {
	// Strip inline '#' comment outside double quotes.
	inQuote := false
	for i := 0; i < len(line); i++ {
		if line[i] == '"' {
			inQuote = !inQuote
		} else if line[i] == '#' && !inQuote {
			line = strings.TrimSpace(line[:i])
			break
		}
	}
	if line == "" {
		return "", ""
	}
	i := 0
	for i < len(line) && line[i] != ' ' && line[i] != '\t' && line[i] != '=' {
		i++
	}
	key = line[:i]
	rest := strings.TrimSpace(line[i:])
	if strings.HasPrefix(rest, "=") {
		rest = strings.TrimSpace(rest[1:])
	}
	return key, rest
}

// splitSSHTokens splits whitespace-separated tokens honoring double quotes.
func splitSSHTokens(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	hasToken := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
			hasToken = true
		case (ch == ' ' || ch == '\t') && !inQuote:
			if hasToken {
				out = append(out, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if hasToken {
		out = append(out, cur.String())
	}
	return out
}

func unquoteSSHValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// expandSSHPath expands ~/ paths and resolves relative key paths
// against sshDir (falling back to home dir).
func expandSSHPath(p, sshDir string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	home := filepath.Dir(sshDir)
	if h, err := os.UserHomeDir(); err == nil && h != "" && sshDir == filepath.Join(h, ".ssh") {
		home = h
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	inSSH := filepath.Join(sshDir, p)
	if _, err := os.Stat(inSSH); err == nil {
		return inSSH
	}
	return filepath.Join(home, p)
}

func expandIncludePath(p, sshDir string) string {
	if strings.HasPrefix(p, "~/") {
		home := filepath.Dir(sshDir)
		if h, err := os.UserHomeDir(); err == nil && h != "" && sshDir == filepath.Join(h, ".ssh") {
			home = h
		}
		return filepath.Join(home, p[2:])
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(sshDir, p)
}

// listSSHKeys scans sshDir for private SSH key files (OpenSSH, RSA, EC,
// DSA, PKCS8 PEM headers) and returns their sorted base filenames.
func listSSHKeys(sshDir string) []string {
	entries, err := os.ReadDir(sshDir)
	if err != nil {
		return nil
	}
	skipExact := map[string]bool{
		"config":           true,
		lnnSSHConfigName:   true,
		"known_hosts":      true,
		"known_hosts.old":  true,
		"authorized_keys":  true,
		"authorized_keys2": true,
		"environment":      true,
		"rc":               true,
	}
	var keys []string
	for _, de := range entries {
		name := de.Name()
		if skipExact[name] || strings.HasSuffix(name, ".pub") || strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(sshDir, name)
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			continue
		}
		if looksLikePrivateKey(full) {
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	return keys
}

// looksLikePrivateKey peeks at the beginning of a file to detect
// standard PEM / OpenSSH private key headers.
func looksLikePrivateKey(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 96)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	head := buf[:n]
	return bytes.Contains(head, []byte("-----BEGIN ")) && bytes.Contains(head, []byte("PRIVATE KEY"))
}

// formatSSHHostBlock formats an sshHostEntry as a standard OpenSSH Host
// stanza for ~/.ssh/lnn_config. Passwords are never persisted on disk.
func formatSSHHostBlock(e sshHostEntry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Host %s\n", formatSSHToken(e.Name))
	if e.HostName != "" {
		fmt.Fprintf(&b, "    HostName %s\n", formatSSHToken(e.HostName))
	}
	if e.User != "" {
		fmt.Fprintf(&b, "    User %s\n", formatSSHToken(e.User))
	}
	if e.Port > 0 && e.Port != 22 {
		fmt.Fprintf(&b, "    Port %d\n", e.Port)
	}
	for _, idf := range e.IdentityFiles {
		if idf != "" {
			fmt.Fprintf(&b, "    IdentityFile %s\n", formatSSHToken(idf))
		}
	}
	if e.IdentitiesOnly {
		b.WriteString("    IdentitiesOnly yes\n")
	}
	if e.ProxyJump != "" {
		fmt.Fprintf(&b, "    ProxyJump %s\n", formatSSHToken(e.ProxyJump))
	}
	return b.String()
}

func formatSSHToken(s string) string {
	if strings.ContainsAny(s, " \t\"") {
		return fmt.Sprintf("%q", s)
	}
	return s
}

// saveSSHHost writes or updates an entry in <sshDir>/lnn_config with
// mode 0600 (creating sshDir 0700 if needed). If a Host block with the
// same alias already exists in lnn_config, it is replaced cleanly.
func saveSSHHost(sshDir string, entry sshHostEntry) error {
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		return fmt.Errorf("connection name is required")
	}
	if strings.ContainsAny(name, " \t\r\n*?") {
		return fmt.Errorf("invalid connection name %q", name)
	}
	entry.Name = name
	if entry.HostName == "" {
		entry.HostName = name
	}
	if entry.Port <= 0 {
		entry.Port = 22
	}

	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return err
	}

	cfgPath := filepath.Join(sshDir, lnnSSHConfigName)
	newBlock := formatSSHHostBlock(entry)

	var out strings.Builder
	existing, err := os.ReadFile(cfgPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	replaced := false
	if len(existing) > 0 {
		lines := strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n")
		skipping := false
		for i, ln := range lines {
			trimmed := strings.TrimSpace(ln)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				key, val := splitSSHDirective(trimmed)
				if strings.EqualFold(key, "host") {
					pats := splitSSHTokens(val)
					if len(pats) == 1 && pats[0] == entry.Name {
						if !replaced {
							out.WriteString(newBlock)
							replaced = true
						}
						skipping = true
						continue
					}
					skipping = false
				} else if strings.EqualFold(key, "match") {
					skipping = false
				}
			}
			if skipping {
				continue
			}
			// Preserve original lines except trailing empty line after final newline.
			if i == len(lines)-1 && ln == "" {
				continue
			}
			out.WriteString(ln)
			out.WriteByte('\n')
		}
	}

	if !replaced {
		if out.Len() == 0 {
			out.WriteString("# Managed by LN Navigator (lnn)\n\n")
		} else if !strings.HasSuffix(out.String(), "\n\n") {
			out.WriteByte('\n')
		}
		out.WriteString(newBlock)
	}

	tmpPath := cfgPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(out.String()), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// parseQuickHostSpec parses a Host/IP field that may optionally include
// user@ and/or :port (e.g. "admin@10.0.0.5:2222" or "[::1]:2222").
func parseQuickHostSpec(raw, fallbackUser string, fallbackPort int) (host, usr string, port int) {
	s := strings.TrimSpace(raw)
	usr = strings.TrimSpace(fallbackUser)
	port = fallbackPort
	if port <= 0 {
		port = 22
	}

	if at := strings.LastIndex(s, "@"); at > 0 {
		if usr == "" || usr == currentOSUser() {
			usr = s[:at]
		}
		s = s[at+1:]
	}

	// Handle bracketed IPv6 "[::1]:2222" or "[::1]".
	if strings.HasPrefix(s, "[") {
		if closeIdx := strings.Index(s, "]"); closeIdx > 1 {
			host = s[1:closeIdx]
			rest := s[closeIdx+1:]
			if strings.HasPrefix(rest, ":") {
				if p, err := strconv.Atoi(rest[1:]); err == nil && p > 0 && p <= 65535 {
					port = p
				}
			}
			return host, usr, port
		}
	}

	// Single colon indicates host:port (multiple colons = bare IPv6 address).
	if strings.Count(s, ":") == 1 {
		idx := strings.IndexByte(s, ':')
		if p, err := strconv.Atoi(s[idx+1:]); err == nil && p > 0 && p <= 65535 {
			host = s[:idx]
			port = p
			return host, usr, port
		}
	}
	return s, usr, port
}
