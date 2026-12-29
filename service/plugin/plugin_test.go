package plugin

import (
	"LiteNAS/database"
	"LiteNAS/proto/pluginpb"
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openPluginTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "plugin.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.InstalledPlugin{}, &database.SystemSetting{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func makeTarGz(t *testing.T, dst string, entries []struct {
	name     string
	body     string
	typeflag byte
	linkname string
	mode     int64
}) string {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0644
		}
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeDir || tf == tar.TypeSymlink || tf == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if tf == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(dst)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestPermissionsAndIDValidation(t *testing.T) {
	if len(ListPermissions()) != 8 {
		t.Fatalf("expected 8 v1 permission scopes, got %d", len(ListPermissions()))
	}
	perms, err := ValidatePermissions([]string{"auth:verify", "ws:push", "auth:verify", "fs:mnt_rw"})
	if err != nil {
		t.Fatal(err)
	}
	if len(perms) != 3 {
		t.Fatalf("expected deduplicated permissions length 3, got %v", perms)
	}
	if _, err := ValidatePermissions([]string{"root:godmode"}); err == nil {
		t.Fatal("expected unknown scope to fail validation")
	}

	for _, good := range []string{"com.litenas.clouddrive", "demo_plugin-1"} {
		if err := ValidatePluginID(good); err != nil {
			t.Fatalf("expected valid id %q, got %v", good, err)
		}
	}
	for _, bad := range []string{"", "../evil", "a/b", "a\\b", ".hidden", "foo..bar"} {
		if err := ValidatePluginID(bad); err == nil {
			t.Fatalf("expected invalid id %q to be rejected", bad)
		}
	}
}

func TestExtractTarGzZipSlipProtection(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name  string
		entry struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}
	}{
		{"dotdot", struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}{name: "../escape.txt", body: "pwned"}},
		{"nested_dotdot", struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}{name: "bin/../../escape.txt", body: "pwned"}},
		{"abs_path", struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}{name: "/etc/evil", body: "pwned"}},
		{"symlink", struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}{name: "web/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
		{"hardlink", struct {
			name     string
			body     string
			typeflag byte
			linkname string
			mode     int64
		}{name: "web/hlink", typeflag: tar.TypeLink, linkname: "../secret"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(dir, tc.name+".tar.gz")
			makeTarGz(t, archive, []struct {
				name     string
				body     string
				typeflag byte
				linkname string
				mode     int64
			}{tc.entry})
			target := filepath.Join(dir, "out-"+tc.name)
			if err := ExtractTarGz(archive, target); err == nil {
				t.Fatalf("expected Zip Slip entry %+v to be rejected", tc.entry)
			}
		})
	}
}

