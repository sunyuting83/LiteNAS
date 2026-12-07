package netdriver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedCmd struct {
	name string
	args []string
}

type fakeRunner struct {
	mu       sync.Mutex
	cmds     []recordedCmd
	outputs  map[string]string
	runErrs  map[string]error
	lookPath map[string]bool
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		outputs:  make(map[string]string),
		runErrs:  make(map[string]error),
		lookPath: make(map[string]bool),
	}
}

func (r *fakeRunner) key(name string, args ...string) string {
	if len(args) == 0 {
		return name
	}
	return name + " " + strings.Join(args, " ")
}

func (r *fakeRunner) Run(name string, args ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cmds = append(r.cmds, recordedCmd{name: name, args: append([]string{}, args...)})
	if err, ok := r.runErrs[r.key(name, args...)]; ok {
		return err
	}
	if err, ok := r.runErrs[name]; ok {
		return err
	}
	return nil
}

func (r *fakeRunner) Output(name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := r.key(name, args...)
	if err, ok := r.runErrs[k]; ok {
		return nil, err
	}
	if out, ok := r.outputs[k]; ok {
		return []byte(out), nil
	}
	return nil, errors.New("unexpected output command: " + k)
}

func (r *fakeRunner) LookPath(file string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lookPath[file] {
		return "/usr/bin/" + file, nil
	}
	return "", errors.New("not found: " + file)
}

func (r *fakeRunner) hasCommand(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.cmds {
		if strings.HasPrefix(r.key(c.name, c.args...), prefix) {
			return true
		}
	}
	return false
}

func TestDetectDistroAndFactory(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"alpine", "NAME=\"Alpine Linux\"\nID=alpine\n", DistroAlpine},
		{"debian", "ID=debian\nNAME=\"Debian GNU/Linux\"\n", DistroDebian},
		{"ubuntu", "ID=ubuntu\nID_LIKE=debian\n", DistroDebian},
		{"armbian", "ID=armbian\nID_LIKE=\"debian ubuntu\"\n", DistroDebian},
		{"unknown", "ID=arch\n", DistroUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectDistro(tc.content); got != tc.want {
				t.Fatalf("DetectDistro() = %q, want %q", got, tc.want)
			}
		})
	}

	dir := t.TempDir()
	alpinePath := filepath.Join(dir, "os-release-alpine")
	if err := os.WriteFile(alpinePath, []byte("ID=alpine\n"), 0644); err != nil {
		t.Fatal(err)
	}
	drv, err := NewDriverFromOSRelease(alpinePath)
	if err != nil {
		t.Fatalf("NewDriverFromOSRelease(alpine) error: %v", err)
	}
	if _, ok := drv.(*AlpineDriver); !ok {
		t.Fatalf("expected *AlpineDriver, got %T", drv)
	}

	armbianPath := filepath.Join(dir, "os-release-armbian")
	if err := os.WriteFile(armbianPath, []byte("ID=armbian\nID_LIKE=debian\n"), 0644); err != nil {
		t.Fatal(err)
	}
	drv, err = NewDriverFromOSRelease(armbianPath)
	if err != nil {
		t.Fatalf("NewDriverFromOSRelease(armbian) error: %v", err)
	}
	if _, ok := drv.(*DebianDriver); !ok {
		t.Fatalf("expected *DebianDriver, got %T", drv)
	}
}

func TestValidation(t *testing.T) {
	validStatic := &NetConfig{
		Interface: "eth0",
		Mode:      ModeStatic,
		IP:        "192.168.1.100",
		Netmask:   "255.255.255.0",
		Gateway:   "192.168.1.1",
		DNS:       []string{"114.114.114.114", "8.8.8.8"},
	}
	if err := ValidateNetConfig(validStatic); err != nil {
		t.Fatalf("expected valid static config, got %v", err)
	}

	invalidCases := []*NetConfig{
		{Interface: "eth0;rm -rf /", Mode: ModeDHCP},
		{Interface: "eth0\nid", Mode: ModeDHCP},
		{Interface: "eth0", Mode: "auto"},
		{Interface: "eth0", Mode: ModeStatic, IP: "999.1.1.1", Netmask: "255.255.255.0"},
		{Interface: "eth0", Mode: ModeStatic, IP: "192.168.1.10", Netmask: "255.0.255.0"},
		{Interface: "eth0", Mode: ModeStatic, IP: "192.168.1.10", Netmask: "255.255.255.0", Gateway: "bad-gw"},
		{Interface: "eth0", Mode: ModeStatic, IP: "192.168.1.10", Netmask: "255.255.255.0", DNS: []string{"1.2.3.4;echo"}},
	}
	for i, tc := range invalidCases {
		if err := ValidateNetConfig(tc); err == nil {
			t.Fatalf("case %d: expected validation error for %+v", i, tc)
		}
	}
}

