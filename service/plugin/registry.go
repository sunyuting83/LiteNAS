package plugin

import (
	"LiteNAS/database"
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Standard LiteNAS plugin runtime paths.
	DefaultPluginsDir = "/var/lib/litenas/plugins"
	DefaultSocketsDir = "/var/run/litenas"
	DefaultLogsDir    = "/var/log/litenas/plugins"

	// Default market endpoints and token cache TTL.
	DefaultMirrorURL   = "https://raw.githubusercontent.com/LiteNAS/registry/main"
	DefaultMgmtURL     = "https://market.litenas.org"
	DefaultDevTokenTTL = 24 * time.Hour

	// Keys stored in SQLite system_settings.
	SettingMarketMirrorURL    = "market_mirror_url"
	SettingMarketMgmtURL      = "market_mgmt_url"
	SettingDevToken           = "dev_token"
	SettingDevTokenVerifiedAt = "dev_token_verified_at"

	// Size caps for downloads and tar extraction (defends against gzip bombs / exhaustion).
	MaxDownloadBytes       int64 = 256 << 20 // 256 MiB
	MaxExtractedFileBytes  int64 = 256 << 20 // 256 MiB
	MaxExtractedTotalBytes int64 = 512 << 20 // 512 MiB
)

var (
	// ErrMgmtUnreachable indicates the remote management server could not be reached.
	ErrMgmtUnreachable = errors.New("unable to reach management server")
	// ErrDevTokenInvalid indicates the developer token was rejected by the management server.
	ErrDevTokenInvalid = errors.New("invalid developer token")
	// ErrSHA256Mismatch indicates a downloaded archive failed integrity verification.
	ErrSHA256Mismatch = errors.New("SHA256 checksum mismatch")
)

// MarketSettings holds the market configuration stored in SQLite system_settings.
type MarketSettings struct {
	MirrorURL          string `json:"mirror_url"`
	MgmtURL            string `json:"mgmt_url"`
	DevToken           string `json:"-"`
	HasDevToken        bool   `json:"has_dev_token"`
	DevTokenVerifiedAt string `json:"dev_token_verified_at"`
	DevMode            bool   `json:"dev_mode"`
}

// Manifest represents a plugin package's manifest.json schema.
type Manifest struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Description string            `json:"description"`
	Arch        []string          `json:"arch"`
	Entrypoint  string            `json:"entrypoint"`
	Permissions []string          `json:"permissions"`
	UIRoute     *database.UIRoute `json:"ui_route,omitempty"`
}

// RegistryArtifact describes a downloadable package archive for a CPU architecture.
type RegistryArtifact struct {
	Path   string `json:"path,omitempty"`
	URL    string `json:"url,omitempty"`
	SHA256 string `json:"sha256"`
}

// RegistryEntry represents a single plugin listing in registry.json.
type RegistryEntry struct {
	ID          string                      `json:"id"`
	Name        string                      `json:"name"`
	Version     string                      `json:"version"`
	Description string                      `json:"description"`
	Arch        []string                    `json:"arch"`
	Entrypoint  string                      `json:"entrypoint,omitempty"`
	Permissions []string                    `json:"permissions"`
	UIRoute     *database.UIRoute           `json:"ui_route,omitempty"`
	Downloads   map[string]RegistryArtifact `json:"downloads,omitempty"`
	PackagePath string                      `json:"package_path,omitempty"`
	SHA256      string                      `json:"sha256,omitempty"`
}

// Registry represents the remote registry.json index.
type Registry struct {
	Version string          `json:"version"`
	Plugins []RegistryEntry `json:"plugins"`
}

// RegistryClient handles remote management server probing, registry fetching,
// mirror URL resolution, SHA256-verified downloads, and dev token validation.
type RegistryClient struct {
	HTTPClient *http.Client
}

// NewRegistryClient creates a RegistryClient with sensible default timeouts.
func NewRegistryClient() *RegistryClient {
	return &RegistryClient{
		HTTPClient: &http.Client{Timeout: 60 * time.Second},
	}
}

