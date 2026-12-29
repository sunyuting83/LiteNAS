package Market

import (
	"LiteNAS/database"
	"LiteNAS/service/plugin"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const msgMgmtUnreachable = "Unable to reach management server"

// Controller handles App Market and installed plugin endpoints.
type Controller struct {
	db       *gorm.DB
	mgr      *plugin.Manager
	registry *plugin.RegistryClient
	arch     string
	now      func() time.Time
}

// NewController constructs a Market Controller with injectable dependencies.
func NewController(db *gorm.DB, mgr *plugin.Manager, reg *plugin.RegistryClient) *Controller {
	if reg == nil {
		reg = plugin.NewRegistryClient()
	}
	return &Controller{
		db:       db,
		mgr:      mgr,
		registry: reg,
		arch:     runtime.GOARCH,
		now:      time.Now,
	}
}

func defaultController() *Controller {
	return NewController(database.DB, plugin.DefaultManager(), plugin.NewRegistryClient())
}

func (ctl *Controller) getDB() *gorm.DB {
	if ctl.db != nil {
		return ctl.db
	}
	return database.DB
}

func (ctl *Controller) getManager() *plugin.Manager {
	if ctl.mgr != nil {
		return ctl.mgr
	}
	return plugin.DefaultManager()
}

func (ctl *Controller) getRegistry() *plugin.RegistryClient {
	if ctl.registry != nil {
		return ctl.registry
	}
	return plugin.NewRegistryClient()
}

func (ctl *Controller) getArch() string {
	if ctl.arch != "" {
		return ctl.arch
	}
	return runtime.GOARCH
}

func (ctl *Controller) getNow() time.Time {
	if ctl.now != nil {
		return ctl.now()
	}
	return time.Now()
}

// UpdateSettingsRequest is the payload for PUT /api/market/settings.
type UpdateSettingsRequest struct {
	MirrorURL *string `json:"mirror_url"`
	MgmtURL   *string `json:"mgmt_url"`
	DevToken  *string `json:"dev_token"`
}

// InstallRequest is the payload for POST /api/market/install.
type InstallRequest struct {
	ID string `json:"id" binding:"required"`
}

// GetRegistry handles GET /api/market/registry.
func GetRegistry(c *gin.Context) { defaultController().GetRegistry(c) }

// GetSettings handles GET /api/market/settings.
func GetSettings(c *gin.Context) { defaultController().GetSettings(c) }

// UpdateSettings handles PUT /api/market/settings.
func UpdateSettings(c *gin.Context) { defaultController().UpdateSettings(c) }

// InstallPlugin handles POST /api/market/install.
func InstallPlugin(c *gin.Context) { defaultController().InstallPlugin(c) }

// UploadPlugin handles POST /api/market/upload.
func UploadPlugin(c *gin.Context) { defaultController().UploadPlugin(c) }

// GetRegistry fetches the remote registry.json filtered by runtime.GOARCH.
// Returns HTTP 503 if the management server is unreachable.
func (ctl *Controller) GetRegistry(c *gin.Context) {
	settings := ctl.loadSettings()
	reg, err := ctl.getRegistry().FetchRegistry(c.Request.Context(), settings.MgmtURL, ctl.getArch())
	if err != nil {
		if errors.Is(err, plugin.ErrMgmtUnreachable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": http.StatusServiceUnavailable,
				"msg":    msgMgmtUnreachable,
			})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{
			"status": 1,
			"msg":    err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   reg,
	})
}

// GetSettings returns the current market configuration (without exposing raw dev_token).
func (ctl *Controller) GetSettings(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   ctl.loadSettings(),
	})
}

