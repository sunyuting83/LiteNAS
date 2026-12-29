package Shares

import (
	"LiteNAS/database"
	"LiteNAS/service/sharedriver"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type stubShareDriver struct {
	smbReloads int
	nfsReloads int
}

func (s *stubShareDriver) ReloadSamba() error {
	s.smbReloads++
	return nil
}

func (s *stubShareDriver) ReloadNFS() error {
	s.nfsReloads++
	return nil
}

func setupTestEnv(t *testing.T) (*Controller, *gorm.DB, *stubShareDriver, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dir := t.TempDir()
	db, err := gorm.Open(sqlite.Open(filepath.Join(dir, "shares.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.Manager{}, &database.Share{}); err != nil {
		t.Fatal(err)
	}

	mntRoot := filepath.Join(dir, "mnt")
	for _, sub := range []string{"sda1/Movies", "sda1/Movies/Action", "sda1/Shared", "sda1/Private"} {
		if err := os.MkdirAll(filepath.Join(mntRoot, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}

	smbConf := filepath.Join(dir, "smb.conf")
	if err := os.WriteFile(smbConf, []byte("[global]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	drv := &stubShareDriver{}
	// Configure manager with test paths via temp Manager helper inside sharedriver
	// using Export-free approach: test with real DefaultManager? Better: create test helper?
	// We only need to check controller logic; let's check exported fields.
	mgr := sharedriver.NewTestManager(
		drv,
		mntRoot,
		smbConf,
		filepath.Join(dir, "smb_shares.conf"),
		filepath.Join(dir, "exports.d"),
		filepath.Join(dir, "exports.d", "litenas.exports"),
		"192.168.10.0/24",
	)
	return NewController(db, mgr), db, drv, mntRoot
}

func makeRouter(ctl *Controller, uid uint) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("user_id", uid)
		c.Next()
	})
	g := r.Group("/api/shares")
	g.GET("", ctl.ListShares)
	g.GET("/paths", ctl.ListSharePaths)
	g.POST("", ctl.CreateShare)
	g.PUT("/:id", ctl.UpdateShare)
	g.DELETE("/:id", ctl.DeleteShare)
	g.POST("/:id/join", ctl.JoinShare)
	return r
}

func TestSharesCRUDConflictsAndJoin(t *testing.T) {
	ctl, db, drv, mntRoot := setupTestEnv(t)

	admin := database.Manager{UserName: "admin", Status: 0, IsAdmin: true}
	alice := database.Manager{
		UserName: "alice",
		Status:   0,
		IsAdmin:  false,
		UserPath: `[{"path":"` + filepath.Join(mntRoot, "sda1/Movies") + `","label":"movies","read":true,"write":true},{"path":"` + filepath.Join(mntRoot, "sda1/Shared") + `","label":"shared","read":true,"write":false}]`,
	}
	bob := database.Manager{
		UserName: "bob",
		Status:   0,
		IsAdmin:  false,
		UserPath: `[{"path":"` + filepath.Join(mntRoot, "sda1/Shared") + `","label":"shared","read":true,"write":false}]`,
	}
	carol := database.Manager{
		UserName: "carol",
		Status:   0,
		IsAdmin:  false,
		UserPath: `[{"path":"` + filepath.Join(mntRoot, "sda1/Private") + `","label":"priv","read":true,"write":true}]`,
	}
	for _, u := range []*database.Manager{&admin, &alice, &bob, &carol} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	doJSON := func(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	aliceRouter := makeRouter(ctl, alice.ID)
	bobRouter := makeRouter(ctl, bob.ID)
	carolRouter := makeRouter(ctl, carol.ID)
	adminRouter := makeRouter(ctl, admin.ID)

	// 1. Alice creates a Movies share with NFS enabled
	w := doJSON(aliceRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name":    "Movies",
		"path":          filepath.Join(mntRoot, "sda1/Movies"),
		"smb_enabled":   true,
		"nfs_enabled":   true,
		"nfs_read_only": true,
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if drv.smbReloads != 1 || drv.nfsReloads != 1 {
		t.Fatalf("expected smb=1 nfs=1 reloads, got smb=%d nfs=%d", drv.smbReloads, drv.nfsReloads)
	}
	var createResp struct {
		Data ShareResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &createResp)
	moviesID := createResp.Data.ID
	if createResp.Data.NfsCIDR != "192.168.10.0/24" {
		t.Fatalf("expected auto-detected CIDR, got %q", createResp.Data.NfsCIDR)
	}

	// 2. Exact same path owned by self -> 409
	w = doJSON(aliceRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name": "MoviesAgain",
		"path":       filepath.Join(mntRoot, "sda1/Movies"),
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for own exact path, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Nested child path -> 400
	w = doJSON(aliceRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name": "Action",
		"path":       filepath.Join(mntRoot, "sda1/Movies/Action"),
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nested path, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Alice shares /mnt/sda1/Shared; Bob tries same path -> 409 PATH_SHARED_BY_OTHER
	w = doJSON(aliceRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name": "Shared",
		"path":       filepath.Join(mntRoot, "sda1/Shared"),
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var sharedResp struct {
		Data ShareResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &sharedResp)
	sharedID := sharedResp.Data.ID

	w = doJSON(bobRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name": "BobShared",
		"path":       filepath.Join(mntRoot, "sda1/Shared"),
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 PATH_SHARED_BY_OTHER, got %d: %s", w.Code, w.Body.String())
	}
	var conflictBody map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &conflictBody)
	if conflictBody["code"] != "PATH_SHARED_BY_OTHER" || conflictBody["owner"] != "alice" {
		t.Fatalf("unexpected conflict payload: %+v", conflictBody)
	}

	// 5. Carol (no permission on Shared) cannot join; Bob can join.
	w = doJSON(carolRouter, http.MethodPost, "/api/shares/"+itoa(sharedID)+"/join", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for carol joining Shared, got %d: %s", w.Code, w.Body.String())
	}
	w = doJSON(bobRouter, http.MethodPost, "/api/shares/"+itoa(sharedID)+"/join", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for bob joining Shared, got %d: %s", w.Code, w.Body.String())
	}

	// 6. Visibility & /paths check
	w = doJSON(bobRouter, http.MethodGet, "/api/shares", nil)
	var listResp struct {
		Data []ShareResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if len(listResp.Data) != 1 || listResp.Data[0].ID != sharedID {
		t.Fatalf("expected bob to see only Shared, got %+v", listResp.Data)
	}

	w = doJSON(adminRouter, http.MethodGet, "/api/shares/paths", nil)
	var pathsResp struct {
		Data map[string]uint `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pathsResp)
	if len(pathsResp.Data) != 2 {
		t.Fatalf("expected admin to see 2 paths, got %+v", pathsResp.Data)
	}

	// 7. Share name collision auto-suffix
	w = doJSON(carolRouter, http.MethodPost, "/api/shares", map[string]any{
		"share_name": "Movies",
		"path":       filepath.Join(mntRoot, "sda1/Private"),
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var carolShare struct {
		Data ShareResponse `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &carolShare)
	if carolShare.Data.ShareName != "Movies_carol" {
		t.Fatalf("expected auto-suffixed name Movies_carol, got %q", carolShare.Data.ShareName)
	}

	// 8. Bob cannot delete Alice's Movies share; Alice can.
	w = doJSON(bobRouter, http.MethodDelete, "/api/shares/"+itoa(moviesID), nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bob deleting alice's share, got %d", w.Code)
	}
	w = doJSON(aliceRouter, http.MethodDelete, "/api/shares/"+itoa(moviesID), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for alice deleting own share, got %d: %s", w.Code, w.Body.String())
	}
}

func itoa(id uint) string {
	b, _ := json.Marshal(id)
	return string(b)
}