func (c *RegistryClient) client() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// ValidateHTTPURL ensures rawURL uses http or https with a non-empty host.
func ValidateHTTPURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("URL cannot be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", trimmed, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q: must be http or https", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("URL %q is missing host", trimmed)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// LoadMarketSettings reads market settings from SQLite system_settings with defaults.
func LoadMarketSettings() MarketSettings {
	mirror := DefaultMirrorURL
	if v, ok, err := database.GetSystemSetting(SettingMarketMirrorURL); err == nil && ok && strings.TrimSpace(v) != "" {
		mirror = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	mgmt := DefaultMgmtURL
	if v, ok, err := database.GetSystemSetting(SettingMarketMgmtURL); err == nil && ok && strings.TrimSpace(v) != "" {
		mgmt = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	var devToken, verifiedAt string
	if v, ok, err := database.GetSystemSetting(SettingDevToken); err == nil && ok {
		devToken = strings.TrimSpace(v)
	}
	if v, ok, err := database.GetSystemSetting(SettingDevTokenVerifiedAt); err == nil && ok {
		verifiedAt = strings.TrimSpace(v)
	}
	return MarketSettings{
		MirrorURL:          mirror,
		MgmtURL:            mgmt,
		DevToken:           devToken,
		HasDevToken:        devToken != "",
		DevTokenVerifiedAt: verifiedAt,
		DevMode:            os.Getenv("LITENAS_DEV_MODE") == "1",
	}
}

// FetchRegistry fetches registry.json from mgmtURL and filters entries by arch.
// Returns ErrMgmtUnreachable if the management server cannot be reached or returns 5xx.
func (c *RegistryClient) FetchRegistry(ctx context.Context, mgmtURL, arch string) (*Registry, error) {
	base, err := ValidateHTTPURL(mgmtURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	endpoint := base + "/registry.json"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("%w: HTTP %d", ErrMgmtUnreachable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch registry failed: HTTP %d", resp.StatusCode)
	}

	var reg Registry
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&reg); err != nil {
		return nil, fmt.Errorf("decode registry.json: %w", err)
	}

	if arch != "" {
		filtered := make([]RegistryEntry, 0, len(reg.Plugins))
		for _, p := range reg.Plugins {
			if supportsArch(p.Arch, arch) {
				filtered = append(filtered, p)
			}
		}
		reg.Plugins = filtered
	}
	return &reg, nil
}

// VerifyDevToken verifies a developer token against the management server.
// Returns ErrMgmtUnreachable on network/5xx errors and ErrDevTokenInvalid on 401/403/4xx.
func (c *RegistryClient) VerifyDevToken(ctx context.Context, mgmtURL, token string) error {
	trimmedToken := strings.TrimSpace(token)
	if trimmedToken == "" {
		return ErrDevTokenInvalid
	}
	base, err := ValidateHTTPURL(mgmtURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/api/dev/verify", nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}
	req.Header.Set("Authorization", "Bearer "+trimmedToken)

	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMgmtUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout {
		return fmt.Errorf("%w: HTTP %d", ErrMgmtUnreachable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", ErrDevTokenInvalid, resp.StatusCode)
	}
	return nil
}

// ResolveArtifact resolves the download URL and expected SHA256 for arch using mirrorURL.
func (e *RegistryEntry) ResolveArtifact(mirrorURL, arch string) (downloadURL string, expectedSHA256 string, err error) {
	if e == nil {
		return "", "", errors.New("registry entry is nil")
	}
	baseMirror, err := ValidateHTTPURL(mirrorURL)
	if err != nil {
		return "", "", fmt.Errorf("invalid mirror URL: %w", err)
	}

	var art RegistryArtifact
	if e.Downloads != nil {
		if found, ok := e.Downloads[arch]; ok {
			art = found
		}
	}
	if art.SHA256 == "" && art.Path == "" && art.URL == "" {
		art.Path = e.PackagePath
		art.SHA256 = e.SHA256
	}

	if strings.TrimSpace(art.SHA256) == "" {
		return "", "", fmt.Errorf("plugin %q missing SHA256 checksum for arch %q", e.ID, arch)
	}
	if _, err := normalizeSHA256(art.SHA256); err != nil {
		return "", "", fmt.Errorf("plugin %q has invalid SHA256 checksum: %w", e.ID, err)
	}

	if strings.TrimSpace(art.Path) != "" {
		rel := strings.TrimLeft(strings.TrimSpace(art.Path), "/")
		if strings.Contains(rel, "..") {
			return "", "", fmt.Errorf("plugin %q has unsafe artifact path %q", e.ID, art.Path)
		}
		downloadURL = baseMirror + "/" + rel
	} else if strings.TrimSpace(art.URL) != "" {
		validated, err := ValidateHTTPURL(art.URL)
		if err != nil {
			return "", "", fmt.Errorf("plugin %q has invalid artifact URL: %w", e.ID, err)
		}
		downloadURL = validated
	} else {
		return "", "", fmt.Errorf("plugin %q has no download source for arch %q", e.ID, arch)
	}

	return downloadURL, strings.ToLower(strings.TrimSpace(art.SHA256)), nil
}

// DownloadAndVerify downloads downloadURL to dstPath while verifying SHA256 strictly.
// On any error or checksum mismatch, dstPath is removed before returning.
func (c *RegistryClient) DownloadAndVerify(ctx context.Context, downloadURL, expectedSHA256, dstPath string) error {
	wantHex, err := normalizeSHA256(expectedSHA256)
	if err != nil {
		return err
	}
	if _, err := ValidateHTTPURL(downloadURL); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create download request: %w", err)
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("download archive: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download archive failed: HTTP %d", resp.StatusCode)
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return fmt.Errorf("create download dir: %w", err)
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create archive file: %w", err)
	}

	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(dstPath)
	}

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, MaxDownloadBytes+1)
	written, err := io.Copy(io.MultiWriter(f, hasher), limited)
	if err != nil {
		cleanup()
		return fmt.Errorf("write archive: %w", err)
	}
	if written > MaxDownloadBytes {
		cleanup()
		return fmt.Errorf("archive exceeds max allowed size (%d bytes)", MaxDownloadBytes)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dstPath)
		return fmt.Errorf("close archive: %w", err)
	}

	gotHex := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotHex), []byte(wantHex)) != 1 {
		_ = os.Remove(dstPath)
		return fmt.Errorf("%w: expected %s, got %s", ErrSHA256Mismatch, wantHex, gotHex)
	}
	return nil
}

