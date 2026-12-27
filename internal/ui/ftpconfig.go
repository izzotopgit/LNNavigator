package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zalando/go-keyring"
)

const (
	ftpConfigFileName = "ftp.json"
	ftpKeyringService = "lnn-ftp"

	ftpTLSPlain    = "plain"
	ftpTLSExplicit = "explicit"
	ftpTLSImplicit = "implicit"
)

var ftpTLSModes = []string{ftpTLSPlain, ftpTLSExplicit, ftpTLSImplicit}

func normalizeFTPTLSMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "explicit", "ftpes", "tls", "starttls":
		return ftpTLSExplicit
	case "implicit", "ftps":
		return ftpTLSImplicit
	default:
		return ftpTLSPlain
	}
}

func ftpTLSModeLabel(mode string) string {
	switch normalizeFTPTLSMode(mode) {
	case ftpTLSExplicit:
		return "Explicit TLS (FTPS)"
	case ftpTLSImplicit:
		return "Implicit TLS (FTPS)"
	default:
		return "Plain (FTP)"
	}
}

func defaultFTPPort(tlsMode string) int {
	if normalizeFTPTLSMode(tlsMode) == ftpTLSImplicit {
		return 990
	}
	return 21
}

func isAnonymousFTPUser(username string) bool {
	u := strings.ToLower(strings.TrimSpace(username))
	return u == "" || u == "anonymous" || u == "ftp"
}

// ftpHostEntry stores non-secret FTP/FTPS bookmark metadata in
// ~/.config/lnn/ftp.json (mode 0600). Passwords are NEVER written to
// disk — they live strictly in the host OS keyring.
type ftpHostEntry struct {
	Name          string `json:"name"`
	Host          string `json:"host"`
	Port          int    `json:"port,omitempty"`
	TLSMode       string `json:"tls_mode,omitempty"`
	SkipTLSVerify bool   `json:"skip_tls_verify,omitempty"`
	Username      string `json:"username,omitempty"`
	RemotePath    string `json:"remote_path,omitempty"`
}

// osFTPKeyringStore stores FTP passwords strictly in the host OS keyring
// under the "lnn-ftp" service via github.com/zalando/go-keyring.
type osFTPKeyringStore struct{}

func (osFTPKeyringStore) Get(key string) (string, error) {
	return keyring.Get(ftpKeyringService, key)
}

func (osFTPKeyringStore) Set(key, password string) error {
	return keyring.Set(ftpKeyringService, key, password)
}

func (osFTPKeyringStore) Delete(key string) error {
	return keyring.Delete(ftpKeyringService, key)
}

func (osFTPKeyringStore) BackendName() string {
	switch runtime.GOOS {
	case "darwin":
		return "Keychain"
	case "linux":
		return "Secret Service"
	default:
		return "OS Keyring"
	}
}

var defaultFTPCredStore smbCredStore = osFTPKeyringStore{}

// ftpCredKey builds a deterministic keyring account key for an FTP
// user@host:port tuple.
func ftpCredKey(host string, port int, username string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	u := strings.TrimSpace(username)
	if port <= 0 {
		port = 21
	}
	return fmt.Sprintf("%s@%s:%d", u, h, port)
}

type ftpConfigFile struct {
	Hosts []ftpHostEntry `json:"hosts"`
}

// loadFTPHosts reads saved FTP bookmark metadata from <configDir>/ftp.json.
func loadFTPHosts(configDir string) []ftpHostEntry {
	if configDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(configDir, ftpConfigFileName))
	if err != nil {
		return nil
	}
	var cfg ftpConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	out := make([]ftpHostEntry, 0, len(cfg.Hosts))
	for _, h := range cfg.Hosts {
		h.Host = strings.TrimSpace(h.Host)
		if h.Host == "" {
			continue
		}
		h.Name = strings.TrimSpace(h.Name)
		if h.Name == "" {
			h.Name = h.Host
		}
		h.TLSMode = normalizeFTPTLSMode(h.TLSMode)
		if h.Port <= 0 {
			h.Port = defaultFTPPort(h.TLSMode)
		}
		h.Username = strings.TrimSpace(h.Username)
		h.RemotePath = strings.TrimSpace(h.RemotePath)
		out = append(out, h)
	}
	return out
}

// findFTPHost looks up a saved FTP bookmark matching any candidate name or host.
func findFTPHost(configDir string, candidates ...string) (ftpHostEntry, bool) {
	hosts := loadFTPHosts(configDir)
	for _, cand := range candidates {
		c := strings.TrimSpace(cand)
		if c == "" {
			continue
		}
		for _, h := range hosts {
			if strings.EqualFold(h.Name, c) || strings.EqualFold(h.Host, c) {
				return h, true
			}
		}
	}
	return ftpHostEntry{}, false
}

// saveFTPHost atomically writes or updates a non-secret FTP bookmark
// entry in <configDir>/ftp.json (mode 0600, dir 0700).
func saveFTPHost(configDir string, entry ftpHostEntry) error {
	entry.Host = strings.TrimSpace(entry.Host)
	if entry.Host == "" {
		return errors.New("FTP host is required")
	}
	entry.Name = strings.TrimSpace(entry.Name)
	if entry.Name == "" {
		entry.Name = entry.Host
	}
	entry.TLSMode = normalizeFTPTLSMode(entry.TLSMode)
	if entry.Port <= 0 {
		entry.Port = defaultFTPPort(entry.TLSMode)
	}
	entry.Username = strings.TrimSpace(entry.Username)
	entry.RemotePath = strings.TrimSpace(entry.RemotePath)

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}

	hosts := loadFTPHosts(configDir)
	replaced := false
	for i, existing := range hosts {
		sameName := strings.EqualFold(existing.Name, entry.Name)
		sameTarget := strings.EqualFold(existing.Host, entry.Host) &&
			existing.Port == entry.Port &&
			strings.EqualFold(existing.Username, entry.Username)
		if sameName || sameTarget {
			hosts[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		hosts = append(hosts, entry)
	}

	data, err := json.MarshalIndent(ftpConfigFile{Hosts: hosts}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	cfgPath := filepath.Join(configDir, ftpConfigFileName)
	tmpPath := cfgPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// lookupSavedFTPCreds loads saved metadata from ftp.json and fetches the
// matching password from the OS keyring (if present).
func lookupSavedFTPCreds(configDir string, store smbCredStore, candidates ...string) (entry ftpHostEntry, password string, found bool) {
	entry, ok := findFTPHost(configDir, candidates...)
	if !ok {
		return ftpHostEntry{}, "", false
	}
	if store == nil {
		store = defaultFTPCredStore
	}
	if !isAnonymousFTPUser(entry.Username) {
		if pw, err := store.Get(ftpCredKey(entry.Host, entry.Port, entry.Username)); err == nil {
			return entry, pw, true
		}
	}
	return entry, "", true
}

// persistFTPCreds saves non-secret host metadata to ftp.json and stores
// non-anonymous passwords strictly in the OS keyring. Never writes
// passwords to disk.
func persistFTPCreds(configDir string, store smbCredStore, entry ftpHostEntry, password string) error {
	if store == nil {
		store = defaultFTPCredStore
	}
	entry.TLSMode = normalizeFTPTLSMode(entry.TLSMode)
	if entry.Port <= 0 {
		entry.Port = defaultFTPPort(entry.TLSMode)
	}
	if !isAnonymousFTPUser(entry.Username) && password != "" {
		key := ftpCredKey(entry.Host, entry.Port, entry.Username)
		if err := store.Set(key, password); err != nil {
			return formatKeyringError(err)
		}
	}
	return saveFTPHost(configDir, entry)
}
