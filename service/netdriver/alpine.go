package netdriver

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

const defaultAlpineInterfacesPath = "/etc/network/interfaces"

// AlpineDriver implements NetworkDriver for Alpine Linux (/etc/network/interfaces).
type AlpineDriver struct {
	interfacesPath string
	resolvPath     string
	sysctlPath     string
	runner         CommandRunner
}

// NewAlpineDriver creates an AlpineDriver using standard system paths.
func NewAlpineDriver() *AlpineDriver {
	return &AlpineDriver{
		interfacesPath: defaultAlpineInterfacesPath,
		resolvPath:     defaultResolvPath,
		sysctlPath:     defaultSysctlPath,
		runner:         execRunner{},
	}
}

func (d *AlpineDriver) GetConfig(iface string) (*NetConfig, error) {
	if err := ValidateInterfaceName(iface); err != nil {
		return nil, err
	}

	cfg := &NetConfig{
		Interface: iface,
		Mode:      ModeDHCP,
		DNS:       []string{},
	}

	data, err := os.ReadFile(d.interfacesPath)
	if err == nil {
		if parsed, found := parseAlpineInterfaces(string(data), iface); found {
			cfg = parsed
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	if len(cfg.DNS) == 0 {
		cfg.DNS = ReadResolvConf(d.resolvPath)
	}
	return cfg, nil
}

func (d *AlpineDriver) ApplyTemporary(cfg *NetConfig) error {
	return applyIPv4Runtime(d.runner, d.resolvPath, cfg)
}

func (d *AlpineDriver) SavePermanent(cfg *NetConfig) error {
	if err := ValidateNetConfig(cfg); err != nil {
		return err
	}

	existing := ""
	if data, err := os.ReadFile(d.interfacesPath); err == nil {
		existing = string(data)
	} else if !os.IsNotExist(err) {
		return err
	}

	rendered := renderAlpineInterfaces(existing, cfg)
	if err := os.MkdirAll(filepath.Dir(d.interfacesPath), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(d.interfacesPath, []byte(rendered), 0644); err != nil {
		return err
	}

	if len(cfg.DNS) > 0 {
		if err := WriteResolvConf(d.resolvPath, cfg.DNS); err != nil {
			return err
		}
	}

	if _, err := d.runner.LookPath("rc-service"); err == nil {
		return d.runner.Run("rc-service", "networking", "restart")
	}
	return nil
}

func (d *AlpineDriver) SetIPv6(iface string, enabled bool) error {
	return setIPv6Sysctl(d.runner, d.sysctlPath, iface, enabled)
}

func (d *AlpineDriver) BackupFiles(_ string) (map[string][]byte, []string, error) {
	files := make(map[string][]byte)
	var candidates []string
	if data, err := os.ReadFile(d.interfacesPath); err == nil {
		files[d.interfacesPath] = data
	} else if os.IsNotExist(err) {
		candidates = append(candidates, d.interfacesPath)
	} else {
		return nil, nil, err
	}
	return files, candidates, nil
}

func (d *AlpineDriver) RestoreConfig(snap *Snapshot) error {
	if err := restoreFilesFromSnapshot(snap); err != nil {
		return err
	}
	if _, err := d.runner.LookPath("rc-service"); err == nil {
		_ = d.runner.Run("rc-service", "networking", "restart")
	}
	return nil
}

func parseAlpineInterfaces(content, targetIface string) (*NetConfig, bool) {
	cfg := &NetConfig{
		Interface: targetIface,
		Mode:      ModeDHCP,
		DNS:       []string{},
	}
	found := false
	inTarget := false

	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		isIndented := len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t')
		if isIndented && inTarget {
			fields := strings.Fields(trimmed)
			if len(fields) < 2 {
				continue
			}
			switch fields[0] {
			case "address":
				addr := fields[1]
				if strings.Contains(addr, "/") {
					if ip, ipNet, err := net.ParseCIDR(addr); err == nil && ip.To4() != nil {
						cfg.IP = ip.String()
						ones, _ := ipNet.Mask.Size()
						cfg.Netmask = CIDRToNetmask(ones)
					}
				} else {
					cfg.IP = addr
				}
			case "netmask":
				cfg.Netmask = fields[1]
			case "gateway":
				cfg.Gateway = fields[1]
			case "dns-nameservers":
				for _, dns := range fields[1:] {
					if ip := net.ParseIP(dns); ip != nil {
						cfg.DNS = append(cfg.DNS, ip.String())
					}
				}
			}
			continue
		}

		// Top-level directive ends previous iface stanza.
		inTarget = false
		fields := strings.Fields(trimmed)
		if len(fields) >= 4 && fields[0] == "iface" && fields[1] == targetIface && fields[2] == "inet" {
			found = true
			inTarget = true
			if fields[3] == ModeStatic {
				cfg.Mode = ModeStatic
			} else {
				cfg.Mode = ModeDHCP
			}
		}
	}

	return cfg, found
}

func renderAlpineInterfaces(existing string, cfg *NetConfig) string {
	var kept []string
	hasLoopback := false

	if strings.TrimSpace(existing) != "" {
		lines := strings.Split(strings.ReplaceAll(existing, "\r\n", "\n"), "\n")
		skipIndented := false
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			isIndented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')

			if skipIndented {
				if isIndented || trimmed == "" {
					continue
				}
				skipIndented = false
			}

			fields := strings.Fields(trimmed)
			if !isIndented && len(fields) >= 2 {
				if (fields[0] == "auto" || fields[0] == "allow-hotplug") && containsToken(strings.Join(fields[1:], " "), cfg.Interface) {
					// Rebuild auto line without target interface if shared, or drop entirely.
					remaining := make([]string, 0, len(fields)-1)
					for _, f := range fields[1:] {
						if f != cfg.Interface {
							remaining = append(remaining, f)
						}
						if f == "lo" {
							hasLoopback = true
						}
					}
					if len(remaining) > 0 {
						kept = append(kept, fields[0]+" "+strings.Join(remaining, " "))
					}
					continue
				}
				if fields[0] == "iface" && fields[1] == "lo" {
					hasLoopback = true
				}
				if fields[0] == "iface" && fields[1] == cfg.Interface && (len(fields) < 3 || fields[2] == "inet") {
					skipIndented = true
					continue
				}
			}

			kept = append(kept, line)
		}
	}

	// Trim trailing blank lines from kept content.
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}

	var buf bytes.Buffer
	if !hasLoopback {
		buf.WriteString("auto lo\niface lo inet loopback\n")
	}
	if len(kept) > 0 {
		if buf.Len() > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(strings.Join(kept, "\n"))
		buf.WriteByte('\n')
	}

	if buf.Len() > 0 {
		buf.WriteByte('\n')
	}
	buf.WriteString(fmt.Sprintf("auto %s\n", cfg.Interface))
	if cfg.Mode == ModeDHCP {
		buf.WriteString(fmt.Sprintf("iface %s inet dhcp\n", cfg.Interface))
	} else {
		buf.WriteString(fmt.Sprintf("iface %s inet static\n", cfg.Interface))
		buf.WriteString(fmt.Sprintf("\taddress %s\n", cfg.IP))
		buf.WriteString(fmt.Sprintf("\tnetmask %s\n", cfg.Netmask))
		if cfg.Gateway != "" {
			buf.WriteString(fmt.Sprintf("\tgateway %s\n", cfg.Gateway))
		}
		if len(cfg.DNS) > 0 {
			buf.WriteString(fmt.Sprintf("\tdns-nameservers %s\n", strings.Join(cfg.DNS, " ")))
		}
	}

	return buf.String()
}
