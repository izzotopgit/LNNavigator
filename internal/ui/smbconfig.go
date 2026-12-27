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
	smbConfigFileName = "smb.json"
	smbKeyringService = "lnn-smb"
)

// smbHostEntry stores non-secret SMB connection metadata in
// ~/.config/lnn/smb.json (mode 0600). Passwords are NEVER serialized
// to disk — they live exclusively in the OS keyring (macOS Keychain or
// Linux D-Bus Secret Service).
type smbHostEntry struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port,omitempty"`
	Share    string `json:"share,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Username string `json:"username,omitempty"`
}

// smbCredStore abstracts the OS secret store (macOS Keychain / Linux
// D-Bus Secret Service) so credential persistence is strictly backed by
// the OS keyring in production and cleanly injectable in tests.
type smbCredStore interface {
	Get(key string) (string, error)
	Set(key, password string) error
	Delete(key string) error
	BackendName() string
}

// osKeyringStore stores SMB passwords strictly in the host OS keyring
// via github.com/zalando/go-keyring (CGO-free: /usr/bin/security on
// macOS, D-Bus org.freedesktop.secrets Secret Service on Linux).
type osKeyringStore struct{}

func (osKeyringStore) Get(key string) (string, error) {
	return keyring.Get(smbKeyringService, key)
}

func (osKeyringStore) Set(key, password string) error {
	return keyring.Set(smbKeyringService, key, password)
}

func (osKeyringStore) Delete(key string) error {
	return keyring.Delete(smbKeyringService, key)
}

func (osKeyringStore) BackendName() string {
	switch runtime.GOOS {
	case "darwin":
		return "Keychain"
	case "linux":
		return "Secret Service"
	default:
		return "OS Keyring"
	}
}

var defaultSMBCredStore smbCredStore = osKeyringStore{}

// defaultLNNConfigDir returns the per-user lnn configuration directory
// (~/.config/lnn on Linux, ~/Library/Application Support/lnn on macOS).
func defaultLNNConfigDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "lnn")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "lnn")
	}
	return ".lnn"
}

// smbCredKey builds a deterministic, case-normalized keyring account key
// for an SMB host/domain/username tuple.
func smbCredKey(host, domain, username string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	d := strings.ToLower(strings.TrimSpace(domain))
	u := strings.ToLower(strings.TrimSpace(username))
	if d != "" {
		return fmt.Sprintf("%s\\%s@%s", d, u, h)
	}
	return fmt.Sprintf("%s@%s", u, h)
}

// formatKeyringError wraps OS keyring failures with an actionable hint
// without ever falling back to plaintext files on disk.
func formatKeyringError(err error) error {
	if err == nil {
		return nil
	}
	switch runtime.GOOS {
	case "linux":
		return fmt.Errorf("OS keyring (Secret Service) unavailable (%v) — start gnome-keyring-daemon or enable KeePassXC Secret Service", err)
	case "darwin":
		return fmt.Errorf("macOS Keychain unavailable (%v) — unlock your login keychain", err)
	default:
		return fmt.Errorf("OS keyring unavailable: %w", err)
	}
}

// isKeyringNotFound reports whether err indicates no saved secret exists
// for the requested key (distinct from keyring daemon unavailability).
func isKeyringNotFound(err error) bool {
	return errors.Is(err, keyring.ErrNotFound)
}

type smbConfigFile struct {
	Hosts []smbHostEntry `json:"hosts"`
}

// loadSMBHosts reads saved SMB bookmark metadata from <configDir>/smb.json.
func loadSMBHosts(configDir string) []smbHostEntry {
	if configDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(configDir, smbConfigFileName))
	if err != nil {
		return nil
	}
	var cfg smbConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	out := make([]smbHostEntry, 0, len(cfg.Hosts))
	for _, h := range cfg.Hosts {
		h.Host = strings.TrimSpace(h.Host)
		if h.Host == "" {
			continue
		}
		h.Name = strings.TrimSpace(h.Name)
		if h.Name == "" {
			h.Name = h.Host
		}
		if h.Port <= 0 {
			h.Port = 445
		}
		out = append(out, h)
	}
	return out
}

// findSMBHost looks up a saved SMB entry matching any of the candidate
// identifiers (e.g. IP, .local name, DNS name, or bookmark alias).
func findSMBHost(configDir string, candidates ...string) (smbHostEntry, bool) {
	hosts := loadSMBHosts(configDir)
	for _, cand := range candidates {
		c := strings.TrimSpace(cand)
		if c == "" {
			continue
		}
		for _, h := range hosts {
			if strings.EqualFold(h.Host, c) || strings.EqualFold(h.Name, c) {
				return h, true
			}
		}
	}
	return smbHostEntry{}, false
}

// saveSMBHost atomically writes or updates a non-secret SMB connection
// entry in <configDir>/smb.json (mode 0600, dir 0700).
func saveSMBHost(configDir string, entry smbHostEntry) error {
	entry.Host = strings.TrimSpace(entry.Host)
	if entry.Host == "" {
		return errors.New("SMB host is required")
	}
	entry.Name = strings.TrimSpace(entry.Name)
	if entry.Name == "" {
		entry.Name = entry.Host
	}
	if entry.Port <= 0 {
		entry.Port = 445
	}
	entry.Share = strings.Trim(strings.TrimSpace(entry.Share), "/\\")
	entry.Domain = strings.TrimSpace(entry.Domain)
	entry.Username = strings.TrimSpace(entry.Username)

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}

	hosts := loadSMBHosts(configDir)
	replaced := false
	for i, existing := range hosts {
		sameName := strings.EqualFold(existing.Name, entry.Name)
		sameTarget := strings.EqualFold(existing.Host, entry.Host) &&
			strings.EqualFold(existing.Share, entry.Share)
		if sameName || sameTarget {
			hosts[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		hosts = append(hosts, entry)
	}

	data, err := json.MarshalIndent(smbConfigFile{Hosts: hosts}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	cfgPath := filepath.Join(configDir, smbConfigFileName)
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

// lookupSavedSMBCreds loads saved metadata from smb.json and fetches the
// matching password from the OS keyring (if present).
func lookupSavedSMBCreds(configDir string, store smbCredStore, candidates ...string) (entry smbHostEntry, password string, found bool) {
	entry, ok := findSMBHost(configDir, candidates...)
	if !ok {
		return smbHostEntry{}, "", false
	}
	if store == nil {
		store = defaultSMBCredStore
	}
	if entry.Username != "" {
		if pw, err := store.Get(smbCredKey(entry.Host, entry.Domain, entry.Username)); err == nil {
			return entry, pw, true
		}
		// Also try matching candidate keys if host was saved under alias/IP.
		for _, c := range candidates {
			if c == "" || strings.EqualFold(c, entry.Host) {
				continue
			}
			if pw, err := store.Get(smbCredKey(c, entry.Domain, entry.Username)); err == nil {
				return entry, pw, true
			}
		}
	}
	return entry, "", true
}

// persistSMBCreds saves non-secret host metadata to smb.json and stores
// the password strictly in the OS keyring. Never writes passwords to disk.
func persistSMBCreds(configDir string, store smbCredStore, entry smbHostEntry, password string) error {
	if store == nil {
		store = defaultSMBCredStore
	}
	if entry.Username != "" && password != "" {
		key := smbCredKey(entry.Host, entry.Domain, entry.Username)
		if err := store.Set(key, password); err != nil {
			return formatKeyringError(err)
		}
	}
	return saveSMBHost(configDir, entry)
}
