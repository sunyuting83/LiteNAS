package sharedriver

import "fmt"

// DebianDriver implements ShareDriver for Debian, Ubuntu, and Armbian.
type DebianDriver struct {
	runner CommandRunner
}

// NewDebianDriver creates a DebianDriver using the real command executor.
func NewDebianDriver() *DebianDriver {
	return &DebianDriver{runner: execRunner{}}
}

// ReloadSamba hot-reloads Samba configuration via smbcontrol, falling back to
// systemd/service reload or start if Samba is not yet running.
func (d *DebianDriver) ReloadSamba() error {
	if _, err := d.runner.LookPath("smbcontrol"); err == nil {
		if err := d.runner.Run("smbcontrol", "all", "reload-config"); err == nil {
			return nil
		}
	}

	fallbacks := [][]string{
		{"systemctl", "reload", "smbd"},
		{"systemctl", "start", "smbd"},
		{"service", "smbd", "reload"},
		{"service", "smbd", "start"},
	}
	var lastErr error
	for _, cmd := range fallbacks {
		if _, err := d.runner.LookPath(cmd[0]); err != nil {
			continue
		}
		if err := d.runner.Run(cmd[0], cmd[1:]...); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return fmt.Errorf("reload samba failed: %w", lastErr)
	}
	return fmt.Errorf("reload samba failed: no samba control tool found")
}

// ReloadNFS re-exports NFS share definitions via exportfs -ra.
func (d *DebianDriver) ReloadNFS() error {
	if _, err := d.runner.LookPath("exportfs"); err != nil {
		return fmt.Errorf("reload nfs failed: exportfs not found: %w", err)
	}
	return d.runner.Run("exportfs", "-ra")
}