// UpdateSettings validates and persists mirror URL, management URL, and optional dev_token.
func (ctl *Controller) UpdateSettings(c *gin.Context) {
	var req UpdateSettingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "参数解析失败: " + err.Error()})
		return
	}

	current := ctl.loadSettings()
	newMirror := current.MirrorURL
	newMgmt := current.MgmtURL

	if req.MirrorURL != nil {
		validated, err := plugin.ValidateHTTPURL(*req.MirrorURL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "invalid mirror_url: " + err.Error()})
			return
		}
		newMirror = validated
	}
	if req.MgmtURL != nil {
		validated, err := plugin.ValidateHTTPURL(*req.MgmtURL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "invalid mgmt_url: " + err.Error()})
			return
		}
		newMgmt = validated
	}

	if req.DevToken != nil {
		trimmedToken := strings.TrimSpace(*req.DevToken)
		if trimmedToken == "" {
			if err := ctl.setSetting(plugin.SettingDevToken, ""); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
				return
			}
			if err := ctl.setSetting(plugin.SettingDevTokenVerifiedAt, ""); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
				return
			}
		} else {
			if err := ctl.getRegistry().VerifyDevToken(c.Request.Context(), newMgmt, trimmedToken); err != nil {
				if errors.Is(err, plugin.ErrMgmtUnreachable) {
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"status": http.StatusServiceUnavailable,
						"msg":    msgMgmtUnreachable,
					})
					return
				}
				c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "invalid dev_token"})
				return
			}
			if err := ctl.setSetting(plugin.SettingDevToken, trimmedToken); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
				return
			}
			if err := ctl.setSetting(plugin.SettingDevTokenVerifiedAt, ctl.getNow().UTC().Format(time.RFC3339)); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
				return
			}
		}
	}

	if req.MirrorURL != nil {
		if err := ctl.setSetting(plugin.SettingMarketMirrorURL, newMirror); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	}
	if req.MgmtURL != nil {
		if err := ctl.setSetting(plugin.SettingMarketMgmtURL, newMgmt); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   ctl.loadSettings(),
	})
}

// InstallPlugin downloads a plugin archive from the active mirror, strictly verifies SHA256
// against the official registry.json, validates manifest & permissions, extracts preserving data/,
// records it in SQLite, and starts the plugin.
func (ctl *Controller) InstallPlugin(c *gin.Context) {
	var req InstallRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "参数解析失败: " + err.Error()})
		return
	}
	if err := plugin.ValidatePluginID(req.ID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	settings := ctl.loadSettings()
	arch := ctl.getArch()
	regClient := ctl.getRegistry()

	reg, err := regClient.FetchRegistry(c.Request.Context(), settings.MgmtURL, arch)
	if err != nil {
		if errors.Is(err, plugin.ErrMgmtUnreachable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"status": http.StatusServiceUnavailable,
				"msg":    msgMgmtUnreachable,
			})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	var entry *plugin.RegistryEntry
	for i := range reg.Plugins {
		if reg.Plugins[i].ID == req.ID {
			entry = &reg.Plugins[i]
			break
		}
	}
	if entry == nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "plugin not found in registry for architecture " + arch})
		return
	}

	downloadURL, expectedSHA256, err := entry.ResolveArtifact(settings.MirrorURL, arch)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	tmpFile, err := os.CreateTemp("", "litenas-plugin-*.tar.gz")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "failed to create temp file"})
		return
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if err := regClient.DownloadAndVerify(c.Request.Context(), downloadURL, expectedSHA256, tmpPath); err != nil {
		if errors.Is(err, plugin.ErrSHA256Mismatch) {
			c.JSON(http.StatusBadGateway, gin.H{"status": 1, "msg": "SHA256 verification failed; archive deleted"})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"status": 1, "msg": "download failed: " + err.Error()})
		return
	}

	rec, err := ctl.installAndStart(tmpPath, entry.ID, arch)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   ctl.buildPluginDTO(rec),
	})
}

// UploadPlugin handles developer-gated offline .tar.gz plugin installation.
func (ctl *Controller) UploadPlugin(c *gin.Context) {
	if statusCode, msg := ctl.authorizeDevUpload(c); statusCode != 0 {
		c.JSON(statusCode, gin.H{"status": statusCode, "msg": msg})
		return
	}

	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "missing multipart file field 'file'"})
		return
	}
	if fileHeader.Size > plugin.MaxDownloadBytes {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "uploaded archive exceeds maximum allowed size"})
		return
	}

	src, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "failed to read uploaded file"})
		return
	}
	defer src.Close()

	tmpFile, err := os.CreateTemp("", "litenas-upload-*.tar.gz")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "failed to create temp file"})
		return
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	written, err := io.Copy(tmpFile, io.LimitReader(src, plugin.MaxDownloadBytes+1))
	closeErr := tmpFile.Close()
	if err != nil || closeErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "failed to save uploaded archive"})
		return
	}
	if written > plugin.MaxDownloadBytes {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "uploaded archive exceeds maximum allowed size"})
		return
	}

	rec, err := ctl.installAndStart(tmpPath, "", ctl.getArch())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   ctl.buildPluginDTO(rec),
	})
}

