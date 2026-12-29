package System_test

import (
	"LiteNAS/controller/System"
	"LiteNAS/database"
	"LiteNAS/middleware"
	"LiteNAS/service/sysdriver"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type noopDriver struct{}

func (noopDriver) GetInfo() (*sysdriver.SystemInfo, error) {
	return &sysdriver.SystemInfo{Hostname: "host"}, nil
}
func (noopDriver) SetTimezone(string) error { return nil }
func (noopDriver) SetNTP(bool) error        { return nil }
func (noopDriver) Reboot() error            { return nil }
func (noopDriver) Shutdown() error          { return nil }

func TestAdminOnlyEnforcement(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dbFile := filepath.Join(t.TempDir(), "auth_test.db")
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

	regular := database.Manager{UserName: "regular", Password: "x", Status: 0, IsAdmin: false}
	if err := db.Create(&regular).Error; err != nil {
		t.Fatal(err)
	}

	admin := database.Manager{UserName: "admin", Password: "x", Status: 0, IsAdmin: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}

	ctl := System.NewController(noopDriver{})

	newEngine := func(uid uint) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("user_id", uid)
			c.Next()
		})
		r.Use(middleware.AdminOnlyMiddleware())
		r.GET("/api/system/info", ctl.GetInfo)
		return r
	}

	rec := httptest.NewRecorder()
	newEngine(regular.ID).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/info", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	newEngine(admin.ID).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/system/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin, got %d: %s", rec.Code, rec.Body.String())
	}
}