// ValidateManifest validates manifest.json fields, entrypoint path safety, architecture, and permissions.
func ValidateManifest(m *Manifest, currentArch string) error {
	if m == nil {
		return errors.New("manifest is nil")
	}
	if err := ValidatePluginID(m.ID); err != nil {
		return err
	}
	if strings.TrimSpace(m.Name) == "" {
		return errors.New("manifest name cannot be empty")
	}
	if strings.TrimSpace(m.Version) == "" {
		return errors.New("manifest version cannot be empty")
	}
	if err := validateEntrypoint(m.Entrypoint); err != nil {
		return err
	}
	if currentArch != "" && len(m.Arch) > 0 && !supportsArch(m.Arch, currentArch) {
		return fmt.Errorf("plugin %q does not support architecture %q", m.ID, currentArch)
	}
	normalized, err := ValidatePermissions(m.Permissions)
	if err != nil {
		return err
	}
	m.Permissions = normalized

	if m.UIRoute != nil && m.UIRoute.Path != "" {
		if !strings.HasPrefix(m.UIRoute.Path, "/") || strings.Contains(m.UIRoute.Path, "..") || strings.ContainsAny(m.UIRoute.Path, "\r\n\x00") {
			return fmt.Errorf("invalid ui_route.path %q", m.UIRoute.Path)
		}
	}
	return nil
}