func (ctl *Controller) authorizeDevUpload(c *gin.Context) (int, string) {
	if os.Getenv("LITENAS_DEV_MODE") == "1" {
		return 0, ""
	}
	settings := ctl.loadSettings()
	if settings.DevToken == "" {
		return http.StatusForbidden, "offline upload requires LITENAS_DEV_MODE=1 or a verified dev_token"
	}

	if settings.DevTokenVerifiedAt != "" {
		if verifiedAt, err := time.Parse(time.RFC3339, settings.DevTokenVerifiedAt); err == nil {
			if ctl.getNow().Sub(verifiedAt) < plugin.DefaultDevTokenTTL {
				return 0, ""
			}
		}
	}

	// Token cache expired or unverified — re-check online against management server.
	if err := ctl.getRegistry().VerifyDevToken(c.Request.Context(), settings.MgmtURL, settings.DevToken); err != nil {
		if errors.Is(err, plugin.ErrMgmtUnreachable) {
			return http.StatusServiceUnavailable, msgMgmtUnreachable
		}
		return http.StatusForbidden, "dev_token verification failed"
	}
	_ = ctl.setSetting(plugin.SettingDevTokenVerifiedAt, ctl.getNow().UTC().Format(time.RFC3339))
	return 0, ""
}

func (ctl *Controller) installAndStart(archivePath, expectedID, arch string) (*database.InstalledPlugin, error) {
	mgr := ctl.getManager()
	db := ctl.getDB()

	// Stop existing instance before replacing binary (if upgrading).
	if expectedID != "" {
		_ = mgr.Stop(expectedID)
	}

	manifest, err := plugin.InstallFromArchive(mgr.PluginsDir(), archivePath, expectedID, arch)
	if err != nil {
		return nil, err
	}

	// If offline upload upgraded an already running plugin, stop previous instance cleanly.
	if expectedID == "" {
		_ = mgr.Stop(manifest.ID)
	}

	enabled := true
	autoStart := true
	if prev, err := database.GetInstalledPlugin(db, manifest.ID); err == nil && prev != nil {
		enabled = prev.Enabled
		autoStart = prev.AutoStart
	}

	rec := &database.InstalledPlugin{
		ID:          manifest.ID,
		Name:        manifest.Name,
		Version:     manifest.Version,
		Description: manifest.Description,
		Entrypoint:  manifest.Entrypoint,
		Enabled:     enabled,
		AutoStart:   autoStart,
	}
	if err := rec.SetPermissions(manifest.Permissions); err != nil {
		return nil, err
	}
	if err := rec.SetUIRoute(manifest.UIRoute); err != nil {
		return nil, err
	}
	if err := database.UpsertInstalledPlugin(db, rec); err != nil {
		return nil, err
	}

	if rec.Enabled {
		if err := mgr.Start(rec.ID); err != nil {
			return rec, err
		}
	}
	return rec, nil
}

func (ctl *Controller) loadSettings() plugin.MarketSettings {
	mirror := plugin.DefaultMirrorURL
	mgmt := plugin.DefaultMgmtURL
	var devToken, verifiedAt string

	if db := ctl.getDB(); db != nil {
		if v, ok := ctl.getSetting(plugin.SettingMarketMirrorURL); ok && strings.TrimSpace(v) != "" {
			mirror = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ctl.getSetting(plugin.SettingMarketMgmtURL); ok && strings.TrimSpace(v) != "" {
			mgmt = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ctl.getSetting(plugin.SettingDevToken); ok {
			devToken = strings.TrimSpace(v)
		}
		if v, ok := ctl.getSetting(plugin.SettingDevTokenVerifiedAt); ok {
			verifiedAt = strings.TrimSpace(v)
		}
	}

	return plugin.MarketSettings{
		MirrorURL:          mirror,
		MgmtURL:            mgmt,
		DevToken:           devToken,
		HasDevToken:        devToken != "",
		DevTokenVerifiedAt: verifiedAt,
		DevMode:            os.Getenv("LITENAS_DEV_MODE") == "1",
	}
}

func (ctl *Controller) getSetting(key string) (string, bool) {
	db := ctl.getDB()
	if db == nil {
		return "", false
	}
	var s database.SystemSetting
	if err := db.First(&s, "key = ?", key).Error; err != nil {
		return "", false
	}
	return s.Value, true
}

func (ctl *Controller) setSetting(key, value string) error {
	db := ctl.getDB()
	if db == nil {
		return errors.New("database is not initialized")
	}
	s := database.SystemSetting{
		Key:       key,
		Value:     value,
		UpdatedAt: ctl.getNow(),
	}
	return db.Save(&s).Error
}
