package sysdriver

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type recordedCmd struct {
	name string
	args []string
}

type mockRunner struct {
	calls     []recordedCmd
	outputs   map[string]string
	runErrs   map[string]error
	lookPaths map[string]bool
}

func newMockRunner() *mockRunner {
	return &mockRunner{
		outputs:   make(map[string]string),
		runErrs:   make(map[string]error),
		lookPaths: make(map[string]bool),
	}
}

func cmdKey(name string, args ...string) string {
	if len(args) == 0 {
		return name
	}
	return name + " " + strings.Join(args, " ")
}

func (m *mockRunner) Run(name string, args ...string) error {
	if len(args) == 0 {
		args = nil
	}
	m.calls = append(m.calls, recordedCmd{name: name, args: args})
	if err, ok := m.runErrs[cmdKey(name, args...)]; ok {
		return err
	}
	return nil
}

func (m *mockRunner) Output(name string, args ...string) ([]byte, error) {
	k := cmdKey(name, args...)
	if err, ok := m.runErrs[k]; ok {
		return nil, err
	}
	if out, ok := m.outputs[k]; ok {
		return []byte(out), nil
	}
	return nil, errors.New("mock output not configured: " + k)
}

func (m *mockRunner) LookPath(file string) (string, error) {
	if ok, exists := m.lookPaths[file]; exists {
		if ok {
			return "/usr/bin/" + file, nil
		}
		return "", errors.New("not found: " + file)
	}
	return "/usr/bin/" + file, nil
}

func createFakeZoneinfo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, rel := range []string{
		"UTC",
		"Asia/Shanghai",
		"America/New_York",
		"Europe/London",
		"posix/UTC",
		"right/UTC",
		"zone.tab",
		"localtime",
		"leap-seconds.list",
		"tzdata.zi",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("TZif2"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestNewDriverFromOSRelease(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name     string
		content  string
		wantType interface{}
	}{
		{"debian", "ID=debian\nPRETTY_NAME=\"Debian GNU/Linux 12\"\n", &DebianDriver{}},
		{"armbian", "ID=armbian\nID_LIKE=debian\nPRETTY_NAME=\"Armbian 24.11\"\n", &DebianDriver{}},
		{"ubuntu", "ID=ubuntu\nPRETTY_NAME=\"Ubuntu 24.04\"\n", &DebianDriver{}},
		{"alpine", "ID=alpine\nPRETTY_NAME=\"Alpine Linux v3.20\"\n", &AlpineDriver{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".release")
			if err := os.WriteFile(p, []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}
			drv, err := NewDriverFromOSRelease(p)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if reflect.TypeOf(drv) != reflect.TypeOf(tc.wantType) {
				t.Fatalf("got %T, want %T", drv, tc.wantType)
			}
		})
	}
}

func TestValidateTimezone(t *testing.T) {
	zoneDir := createFakeZoneinfo(t)

	// Add an outside file and a symlink pointing outside zoneinfo.
	outside := filepath.Join(t.TempDir(), "escape")
	if err := os.WriteFile(outside, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(zoneDir, "EvilZone")); err != nil {
		t.Fatal(err)
	}

	valid := []string{"UTC", "Asia/Shanghai", "America/New_York"}
	for _, tz := range valid {
		if err := ValidateTimezone(zoneDir, tz); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", tz, err)
		}
	}

	invalid := []string{
		"",
		"../etc/passwd",
		"Asia/../../etc/passwd",
		"/etc/passwd",
		"Asia", // directory
		"Asia/NonExistent",
		"UTC; rm -rf /",
		"Asia\\Shanghai",
		"EvilZone", // symlink escape
	}
	for _, tz := range invalid {
		if err := ValidateTimezone(zoneDir, tz); err == nil {
			t.Errorf("expected %q to be rejected", tz)
		}
	}
}

