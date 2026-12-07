package netdriver

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultNetplanDir         = "/etc/netplan"
	defaultNetplanManagedFile = "99-litenas.yaml"
	defaultNMConnectionsDir   = "/etc/NetworkManager/system-connections"
)

type debianBackend int

const (
	backendAuto debianBackend = iota
	backendNMCLI
	backendNetplan
)

// DebianDriver implements NetworkDriver for Debian, Ubuntu, and Armbian
// using nmcli when active, or falling back to /etc/netplan/*.yaml.
type DebianDriver struct {
	netplanDir       string
	nmConnectionsDir string
	resolvPath       string
	sysctlPath       string
	runner           CommandRunner
	backend          debianBackend
}

// NewDebianDriver creates a DebianDriver using standard system paths.
func NewDebianDriver() *DebianDriver {
	return &DebianDriver{
		netplanDir:       defaultNetplanDir,
		nmConnectionsDir: defaultNMConnectionsDir,
		resolvPath:       defaultResolvPath,
		sysctlPath:       defaultSysctlPath,
		runner:           execRunner{},
		backend:          backendAuto,
	}
}

func (d *DebianDriver) useNMCLI() bool {
	if d.backend == backendNMCLI {
		return true
	}
	if d.backend == backendNetplan {
		return false
	}
	if _, err := d.runner.LookPath("nmcli"); err != nil {
		return false
	}
	out, err := d.runner.Output("nmcli", "-t", "-f", "RUNNING", "general")
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "running")
}

func (d *DebianDriver) GetConfig(iface string) (*NetConfig, error) {
	if err := ValidateInterfaceName(iface); err != nil {
		return nil, err
	}

	var cfg *NetConfig
	var err error
	if d.useNMCLI() {
		cfg, err = d.getConfigNMCLI(iface)
	} else {
		cfg, err = d.getConfigNetplan(iface)
	}
	if err != nil {
		return nil, err
	}
	if len(cfg.DNS) == 0 {
		cfg.DNS = ReadResolvConf(d.resolvPath)
	}
	return cfg, nil
}

func (d *DebianDriver) ApplyTemporary(cfg *NetConfig) error {
	if err := ValidateNetConfig(cfg); err != nil {
		return err
	}
	if d.useNMCLI() {
		return d.applyNMCLI(cfg)
	}
	return applyIPv4Runtime(d.runner, d.resolvPath, cfg)
}

func (d *DebianDriver) SavePermanent(cfg *NetConfig) error {
	if err := ValidateNetConfig(cfg); err != nil {
		return err
	}
	if d.useNMCLI() {
		return d.applyNMCLI(cfg)
	}
	return d.saveNetplan(cfg)
}

func (d *DebianDriver) SetIPv6(iface string, enabled bool) error {
	return setIPv6Sysctl(d.runner, d.sysctlPath, iface, enabled)
}

func (d *DebianDriver) BackupFiles(_ string) (map[string][]byte, []string, error) {
	files := make(map[string][]byte)
	var candidates []string

	if d.useNMCLI() {
		entries, err := os.ReadDir(d.nmConnectionsDir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				p := filepath.Join(d.nmConnectionsDir, e.Name())
				if data, err := os.ReadFile(p); err == nil {
					files[p] = data
				}
			}
		}
		return files, candidates, nil
	}

	yamlFiles, err := listNetplanFiles(d.netplanDir)
	if err == nil {
		for _, p := range yamlFiles {
			if data, err := os.ReadFile(p); err == nil {
				files[p] = data
			}
		}
	}
	managed := filepath.Join(d.netplanDir, defaultNetplanManagedFile)
	if _, ok := files[managed]; !ok {
		candidates = append(candidates, managed)
	}
	return files, candidates, nil
}

func (d *DebianDriver) RestoreConfig(snap *Snapshot) error {
	if err := restoreFilesFromSnapshot(snap); err != nil {
		return err
	}
	if d.useNMCLI() {
		_ = d.runner.Run("nmcli", "con", "reload")
		if snap != nil && snap.RuntimeConfig != nil {
			if err := d.applyNMCLI(snap.RuntimeConfig); err == nil {
				return nil
			}
		}
		return nil
	}
	if _, err := d.runner.LookPath("netplan"); err == nil {
		_ = d.runner.Run("netplan", "apply")
	}
	return nil
}

// --- nmcli helpers ---