func validateEntrypoint(ep string) error {
	trimmed := strings.TrimSpace(ep)
	if trimmed == "" {
		return errors.New("manifest entrypoint cannot be empty")
	}
	if strings.ContainsAny(trimmed, "\\\x00\r\n") {
		return fmt.Errorf("invalid entrypoint %q", ep)
	}
	if strings.HasPrefix(trimmed, "/") || filepath.IsAbs(trimmed) {
		return fmt.Errorf("entrypoint %q must be a relative path", ep)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return fmt.Errorf("entrypoint %q must not contain traversal segments", ep)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(trimmed))
	if !strings.HasPrefix(clean, "bin/") || clean == "bin/" {
		return fmt.Errorf("entrypoint %q must reside under bin/", ep)
	}
	return nil
}

// ExtractTarGz safely extracts a .tar.gz archive into targetDir with strict Zip Slip protection.
// It rejects absolute paths, ".." traversal, symlinks, hardlinks, device nodes, and oversized files.
func ExtractTarGz(archivePath, targetDir string) error {
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("resolve target dir: %w", err)
	}
	if err := os.MkdirAll(absTarget, 0755); err != nil {
		return fmt.Errorf("create target dir: %w", err)
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	var totalWritten int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}

		destPath, err := safeTarDest(absTarget, hdr.Name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destPath, 0755); err != nil {
				return fmt.Errorf("create dir %s: %w", hdr.Name, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > MaxExtractedFileBytes {
				return fmt.Errorf("archive entry %q exceeds max file size", hdr.Name)
			}
			if totalWritten+hdr.Size > MaxExtractedTotalBytes {
				return fmt.Errorf("archive exceeds max total extracted size (%d bytes)", MaxExtractedTotalBytes)
			}
			if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
				return fmt.Errorf("create parent dir for %s: %w", hdr.Name, err)
			}

			perm := os.FileMode(hdr.Mode) & 0755
			if perm == 0 {
				perm = 0644
			}
			out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return fmt.Errorf("create file %s: %w", hdr.Name, err)
			}
			n, err := io.Copy(out, io.LimitReader(tr, MaxExtractedFileBytes+1))
			closeErr := out.Close()
			if err != nil {
				return fmt.Errorf("extract file %s: %w", hdr.Name, err)
			}
			if closeErr != nil {
				return fmt.Errorf("close file %s: %w", hdr.Name, closeErr)
			}
			if n > MaxExtractedFileBytes {
				return fmt.Errorf("archive entry %q exceeded max file size during extraction", hdr.Name)
			}
			totalWritten += n
			if totalWritten > MaxExtractedTotalBytes {
				return fmt.Errorf("archive exceeded max total extracted size")
			}
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive entry %q uses disallowed link type", hdr.Name)
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			// Handled internally by tar.Reader; skip if surfaced.
			continue
		default:
			return fmt.Errorf("archive entry %q uses unsupported file type %d", hdr.Name, hdr.Typeflag)
		}
	}

	return nil
}

func safeTarDest(absTarget, entryName string) (string, error) {
	if entryName == "" || strings.ContainsRune(entryName, '\x00') {
		return "", fmt.Errorf("unsafe archive entry name %q", entryName)
	}
	if strings.ContainsRune(entryName, '\\') {
		return "", fmt.Errorf("unsafe archive entry path separator in %q", entryName)
	}
	if strings.HasPrefix(entryName, "/") || filepath.IsAbs(entryName) {
		return "", fmt.Errorf("absolute path not allowed in archive: %q", entryName)
	}
	for _, seg := range strings.Split(entryName, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path traversal not allowed in archive: %q", entryName)
		}
	}

	clean := filepath.Clean(filepath.FromSlash(entryName))
	if clean == "." {
		return absTarget, nil
	}
	dest := filepath.Join(absTarget, clean)
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return "", fmt.Errorf("resolve archive destination %q: %w", entryName, err)
	}
	if absDest != absTarget && !strings.HasPrefix(absDest, absTarget+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q escapes target directory", entryName)
	}
	return absDest, nil
}