func TestAlpineDriver(t *testing.T) {
	dir := t.TempDir()
	ifacesPath := filepath.Join(dir, "interfaces")
	resolvPath := filepath.Join(dir, "resolv.conf")
	sysctlPath := filepath.Join(dir, "99-litenas-ipv6.conf")

	initial := `auto lo
iface lo inet loopback

auto eth0
iface eth0 inet dhcp

auto eth1
iface eth1 inet static
	address 10.0.0.2
	netmask 255.255.255.0
`
	if err := os.WriteFile(ifacesPath, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resolvPath, []byte("nameserver 1.1.1.1\n"), 0644); err != nil {
		t.Fatal(err)
	}

	runner := newFakeRunner()
	runner.lookPath["rc-service"] = true

	drv := &AlpineDriver{
		interfacesPath: ifacesPath,
		resolvPath:     resolvPath,
		sysctlPath:     sysctlPath,
		runner:         runner,
	}

	got, err := drv.GetConfig("eth1")
	if err != nil {
		t.Fatalf("GetConfig(eth1) error: %v", err)
	}
	if got.Mode != ModeStatic || got.IP != "10.0.0.2" || got.Netmask != "255.255.255.0" {
		t.Fatalf("unexpected GetConfig(eth1): %+v", got)
	}

	newCfg := &NetConfig{
		Interface: "eth0",
		Mode:      ModeStatic,
		IP:        "192.168.1.100",
		Netmask:   "255.255.255.0",
		Gateway:   "192.168.1.1",
		DNS:       []string{"114.114.114.114", "8.8.8.8"},
	}

	if err := drv.ApplyTemporary(newCfg); err != nil {
		t.Fatalf("ApplyTemporary error: %v", err)
	}
	if !runner.hasCommand("ip addr add 192.168.1.100/24 dev eth0") {
		t.Fatalf("expected ip addr add command, got %+v", runner.cmds)
	}
	if !runner.hasCommand("ip route replace default via 192.168.1.1 dev eth0") {
		t.Fatalf("expected ip route replace command, got %+v", runner.cmds)
	}

	if err := drv.SavePermanent(newCfg); err != nil {
		t.Fatalf("SavePermanent error: %v", err)
	}
	if !runner.hasCommand("rc-service networking restart") {
		t.Fatalf("expected rc-service networking restart, got %+v", runner.cmds)
	}

	data, err := os.ReadFile(ifacesPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.Contains(content, "iface lo inet loopback") || !strings.Contains(content, "iface eth1 inet static") {
		t.Fatalf("expected lo and eth1 preserved in interfaces:\n%s", content)
	}
	if !strings.Contains(content, "address 192.168.1.100") || !strings.Contains(content, "gateway 192.168.1.1") {
		t.Fatalf("expected eth0 static config in interfaces:\n%s", content)
	}

	if err := drv.SetIPv6("eth0", true); err != nil {
		t.Fatalf("SetIPv6(true) error: %v", err)
	}
	if !runner.hasCommand("sysctl -w net.ipv6.conf.eth0.disable_ipv6=0") || !runner.hasCommand("sysctl -w net.ipv6.conf.eth0.accept_ra=1") {
		t.Fatalf("expected sysctl ipv6 enable commands, got %+v", runner.cmds)
	}
	sysctlBytes, err := os.ReadFile(sysctlPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sysctlBytes), "net.ipv6.conf.eth0.disable_ipv6 = 0") {
		t.Fatalf("unexpected sysctl file:\n%s", string(sysctlBytes))
	}
}

