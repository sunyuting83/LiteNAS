package netdriver

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	ModeDHCP   = "dhcp"
	ModeStatic = "static"

	DistroAlpine  = "alpine"
	DistroDebian  = "debian"
	DistroUnknown = "unknown"

	defaultOSReleasePath = "/etc/os-release"
	defaultSysctlPath    = "/etc/sysctl.d/99-litenas-ipv6.conf"
	defaultResolvPath    = "/etc/resolv.conf"
)

var ifaceNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// NetConfig represents IPv4 and DNS configuration for a network interface.
type NetConfig struct {
	Interface string   `json:"interface"`
	Mode      string   `json:"mode"` // dhcp | static
	IP        string   `json:"ip"`
	Netmask   string   `json:"netmask"`
	Gateway   string   `json:"gateway"`
	DNS       []string `json:"dns"`
}

// NetworkDriver defines the unified OS network adapter contract.
type NetworkDriver interface {
	GetConfig(iface string) (*NetConfig, error)
	ApplyTemporary(cfg *NetConfig) error
	SavePermanent(cfg *NetConfig) error
	SetIPv6(iface string, enabled bool) error
}

// Snapshot stores runtime network state and OS configuration files for rollback.
type Snapshot struct {
	Interface     string
	RuntimeConfig *NetConfig
	RuntimeCIDRs  []string
	DefaultGW     string
	ResolvConf    []byte
	HasResolvConf bool
	Files         map[string][]byte
	CreatedFiles  []string
}

// ConfigBackupDriver is an optional interface implemented by drivers to snapshot
// and restore OS-specific persistent network configuration files.
type ConfigBackupDriver interface {
	BackupFiles(iface string) (files map[string][]byte, candidates []string, err error)
	RestoreConfig(snap *Snapshot) error
}

// CommandRunner abstracts command execution for testability.
type CommandRunner interface {
	Run(name string, args ...string) error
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

func (execRunner) Output(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}

func (execRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// NewDriver detects the current Linux distribution via /etc/os-release and returns
// the matching NetworkDriver implementation.
func NewDriver() (NetworkDriver, error) {
	return NewDriverFromOSRelease(defaultOSReleasePath)
}

// NewDriverFromOSRelease detects the distribution from the given os-release file path.
func NewDriverFromOSRelease(osReleasePath string) (NetworkDriver, error) {
	data, err := os.ReadFile(osReleasePath)
	if err != nil {
		if _, statErr := os.Stat("/etc/alpine-release"); statErr == nil {
			return NewAlpineDriver(), nil
		}
		return nil, fmt.Errorf("read %s: %w", osReleasePath, err)
	}

	switch DetectDistro(string(data)) {
	case DistroAlpine:
		return NewAlpineDriver(), nil
	case DistroDebian:
		return NewDebianDriver(), nil
	default:
		// Probe common tools as fallback if os-release is customized.
		if _, err := os.Stat("/etc/alpine-release"); err == nil {
			return NewAlpineDriver(), nil
		}
		if _, err := exec.LookPath("nmcli"); err == nil {
			return NewDebianDriver(), nil
		}
		if _, err := os.Stat("/etc/netplan"); err == nil {
			return NewDebianDriver(), nil
		}
		if _, err := os.Stat("/etc/network/interfaces"); err == nil {
			return NewAlpineDriver(), nil
		}
		return nil, fmt.Errorf("unsupported Linux distribution in %s", osReleasePath)
	}
}

// DetectDistro parses /etc/os-release content and returns DistroAlpine, DistroDebian, or DistroUnknown.
func DetectDistro(osReleaseContent string) string {
	var id, idLike string
	scanner := bufio.NewScanner(strings.NewReader(osReleaseContent))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		val = strings.ToLower(val)
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "ID":
			id = val
		case "ID_LIKE":
			idLike = val
		}
	}

	if id == "alpine" || containsToken(idLike, "alpine") {
		return DistroAlpine
	}
	switch id {
	case "debian", "ubuntu", "armbian", "raspbian":
		return DistroDebian
	}
	if containsToken(idLike, "debian") || containsToken(idLike, "ubuntu") {
		return DistroDebian
	}
	return DistroUnknown
}

