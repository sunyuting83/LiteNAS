package System

import (
	"LiteNAS/database"
	"LiteNAS/service/sysdriver"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type stubDriver struct {
	mu           sync.Mutex
	info         *sysdriver.SystemInfo
	tzSet        string
	ntpSet       *bool
	rebootCalled int
	shutdownCall int
	powerCh      chan string
}

func (s *stubDriver) GetInfo() (*sysdriver.SystemInfo, error) {
	cp := *s.info
	return &cp, nil
}

func (s *stubDriver) SetTimezone(tz string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tzSet = tz
	return nil
}

func (s *stubDriver) SetNTP(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := enabled
	s.ntpSet = &v
	return nil
}

func (s *stubDriver) Reboot() error {
	s.mu.Lock()
	s.rebootCalled++
	s.mu.Unlock()
	if s.powerCh != nil {
		s.powerCh <- "reboot"
	}
	return nil
}

func (s *stubDriver) Shutdown() error {
	s.mu.Lock()
	s.shutdownCall++
	s.mu.Unlock()
	if s.powerCh != nil {
		s.powerCh <- "shutdown"
	}
	return nil
}

func setupTestDB(t *testing.T) {
	t.Helper()
	dbFile := filepath.Join(t.TempDir(), "test.db")
	db, err := gorm.Open(sqlite.Open(dbFile), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&database.Manager{}, &database.SystemSetting{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	oldDB := database.DB
	database.DB = db
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		database.DB = oldDB
	})
}

func setupTestZoneinfo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, rel := range []string{"UTC", "Asia/Shanghai"} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0755)
		_ = os.WriteFile(full, []byte("TZif2"), 0644)
	}
	return dir
}

func TestHostnameDBOverrideAndGetInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupTestDB(t)

	drv := &stubDriver{
		info: &sysdriver.SystemInfo{
			Hostname:      "os-host",
			OS:            "Armbian 24.x (Debian 12)",
			Kernel:        "6.1.0",
			Arch:          "arm64",
			UptimeSeconds: 100,
			Timezone:      "UTC",
			CurrentTime:   "2026-12-29T00:00:00Z",
			NtpEnabled:    true,
		},
	}
	ctl := NewController(drv)
	r := gin.New()
	r.GET("/api/system/info", ctl.GetInfo)
	r.POST("/api/system/hostname", ctl.UpdateHostname)

	// Before DB setting exists, falls back to OS hostname from driver.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET info status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status int                  `json:"status"`
		Data   sysdriver.SystemInfo `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Hostname != "os-host" {
		t.Fatalf("got hostname %q, want os-host", resp.Data.Hostname)
	}

	// Reject empty/whitespace and >64 chars.
	for _, bad := range []string{`{"hostname":"   "}`, `{"hostname":"` + strings.Repeat("a", 65) + `"}`} {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/system/hostname", bytes.NewBufferString(bad))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", bad, rec.Code)
		}
	}

	// Valid update persists to SQLite and overrides GetInfo.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/system/hostname", bytes.NewBufferString(`{"hostname":"  my-nas  "}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST hostname status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/info", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Hostname != "my-nas" {
		t.Fatalf("got hostname %q, want my-nas", resp.Data.Hostname)
	}
}

func TestPowerControlValidationAndAsync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	drv := &stubDriver{
		info:    &sysdriver.SystemInfo{},
		powerCh: make(chan string, 2),
	}
	ctl := NewController(drv)
	ctl.powerDelay = 20 * time.Millisecond

	r := gin.New()
	r.POST("/api/system/power", ctl.PowerControl)

	// Reject invalid action.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/system/power", bytes.NewBufferString(`{"action":"sleep"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid action, got %d", rec.Code)
	}

	// Valid reboot responds immediately and runs asynchronously after delay.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/system/power", bytes.NewBufferString(`{"action":"reboot"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "System will reboot shortly") {
		t.Fatalf("unexpected response body: %s", rec.Body.String())
	}

	select {
	case act := <-drv.powerCh:
		if act != "reboot" {
			t.Fatalf("expected reboot, got %q", act)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async reboot")
	}

	// Valid shutdown.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/system/power", bytes.NewBufferString(`{"action":"shutdown"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	select {
	case act := <-drv.powerCh:
		if act != "shutdown" {
			t.Fatalf("expected shutdown, got %q", act)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async shutdown")
	}
}

func TestUpdateTimeAndListTimezones(t *testing.T) {
	gin.SetMode(gin.TestMode)
	zoneDir := setupTestZoneinfo(t)
	drv := &stubDriver{info: &sysdriver.SystemInfo{}}
	ctl := NewController(drv)
	ctl.zoneinfoDir = zoneDir
	ctl.listTimezones = func() ([]string, error) {
		return []string{"Asia/Shanghai", "UTC"}, nil
	}

	r := gin.New()
	r.POST("/api/system/time", ctl.UpdateTime)
	r.GET("/api/system/timezones", ctl.ListTimezones)

	// Empty body rejected.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/system/time", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty update, got %d", rec.Code)
	}

	// Path traversal rejected without touching NTP.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/system/time", bytes.NewBufferString(`{"timezone":"../etc/passwd","ntp_enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal, got %d", rec.Code)
	}
	if drv.ntpSet != nil {
		t.Fatal("expected NTP not to be modified when timezone validation fails")
	}

	// Valid update applies both.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/system/time", bytes.NewBufferString(`{"timezone":"Asia/Shanghai","ntp_enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if drv.tzSet != "Asia/Shanghai" || drv.ntpSet == nil || !*drv.ntpSet {
		t.Fatalf("unexpected driver state: tz=%q ntp=%v", drv.tzSet, drv.ntpSet)
	}

	// List timezones.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/timezones", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Asia/Shanghai") {
		t.Fatalf("unexpected timezones response: %s", rec.Body.String())
	}
}