func TestDebianDriverNMCLIAndNetplan(t *testing.T) {
	t.Run("nmcli", func(t *testing.T) {
		dir := t.TempDir()
		runner := newFakeRunner()
		runner.lookPath["nmcli"] = true
		runner.outputs["nmcli -t -f RUNNING general"] = "running\n"
		runner.outputs["nmcli -t -f NAME,DEVICE con show --active"] = "Wired connection 1:eth0\n"
		runner.outputs["nmcli -t -f ipv4.method,ipv4.addresses,ipv4.gateway,ipv4.dns con show Wired connection 1"] =
			"ipv4.method:manual\nipv4.addresses:192.168.1.50/24\nipv4.gateway:192.168.1.1\nipv4.dns:114.114.114.114,8.8.8.8\n"

		drv := &DebianDriver{
			netplanDir:       dir,
			nmConnectionsDir: dir,
			resolvPath:       filepath.Join(dir, "resolv.conf"),
			sysctlPath:       filepath.Join(dir, "99-litenas-ipv6.conf"),
			runner:           runner,
			backend:          backendAuto,
		}

		cfg, err := drv.GetConfig("eth0")
		if err != nil {
			t.Fatalf("GetConfig error: %v", err)
		}
		if cfg.Mode != ModeStatic || cfg.IP != "192.168.1.50" || cfg.Netmask != "255.255.255.0" || cfg.Gateway != "192.168.1.1" || len(cfg.DNS) != 2 {
			t.Fatalf("unexpected nmcli GetConfig: %+v", cfg)
		}

		if err := drv.SavePermanent(&NetConfig{
			Interface: "eth0",
			Mode:      ModeStatic,
			IP:        "192.168.1.100",
			Netmask:   "255.255.255.0",
			Gateway:   "192.168.1.1",
			DNS:       []string{"8.8.8.8"},
		}); err != nil {
			t.Fatalf("SavePermanent(nmcli) error: %v", err)
		}
		if !runner.hasCommand("nmcli con mod Wired connection 1") || !runner.hasCommand("nmcli con up Wired connection 1") {
			t.Fatalf("expected nmcli con mod/up commands, got %+v", runner.cmds)
		}
	})

	t.Run("netplan fallback", func(t *testing.T) {
		dir := t.TempDir()
		runner := newFakeRunner()
		// nmcli unavailable -> falls back to netplan
		drv := &DebianDriver{
			netplanDir:       dir,
			nmConnectionsDir: dir,
			resolvPath:       filepath.Join(dir, "resolv.conf"),
			sysctlPath:       filepath.Join(dir, "99-litenas-ipv6.conf"),
			runner:           runner,
			backend:          backendAuto,
		}

		cfg := &NetConfig{
			Interface: "enp3s0",
			Mode:      ModeStatic,
			IP:        "10.10.0.5",
			Netmask:   "255.255.255.0",
			Gateway:   "10.10.0.1",
			DNS:       []string{"9.9.9.9"},
		}
		if err := drv.SavePermanent(cfg); err != nil {
			t.Fatalf("SavePermanent(netplan) error: %v", err)
		}
		if !runner.hasCommand("netplan apply") {
			t.Fatalf("expected netplan apply, got %+v", runner.cmds)
		}

		readCfg, err := drv.GetConfig("enp3s0")
		if err != nil {
			t.Fatalf("GetConfig(netplan) error: %v", err)
		}
		if readCfg.Mode != ModeStatic || readCfg.IP != "10.10.0.5" || readCfg.Gateway != "10.10.0.1" {
			t.Fatalf("unexpected netplan GetConfig: %+v", readCfg)
		}
	})
}

type mockNetworkDriver struct {
	mu             sync.Mutex
	current        *NetConfig
	tempApplied    []*NetConfig
	permSaved      []*NetConfig
	applyTempErr   error
	backupFiles    map[string][]byte
	restoredCalled bool
}

func (m *mockNetworkDriver) GetConfig(iface string) (*NetConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current == nil {
		return &NetConfig{Interface: iface, Mode: ModeDHCP, DNS: []string{}}, nil
	}
	return cloneNetConfig(m.current), nil
}

func (m *mockNetworkDriver) ApplyTemporary(cfg *NetConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.applyTempErr != nil {
		return m.applyTempErr
	}
	m.tempApplied = append(m.tempApplied, cloneNetConfig(cfg))
	m.current = cloneNetConfig(cfg)
	return nil
}

func (m *mockNetworkDriver) SavePermanent(cfg *NetConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.permSaved = append(m.permSaved, cloneNetConfig(cfg))
	m.current = cloneNetConfig(cfg)
	return nil
}

func (m *mockNetworkDriver) SetIPv6(string, bool) error { return nil }

func (m *mockNetworkDriver) BackupFiles(string) (map[string][]byte, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string][]byte, len(m.backupFiles))
	for k, v := range m.backupFiles {
		cp[k] = append([]byte{}, v...)
	}
	return cp, nil, nil
}

func (m *mockNetworkDriver) RestoreConfig(snap *Snapshot) error {
	m.mu.Lock()
	m.restoredCalled = true
	m.mu.Unlock()
	return restoreFilesFromSnapshot(snap)
}