func (d *DebianDriver) findNMConnection(iface string) (string, error) {
	// Prefer active connection bound to iface.
	if out, err := d.runner.Output("nmcli", "-t", "-f", "NAME,DEVICE", "con", "show", "--active"); err == nil {
		if name := parseNMConnectionForDevice(string(out), iface); name != "" {
			return name, nil
		}
	}
	out, err := d.runner.Output("nmcli", "-t", "-f", "NAME,DEVICE", "con", "show")
	if err != nil {
		return "", err
	}
	if name := parseNMConnectionForDevice(string(out), iface); name != "" {
		return name, nil
	}
	return "", fmt.Errorf("no NetworkManager connection found for %s", iface)
}

func parseNMConnectionForDevice(output, iface string) string {
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// nmcli -t escapes ':' inside values as '\:'; split on last unescaped ':'
		idx := lastUnescapedColon(line)
		if idx < 0 {
			continue
		}
		name := strings.ReplaceAll(line[:idx], `\:`, `:`)
		dev := strings.TrimSpace(line[idx+1:])
		if dev == iface {
			return name
		}
	}
	return ""
}

func lastUnescapedColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' && (i == 0 || s[i-1] != '\\') {
			return i
		}
	}
	return -1
}

func (d *DebianDriver) getConfigNMCLI(iface string) (*NetConfig, error) {
	cfg := &NetConfig{
		Interface: iface,
		Mode:      ModeDHCP,
		DNS:       []string{},
	}
	conName, err := d.findNMConnection(iface)
	if err != nil {
		return cfg, nil
	}

	out, err := d.runner.Output("nmcli", "-t", "-f", "ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns", "con", "show", conName)
	if err != nil {
		return cfg, nil
	}

	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "ipv4.method":
			if val == "manual" {
				cfg.Mode = ModeStatic
			} else {
				cfg.Mode = ModeDHCP
			}
		case "ipv4.addresses":
			if val != "" {
				first := strings.TrimSpace(strings.Split(val, ",")[0])
				if ip, ipNet, err := net.ParseCIDR(first); err == nil && ip.To4() != nil {
					cfg.IP = ip.String()
					ones, _ := ipNet.Mask.Size()
					cfg.Netmask = CIDRToNetmask(ones)
				}
			}
		case "ipv4.gateway":
			if val != "" && val != "--" {
				cfg.Gateway = val
			}
		case "ipv4.dns":
			if val != "" && val != "--" {
				cfg.DNS = parseDNSList(val)
			}
		}
	}
	return cfg, nil
}

func (d *DebianDriver) applyNMCLI(cfg *NetConfig) error {
	conName, err := d.findNMConnection(cfg.Interface)
	if err != nil {
		conName = cfg.Interface
		if addErr := d.runner.Run("nmcli", "con", "add", "type", "ethernet", "ifname", cfg.Interface, "con-name", conName); addErr != nil {
			return addErr
		}
	}

	var args []string
	args = append(args, "con", "mod", conName, "connection.autoconnect", "yes")
	if cfg.Mode == ModeDHCP {
		args = append(args,
			"ipv4.method", "auto",
			"ipv4.addresses", "",
			"ipv4.gateway", "",
		)
		if len(cfg.DNS) > 0 {
			args = append(args, "ipv4.dns", strings.Join(cfg.DNS, ","), "ipv4.ignore-auto-dns", "yes")
		} else {
			args = append(args, "ipv4.dns", "", "ipv4.ignore-auto-dns", "no")
		}
	} else {
		ones, err := NetmaskToCIDR(cfg.Netmask)
		if err != nil {
			return err
		}
		cidr := fmt.Sprintf("%s/%d", cfg.IP, ones)
		args = append(args,
			"ipv4.method", "manual",
			"ipv4.addresses", cidr,
			"ipv4.gateway", cfg.Gateway,
			"ipv4.dns", strings.Join(cfg.DNS, ","),
			"ipv4.ignore-auto-dns", "no",
		)
	}

	if err := d.runner.Run("nmcli", args...); err != nil {
		return err
	}
	return d.runner.Run("nmcli", "con", "up", conName)
}

func parseDNSList(raw string) []string {
	replacer := strings.NewReplacer(",", " ", ";", " ")
	var list []string
	for _, token := range strings.Fields(replacer.Replace(raw)) {
		if ip := net.ParseIP(token); ip != nil {
			list = append(list, ip.String())
		}
	}
	if list == nil {
		return []string{}
	}
	return list
}

// --- netplan helpers ---

type netplanDocument struct {
	Network netplanNetwork `yaml:"network"`
}

type netplanNetwork struct {
	Version   int                       `yaml:"version"`
	Renderer  string                    `yaml:"renderer,omitempty"`
	Ethernets map[string]netplanIfEntry `yaml:"ethernets,omitempty"`
	Wifis     map[string]netplanIfEntry `yaml:"wifis,omitempty"`
}

