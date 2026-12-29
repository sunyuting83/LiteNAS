package sysdriver

import (
	"bufio"
	"os"
	"runtime"
	"strings"
	"time"
)

// DebianDriver implements SystemDriver for Debian, Ubuntu, and Armbian using systemd/timedatectl.
type DebianDriver struct {
	osReleasePath  string
	procKernelPath string
	procUptimePath string
	timezonePath   string
	localtimePath  string
	zoneinfoDir    string
	runner         CommandRunner
	now            func() time.Time
}

// NewDebianDriver creates a DebianDriver using standard system paths.
func NewDebianDriver() *DebianDriver {
	return &DebianDriver{
		osReleasePath:  defaultOSReleasePath,
		procKernelPath: defaultProcKernelPath,
		procUptimePath: defaultProcUptimePath,
		timezonePath:   defaultTimezonePath,
		localtimePath:  defaultLocaltimePath,
		zoneinfoDir:    DefaultZoneinfoDir,
		runner:         execRunner{},
		now:            time.Now,
	}
}

func (d *DebianDriver) GetInfo() (*SystemInfo, error) {
	hostname, _ := os.Hostname()
	tz := d.readTimezone()
	now := time.Now()
	if d.now != nil {
		now = d.now()
	}

	return &SystemInfo{
		Hostname:      hostname,
		OS:            readOSPrettyName(d.osReleasePath),
		Kernel:        readKernelVersion(d.procKernelPath, d.runner),
		Arch:          runtime.GOARCH,
		UptimeSeconds: readUptimeSeconds(d.procUptimePath),
		Timezone:      tz,
		CurrentTime:   formatCurrentTime(tz, now),
		NtpEnabled:    d.readNTPEnabled(),
	}, nil
}

func (d *DebianDriver) readTimezone() string {
	if out, err := d.runner.Output("timedatectl", "show", "-p", "Timezone", "--value"); err == nil {
		if tz := strings.TrimSpace(string(out)); tz != "" && tz != "n/a" {
			return tz
		}
	}
	return readCurrentTimezone(d.timezonePath, d.localtimePath, d.zoneinfoDir)
}

func (d *DebianDriver) readNTPEnabled() bool {
	if out, err := d.runner.Output("timedatectl", "show", "-p", "NTP", "--value"); err == nil {
		val := strings.ToLower(strings.TrimSpace(string(out)))
		if val == "yes" || val == "true" {
			return true
		}
		if val == "no" || val == "false" {
			return false
		}
	}

	if out, err := d.runner.Output("timedatectl", "status"); err == nil {
		scanner := bufio.NewScanner(strings.NewReader(string(out)))
		for scanner.Scan() {
			line := strings.ToLower(strings.TrimSpace(scanner.Text()))
			if strings.HasPrefix(line, "ntp service:") {
				return strings.Contains(line, "active") && !strings.Contains(line, "inactive")
			}
			if strings.HasPrefix(line, "ntp enabled:") {
				return strings.Contains(line, "yes")
			}
			if strings.HasPrefix(line, "systemd-timesyncd.service active:") {
				return strings.Contains(line, "yes")
			}
		}
	}

	return false
}

func (d *DebianDriver) SetTimezone(tz string) error {
	if err := ValidateTimezone(d.zoneinfoDir, tz); err != nil {
		return err
	}
	return d.runner.Run("timedatectl", "set-timezone", tz)
}

func (d *DebianDriver) SetNTP(enabled bool) error {
	val := "false"
	if enabled {
		val = "true"
	}
	return d.runner.Run("timedatectl", "set-ntp", val)
}

func (d *DebianDriver) Reboot() error {
	return syncAndRun(
		d.runner,
		[]string{"reboot"},
		[]string{"systemctl", "reboot"},
		[]string{"shutdown", "-r", "now"},
	)
}

func (d *DebianDriver) Shutdown() error {
	return syncAndRun(
		d.runner,
		[]string{"poweroff"},
		[]string{"systemctl", "poweroff"},
		[]string{"shutdown", "-h", "now"},
	)
}
