package sysdriver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// AlpineDriver implements SystemDriver for Alpine Linux (OpenRC + /etc/localtime symlink).
type AlpineDriver struct {
	osReleasePath  string
	procKernelPath string
	procUptimePath string
	timezonePath   string
	localtimePath  string
	zoneinfoDir    string
	initDir        string
	runner         CommandRunner
	now            func() time.Time
}

// NewAlpineDriver creates an AlpineDriver using standard system paths.
func NewAlpineDriver() *AlpineDriver {
	return &AlpineDriver{
		osReleasePath:  defaultOSReleasePath,
		procKernelPath: defaultProcKernelPath,
		procUptimePath: defaultProcUptimePath,
		timezonePath:   defaultTimezonePath,
		localtimePath:  defaultLocaltimePath,
		zoneinfoDir:    DefaultZoneinfoDir,
		initDir:        defaultInitDir,
		runner:         execRunner{},
		now:            time.Now,
	}
}

func (d *AlpineDriver) GetInfo() (*SystemInfo, error) {
	hostname, _ := os.Hostname()
	tz := readCurrentTimezone(d.timezonePath, d.localtimePath, d.zoneinfoDir)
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

func (d *AlpineDriver) readNTPEnabled() bool {
	for _, svc := range []string{"chronyd", "ntpd"} {
		if err := d.runner.Run("rc-service", svc, "status"); err == nil {
			return true
		}
	}
	return false
}

func (d *AlpineDriver) SetTimezone(tz string) error {
	if err := ValidateTimezone(d.zoneinfoDir, tz); err != nil {
		return err
	}

	target := filepath.Join(d.zoneinfoDir, filepath.FromSlash(tz))

	if err := os.MkdirAll(filepath.Dir(d.localtimePath), 0755); err != nil {
		return fmt.Errorf("create localtime dir: %w", err)
	}
	tmpLink := d.localtimePath + ".litenas.tmp"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(target, tmpLink); err != nil {
		return fmt.Errorf("create timezone symlink: %w", err)
	}
	if err := os.Rename(tmpLink, d.localtimePath); err != nil {
		_ = os.Remove(tmpLink)
		return fmt.Errorf("replace %s: %w", d.localtimePath, err)
	}

	if err := os.MkdirAll(filepath.Dir(d.timezonePath), 0755); err != nil {
		return fmt.Errorf("create timezone dir: %w", err)
	}
	if err := os.WriteFile(d.timezonePath, []byte(tz+"\n"), 0644); err != nil {
		return fmt.Errorf("write %s: %w", d.timezonePath, err)
	}

	return nil
}

func (d *AlpineDriver) detectNTPService() (string, error) {
	candidates := []string{"chronyd", "ntpd"}
	for _, svc := range candidates {
		initScript := filepath.Join(d.initDir, svc)
		if info, err := os.Stat(initScript); err == nil && !info.IsDir() {
			return svc, nil
		}
	}
	for _, svc := range candidates {
		if _, err := d.runner.LookPath(svc); err == nil {
			return svc, nil
		}
	}
	return "", errors.New("no supported NTP service (chronyd or ntpd) found")
}

func (d *AlpineDriver) SetNTP(enabled bool) error {
	svc, err := d.detectNTPService()
	if err != nil {
		return err
	}

	if enabled {
		if err := d.runner.Run("rc-update", "add", svc, "default"); err != nil {
			return err
		}
		return d.runner.Run("rc-service", svc, "start")
	}

	// Stop service (best-effort if already stopped), then remove from default runlevel.
	_ = d.runner.Run("rc-service", svc, "stop")
	return d.runner.Run("rc-update", "del", svc, "default")
}

func (d *AlpineDriver) Reboot() error {
	return syncAndRun(d.runner, []string{"reboot"})
}

func (d *AlpineDriver) Shutdown() error {
	return syncAndRun(d.runner, []string{"poweroff"})
}
