package sharedriver

import (
	"LiteNAS/database"
	"LiteNAS/service/netdriver"
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"

	"gorm.io/gorm"
)

const (
	// DefaultGlobalDataRoot is the enforced root directory for all shared paths.
	DefaultGlobalDataRoot = "/mnt"
	// DefaultSmbConfPath is the main Samba configuration file.
	DefaultSmbConfPath = "/etc/samba/smb.conf"
	// DefaultSmbFragmentPath is the LiteNAS-managed Samba share fragment.
	DefaultSmbFragmentPath = "/etc/litenas/smb_shares.conf"
	// DefaultExportsDir is the drop-in directory for NFS exports.
	DefaultExportsDir = "/etc/exports.d"
	// DefaultNfsFragmentPath is the LiteNAS-managed NFS exports fragment.
	DefaultNfsFragmentPath = "/etc/exports.d/litenas.exports"

	defaultOSReleasePath = "/etc/os-release"
	defaultProcRoutePath = "/proc/net/route"
)

var (
	// ErrNoLANCIDR indicates no active physical IPv4 subnet could be auto-detected for NFS.
	ErrNoLANCIDR = errors.New("no active physical LAN IPv4 subnet detected for NFS export")

	usernameRegex = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,31}$`)

	reservedShareNames = map[string]bool{
		"global":   true,
		"homes":    true,
		"printers": true,
		"print$":   true,
		"ipc$":     true,
	}

	smbTemplate = template.Must(template.New("smb").Funcs(template.FuncMap{
		"join": strings.Join,
	}).Parse(`# Managed by LiteNAS - DO NOT EDIT MANUALLY
{{range .}}
[{{.ShareName}}]
    path = {{.Path}}
    browseable = {{if .Browseable}}yes{{else}}no{{end}}
    read only = {{if .SmbReadOnly}}yes{{else}}no{{end}}
    guest ok = {{if .GuestOK}}yes{{else}}no{{end}}
{{- if not .GuestOK}}
    valid users = {{join .AllowedUsers " "}}
{{- end}}
{{end}}`))

	nfsTemplate = template.Must(template.New("nfs").Parse(`# Managed by LiteNAS - DO NOT EDIT MANUALLY
{{range .}}"{{.Path}}" {{.NfsCIDR}}({{if .NfsReadOnly}}ro{{else}}rw{{end}},sync,no_subtree_check)
{{end}}`))
)

// ConflictKind describes the relationship between a candidate path and an existing share path.
type ConflictKind int

const (
	// ConflictNone means no path conflict exists.
	ConflictNone ConflictKind = iota
	// ConflictExact means an existing share uses the exact same physical path.
	ConflictExact
	// ConflictNested means the candidate path is a parent or child of an existing share path.
	ConflictNested
)

// PathConflict holds details about a conflicting share.
type PathConflict struct {
	Kind  ConflictKind
	Share database.Share
}

// ShareDriver defines the OS-specific service reload interface for Samba and NFS.
type ShareDriver interface {
	ReloadSamba() error
	ReloadNFS() error
}

// CommandRunner abstracts command execution (including stdin piping) for testability.
// Implementations must never pass sensitive values on CLI args or interpolate into a shell.
type CommandRunner interface {
	Run(name string, args ...string) error
	RunWithStdin(stdin string, name string, args ...string) error
	Output(name string, args ...string) ([]byte, error)
	LookPath(file string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s %s failed: %w (%s)", name, strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("%s %s failed: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func (execRunner) RunWithStdin(stdin string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// Never include stdin contents (e.g. passwords) in error messages.
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s %s failed: %w (%s)", name, strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("%s %s failed: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func (execRunner) Output(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

func (execRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// smbTemplateRow holds sanitized data for rendering a Samba share section.
type smbTemplateRow struct {
	ShareName    string
	Path         string
	Browseable   bool
	SmbReadOnly  bool
	GuestOK      bool
	AllowedUsers []string
}

// nfsTemplateRow holds sanitized data for rendering an NFS export entry.
type nfsTemplateRow struct {
	Path        string
	NfsCIDR     string
	NfsReadOnly bool
}

// Manager coordinates config rendering, service reload, and NFS subnet synchronization.
type Manager struct {
	mu              sync.Mutex
	driver          ShareDriver
	dataRoot        string
	smbConfPath     string
	smbFragmentPath string
	exportsDir      string
	nfsFragmentPath string
	procRoutePath   string
	listIfaces      func() ([]net.Interface, error)
	ifaceAddrs      func(net.Interface) ([]net.Addr, error)
}

var (
	defaultManagerMu sync.RWMutex
	defaultManager   *Manager
)

// NewManager creates a Manager with standard Linux paths and the given ShareDriver.
func NewManager(driver ShareDriver) *Manager {
	if driver == nil {
		drv, err := NewDriver()
		if err != nil {
			drv = NewDebianDriver()
		}
		driver = drv
	}
	return &Manager{
		driver:          driver,
		dataRoot:        DefaultGlobalDataRoot,
		smbConfPath:     DefaultSmbConfPath,
		smbFragmentPath: DefaultSmbFragmentPath,
		exportsDir:      DefaultExportsDir,
		nfsFragmentPath: DefaultNfsFragmentPath,
		procRoutePath:   defaultProcRoutePath,
		listIfaces:      net.Interfaces,
		ifaceAddrs:      func(i net.Interface) ([]net.Addr, error) { return i.Addrs() },
	}
}

// DefaultManager returns the process-wide share Manager (lazily initialized with OS auto-detection).
func DefaultManager() *Manager {
	defaultManagerMu.RLock()
	mgr := defaultManager
	defaultManagerMu.RUnlock()
	if mgr != nil {
		return mgr
	}

	defaultManagerMu.Lock()
	defer defaultManagerMu.Unlock()
	if defaultManager == nil {
		defaultManager = NewManager(nil)
	}
	return defaultManager
}

// SetDefaultManager overrides the process-wide share Manager (useful for initialization or tests).
func SetDefaultManager(mgr *Manager) {
	defaultManagerMu.Lock()
	defaultManager = mgr
	defaultManagerMu.Unlock()
}

// NewDriver detects the current Linux distribution via /etc/os-release and returns
// the matching ShareDriver implementation.
func NewDriver() (ShareDriver, error) {
	return NewDriverFromOSRelease(defaultOSReleasePath)
}

// NewDriverFromOSRelease detects the distribution from the given os-release file path.
func NewDriverFromOSRelease(osReleasePath string) (ShareDriver, error) {
	data, err := os.ReadFile(osReleasePath)
	if err != nil {
		if _, statErr := os.Stat("/etc/alpine-release"); statErr == nil {
			return NewAlpineDriver(), nil
		}
		return nil, fmt.Errorf("read %s: %w", osReleasePath, err)
	}

	switch netdriver.DetectDistro(string(data)) {
	case netdriver.DistroAlpine:
		return NewAlpineDriver(), nil
	case netdriver.DistroDebian:
		return NewDebianDriver(), nil
	default:
		if _, err := os.Stat("/etc/alpine-release"); err == nil {
			return NewAlpineDriver(), nil
		}
		if _, err := exec.LookPath("rc-service"); err == nil {
			return NewAlpineDriver(), nil
		}
		if _, err := exec.LookPath("systemctl"); err == nil {
			return NewDebianDriver(), nil
		}
		return nil, fmt.Errorf("unsupported Linux distribution in %s", osReleasePath)
	}
}

// ValidateShareName checks that a share name is safe for Samba INI sections.
func ValidateShareName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", errors.New("share_name cannot be empty")
	}
	if len(trimmed) > 80 {
		return "", errors.New("share_name is too long (max 80 characters)")
	}
	if trimmed == "." || trimmed == ".." {
		return "", fmt.Errorf("invalid share_name %q", trimmed)
	}
	if reservedShareNames[strings.ToLower(trimmed)] {
		return "", fmt.Errorf("share_name %q is reserved by Samba", trimmed)
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("share_name contains control characters")
		}
		switch r {
		case '[', ']', '/', '\\', ';', '#', '=', '"', '%':
			return "", fmt.Errorf("share_name contains disallowed character %q", r)
		}
	}
	return trimmed, nil
}

// ValidateUsername checks that username is safe for Linux/Samba CLI args and config files.
func ValidateUsername(username string) error {
	if !usernameRegex.MatchString(username) {
		return fmt.Errorf("invalid username %q", username)
	}
	return nil
}

// ValidateSharePath ensures rawPath is an existing directory strictly under dataRoot
// without path traversal segments or characters unsafe for Samba/NFS configs.
func ValidateSharePath(dataRoot, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", errors.New("path cannot be empty")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00\"") {
		return "", errors.New("path contains disallowed characters")
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("path %q must be absolute under %s", trimmed, dataRoot)
	}
	// Reject explicit traversal segments before cleaning.
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == ".." {
			return "", fmt.Errorf("path traversal is not allowed in %q", trimmed)
		}
	}

	absRoot, err := filepath.Abs(dataRoot)
	if err != nil {
		return "", fmt.Errorf("resolve data root: %w", err)
	}
	cleanPath := filepath.Clean(trimmed)
	if !isStrictlyUnder(cleanPath, absRoot) {
		return "", fmt.Errorf("path %q must be under %s", trimmed, absRoot)
	}

	info, err := os.Stat(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("path %q does not exist", cleanPath)
		}
		return "", fmt.Errorf("stat path %q: %w", cleanPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("path %q is not a directory", cleanPath)
	}

	realRoot, errRoot := filepath.EvalSymlinks(absRoot)
	realPath, errPath := filepath.EvalSymlinks(cleanPath)
	if errPath != nil {
		return "", fmt.Errorf("resolve path %q: %w", cleanPath, errPath)
	}
	if errRoot == nil && !isStrictlyUnder(realPath, realRoot) {
		return "", fmt.Errorf("path %q escapes %s via symlink", trimmed, absRoot)
	}
	if strings.ContainsAny(realPath, "\r\n\x00\"") {
		return "", errors.New("resolved path contains disallowed characters")
	}

	return realPath, nil
}

// ValidateSharePath uses the manager's configured data root.
func (m *Manager) ValidateSharePath(rawPath string) (string, error) {
	return ValidateSharePath(m.dataRoot, rawPath)
}

func isStrictlyUnder(path, root string) bool {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if cleanRoot == string(filepath.Separator) {
		return strings.HasPrefix(cleanPath, string(filepath.Separator)) && cleanPath != cleanRoot
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}

// CheckPathConflict checks whether candidatePath conflicts with any existing share
// (optionally excluding excludeID when updating an existing share).
func CheckPathConflict(existing []database.Share, candidatePath string, excludeID uint) *PathConflict {
	cleanCandidate := filepath.Clean(candidatePath)
	var nestedMatch *database.Share

	for i := range existing {
		s := existing[i]
		if excludeID != 0 && s.ID == excludeID {
			continue
		}
		cleanExisting := filepath.Clean(s.Path)
		if cleanExisting == cleanCandidate {
			return &PathConflict{Kind: ConflictExact, Share: s}
		}
		// Parent/child nested relationship check with separator boundary.
		if strings.HasPrefix(cleanCandidate, cleanExisting+string(filepath.Separator)) ||
			strings.HasPrefix(cleanExisting, cleanCandidate+string(filepath.Separator)) {
			if nestedMatch == nil {
				cp := s
				nestedMatch = &cp
			}
		}
	}

	if nestedMatch != nil {
		return &PathConflict{Kind: ConflictNested, Share: *nestedMatch}
	}
	return nil
}

// ResolveUniqueShareName returns baseName if unused, otherwise appends _<username>
// or numeric suffixes (_2, _3, ...) until a globally unique name is found.
func ResolveUniqueShareName(baseName, username string, existing []database.Share, excludeID uint) string {
	taken := make(map[string]bool, len(existing))
	for _, s := range existing {
		if excludeID != 0 && s.ID == excludeID {
			continue
		}
		taken[strings.ToLower(s.ShareName)] = true
	}

	if !taken[strings.ToLower(baseName)] {
		return baseName
	}

	if u := strings.TrimSpace(username); u != "" {
		candidate := baseName + "_" + u
		if len(candidate) <= 80 && !taken[strings.ToLower(candidate)] {
			return candidate
		}
	}

	for i := 2; ; i++ {
		suffix := fmt.Sprintf("_%d", i)
		prefix := baseName
		if len(prefix)+len(suffix) > 80 {
			prefix = prefix[:80-len(suffix)]
		}
		candidate := prefix + suffix
		if !taken[strings.ToLower(candidate)] {
			return candidate
		}
	}
}

// ValidateNFSCIDR ensures cidr is a valid CIDR notation and never a wildcard "*".
func ValidateNFSCIDR(cidr string) error {
	trimmed := strings.TrimSpace(cidr)
	if trimmed == "" || trimmed == "*" {
		return errors.New("NFS CIDR cannot be empty or wildcard '*'")
	}
	_, _, err := net.ParseCIDR(trimmed)
	if err != nil {
		return fmt.Errorf("invalid NFS CIDR %q: %w", cidr, err)
	}
	return nil
}

// EnsureSmbInclude ensures smbConfPath contains an active `include = <fragmentPath>` directive.
// If missing and a [global] section exists, it inserts the directive under [global] so it applies
// globally rather than inside the last share stanza; otherwise it appends the directive.
func EnsureSmbInclude(smbConfPath, fragmentPath string) error {
	data, err := os.ReadFile(smbConfPath)
	if err != nil {
		return fmt.Errorf("read samba config %s: %w", smbConfPath, err)
	}

	includeLine := "include = " + fragmentPath
	var lines []string
	globalIdx := -1
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if strings.EqualFold(trimmed, "[global]") && globalIdx == -1 {
			globalIdx = len(lines)
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
			if key, val, ok := strings.Cut(trimmed, "="); ok {
				if strings.EqualFold(strings.TrimSpace(key), "include") && strings.TrimSpace(val) == fragmentPath {
					return nil
				}
			}
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan samba config %s: %w", smbConfPath, err)
	}

	if globalIdx >= 0 {
		updated := make([]string, 0, len(lines)+1)
		updated = append(updated, lines[:globalIdx+1]...)
		updated = append(updated, "    "+includeLine)
		updated = append(updated, lines[globalIdx+1:]...)
		lines = updated
	} else {
		lines = append(lines, "", includeLine)
	}

	content := strings.Join(lines, "\n") + "\n"
	return atomicWriteFile(smbConfPath, []byte(content), 0644)
}

// RenderSambaConfig renders all smb_enabled share rows into fragmentPath.
func RenderSambaConfig(fragmentPath string, shares []database.Share) error {
	rows := make([]smbTemplateRow, 0, len(shares))
	for _, s := range shares {
		if !s.SmbEnabled {
			continue
		}
		if _, err := ValidateShareName(s.ShareName); err != nil {
			return fmt.Errorf("invalid share %q: %w", s.ShareName, err)
		}
		if strings.ContainsAny(s.Path, "\r\n\x00") {
			return fmt.Errorf("invalid path for share %q", s.ShareName)
		}
		allowed := s.GetAllowedUsers()
		if !s.GuestOK {
			cleanUsers := make([]string, 0, len(allowed))
			for _, u := range allowed {
				if err := ValidateUsername(u); err != nil {
					return fmt.Errorf("invalid allowed user in share %q: %w", s.ShareName, err)
				}
				cleanUsers = append(cleanUsers, u)
			}
			allowed = cleanUsers
		}
		rows = append(rows, smbTemplateRow{
			ShareName:    s.ShareName,
			Path:         s.Path,
			Browseable:   s.Browseable,
			SmbReadOnly:  s.SmbReadOnly,
			GuestOK:      s.GuestOK,
			AllowedUsers: allowed,
		})
	}

	var buf bytes.Buffer
	if err := smbTemplate.Execute(&buf, rows); err != nil {
		return fmt.Errorf("render samba template: %w", err)
	}
	return atomicWriteFile(fragmentPath, buf.Bytes(), 0644)
}

// RenderNFSConfig renders all nfs_enabled share rows into fragmentPath.
func RenderNFSConfig(exportsDir, fragmentPath string, shares []database.Share) error {
	if err := os.MkdirAll(exportsDir, 0755); err != nil {
		return fmt.Errorf("create exports dir %s: %w", exportsDir, err)
	}

	rows := make([]nfsTemplateRow, 0, len(shares))
	for _, s := range shares {
		if !s.NfsEnabled {
			continue
		}
		if strings.ContainsAny(s.Path, "\r\n\x00\"") {
			return fmt.Errorf("invalid path for NFS share %q", s.ShareName)
		}
		if err := ValidateNFSCIDR(s.NfsCIDR); err != nil {
			return fmt.Errorf("NFS share %q: %w", s.ShareName, err)
		}
		rows = append(rows, nfsTemplateRow{
			Path:        s.Path,
			NfsCIDR:     strings.TrimSpace(s.NfsCIDR),
			NfsReadOnly: s.NfsReadOnly,
		})
	}

	var buf bytes.Buffer
	if err := nfsTemplate.Execute(&buf, rows); err != nil {
		return fmt.Errorf("render nfs template: %w", err)
	}
	return atomicWriteFile(fragmentPath, buf.Bytes(), 0644)
}

// RenderAndReload renders Samba and/or NFS fragments from shares and hot-reloads the affected services.
func (m *Manager) RenderAndReload(shares []database.Share, reloadSmb, reloadNfs bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if reloadSmb {
		if err := EnsureSmbInclude(m.smbConfPath, m.smbFragmentPath); err != nil {
			return err
		}
		if err := RenderSambaConfig(m.smbFragmentPath, shares); err != nil {
			return err
		}
		if m.driver != nil {
			if err := m.driver.ReloadSamba(); err != nil {
				return err
			}
		}
	}

	if reloadNfs {
		if err := RenderNFSConfig(m.exportsDir, m.nfsFragmentPath, shares); err != nil {
			return err
		}
		if m.driver != nil {
			if err := m.driver.ReloadNFS(); err != nil {
				return err
			}
		}
	}

	return nil
}

// RenderSambaAndReload renders the Samba fragment from db and reloads Samba.
func (m *Manager) RenderSambaAndReload(db *gorm.DB) error {
	var shares []database.Share
	if err := db.Order("id asc").Find(&shares).Error; err != nil {
		return err
	}
	return m.RenderAndReload(shares, true, false)
}

// DetectLANCIDR auto-detects the active physical NIC's IPv4 subnet CIDR (e.g. "192.168.1.0/24").
// It prefers the interface carrying the default route and never returns "*".
func DetectLANCIDR() (string, error) {
	return DefaultManager().DetectLANCIDR()
}

// DetectLANCIDR detects the active physical NIC IPv4 subnet CIDR using the manager's probes.
func (m *Manager) DetectLANCIDR() (string, error) {
	ifaces, err := m.listIfaces()
	if err != nil {
		return "", fmt.Errorf("list network interfaces: %w", err)
	}

	defaultIface := readDefaultRouteInterface(m.procRoutePath)

	var fallbackCIDR string
	var nonPrivateCIDR string

	for _, iface := range ifaces {
		if !isPhysicalInterface(iface.Name) {
			continue
		}
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		addrs, err := m.ifaceAddrs(iface)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsUnspecified() {
				continue
			}
			ones, bits := ipNet.Mask.Size()
			if bits != 32 || ones == 0 {
				continue
			}
			network := &net.IPNet{
				IP:   v4.Mask(ipNet.Mask),
				Mask: ipNet.Mask,
			}
			cidr := network.String()
			if defaultIface != "" && iface.Name == defaultIface {
				return cidr, nil
			}
			if v4.IsPrivate() && fallbackCIDR == "" {
				fallbackCIDR = cidr
			} else if nonPrivateCIDR == "" {
				nonPrivateCIDR = cidr
			}
		}
	}

	if fallbackCIDR != "" {
		return fallbackCIDR, nil
	}
	if nonPrivateCIDR != "" {
		return nonPrivateCIDR, nil
	}
	return "", ErrNoLANCIDR
}

// SyncNFSSubnet re-detects the active LAN CIDR, updates all NFS-enabled shares in SQLite
// whose CIDR changed, and re-renders/reloads NFS exports.
func SyncNFSSubnet() error {
	if database.DB == nil {
		return nil
	}
	return DefaultManager().SyncNFSSubnet(database.DB)
}

// SyncNFSSubnet updates nfs_cidr on NFS-enabled shares in db and reloads exports when needed.
func (m *Manager) SyncNFSSubnet(db *gorm.DB) error {
	if db == nil {
		return errors.New("database is not initialized")
	}

	var shares []database.Share
	if err := db.Order("id asc").Find(&shares).Error; err != nil {
		return err
	}

	hasNFS := false
	for _, s := range shares {
		if s.NfsEnabled {
			hasNFS = true
			break
		}
	}
	if !hasNFS {
		return nil
	}

	cidr, err := m.DetectLANCIDR()
	if err != nil {
		return err
	}
	if err := ValidateNFSCIDR(cidr); err != nil {
		return err
	}

	changed := false
	if err := db.Transaction(func(tx *gorm.DB) error {
		for i := range shares {
			if !shares[i].NfsEnabled || shares[i].NfsCIDR == cidr {
				continue
			}
			if err := tx.Model(&database.Share{}).Where("id = ?", shares[i].ID).Update("nfs_cidr", cidr).Error; err != nil {
				return err
			}
			shares[i].NfsCIDR = cidr
			changed = true
		}
		return nil
	}); err != nil {
		return err
	}

	if !changed {
		return nil
	}
	return m.RenderAndReload(shares, false, true)
}

func readDefaultRouteInterface(routePath string) string {
	data, err := os.ReadFile(routePath)
	if err != nil {
		return ""
	}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 64)
		if err != nil || (flags&0x2) == 0 {
			continue
		}
		gwBytes, err := hex.DecodeString(fields[2])
		if err != nil || len(gwBytes) != 4 {
			continue
		}
		gw := net.IPv4(gwBytes[3], gwBytes[2], gwBytes[1], gwBytes[0])
		if !gw.Equal(net.IPv4zero) {
			return fields[0]
		}
	}
	return ""
}

func isPhysicalInterface(name string) bool {
	if name == "" || name == "lo" {
		return false
	}
	excludedPrefixes := []string{
		"docker", "veth", "br-", "virbr", "cni", "flannel",
		"tun", "tap", "wg", "tailscale", "zt", "ppp", "utun", "sit", "gre", "dummy",
	}
	for _, prefix := range excludedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	physicalPrefixes := []string{
		"eth", "enp", "eno", "ens", "enx", "wlan", "wlp",
	}
	for _, prefix := range physicalPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".litenas-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp file %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