func containsToken(spaceSeparated, target string) bool {
	for _, tok := range strings.Fields(spaceSeparated) {
		if tok == target {
			return true
		}
	}
	return false
}

// ValidateInterfaceName ensures an interface name matches ^[a-zA-Z0-9_-]+$.
func ValidateInterfaceName(iface string) error {
	if iface == "" || !ifaceNameRegex.MatchString(iface) {
		return fmt.Errorf("invalid interface name %q", iface)
	}
	return nil
}

// ValidateNetConfig strictly validates interface name, mode, IPv4 addresses, netmask, gateway, and DNS.
func ValidateNetConfig(cfg *NetConfig) error {
	if cfg == nil {
		return errors.New("network config is nil")
	}
	if err := ValidateInterfaceName(cfg.Interface); err != nil {
		return err
	}
	switch cfg.Mode {
	case ModeDHCP:
		for _, dns := range cfg.DNS {
			if net.ParseIP(dns) == nil {
				return fmt.Errorf("invalid DNS IP %q", dns)
			}
		}
		return nil
	case ModeStatic:
		if ip := net.ParseIP(cfg.IP); ip == nil || ip.To4() == nil {
			return fmt.Errorf("invalid IPv4 address %q", cfg.IP)
		}
		if _, err := NetmaskToCIDR(cfg.Netmask); err != nil {
			return err
		}
		if cfg.Gateway != "" {
			if gw := net.ParseIP(cfg.Gateway); gw == nil || gw.To4() == nil {
				return fmt.Errorf("invalid gateway IPv4 address %q", cfg.Gateway)
			}
		}
		for _, dns := range cfg.DNS {
			if net.ParseIP(dns) == nil {
				return fmt.Errorf("invalid DNS IP %q", dns)
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported mode %q: must be dhcp or static", cfg.Mode)
	}
}

// NetmaskToCIDR validates a dotted-decimal IPv4 netmask and returns its CIDR prefix length.
func NetmaskToCIDR(netmask string) (int, error) {
	ip := net.ParseIP(netmask)
	if ip == nil {
		return 0, fmt.Errorf("invalid netmask %q", netmask)
	}
	v4 := ip.To4()
	if v4 == nil {
		return 0, fmt.Errorf("netmask %q is not IPv4", netmask)
	}
	ones, bits := net.IPMask(v4).Size()
	if bits != 32 || ones == 0 {
		return 0, fmt.Errorf("non-contiguous or zero netmask %q", netmask)
	}
	return ones, nil
}

// CIDRToNetmask converts a prefix length (0..32) to dotted-decimal IPv4 netmask.
func CIDRToNetmask(ones int) string {
	if ones < 0 || ones > 32 {
		return ""
	}
	mask := net.CIDRMask(ones, 32)
	return net.IP(mask).String()
}

// applyIPv4Runtime applies IPv4 address, default route, and resolv.conf temporarily via ip commands.
func applyIPv4Runtime(runner CommandRunner, resolvPath string, cfg *NetConfig) error {
	if err := ValidateNetConfig(cfg); err != nil {
		return err
	}
	if err := runner.Run("ip", "link", "set", "dev", cfg.Interface, "up"); err != nil {
		return err
	}
	if err := runner.Run("ip", "-4", "addr", "flush", "dev", cfg.Interface); err != nil {
		return err
	}
	_ = runner.Run("ip", "route", "del", "default", "dev", cfg.Interface)

	if cfg.Mode == ModeDHCP {
		if _, err := runner.LookPath("udhcpc"); err == nil {
			return runner.Run("udhcpc", "-i", cfg.Interface, "-n", "-q")
		}
		if _, err := runner.LookPath("dhclient"); err == nil {
			return runner.Run("dhclient", "-1", cfg.Interface)
		}
		return errors.New("no DHCP client (udhcpc or dhclient) found")
	}

	ones, err := NetmaskToCIDR(cfg.Netmask)
	if err != nil {
		return err
	}
	cidr := fmt.Sprintf("%s/%d", cfg.IP, ones)
	if err := runner.Run("ip", "addr", "add", cidr, "dev", cfg.Interface); err != nil {
		return err
	}
	if cfg.Gateway != "" {
		if err := runner.Run("ip", "route", "replace", "default", "via", cfg.Gateway, "dev", cfg.Interface); err != nil {
			return err
		}
	}
	if len(cfg.DNS) > 0 {
		if err := WriteResolvConf(resolvPath, cfg.DNS); err != nil {
			return err
		}
	}
	return nil
}

// setIPv6Sysctl toggles IPv6 for iface via sysctl and persists settings to sysctlPath.
func setIPv6Sysctl(runner CommandRunner, sysctlPath, iface string, enabled bool) error {
	if err := ValidateInterfaceName(iface); err != nil {
		return err
	}
	disableVal := "1"
	acceptRAVal := "0"
	if enabled {
		disableVal = "0"
		acceptRAVal = "1"
	}

	disableKey := fmt.Sprintf("net.ipv6.conf.%s.disable_ipv6", iface)
	acceptRAKey := fmt.Sprintf("net.ipv6.conf.%s.accept_ra", iface)

	if err := runner.Run("sysctl", "-w", fmt.Sprintf("%s=%s", disableKey, disableVal)); err != nil {
		return err
	}
	if enabled {
		if err := runner.Run("sysctl", "-w", fmt.Sprintf("%s=%s", acceptRAKey, acceptRAVal)); err != nil {
			return err
		}
	}

	return upsertSysctlFile(sysctlPath, map[string]string{
		disableKey:  disableVal,
		acceptRAKey: acceptRAVal,
	})
}

func upsertSysctlFile(sysctlPath string, updates map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(sysctlPath), 0755); err != nil {
		return err
	}

	existing, err := os.ReadFile(sysctlPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	seen := make(map[string]bool, len(updates))
	var out []string
	if len(existing) > 0 {
		scanner := bufio.NewScanner(bytes.NewReader(existing))
		for scanner.Scan() {
			line := scanner.Text()
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				out = append(out, line)
				continue
			}
			key, _, ok := strings.Cut(trimmed, "=")
			if ok {
				k := strings.TrimSpace(key)
				if newVal, match := updates[k]; match {
					out = append(out, fmt.Sprintf("%s = %s", k, newVal))
					seen[k] = true
					continue
				}
			}
			out = append(out, line)
		}
	}

	// Append keys not yet present in sorted order for deterministic output.
	keys := make([]string, 0, len(updates))
	for k := range updates {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sortStrings(keys)
	for _, k := range keys {
		out = append(out, fmt.Sprintf("%s = %s", k, updates[k]))
	}

	content := strings.Join(out, "\n") + "\n"
	return os.WriteFile(sysctlPath, []byte(content), 0644)
}

func sortStrings(s []string) {
	for i := 0; i < len(s); i++ {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

// ReadResolvConf parses nameserver entries from resolv.conf.
func ReadResolvConf(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{}
	}
	var servers []string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip := net.ParseIP(fields[1]); ip != nil {
				servers = append(servers, ip.String())
			}
		}
	}
	if servers == nil {
		return []string{}
	}
	return servers
}

// WriteResolvConf writes nameserver entries to resolv.conf, validating each IP.
func WriteResolvConf(path string, dns []string) error {
	var buf bytes.Buffer
	buf.WriteString("# Managed by LiteNAS\n")
	for _, d := range dns {
		ip := net.ParseIP(strings.TrimSpace(d))
		if ip == nil {
			return fmt.Errorf("invalid DNS IP %q", d)
		}
		buf.WriteString("nameserver ")
		buf.WriteString(ip.String())
		buf.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0644)
}