func TestInstallFromArchivePreservesData(t *testing.T) {
	dir := t.TempDir()
	pluginsDir := filepath.Join(dir, "plugins")
	id := "com.litenas.demo"

	manifestBytes, _ := json.Marshal(Manifest{
		ID:          id,
		Name:        "Demo",
		Version:     "1.0.0",
		Description: "test",
		Arch:        []string{"amd64", "arm64"},
		Entrypoint:  "bin/demo",
		Permissions: []string{"auth:verify"},
		UIRoute:     &database.UIRoute{Title: "Demo", Path: "/plugins/com.litenas.demo/web/"},
	})
	archive1 := filepath.Join(dir, "v1.tar.gz")
	makeTarGz(t, archive1, []struct {
		name     string
		body     string
		typeflag byte
		linkname string
		mode     int64
	}{
		{name: "manifest.json", body: string(manifestBytes)},
		{name: "bin/demo", body: "#!/bin/sh\nsleep 1\n", mode: 0644},
		{name: "web/index.html", body: "<h1>v1</h1>"},
	})

	m, err := InstallFromArchive(pluginsDir, archive1, id, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != id {
		t.Fatalf("got id %q", m.ID)
	}
	info, err := os.Stat(filepath.Join(pluginsDir, id, "bin/demo"))
	if err != nil || (info.Mode()&0111) == 0 {
		t.Fatalf("expected executable entrypoint, err=%v mode=%v", err, info.Mode())
	}

	// Write persistent data that must survive upgrade.
	dataFile := filepath.Join(pluginsDir, id, "data", "state.txt")
	if err := os.WriteFile(dataFile, []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}

	manifestV2, _ := json.Marshal(Manifest{
		ID:          id,
		Name:        "Demo",
		Version:     "2.0.0",
		Entrypoint:  "bin/demo",
		Permissions: []string{"auth:verify"},
	})
	archive2 := filepath.Join(dir, "v2.tar.gz")
	makeTarGz(t, archive2, []struct {
		name     string
		body     string
		typeflag byte
		linkname string
		mode     int64
	}{
		{name: "manifest.json", body: string(manifestV2)},
		{name: "bin/demo", body: "#!/bin/sh\nsleep 1\n"},
		{name: "web/index.html", body: "<h1>v2</h1>"},
	})

	if _, err := InstallFromArchive(pluginsDir, archive2, id, "amd64"); err != nil {
		t.Fatal(err)
	}
	kept, err := os.ReadFile(dataFile)
	if err != nil || string(kept) != "keep-me" {
		t.Fatalf("expected data/state.txt preserved, got %q err=%v", string(kept), err)
	}
	web, _ := os.ReadFile(filepath.Join(pluginsDir, id, "web/index.html"))
	if string(web) != "<h1>v2</h1>" {
		t.Fatalf("expected updated web asset, got %q", string(web))
	}
}

func TestDownloadAndVerifySHA256AndFetchRegistry(t *testing.T) {
	payload := "plugin-archive-bytes"
	sum := sha256.Sum256([]byte(payload))
	goodHash := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			_ = json.NewEncoder(w).Encode(Registry{
				Version: "1",
				Plugins: []RegistryEntry{
					{ID: "amd64.only", Arch: []string{"amd64"}},
					{ID: "arm64.only", Arch: []string{"arm64"}},
				},
			})
		case "/pkg.tar.gz":
			_, _ = w.Write([]byte(payload))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewRegistryClient()
	reg, err := client.FetchRegistry(context.Background(), srv.URL, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Plugins) != 1 || reg.Plugins[0].ID != "amd64.only" {
		t.Fatalf("expected amd64 filtering, got %+v", reg.Plugins)
	}

	// Mismatch must fail and delete destination file.
	badDst := filepath.Join(t.TempDir(), "bad.tar.gz")
	err = client.DownloadAndVerify(context.Background(), srv.URL+"/pkg.tar.gz", strings.Repeat("0", 64), badDst)
	if !errors.Is(err, ErrSHA256Mismatch) {
		t.Fatalf("expected ErrSHA256Mismatch, got %v", err)
	}
	if _, statErr := os.Stat(badDst); !os.IsNotExist(statErr) {
		t.Fatal("expected mismatched archive to be deleted")
	}

	goodDst := filepath.Join(t.TempDir(), "good.tar.gz")
	if err := client.DownloadAndVerify(context.Background(), srv.URL+"/pkg.tar.gz", goodHash, goodDst); err != nil {
		t.Fatal(err)
	}

	// Unreachable server must return ErrMgmtUnreachable.
	srv.Close()
	if _, err := client.FetchRegistry(context.Background(), srv.URL, "amd64"); !errors.Is(err, ErrMgmtUnreachable) {
		t.Fatalf("expected ErrMgmtUnreachable, got %v", err)
	}
}

func TestCoreGRPCServerPermissionInterceptor(t *testing.T) {
	db := openPluginTestDB(t)
	plug := database.InstalledPlugin{
		ID:          "com.litenas.test",
		Name:        "Test",
		Version:     "1.0.0",
		Entrypoint:  "bin/test",
		Permissions: `["auth:verify","sys:info"]`,
		Enabled:     true,
		AutoStart:   true,
	}
	if err := db.Create(&plug).Error; err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(t.TempDir(), "core.sock")
	var lastEventType, lastEventPayload string
	cs, err := StartCoreGRPCServer(CoreServerConfig{
		SocketPath: sockPath,
		DB:         db,
		SecretVerifier: func(pluginID, secret string) bool {
			return pluginID == "com.litenas.test" && secret == "launch-secret"
		},
		TokenVerifier: func(token string) (bool, uint64, string, string) {
			if token == "good-tok" {
				return true, 7, "alice", "user"
			}
			return false, 0, "", ""
		},
		EventEmitter: func(eventType, payloadJSON string) {
			lastEventType = eventType
			lastEventPayload = payloadJSON
		},
		HostnameProvider: func() string { return "litenas-box" },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Stop()

	conn, err := grpc.Dial(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cli := pluginpb.NewCoreServiceClient(conn)

	// Missing metadata -> Unauthenticated
	if _, err := cli.VerifyToken(context.Background(), &pluginpb.TokenRequest{Token: "good-tok"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}

	// Wrong secret -> Unauthenticated
	badCtx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(MetaPluginID, "com.litenas.test", MetaPluginSecret, "wrong"))
	if _, err := cli.VerifyToken(badCtx, &pluginpb.TokenRequest{Token: "good-tok"}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for bad secret, got %v", err)
	}

	// Authorized auth:verify & sys:info
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(MetaPluginID, "com.litenas.test", MetaPluginSecret, "launch-secret"))
	tokResp, err := cli.VerifyToken(ctx, &pluginpb.TokenRequest{Token: "good-tok"})
	if err != nil || !tokResp.Valid || tokResp.UserId != 7 || tokResp.Username != "alice" {
		t.Fatalf("unexpected VerifyToken response: %+v err=%v", tokResp, err)
	}
	sysResp, err := cli.GetSystemInfo(ctx, &pluginpb.Empty{})
	if err != nil || sysResp.Hostname != "litenas-box" {
		t.Fatalf("unexpected GetSystemInfo response: %+v err=%v", sysResp, err)
	}

	// Missing ws:push -> PermissionDenied
	if _, err := cli.EmitEvent(ctx, &pluginpb.EventRequest{Type: "ping", PayloadJson: `{}`}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for EmitEvent, got %v", err)
	}

	// Grant ws:push -> succeeds
	db.Model(&database.InstalledPlugin{}).Where("id = ?", "com.litenas.test").Update("permissions", `["auth:verify","sys:info","ws:push"]`)
	if _, err := cli.EmitEvent(ctx, &pluginpb.EventRequest{Type: "done", PayloadJson: `{"ok":true}`}); err != nil {
		t.Fatalf("expected EmitEvent success, got %v", err)
	}
	if lastEventType != "done" || lastEventPayload != `{"ok":true}` {
		t.Fatalf("unexpected emitted event: %s %s", lastEventType, lastEventPayload)
	}
}

func TestManagerLifecycleEnvAndLogs(t *testing.T) {
	db := openPluginTestDB(t)
	mgr := NewTestManager(db, t.TempDir())
	id := "com.litenas.envcheck"
	binDir := filepath.Join(mgr.PluginDir(id), "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "CORE=$LITENAS_CORE_SOCK"
echo "ID=$LITENAS_PLUGIN_ID"
echo "HAS_SECRET=$(test -n "$LITENAS_PLUGIN_SECRET" && echo yes || echo no)"
echo "DATA=$LITENAS_PLUGIN_DATA"
echo "HTTP=$LITENAS_PLUGIN_HTTP_SOCK"
echo "GRPC=$LITENAS_PLUGIN_GRPC_SOCK"
trap 'exit 0' TERM
while true; do sleep 0.2; done
`
	binPath := filepath.Join(binDir, "envcheck")
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	rec := &database.InstalledPlugin{
		ID:          id,
		Name:        "EnvCheck",
		Version:     "1.0.0",
		Entrypoint:  "bin/envcheck",
		Permissions: `[]`,
		Enabled:     true,
		AutoStart:   true,
	}
	if err := db.Create(rec).Error; err != nil {
		t.Fatal(err)
	}

	if err := mgr.Start(id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	rt := mgr.GetRuntimeInfo(id)
	if rt.Status != StatusRunning || rt.PID <= 0 {
		t.Fatalf("expected running plugin with PID, got %+v", rt)
	}

	logBytes, err := os.ReadFile(mgr.PluginLogPath(id))
	if err != nil {
		t.Fatal(err)
	}
	logOut := string(logBytes)
	for _, want := range []string{
		"CORE=" + mgr.CoreSocketPath(),
		"ID=" + id,
		"HAS_SECRET=yes",
		"DATA=" + mgr.PluginDataDir(id),
		"HTTP=" + mgr.PluginHTTPSock(id),
		"GRPC=" + mgr.PluginGRPCSock(id),
	} {
		if !strings.Contains(logOut, want) {
			t.Fatalf("missing %q in plugin log:\n%s", want, logOut)
		}
	}

	if err := mgr.Stop(id); err != nil {
		t.Fatal(err)
	}
	if rt := mgr.GetRuntimeInfo(id); rt.Status != StatusStopped {
		t.Fatalf("expected stopped after Stop, got %+v", rt)
	}
}
