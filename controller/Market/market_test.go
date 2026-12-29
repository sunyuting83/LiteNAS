package Market_test

import (
	"LiteNAS/controller/Market"
	"LiteNAS/database"
	"LiteNAS/router"
	"LiteNAS/service/plugin"
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func buildPluginArchive(t *testing.T, id, version string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	manifestBytes, _ := json.Marshal(plugin.Manifest{
		ID:          id,
		Name:        "Test Plugin",
		Version:     version,
		Entrypoint:  "bin/run",
		Permissions: []string{"auth:verify"},
		UIRoute:     &database.UIRoute{Title: "Test", Path: "/plugins/" + id + "/web/"},
	})
	files := []struct {
		name string
		body string
		mode int64
	}{
		{"manifest.json", string(manifestBytes), 0644},
		{"bin/run", "#!/bin/sh\ntrap 'exit 0' TERM\nwhile true; do sleep 0.5; done\n", 0755},
		{"web/index.html", "<html>ok</html>", 0644},
	}
	for _, f := range files {
		hdr := &tar.Header{
			Name:     f.name,
			Mode:     f.mode,
			Size:     int64(len(f.body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gzw.Close()

	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func setupMarketTest(t *testing.T) (*Market.Controller, *gorm.DB, *plugin.Manager) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(dir, "market.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.Manager{}, &database.SystemSetting{}, &database.InstalledPlugin{}); err != nil {
		t.Fatal(err)
	}
	mgr := plugin.NewTestManager(db, dir)
	t.Cleanup(mgr.StopAll)
	return Market.NewController(db, mgr, plugin.NewRegistryClient()), db, mgr
}

func TestRouterBuildsWithoutPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Ensures GET /installed, DELETE /:id, POST /:id/action, and ANY /:id/*path coexist in Gin.
	r := router.InitRouter("1234567890123456", t.TempDir(), 32)
	if r == nil {
		t.Fatal("expected non-nil router")
	}
}

func TestRegistry503AndOfflineInstalledList(t *testing.T) {
	ctl, db, _ := setupMarketTest(t)

	// Point mgmt_url to a closed local server so it is immediately unreachable.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	db.Save(&database.SystemSetting{Key: plugin.SettingMarketMgmtURL, Value: deadURL})
	db.Create(&database.InstalledPlugin{
		ID:          "com.litenas.local",
		Name:        "Local",
		Version:     "1.0.0",
		Entrypoint:  "bin/local",
		Permissions: `["auth:verify"]`,
		Enabled:     true,
		AutoStart:   true,
	})

	r := gin.New()
	r.GET("/api/market/registry", ctl.GetRegistry)
	r.GET("/api/plugins/installed", ctl.ListInstalled)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/market/registry", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when mgmt unreachable, got %d: %s", w.Code, w.Body.String())
	}
	var errResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &errResp)
	if errResp["msg"] != "Unable to reach management server" {
		t.Fatalf("unexpected 503 body: %+v", errResp)
	}

	// Installed plugins endpoint must remain available offline.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/plugins/installed", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 offline for installed plugins, got %d: %s", w.Code, w.Body.String())
	}
	var listResp struct {
		Data []Market.PluginDTO `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if len(listResp.Data) != 1 || listResp.Data[0].ID != "com.litenas.local" {
		t.Fatalf("unexpected installed list: %+v", listResp.Data)
	}
}

func TestInstallSHA256AndDevUploadGate(t *testing.T) {
	ctl, db, mgr := setupMarketTest(t)
	t.Setenv("LITENAS_DEV_MODE", "")

	pkgBytes, pkgHash := buildPluginArchive(t, "com.litenas.hello", "1.0.0")
	badHash := strings.Repeat("a", 64)
	serveBadHash := true

	mgmtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry.json":
			h := pkgHash
			if serveBadHash {
				h = badHash
			}
			_ = json.NewEncoder(w).Encode(plugin.Registry{
				Version: "1",
				Plugins: []plugin.RegistryEntry{{
					ID:          "com.litenas.hello",
					Name:        "Hello",
					Version:     "1.0.0",
					Arch:        []string{"amd64", "arm64"},
					Permissions: []string{"auth:verify"},
					Downloads: map[string]plugin.RegistryArtifact{
						"amd64": {Path: "hello.tar.gz", SHA256: h},
						"arm64": {Path: "hello.tar.gz", SHA256: h},
					},
				}},
			})
		case "/api/dev/verify":
			if r.Header.Get("Authorization") == "Bearer valid-dev-token" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/hello.tar.gz":
			_, _ = w.Write(pkgBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mgmtSrv.Close()

	db.Save(&database.SystemSetting{Key: plugin.SettingMarketMgmtURL, Value: mgmtSrv.URL})
	db.Save(&database.SystemSetting{Key: plugin.SettingMarketMirrorURL, Value: mgmtSrv.URL})

	r := gin.New()
	r.PUT("/api/market/settings", ctl.UpdateSettings)
	r.GET("/api/market/settings", ctl.GetSettings)
	r.POST("/api/market/install", ctl.InstallPlugin)
	r.POST("/api/market/upload", ctl.UploadPlugin)
	r.DELETE("/api/plugins/:id", ctl.UninstallPlugin)

	// 1. Install with mismatched SHA256 must fail.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/market/install", strings.NewReader(`{"id":"com.litenas.hello"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on SHA256 mismatch, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Install with valid SHA256 succeeds and starts plugin.
	serveBadHash = false
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/market/install", strings.NewReader(`{"id":"com.litenas.hello"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid install, got %d: %s", w.Code, w.Body.String())
	}

	// Persist a marker file in data/ and uninstall with keep_data=true.
	dataMarker := filepath.Join(mgr.PluginDataDir("com.litenas.hello"), "keep.txt")
	_ = os.WriteFile(dataMarker, []byte("ok"), 0644)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/plugins/com.litenas.hello?keep_data=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("uninstall failed: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(dataMarker); err != nil {
		t.Fatalf("expected keep_data=true to preserve data/, got %v", err)
	}

	// 3. Offline upload blocked without dev_token / LITENAS_DEV_MODE.
	makeUpload := func() *http.Request {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "hello.tar.gz")
		_, _ = io.Copy(fw, bytes.NewReader(pkgBytes))
		_ = mw.Close()
		uReq := httptest.NewRequest(http.MethodPost, "/api/market/upload", &body)
		uReq.Header.Set("Content-Type", mw.FormDataContentType())
		return uReq
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, makeUpload())
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for ungated upload, got %d", w.Code)
	}

	// 4. Invalid dev_token rejected; valid dev_token cached and allows upload.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/market/settings", strings.NewReader(`{"dev_token":"bad"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad dev_token, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/market/settings", strings.NewReader(`{"dev_token":"valid-dev-token"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid dev_token, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "valid-dev-token") {
		t.Fatal("raw dev_token should not be echoed in settings response")
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, makeUpload())
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for dev_token upload, got %d: %s", w.Code, w.Body.String())
	}
	_ = mgr.Stop("com.litenas.hello")

	// 5. LITENAS_DEV_MODE=1 bypasses token check.
	db.Delete(&database.SystemSetting{}, "key = ?", plugin.SettingDevToken)
	t.Setenv("LITENAS_DEV_MODE", "1")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, makeUpload())
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with LITENAS_DEV_MODE=1, got %d: %s", w.Code, w.Body.String())
	}
}

func TestProxyAndStaticWebServing(t *testing.T) {
	ctl, db, mgr := setupMarketTest(t)

	alice := database.Manager{UserName: "alice", Status: 0, IsAdmin: false}
	db.Create(&alice)
	plugID := "com.litenas.proxy"
	db.Create(&database.InstalledPlugin{
		ID:          plugID,
		Name:        "Proxy",
		Version:     "1.0.0",
		Entrypoint:  "bin/proxy",
		Permissions: `[]`,
		Enabled:     true,
	})

	// Spin up a mock plugin HTTP server listening on its Unix Domain Socket.
	sockPath := mgr.PluginHTTPSock(plugID)
	_ = os.MkdirAll(filepath.Dir(sockPath), 0755)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer os.Remove(sockPath)

	upSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"path":     r.URL.Path,
				"query":    r.URL.RawQuery,
				"user_id":  r.Header.Get("X-User-Id"),
				"username": r.Header.Get("X-Username"),
				"role":     r.Header.Get("X-User-Role"),
			})
		}),
	}
	go upSrv.Serve(ln)
	defer upSrv.Close()

	// Create static web asset.
	webDir := mgr.PluginWebDir(plugID)
	_ = os.MkdirAll(webDir, 0755)
	_ = os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<h1>plugin-ui</h1>"), 0644)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("user_id", alice.ID)
		c.Next()
	})
	r.Any("/api/plugins/:id/*path", ctl.ProxyPluginHTTP)
	r.GET("/plugins/:id/web/*filepath", ctl.ServePluginWeb)

	// Use a real httptest.Server because Gin's responseWriter.CloseNotify panics on httptest.ResponseRecorder.
	apiSrv := httptest.NewServer(r)
	defer apiSrv.Close()

	// Spoofed headers must be overwritten with verified user info.
	req, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/plugins/"+plugID+"/items?a=1", nil)
	req.Header.Set("X-User-Role", "admin")
	req.Header.Set("X-Username", "evil")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("proxy failed: %d %s", resp.StatusCode, string(body))
	}
	var echoed map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&echoed)
	if echoed["path"] != "/items" || echoed["query"] != "a=1" || echoed["username"] != "alice" || echoed["role"] != "user" {
		t.Fatalf("unexpected proxied response: %+v", echoed)
	}

	// Static web serving + traversal block.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/"+plugID+"/web/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "plugin-ui") {
		t.Fatalf("expected index.html, got %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/"+plugID+"/web/../../etc/passwd", nil))
	if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
		t.Fatalf("expected traversal blocked, got %d", w.Code)
	}

	_ = time.Millisecond
}
