package sharedriver

import "fmt"

// AlpineDriver implements ShareDriver for Alpine Linux (OpenRC).
type AlpineDriver struct {
	runner CommandRunner
}

// NewAlpineDriver creates an AlpineDriver using the real command executor.
func NewAlpineDriver() *AlpineDriver {
	return &AlpineDriver{runner: execRunner{}}
}

// ReloadSamba hot-reloads Samba configuration via smbcontrol, falling back to
// OpenRC rc-service reload/start if Samba is not yet running.
func (d *AlpineDriver) ReloadSamba() error {
	if _, err := d.runner.LookPath("smbcontrol"); err == nil {
		if err := d.runner.Run("smbcontrol", "all", "reload-config"); err == nil {
			return nil
		}
	}

	fallbacks := [][]string{
		{"rc-service", "samba", "reload"},
		{"rc-service", "smbd", "reload"},
		{"rc-service", "samba", "start"},
		{"rc-service", "smbd", "start"},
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
func (d *AlpineDriver) ReloadNFS() error {
	if _, err := d.runner.LookPath("exportfs"); err != nil {
		return fmt.Errorf("reload nfs failed: exportfs not found: %w", err)
	}
	return d.runner.Run("exportfs", "-ra")
}
