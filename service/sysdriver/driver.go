package sysdriver

import (
	"LiteNAS/service/netdriver"
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultZoneinfoDir is the standard Linux timezone database directory.
	DefaultZoneinfoDir = "/usr/share/zoneinfo"

	defaultOSReleasePath  = "/etc/os-release"
	defaultProcKernelPath = "/proc/sys/kernel/osrelease"
	defaultProcUptimePath = "/proc/uptime"
	defaultTimezonePath   = "/etc/timezone"
	defaultLocaltimePath  = "/etc/localtime"
	defaultInitDir        = "/etc/init.d"
)

var validTimezoneRegex = regexp.MustCompile(`^[a-zA-Z0-9._+\-/]+$`)

// SystemInfo represents host overview metadata.
type SystemInfo struct {
	Hostname      string `json:"hostname"`
	OS            string `json:"os"`
	Kernel        string `json:"kernel"`
	Arch          string `json:"arch"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	Timezone      string `json:"timezone"`
	CurrentTime   string `json:"current_time"`
	NtpEnabled    bool   `json:"ntp_enabled"`
}

// SystemDriver defines the unified OS host & power management contract.
// Hostname persistence is managed at the controller/database layer via system_settings.
type SystemDriver interface {
	GetInfo() (*SystemInfo, error)
	SetTimezone(tz string) error
	SetNTP(enabled bool) error
	Reboot() error
	Shutdown() error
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
// the matching SystemDriver implementation.
func NewDriver() (SystemDriver, error) {
	return NewDriverFromOSRelease(defaultOSReleasePath)
}

// NewDriverFromOSRelease detects the distribution from the given os-release file path.
func NewDriverFromOSRelease(osReleasePath string) (SystemDriver, error) {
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
		if _, err := exec.LookPath("timedatectl"); err == nil {
			return NewDebianDriver(), nil
		}
		if _, err := exec.LookPath("rc-service"); err == nil {
			return NewAlpineDriver(), nil
		}
		return nil, fmt.Errorf("unsupported Linux distribution in %s", osReleasePath)
	}
}

// ValidateTimezone ensures tz is a safe IANA timezone path pointing to a regular file
// inside zoneinfoDir (rejecting path traversal and invalid characters).
func ValidateTimezone(zoneinfoDir, tz string) error {
	if tz == "" {
		return errors.New("timezone cannot be empty")
	}
	if strings.HasPrefix(tz, "/") || strings.Contains(tz, "\\") || strings.Contains(tz, "\x00") {
		return fmt.Errorf("invalid timezone %q", tz)
	}
	if strings.Contains(tz, "..") {
		return fmt.Errorf("invalid timezone %q: path traversal is not allowed", tz)
	}
	if !validTimezoneRegex.MatchString(tz) {
		return fmt.Errorf("invalid timezone %q: contains disallowed characters", tz)
	}

	absBase, err := filepath.Abs(zoneinfoDir)
	if err != nil {
		return fmt.Errorf("resolve zoneinfo directory: %w", err)
	}
	fullPath := filepath.Join(absBase, filepath.FromSlash(tz))
	absFull, err := filepath.Abs(fullPath)
	if err != nil {
		return fmt.Errorf("resolve timezone path: %w", err)
	}
	if !strings.HasPrefix(absFull, absBase+string(filepath.Separator)) {
		return fmt.Errorf("invalid timezone %q: outside zoneinfo directory", tz)
	}

	info, err := os.Stat(absFull)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("timezone %q does not exist", tz)
		}
		return fmt.Errorf("stat timezone %q: %w", tz, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("timezone %q is not a valid timezone file", tz)
	}

	// Ensure resolved symlinks remain inside the resolved zoneinfo root.
	realBase, errBase := filepath.EvalSymlinks(absBase)
	realFull, errFull := filepath.EvalSymlinks(absFull)
	if errBase == nil && errFull == nil {
		if !strings.HasPrefix(realFull, realBase+string(filepath.Separator)) {
			return fmt.Errorf("invalid timezone %q: symlink escapes zoneinfo directory", tz)
		}
	}

	return nil
}

// ListTimezones returns a sorted list of available IANA timezones.
// It tries `timedatectl list-timezones` first and falls back to walking DefaultZoneinfoDir.
func ListTimezones() ([]string, error) {
	return listTimezonesWith(execRunner{}, DefaultZoneinfoDir)
}

func listTimezonesWith(runner CommandRunner, zoneinfoDir string) ([]string, error) {
	if _, err := runner.LookPath("timedatectl"); err == nil {
		if out, err := runner.Output("timedatectl", "list-timezones"); err == nil {
			var zones []string
			seen := make(map[string]struct{})
			scanner := bufio.NewScanner(strings.NewReader(string(out)))
			for scanner.Scan() {
				tz := strings.TrimSpace(scanner.Text())
				if tz == "" {
					continue
				}
				if _, ok := seen[tz]; !ok {
					seen[tz] = struct{}{}
					zones = append(zones, tz)
				}
			}
			if len(zones) > 0 {
				sort.Strings(zones)
				return zones, nil
			}
		}
	}
	return walkZoneinfo(zoneinfoDir)
}

func walkZoneinfo(zoneinfoDir string) ([]string, error) {
	absBase, err := filepath.Abs(zoneinfoDir)
	if err != nil {
		return nil, fmt.Errorf("resolve zoneinfo dir: %w", err)
	}

	skipTopDirs := map[string]bool{
		"posix":   true,
		"right":   true,
		"SystemV": true,
	}
	skipNames := map[string]bool{
		"localtime":   true,
		"posixrules":  true,
		"leapseconds": true,
		"Factory":     true,
		"SECURITY":    true,
		"+VERSION":    true,
	}

	seen := make(map[string]struct{})
	err = filepath.WalkDir(absBase, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == absBase {
			return nil
		}
		rel, err := filepath.Rel(absBase, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		top := relSlash
		if idx := strings.IndexByte(relSlash, '/'); idx >= 0 {
			top = relSlash[:idx]
		}
		if d.IsDir() {
			if skipTopDirs[top] || len(top) == 0 || top[0] < 'A' || top[0] > 'Z' {
				return filepath.SkipDir
			}
			return nil
		}
		if skipNames[d.Name()] || skipNames[relSlash] {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".tab") || strings.HasSuffix(d.Name(), ".list") || strings.HasSuffix(d.Name(), ".zi") {
			return nil
		}
		if len(top) == 0 || top[0] < 'A' || top[0] > 'Z' {
			return nil
		}
		// Only include regular files or symlinks resolving to regular files.
		if d.Type()&fs.ModeSymlink != 0 {
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		seen[relSlash] = struct{}{}
		return nil
	})
	if err != nil {
		return nil, err
	}

	zones := make([]string, 0, len(seen))
	for tz := range seen {
		zones = append(zones, tz)
	}
	sort.Strings(zones)
	return zones, nil
}

func readOSPrettyName(osReleasePath string) string {
	data, err := os.ReadFile(osReleasePath)
	if err != nil {
		return runtime.GOOS
	}
	var prettyName, name, version string
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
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
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "PRETTY_NAME":
			prettyName = val
		case "NAME":
			name = val
		case "VERSION":
			version = val
		}
	}
	if prettyName != "" {
		return prettyName
	}
	if name != "" {
		if version != "" {
			return name + " " + version
		}
		return name
	}
	return runtime.GOOS
}

func readKernelVersion(procKernelPath string, runner CommandRunner) string {
	if data, err := os.ReadFile(procKernelPath); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v
		}
	}
	if out, err := runner.Output("uname", "-r"); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	return ""
}

func readUptimeSeconds(procUptimePath string) int64 {
	data, err := os.ReadFile(procUptimePath)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || secs < 0 {
		return 0
	}
	return int64(secs)
}

func readCurrentTimezone(etcTimezonePath, localtimePath, zoneinfoDir string) string {
	if data, err := os.ReadFile(etcTimezonePath); err == nil {
		if tz := strings.TrimSpace(string(data)); tz != "" {
			return tz
		}
	}
	if target, err := os.Readlink(localtimePath); err == nil {
		cleanTarget := filepath.ToSlash(filepath.Clean(target))
		prefixes := []string{
			strings.TrimSuffix(filepath.ToSlash(zoneinfoDir), "/") + "/",
			"/usr/share/zoneinfo/",
			"../usr/share/zoneinfo/",
		}
		for _, prefix := range prefixes {
			if idx := strings.Index(cleanTarget, prefix); idx >= 0 {
				if tz := strings.TrimSpace(cleanTarget[idx+len(prefix):]); tz != "" {
					return tz
				}
			}
		}
	}
	return time.Now().Location().String()
}

func formatCurrentTime(tz string, now time.Time) string {
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return now.In(loc).Format(time.RFC3339)
		}
	}
	return now.Format(time.RFC3339)
}

func syncAndRun(runner CommandRunner, primaryCmd []string, fallbacks ...[]string) error {
	_ = runner.Run("sync")

	candidates := append([][]string{primaryCmd}, fallbacks...)
	var lastErr error
	for _, cmd := range candidates {
		if len(cmd) == 0 {
			continue
		}
		if _, err := runner.LookPath(cmd[0]); err != nil {
			lastErr = err
			continue
		}
		return runner.Run(cmd[0], cmd[1:]...)
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("no power command available")
}