// InstallFromArchive extracts archivePath into a staging directory inside pluginsDir,
// validates manifest.json and entrypoint permissions, atomically moves it into
// <pluginsDir>/<id>, and preserves existing <pluginsDir>/<id>/data/ on upgrades.
func InstallFromArchive(pluginsDir, archivePath, expectedID, currentArch string) (*Manifest, error) {
	if err := os.MkdirAll(pluginsDir, 0755); err != nil {
		return nil, fmt.Errorf("create plugins dir: %w", err)
	}

	stagingDir, err := os.MkdirTemp(pluginsDir, ".staging-*")
	if err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	if err := ExtractTarGz(archivePath, stagingDir); err != nil {
		return nil, err
	}

	manifestBytes, err := os.ReadFile(filepath.Join(stagingDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}

	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if err := ValidateManifest(&manifest, currentArch); err != nil {
		return nil, err
	}
	if expectedID != "" && manifest.ID != expectedID {
		return nil, fmt.Errorf("manifest id %q does not match expected plugin id %q", manifest.ID, expectedID)
	}

	binPath := filepath.Join(stagingDir, filepath.FromSlash(manifest.Entrypoint))
	info, err := os.Stat(binPath)
	if err != nil {
		return nil, fmt.Errorf("entrypoint %q not found in package: %w", manifest.Entrypoint, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("entrypoint %q is not a regular file", manifest.Entrypoint)
	}
	if err := os.Chmod(binPath, 0755); err != nil {
		return nil, fmt.Errorf("chmod entrypoint %q: %w", manifest.Entrypoint, err)
	}

	targetDir := filepath.Join(pluginsDir, manifest.ID)
	dataDir := filepath.Join(targetDir, "data")
	stagingDataDir := filepath.Join(stagingDir, "data")

	// Atomic-ish swap while preserving existing data/ directory on upgrades.
	var backupDir string
	hadExisting := false
	if _, err := os.Stat(targetDir); err == nil {
		hadExisting = true
		backupDir, err = os.MkdirTemp(pluginsDir, ".backup-"+manifest.ID+"-*")
		if err != nil {
			return nil, fmt.Errorf("create backup dir: %w", err)
		}
		_ = os.Remove(backupDir) // rename targetDir onto backupDir path
		if err := os.Rename(targetDir, backupDir); err != nil {
			return nil, fmt.Errorf("backup existing plugin dir: %w", err)
		}
	}

	if err := os.Rename(stagingDir, targetDir); err != nil {
		if hadExisting && backupDir != "" {
			_ = os.Rename(backupDir, targetDir)
		}
		return nil, fmt.Errorf("activate plugin dir: %w", err)
	}

	if hadExisting && backupDir != "" {
		oldDataDir := filepath.Join(backupDir, "data")
		if info, err := os.Stat(oldDataDir); err == nil && info.IsDir() {
			_ = os.RemoveAll(dataDir)
			if err := os.Rename(oldDataDir, dataDir); err != nil {
				return nil, fmt.Errorf("preserve plugin data dir: %w", err)
			}
		}
		_ = os.RemoveAll(backupDir)
	}

	if _, err := os.Stat(stagingDataDir); err == nil {
		// stagingDir was renamed to targetDir; keep existing dataDir ready.
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("create plugin data dir: %w", err)
	}

	return &manifest, nil
}

func supportsArch(supported []string, arch string) bool {
	if len(supported) == 0 {
		return true
	}
	for _, a := range supported {
		if strings.EqualFold(strings.TrimSpace(a), arch) {
			return true
		}
	}
	return false
}

func normalizeSHA256(s string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(s))
	if len(trimmed) != 64 {
		return "", errors.New("SHA256 checksum must be 64 hex characters")
	}
	if _, err := hex.DecodeString(trimmed); err != nil {
		return "", fmt.Errorf("SHA256 checksum is not valid hex: %w", err)
	}
	return trimmed, nil
}
