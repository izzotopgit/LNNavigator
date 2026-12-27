package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zalando/go-keyring"
)

const (
	s3ConfigFileName = "s3.json"
	s3KeyringService = "lnn-s3"
	defaultS3Region  = "us-east-1"
)

// s3ProfileEntry stores non-secret S3 connection bookmark metadata in
// ~/.config/lnn/s3.json (mode 0600). Secret Access Keys are NEVER
// written to disk — they live strictly in the host OS keyring.
type s3ProfileEntry struct {
	Name          string `json:"name"`
	Endpoint      string `json:"endpoint"`
	Region        string `json:"region,omitempty"`
	Bucket        string `json:"bucket,omitempty"`
	Prefix        string `json:"prefix,omitempty"`
	AccessKeyID   string `json:"access_key_id,omitempty"`
	PathStyle     bool   `json:"path_style,omitempty"`
	SkipTLSVerify bool   `json:"skip_tls_verify,omitempty"`
}

// normalizeS3Endpoint ensures the endpoint has an http:// or https://
// scheme and no trailing slash.
func normalizeS3Endpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("S3 endpoint is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid S3 endpoint: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported S3 endpoint scheme %q (use http or https)", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("S3 endpoint host is required")
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func normalizeS3Region(region string) string {
	r := strings.TrimSpace(region)
	if r == "" {
		return defaultS3Region
	}
	return r
}

func defaultS3Alias(endpoint, bucket string) string {
	host := endpoint
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		host = u.Host
	}
	b := strings.Trim(strings.TrimSpace(bucket), "/")
	if b != "" {
		return b + "@" + host
	}
	return host
}

// osS3KeyringStore stores S3 secret access keys strictly in the host OS
// keyring under the "lnn-s3" service via github.com/zalando/go-keyring.
type osS3KeyringStore struct{}

func (osS3KeyringStore) Get(key string) (string, error) {
	return keyring.Get(s3KeyringService, key)
}

func (osS3KeyringStore) Set(key, secret string) error {
	return keyring.Set(s3KeyringService, key, secret)
}

func (osS3KeyringStore) Delete(key string) error {
	return keyring.Delete(s3KeyringService, key)
}

func (osS3KeyringStore) BackendName() string {
	switch runtime.GOOS {
	case "darwin":
		return "Keychain"
	case "linux":
		return "Secret Service"
	default:
		return "OS Keyring"
	}
}

var defaultS3CredStore smbCredStore = osS3KeyringStore{}

// s3CredKey builds a deterministic keyring account key for an S3
// accessKey@endpoint tuple.
func s3CredKey(endpoint, accessKeyID string) string {
	ep, err := normalizeS3Endpoint(endpoint)
	if err != nil {
		ep = strings.ToLower(strings.TrimSpace(endpoint))
	} else {
		ep = strings.ToLower(ep)
	}
	ak := strings.TrimSpace(accessKeyID)
	return fmt.Sprintf("%s@%s", ak, ep)
}

type s3ConfigFile struct {
	Profiles []s3ProfileEntry `json:"profiles"`
}

// loadS3Profiles reads saved S3 bookmark metadata from <configDir>/s3.json.
func loadS3Profiles(configDir string) []s3ProfileEntry {
	if configDir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(configDir, s3ConfigFileName))
	if err != nil {
		return nil
	}
	var cfg s3ConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	out := make([]s3ProfileEntry, 0, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		ep, err := normalizeS3Endpoint(p.Endpoint)
		if err != nil {
			continue
		}
		p.Endpoint = ep
		p.Region = normalizeS3Region(p.Region)
		p.Bucket = strings.Trim(strings.TrimSpace(p.Bucket), "/")
		p.Prefix = strings.TrimSpace(p.Prefix)
		p.AccessKeyID = strings.TrimSpace(p.AccessKeyID)
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			p.Name = defaultS3Alias(p.Endpoint, p.Bucket)
		}
		out = append(out, p)
	}
	return out
}

// findS3Profile looks up a saved S3 bookmark matching any candidate name or endpoint.
func findS3Profile(configDir string, candidates ...string) (s3ProfileEntry, bool) {
	profiles := loadS3Profiles(configDir)
	for _, cand := range candidates {
		c := strings.TrimSpace(cand)
		if c == "" {
			continue
		}
		for _, p := range profiles {
			if strings.EqualFold(p.Name, c) || strings.EqualFold(p.Endpoint, c) {
				return p, true
			}
		}
	}
	return s3ProfileEntry{}, false
}

// saveS3Profile atomically writes or updates a non-secret S3 profile
// entry in <configDir>/s3.json (mode 0600, dir 0700).
func saveS3Profile(configDir string, entry s3ProfileEntry) error {
	ep, err := normalizeS3Endpoint(entry.Endpoint)
	if err != nil {
		return err
	}
	entry.Endpoint = ep
	entry.Region = normalizeS3Region(entry.Region)
	entry.Bucket = strings.Trim(strings.TrimSpace(entry.Bucket), "/")
	entry.Prefix = strings.TrimSpace(entry.Prefix)
	entry.AccessKeyID = strings.TrimSpace(entry.AccessKeyID)
	entry.Name = strings.TrimSpace(entry.Name)
	if entry.Name == "" {
		entry.Name = defaultS3Alias(entry.Endpoint, entry.Bucket)
	}

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}

	profiles := loadS3Profiles(configDir)
	replaced := false
	for i, existing := range profiles {
		sameName := strings.EqualFold(existing.Name, entry.Name)
		sameTarget := strings.EqualFold(existing.Endpoint, entry.Endpoint) &&
			strings.EqualFold(existing.Bucket, entry.Bucket) &&
			strings.EqualFold(existing.AccessKeyID, entry.AccessKeyID)
		if sameName || sameTarget {
			profiles[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		profiles = append(profiles, entry)
	}

	data, err := json.MarshalIndent(s3ConfigFile{Profiles: profiles}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	cfgPath := filepath.Join(configDir, s3ConfigFileName)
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

// lookupSavedS3Secret fetches a saved S3 secret access key from the OS keyring.
func lookupSavedS3Secret(store smbCredStore, endpoint, accessKeyID string) (string, bool) {
	if strings.TrimSpace(accessKeyID) == "" {
		return "", false
	}
	if store == nil {
		store = defaultS3CredStore
	}
	sec, err := store.Get(s3CredKey(endpoint, accessKeyID))
	if err != nil || sec == "" {
		return "", false
	}
	return sec, true
}

// persistS3Creds saves non-secret profile metadata to s3.json and stores
// non-empty secret access keys strictly in the OS keyring. Never writes
// secret keys to disk.
func persistS3Creds(configDir string, store smbCredStore, entry s3ProfileEntry, secretKey string) error {
	if store == nil {
		store = defaultS3CredStore
	}
	ep, err := normalizeS3Endpoint(entry.Endpoint)
	if err != nil {
		return err
	}
	entry.Endpoint = ep
	if strings.TrimSpace(entry.AccessKeyID) != "" && secretKey != "" {
		if err := store.Set(s3CredKey(entry.Endpoint, entry.AccessKeyID), secretKey); err != nil {
			return formatKeyringError(err)
		}
	}
	return saveS3Profile(configDir, entry)
}
