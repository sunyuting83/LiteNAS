package sharedriver

import (
	"LiteNAS/database"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type recordedCall struct {
	name  string
	args  []string
	stdin string
}

type fakeRunner struct {
	calls    []recordedCall
	runErr   map[string]error
	lookErr  map[string]error
	stdinErr error
}

func (f *fakeRunner) key(name string, args []string) string {
	if len(args) == 0 {
		return name
	}
	return name + " " + strings.Join(args, " ")
}

func (f *fakeRunner) Run(name string, args ...string) error {
	f.calls = append(f.calls, recordedCall{name: name, args: append([]string{}, args...)})
	if err, ok := f.runErr[f.key(name, args)]; ok {
		return err
	}
	if err, ok := f.runErr[name]; ok {
		return err
	}
	return nil
}

func (f *fakeRunner) RunWithStdin(stdin string, name string, args ...string) error {
	f.calls = append(f.calls, recordedCall{name: name, args: append([]string{}, args...), stdin: stdin})
	if f.stdinErr != nil {
		return f.stdinErr
	}
	if err, ok := f.runErr[f.key(name, args)]; ok {
		return err
	}
	return nil
}

func (f *fakeRunner) Output(name string, args ...string) ([]byte, error) {
	return nil, nil
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if err, ok := f.lookErr[file]; ok {
		return "", err
	}
	return "/usr/bin/" + file, nil
}

type fakeShareDriver struct {
	smbReloads int
	nfsReloads int
	smbErr     error
	nfsErr     error
}

func (d *fakeShareDriver) ReloadSamba() error {
	d.smbReloads++
	return d.smbErr
}

func (d *fakeShareDriver) ReloadNFS() error {
	d.nfsReloads++
	return d.nfsErr
}

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.Manager{}, &database.Share{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestValidateShareNameAndPath(t *testing.T) {
	root := t.TempDir()
	movies := filepath.Join(root, "sda1", "Movies")
	if err := os.MkdirAll(movies, 0755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(root, "sda1", "file.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}

	outside := t.TempDir()
	escapeLink := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}

	if _, err := ValidateShareName("Movies"); err != nil {
		t.Fatalf("expected valid name, got %v", err)
	}
	for _, bad := range []string{"", "global", "homes", "a[b]", "a/b", "a\nb", "a=b"} {
		if _, err := ValidateShareName(bad); err == nil {
			t.Fatalf("expected share_name %q to be rejected", bad)
		}
	}

	got, err := ValidateSharePath(root, movies)
	if err != nil {
		t.Fatalf("expected valid path, got %v", err)
	}
	if got != movies {
		t.Fatalf("got %q, want %q", got, movies)
	}

	for _, bad := range []string{
		"",
		"relative/path",
		root,
		filepath.Join(root, "sda1", "..", "etc"),
		filePath,
		filepath.Join(root, "missing"),
		escapeLink,
		outside,
	} {
		if _, err := ValidateSharePath(root, bad); err == nil {
			t.Fatalf("expected path %q to be rejected", bad)
		}
	}
}

func TestConflictCheckAndUniqueShareName(t *testing.T) {
	existing := []database.Share{
		{ID: 1, ShareName: "Data", Path: "/mnt/sda1/data"},
		{ID: 2, ShareName: "Data_alice", Path: "/mnt/sda1/data2"},
	}

	// Exact match
	if c := CheckPathConflict(existing, "/mnt/sda1/data", 0); c == nil || c.Kind != ConflictExact || c.Share.ID != 1 {
		t.Fatalf("expected exact conflict with ID 1, got %+v", c)
	}
	// Self-excluded on update
	if c := CheckPathConflict(existing, "/mnt/sda1/data", 1); c != nil {
		t.Fatalf("expected no conflict when excluding self, got %+v", c)
	}
	// Prefix boundary must NOT treat data2 as child of data
	if c := CheckPathConflict(existing, "/mnt/sda1/data2/sub", 0); c == nil || c.Share.ID != 2 || c.Kind != ConflictNested {
		t.Fatalf("expected nested conflict with ID 2, got %+v", c)
	}
	// Child of /mnt/sda1/data
	if c := CheckPathConflict(existing, "/mnt/sda1/data/movies", 0); c == nil || c.Kind != ConflictNested || c.Share.ID != 1 {
		t.Fatalf("expected nested conflict with ID 1, got %+v", c)
	}
	// Parent of /mnt/sda1/data
	if c := CheckPathConflict(existing, "/mnt/sda1", 0); c == nil || c.Kind != ConflictNested {
		t.Fatalf("expected parent nested conflict, got %+v", c)
	}
	// Unrelated sibling
	if c := CheckPathConflict(existing, "/mnt/sda1/data3", 0); c != nil {
		t.Fatalf("expected no conflict for sibling, got %+v", c)
	}

	if got := ResolveUniqueShareName("Data", "alice", existing, 0); got != "Data_2" {
		t.Fatalf("expected Data_2 (since Data and Data_alice taken), got %q", got)
	}
	if got := ResolveUniqueShareName("Data", "bob", existing, 0); got != "Data_bob" {
		t.Fatalf("expected Data_bob, got %q", got)
	}
	if got := ResolveUniqueShareName("Photos", "bob", existing, 0); got != "Photos" {
		t.Fatalf("expected Photos, got %q", got)
	}
}

func TestEnsureSmbIncludeAndRenderTemplates(t *testing.T) {
	dir := t.TempDir()
	smbConf := filepath.Join(dir, "smb.conf")
	smbFrag := filepath.Join(dir, "smb_shares.conf")
	exportsDir := filepath.Join(dir, "exports.d")
	nfsFrag := filepath.Join(exportsDir, "litenas.exports")

	initial := "[global]\n    workgroup = WORKGROUP\n\n[existing]\n    path = /tmp\n"
	if err := os.WriteFile(smbConf, []byte(initial), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureSmbInclude(smbConf, smbFrag); err != nil {
		t.Fatal(err)
	}
	// Idempotent second call
	if err := EnsureSmbInclude(smbConf, smbFrag); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(smbConf)
	content := string(data)
	if count := strings.Count(content, "include = "+smbFrag); count != 1 {
		t.Fatalf("expected exactly 1 include directive, got %d:\n%s", count, content)
	}
	if strings.Index(content, "include = "+smbFrag) > strings.Index(content, "[existing]") {
		t.Fatalf("expected include directive inside [global] before [existing]:\n%s", content)
	}

	shares := []database.Share{
		{
			ID:           1,
			ShareName:    "Movies",
			Path:         "/mnt/sda1/Movies",
			AllowedUsers: `["admin","alice"]`,
			SmbEnabled:   true,
			GuestOK:      false,
			Browseable:   true,
			SmbReadOnly:  false,
			NfsEnabled:   true,
			NfsCIDR:      "192.168.1.0/24",
			NfsReadOnly:  true,
		},
		{
			ID:           2,
			ShareName:    "Public",
			Path:         "/mnt/sda1/Public",
			AllowedUsers: `["admin"]`,
			SmbEnabled:   true,
			GuestOK:      true,
			Browseable:   false,
			SmbReadOnly:  true,
			NfsEnabled:   false,
		},
	}

	if err := RenderSambaConfig(smbFrag, shares); err != nil {
		t.Fatal(err)
	}
	smbOutBytes, _ := os.ReadFile(smbFrag)
	smbOut := string(smbOutBytes)
	for _, want := range []string{
		"[Movies]",
		"path = /mnt/sda1/Movies",
		"valid users = admin alice",
		"guest ok = no",
		"[Public]",
		"browseable = no",
		"read only = yes",
		"guest ok = yes",
	} {
		if !strings.Contains(smbOut, want) {
			t.Fatalf("missing %q in samba output:\n%s", want, smbOut)
		}
	}
	if strings.Contains(smbOut, "valid users = admin\n") {
		t.Fatalf("guest share should not contain valid users:\n%s", smbOut)
	}

	if err := RenderNFSConfig(exportsDir, nfsFrag, shares); err != nil {
		t.Fatal(err)
	}
	nfsOutBytes, _ := os.ReadFile(nfsFrag)
	nfsOut := string(nfsOutBytes)
	wantNFS := `"/mnt/sda1/Movies" 192.168.1.0/24(ro,sync,no_subtree_check)`
	if !strings.Contains(nfsOut, wantNFS) {
		t.Fatalf("missing %q in nfs output:\n%s", wantNFS, nfsOut)
	}
	if strings.Contains(nfsOut, "/mnt/sda1/Public") {
		t.Fatalf("disabled NFS share should not appear in exports:\n%s", nfsOut)
	}

	// Wildcard CIDR must be rejected
	bad := []database.Share{{ShareName: "Bad", Path: "/mnt/bad", NfsEnabled: true, NfsCIDR: "*"}}
	if err := RenderNFSConfig(exportsDir, nfsFrag, bad); err == nil {
		t.Fatal("expected wildcard NFS CIDR to be rejected")
	}
}

func TestDetectLANCIDRAndSyncNFSSubnet(t *testing.T) {
	dir := t.TempDir()
	routeFile := filepath.Join(dir, "route")
	_ = os.WriteFile(routeFile, []byte("Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\neth0\t00000000\t0102A8C0\t0003\t0\t0\t100\t00000000\n"), 0644)

	drv := &fakeShareDriver{}
	mgr := NewManager(drv)
	mgr.exportsDir = filepath.Join(dir, "exports.d")
	mgr.nfsFragmentPath = filepath.Join(mgr.exportsDir, "litenas.exports")
	mgr.procRoutePath = routeFile
	mgr.listIfaces = func() ([]net.Interface, error) {
		return []net.Interface{
			{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
			{Name: "docker0", Flags: net.FlagUp},
			{Name: "eth1", Flags: net.FlagUp},
			{Name: "eth0", Flags: net.FlagUp},
		}, nil
	}
	mgr.ifaceAddrs = func(i net.Interface) ([]net.Addr, error) {
		var cidr string
		switch i.Name {
		case "lo":
			cidr = "127.0.0.1/8"
		case "docker0":
			cidr = "172.17.0.1/16"
		case "eth1":
			cidr = "10.0.0.5/24"
		case "eth0":
			cidr = "192.168.2.42/24"
		}
		ip, ipNet, _ := net.ParseCIDR(cidr)
		return []net.Addr{&net.IPNet{IP: ip, Mask: ipNet.Mask}}, nil
	}

	got, err := mgr.DetectLANCIDR()
	if err != nil {
		t.Fatal(err)
	}
	if got != "192.168.2.0/24" {
		t.Fatalf("expected default-route subnet 192.168.2.0/24, got %q", got)
	}

	db := openTestDB(t)
	s := database.Share{
		ShareName:   "Backup",
		Path:        "/mnt/sda1/backup",
		OwnerUserID: 1,
		NfsEnabled:  true,
		NfsCIDR:     "192.168.1.0/24",
	}
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}

	if err := mgr.SyncNFSSubnet(db); err != nil {
		t.Fatal(err)
	}
	var updated database.Share
	db.First(&updated, "id = ?", s.ID)
	if updated.NfsCIDR != "192.168.2.0/24" {
		t.Fatalf("expected DB nfs_cidr updated to 192.168.2.0/24, got %q", updated.NfsCIDR)
	}
	if drv.nfsReloads != 1 {
		t.Fatalf("expected 1 NFS reload, got %d", drv.nfsReloads)
	}
	// Second sync with unchanged CIDR should not reload again.
	if err := mgr.SyncNFSSubnet(db); err != nil {
		t.Fatal(err)
	}
	if drv.nfsReloads != 1 {
		t.Fatalf("expected no extra NFS reload, got %d", drv.nfsReloads)
	}
}

func TestDriversReloadFallback(t *testing.T) {
	debRunner := &fakeRunner{
		runErr: map[string]error{
			"smbcontrol all reload-config": errors.New("not running"),
		},
	}
	deb := &DebianDriver{runner: debRunner}
	if err := deb.ReloadSamba(); err != nil {
		t.Fatalf("debian ReloadSamba failed: %v", err)
	}
	if len(debRunner.calls) != 2 || debRunner.calls[1].name != "systemctl" || debRunner.calls[1].args[0] != "reload" {
		t.Fatalf("unexpected debian fallback calls: %+v", debRunner.calls)
	}
	if err := deb.ReloadNFS(); err != nil {
		t.Fatalf("debian ReloadNFS failed: %v", err)
	}

	alpRunner := &fakeRunner{
		runErr: map[string]error{
			"smbcontrol all reload-config": errors.New("not running"),
		},
	}
	alp := &AlpineDriver{runner: alpRunner}
	if err := alp.ReloadSamba(); err != nil {
		t.Fatalf("alpine ReloadSamba failed: %v", err)
	}
	if len(alpRunner.calls) != 2 || alpRunner.calls[1].name != "rc-service" || alpRunner.calls[1].args[0] != "samba" {
		t.Fatalf("unexpected alpine fallback calls: %+v", alpRunner.calls)
	}
}

func TestAuthSyncerTransactionalAndPasswordViaStdin(t *testing.T) {
	db := openTestDB(t)
	dir := t.TempDir()
	smbConf := filepath.Join(dir, "smb.conf")
	_ = os.WriteFile(smbConf, []byte("[global]\n"), 0644)

	drv := &fakeShareDriver{}
	mgr := NewManager(drv)
	mgr.smbConfPath = smbConf
	mgr.smbFragmentPath = filepath.Join(dir, "smb_shares.conf")

	runner := &fakeRunner{
		runErr: map[string]error{
			"id -u alice": errors.New("no such user"),
		},
	}
	syncer := NewAuthSyncer(runner, mgr)

	alice := &database.Manager{UserName: "alice", Password: "hashed-password", Status: 0}
	if err := syncer.CreateUserWithSync(db, alice, "SuperSecret!"); err != nil {
		t.Fatalf("CreateUserWithSync failed: %v", err)
	}

	// Verify useradd + smbpasswd -s -a received password strictly via stdin.
	foundUseradd := false
	foundSmbpasswd := false
	for _, call := range runner.calls {
		for _, arg := range call.args {
			if strings.Contains(arg, "SuperSecret!") {
				t.Fatalf("password leaked into CLI args: %+v", call)
			}
		}
		if call.name == "useradd" {
			foundUseradd = true
		}
		if call.name == "smbpasswd" && len(call.args) == 3 && call.args[0] == "-s" && call.args[1] == "-a" && call.args[2] == "alice" {
			foundSmbpasswd = true
			if call.stdin != "SuperSecret!\nSuperSecret!\n" {
				t.Fatalf("unexpected stdin for smbpasswd: %q", call.stdin)
			}
		}
	}
	if !foundUseradd || !foundSmbpasswd {
		t.Fatalf("expected useradd and smbpasswd calls, got %+v", runner.calls)
	}

	// Rollback on create failure
	runner.stdinErr = errors.New("smbpasswd boom")
	bob := &database.Manager{UserName: "bob", Password: "hash-bob", Status: 0}
	if err := syncer.CreateUserWithSync(db, bob, "BobPass123"); err == nil {
		t.Fatal("expected CreateUserWithSync error")
	}
	var count int64
	db.Model(&database.Manager{}).Where("user_name = ?", "bob").Count(&count)
	if count != 0 {
		t.Fatalf("expected bob insert to be rolled back, count=%d", count)
	}

	// Rollback on password change failure
	if err := syncer.ChangePasswordWithSync(db, "alice", "new-hash", "NewPass!"); err == nil {
		t.Fatal("expected ChangePasswordWithSync error")
	}
	var checkAlice database.Manager
	db.First(&checkAlice, "user_name = ?", "alice")
	if checkAlice.Password != "hashed-password" {
		t.Fatalf("expected alice password rolled back, got %q", checkAlice.Password)
	}

	// Delete user cleans allowed_users and reloads Samba
	runner.stdinErr = nil
	s := database.Share{
		ShareName:    "Team",
		Path:         "/mnt/sda1/team",
		OwnerUserID:  99,
		AllowedUsers: `["admin","alice"]`,
		SmbEnabled:   true,
		Browseable:   true,
	}
	if err := db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	if err := syncer.DeleteUserWithSync(db, alice.ID); err != nil {
		t.Fatalf("DeleteUserWithSync failed: %v", err)
	}
	var updatedShare database.Share
	db.First(&updatedShare, "id = ?", s.ID)
	if updatedShare.HasAllowedUser("alice") || !updatedShare.HasAllowedUser("admin") {
		t.Fatalf("expected alice removed from allowed_users, got %s", updatedShare.AllowedUsers)
	}
	if drv.smbReloads != 1 {
		t.Fatalf("expected 1 samba reload after user delete, got %d", drv.smbReloads)
	}

	// Rollback on delete failure
	carol := &database.Manager{UserName: "carol", Password: "h", Status: 0}
	db.Create(carol)
	runner.runErr["smbpasswd -x carol"] = errors.New("delete failed")
	if err := syncer.DeleteUserWithSync(db, carol.ID); err == nil {
		t.Fatal("expected DeleteUserWithSync error")
	}
	db.Model(&database.Manager{}).Where("user_name = ?", "carol").Count(&count)
	if count != 1 {
		t.Fatalf("expected carol delete to be rolled back, count=%d", count)
	}
}