type netplanIfEntry struct {
	DHCP4       *bool               `yaml:"dhcp4,omitempty"`
	DHCP6       *bool               `yaml:"dhcp6,omitempty"`
	Addresses   []string            `yaml:"addresses,omitempty"`
	Gateway4    string              `yaml:"gateway4,omitempty"`
	Routes      []netplanRoute      `yaml:"routes,omitempty"`
	Nameservers *netplanNameservers `yaml:"nameservers,omitempty"`
}

type netplanRoute struct {
	To  string `yaml:"to"`
	Via string `yaml:"via"`
}

type netplanNameservers struct {
	Addresses []string `yaml:"addresses,omitempty"`
}

func listNetplanFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext == ".yaml" || ext == ".yml" {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

func (d *DebianDriver) getConfigNetplan(iface string) (*NetConfig, error) {
	cfg := &NetConfig{
		Interface: iface,
		Mode:      ModeDHCP,
		DNS:       []string{},
	}

	files, err := listNetplanFiles(d.netplanDir)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, err
	}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var doc netplanDocument
		if err := yaml.Unmarshal(data, &doc); err != nil {
			continue
		}
		entry, ok := doc.Network.Ethernets[iface]
		if !ok {
			entry, ok = doc.Network.Wifis[iface]
		}
		if !ok {
			continue
		}

		if entry.DHCP4 != nil && *entry.DHCP4 {
			cfg.Mode = ModeDHCP
		} else if len(entry.Addresses) > 0 {
			cfg.Mode = ModeStatic
		}

		for _, addr := range entry.Addresses {
			ip, ipNet, err := net.ParseCIDR(addr)
			if err == nil && ip.To4() != nil {
				cfg.IP = ip.String()
				ones, _ := ipNet.Mask.Size()
				cfg.Netmask = CIDRToNetmask(ones)
				break
			}
		}

		if entry.Gateway4 != "" {
			cfg.Gateway = entry.Gateway4
		}
		for _, r := range entry.Routes {
			if (r.To == "default" || r.To == "0.0.0.0/0") && r.Via != "" {
				cfg.Gateway = r.Via
				break
			}
		}
		if entry.Nameservers != nil && len(entry.Nameservers.Addresses) > 0 {
			cfg.DNS = append([]string{}, entry.Nameservers.Addresses...)
		}
	}

	return cfg, nil
}

func (d *DebianDriver) saveNetplan(cfg *NetConfig) error {
	if err := os.MkdirAll(d.netplanDir, 0755); err != nil {
		return err
	}

	targetFile := filepath.Join(d.netplanDir, defaultNetplanManagedFile)
	files, _ := listNetplanFiles(d.netplanDir)

	var doc netplanDocument
	doc.Network.Version = 2

	// Reuse existing file that already defines this interface, if present.
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var parsed netplanDocument
		if err := yaml.Unmarshal(data, &parsed); err != nil {
			continue
		}
		if _, ok := parsed.Network.Ethernets[cfg.Interface]; ok {
			targetFile = f
			doc = parsed
			break
		}
	}

	if doc.Network.Version == 0 {
		doc.Network.Version = 2
	}
	if doc.Network.Ethernets == nil {
		doc.Network.Ethernets = make(map[string]netplanIfEntry)
	}

	entry := netplanIfEntry{}
	if cfg.Mode == ModeDHCP {
		dhcp4 := true
		entry.DHCP4 = &dhcp4
		if len(cfg.DNS) > 0 {
			entry.Nameservers = &netplanNameservers{Addresses: cfg.DNS}
		}
	} else {
		dhcp4 := false
		entry.DHCP4 = &dhcp4
		ones, err := NetmaskToCIDR(cfg.Netmask)
		if err != nil {
			return err
		}
		entry.Addresses = []string{fmt.Sprintf("%s/%s", cfg.IP, strconv.Itoa(ones))}
		if cfg.Gateway != "" {
			entry.Routes = []netplanRoute{{To: "default", Via: cfg.Gateway}}
		}
		if len(cfg.DNS) > 0 {
			entry.Nameservers = &netplanNameservers{Addresses: cfg.DNS}
		}
	}

	doc.Network.Ethernets[cfg.Interface] = entry

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return err
	}
	// Netplan expects 0600 permissions to avoid world-readable config warnings.
	if err := os.WriteFile(targetFile, out, 0600); err != nil {
		return err
	}

	if len(cfg.DNS) > 0 {
		_ = WriteResolvConf(d.resolvPath, cfg.DNS)
	}

	return d.runner.Run("netplan", "apply")
}