func TestRollbackManagerConfirmAndTimeout(t *testing.T) {
	t.Run("confirm stops timer and saves permanently", func(t *testing.T) {
		dir := t.TempDir()
		resolv := filepath.Join(dir, "resolv.conf")
		_ = os.WriteFile(resolv, []byte("nameserver 1.1.1.1\n"), 0644)

		drv := &mockNetworkDriver{
			current: &NetConfig{
				Interface: "eth0",
				Mode:      ModeStatic,
				IP:        "192.168.1.10",
				Netmask:   "255.255.255.0",
				Gateway:   "192.168.1.1",
				DNS:       []string{"1.1.1.1"},
			},
		}
		mgr := NewRollbackManager(drv)
		mgr.trialTimeout = 200 * time.Millisecond
		mgr.resolvPath = resolv
		mgr.routePath = filepath.Join(dir, "missing-route")
		mgr.runner = newFakeRunner()

		newCfg := &NetConfig{
			Interface: "eth0",
			Mode:      ModeStatic,
			IP:        "192.168.1.100",
			Netmask:   "255.255.255.0",
			Gateway:   "192.168.1.1",
			DNS:       []string{"8.8.8.8"},
		}
		txID, _, err := mgr.StartTrial(newCfg)
		if err != nil {
			t.Fatalf("StartTrial error: %v", err)
		}

		// Concurrency guard: second StartTrial must fail while active.
		if _, _, err := mgr.StartTrial(newCfg); !errors.Is(err, ErrTransactionActive) {
			t.Fatalf("expected ErrTransactionActive, got %v", err)
		}

		if err := mgr.Confirm(txID); err != nil {
			t.Fatalf("Confirm error: %v", err)
		}

		// Wait past timeout to ensure timer was stopped and did not roll back.
		time.Sleep(250 * time.Millisecond)

		drv.mu.Lock()
		defer drv.mu.Unlock()
		if len(drv.permSaved) != 1 || drv.permSaved[0].IP != "192.168.1.100" {
			t.Fatalf("expected SavePermanent called once with new IP, got %+v", drv.permSaved)
		}
		if drv.restoredCalled {
			t.Fatalf("did not expect rollback after confirm")
		}
	})

	t.Run("timeout auto-rolls back snapshot", func(t *testing.T) {
		dir := t.TempDir()
		cfgFile := filepath.Join(dir, "interfaces")
		resolv := filepath.Join(dir, "resolv.conf")
		_ = os.WriteFile(cfgFile, []byte("original-config\n"), 0644)
		_ = os.WriteFile(resolv, []byte("nameserver 1.1.1.1\n"), 0644)

		drv := &mockNetworkDriver{
			current: &NetConfig{
				Interface: "eth0",
				Mode:      ModeStatic,
				IP:        "192.168.1.10",
				Netmask:   "255.255.255.0",
				Gateway:   "192.168.1.1",
				DNS:       []string{"1.1.1.1"},
			},
			backupFiles: map[string][]byte{
				cfgFile: []byte("original-config\n"),
			},
		}

		doneCh := make(chan string, 1)
		mgr := NewRollbackManager(drv)
		mgr.trialTimeout = 60 * time.Millisecond
		mgr.resolvPath = resolv
		mgr.routePath = filepath.Join(dir, "missing-route")
		mgr.runner = newFakeRunner()
		mgr.onRollback = func(txID string, _ error) {
			doneCh <- txID
		}

		txID, _, err := mgr.StartTrial(&NetConfig{
			Interface: "eth0",
			Mode:      ModeStatic,
			IP:        "192.168.1.200",
			Netmask:   "255.255.255.0",
			Gateway:   "192.168.1.1",
			DNS:       []string{"8.8.8.8"},
		})
		if err != nil {
			t.Fatalf("StartTrial error: %v", err)
		}

		// Simulate mutated files during trial.
		_ = os.WriteFile(cfgFile, []byte("mutated\n"), 0644)
		_ = os.WriteFile(resolv, []byte("nameserver 8.8.8.8\n"), 0644)

		select {
		case rolledTx := <-doneCh:
			if rolledTx != txID {
				t.Fatalf("rolled back tx %q, want %q", rolledTx, txID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for auto-rollback")
		}

		if err := mgr.Confirm(txID); !errors.Is(err, ErrTransactionNotFound) {
			t.Fatalf("expected ErrTransactionNotFound after rollback, got %v", err)
		}

		restoredCfg, _ := os.ReadFile(cfgFile)
		if string(restoredCfg) != "original-config\n" {
			t.Fatalf("config file not restored: %q", string(restoredCfg))
		}
		restoredResolv, _ := os.ReadFile(resolv)
		if string(restoredResolv) != "nameserver 1.1.1.1\n" {
			t.Fatalf("resolv.conf not restored: %q", string(restoredResolv))
		}
		drv.mu.Lock()
		defer drv.mu.Unlock()
		if drv.current.IP != "192.168.1.10" {
			t.Fatalf("expected runtime IP restored to 192.168.1.10, got %q", drv.current.IP)
		}
	})
}

func TestParseProcNetRoute(t *testing.T) {
	sample := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	0101A8C0	0003	0	0	100	00000000	0	0	0
eth0	0001A8C0	00000000	0001	0	0	100	00FFFFFF	0	0	0
`
	gw := ParseProcNetRoute(sample, "eth0")
	if gw != "192.168.1.1" {
		t.Fatalf("ParseProcNetRoute() = %q, want 192.168.1.1", gw)
	}
}