func TestWalkZoneinfoAndListTimezones(t *testing.T) {
	zoneDir := createFakeZoneinfo(t)

	runner := newMockRunner()
	runner.lookPaths["timedatectl"] = false
	zones, err := listTimezonesWith(runner, zoneDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"America/New_York", "Asia/Shanghai", "Europe/London", "UTC"}
	if !reflect.DeepEqual(zones, want) {
		t.Fatalf("got %v, want %v", zones, want)
	}

	runner2 := newMockRunner()
	runner2.lookPaths["timedatectl"] = true
	runner2.outputs["timedatectl list-timezones"] = "UTC\nAsia/Shanghai\nAmerica/New_York\nUTC\n"
	zones2, err := listTimezonesWith(runner2, zoneDir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want2 := []string{"America/New_York", "Asia/Shanghai", "UTC"}
	if !reflect.DeepEqual(zones2, want2) {
		t.Fatalf("got %v, want %v", zones2, want2)
	}
}

func TestDebianDriverOperations(t *testing.T) {
	dir := t.TempDir()
	zoneDir := createFakeZoneinfo(t)
	osRel := filepath.Join(dir, "os-release")
	kern := filepath.Join(dir, "osrelease")
	uptime := filepath.Join(dir, "uptime")
	_ = os.WriteFile(osRel, []byte(`PRETTY_NAME="Armbian 24.x (Debian 12)"`+"\n"), 0644)
	_ = os.WriteFile(kern, []byte("6.1.99\n"), 0644)
	_ = os.WriteFile(uptime, []byte("86400.42 12345.00\n"), 0644)

	runner := newMockRunner()
	runner.outputs["timedatectl show -p Timezone --value"] = "Asia/Shanghai\n"
	runner.outputs["timedatectl show -p NTP --value"] = "yes\n"

	drv := &DebianDriver{
		osReleasePath:  osRel,
		procKernelPath: kern,
		procUptimePath: uptime,
		timezonePath:   filepath.Join(dir, "timezone"),
		localtimePath:  filepath.Join(dir, "localtime"),
		zoneinfoDir:    zoneDir,
		runner:         runner,
		now:            func() time.Time { return time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC) },
	}

	info, err := drv.GetInfo()
	if err != nil {
		t.Fatalf("GetInfo error: %v", err)
	}
	if info.OS != "Armbian 24.x (Debian 12)" || info.Kernel != "6.1.99" || info.UptimeSeconds != 86400 || info.Timezone != "Asia/Shanghai" || !info.NtpEnabled {
		t.Fatalf("unexpected info: %+v", info)
	}

	if err := drv.SetTimezone("Asia/Shanghai"); err != nil {
		t.Fatalf("SetTimezone error: %v", err)
	}
	if err := drv.SetNTP(false); err != nil {
		t.Fatalf("SetNTP error: %v", err)
	}
	if err := drv.Reboot(); err != nil {
		t.Fatalf("Reboot error: %v", err)
	}
	if err := drv.Shutdown(); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}

	wantCalls := []recordedCmd{
		{name: "timedatectl", args: []string{"set-timezone", "Asia/Shanghai"}},
		{name: "timedatectl", args: []string{"set-ntp", "false"}},
		{name: "sync"},
		{name: "reboot"},
		{name: "sync"},
		{name: "poweroff"},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", runner.calls, wantCalls)
	}
}

func TestAlpineDriverOperations(t *testing.T) {
	dir := t.TempDir()
	zoneDir := createFakeZoneinfo(t)
	initDir := filepath.Join(dir, "init.d")
	_ = os.MkdirAll(initDir, 0755)
	_ = os.WriteFile(filepath.Join(initDir, "chronyd"), []byte("#!/sbin/openrc-run\n"), 0755)

	tzFile := filepath.Join(dir, "timezone")
	localtime := filepath.Join(dir, "localtime")

	runner := newMockRunner()
	drv := &AlpineDriver{
		osReleasePath:  filepath.Join(dir, "os-release"),
		procKernelPath: filepath.Join(dir, "osrelease"),
		procUptimePath: filepath.Join(dir, "uptime"),
		timezonePath:   tzFile,
		localtimePath:  localtime,
		zoneinfoDir:    zoneDir,
		initDir:        initDir,
		runner:         runner,
		now:            time.Now,
	}

	if err := drv.SetTimezone("Asia/Shanghai"); err != nil {
		t.Fatalf("SetTimezone error: %v", err)
	}
	target, err := os.Readlink(localtime)
	if err != nil {
		t.Fatalf("Readlink error: %v", err)
	}
	if target != filepath.Join(zoneDir, "Asia/Shanghai") {
		t.Fatalf("symlink target = %q, want %q", target, filepath.Join(zoneDir, "Asia/Shanghai"))
	}
	data, err := os.ReadFile(tzFile)
	if err != nil || string(data) != "Asia/Shanghai\n" {
		t.Fatalf("timezone file = %q (err=%v)", string(data), err)
	}

	if err := drv.SetNTP(true); err != nil {
		t.Fatalf("SetNTP(true) error: %v", err)
	}
	if err := drv.SetNTP(false); err != nil {
		t.Fatalf("SetNTP(false) error: %v", err)
	}
	if err := drv.Reboot(); err != nil {
		t.Fatalf("Reboot error: %v", err)
	}

	wantCalls := []recordedCmd{
		{name: "rc-update", args: []string{"add", "chronyd", "default"}},
		{name: "rc-service", args: []string{"chronyd", "start"}},
		{name: "rc-service", args: []string{"chronyd", "stop"}},
		{name: "rc-update", args: []string{"del", "chronyd", "default"}},
		{name: "sync"},
		{name: "reboot"},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("calls = %+v, want %+v", runner.calls, wantCalls)
	}

	info, err := drv.GetInfo()
	if err != nil {
		t.Fatalf("GetInfo error: %v", err)
	}
	if info.Timezone != "Asia/Shanghai" || !info.NtpEnabled {
		t.Fatalf("unexpected alpine info: %+v", info)
	}
}
