package Market

import (
	"LiteNAS/database"
	"LiteNAS/service/plugin"
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// PluginDTO represents an installed plugin enriched with live runtime state.
type PluginDTO struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Description string            `json:"description"`
	Entrypoint  string            `json:"entrypoint"`
	Permissions []string          `json:"permissions"`
	UIRoute     *database.UIRoute `json:"ui_route,omitempty"`
	Enabled     bool              `json:"enabled"`
	AutoStart   bool              `json:"auto_start"`
	Status      string            `json:"status"`
	PID         int               `json:"pid"`
	Restarts    int               `json:"restarts"`
	LastError   string            `json:"last_error,omitempty"`
	InstalledAt time.Time         `json:"installed_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

// PluginActionRequest is the payload for POST /api/plugins/:id/action.
type PluginActionRequest struct {
	Action string `json:"action" binding:"required"`
}

// ListInstalled handles GET /api/plugins/installed.
func ListInstalled(c *gin.Context) { defaultController().ListInstalled(c) }

// PluginAction handles POST /api/plugins/:id/action.
func PluginAction(c *gin.Context) { defaultController().PluginAction(c) }

// UninstallPlugin handles DELETE /api/plugins/:id.
func UninstallPlugin(c *gin.Context) { defaultController().UninstallPlugin(c) }

// ProxyPluginHTTP handles ANY /api/plugins/:id/*path.
func ProxyPluginHTTP(c *gin.Context) { defaultController().ProxyPluginHTTP(c) }

// ServePluginWeb handles GET /plugins/:id/web/*filepath.
func ServePluginWeb(c *gin.Context) { defaultController().ServePluginWeb(c) }

// ListInstalled returns all installed plugins with live supervisor status.
// Works fully offline even when the management server is unreachable.
func (ctl *Controller) ListInstalled(c *gin.Context) {
	plugins, err := database.ListInstalledPlugins(ctl.getDB())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	out := make([]PluginDTO, 0, len(plugins))
	for i := range plugins {
		out = append(out, ctl.buildPluginDTO(&plugins[i]))
	}
	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   out,
	})
}

// PluginAction controls plugin lifecycle: start, stop, restart, enable, or disable.
func (ctl *Controller) PluginAction(c *gin.Context) {
	id := c.Param("id")
	if err := plugin.ValidatePluginID(id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	var req PluginActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "参数解析失败: " + err.Error()})
		return
	}

	db := ctl.getDB()
	mgr := ctl.getManager()

	rec, err := database.GetInstalledPlugin(db, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "plugin not found"})
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "start":
		if err := mgr.Start(id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	case "stop":
		if err := mgr.Stop(id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	case "restart":
		if err := mgr.Restart(id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	case "enable":
		if err := db.Model(&database.InstalledPlugin{}).Where("id = ?", id).Update("enabled", true).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
		rec.Enabled = true
		if err := mgr.Start(id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	case "disable":
		if err := db.Model(&database.InstalledPlugin{}).Where("id = ?", id).Update("enabled", false).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
		rec.Enabled = false
		if err := mgr.Stop(id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
			return
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "unsupported action; must be start, stop, restart, enable, or disable"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   ctl.buildPluginDTO(rec),
	})
}

// UninstallPlugin stops the plugin process, removes its DB record, and deletes files
// (preserving <pluginDir>/data/ when ?keep_data=true).
func (ctl *Controller) UninstallPlugin(c *gin.Context) {
	id := c.Param("id")
	if err := plugin.ValidatePluginID(id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	db := ctl.getDB()
	mgr := ctl.getManager()

	if _, err := database.GetInstalledPlugin(db, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "plugin not found"})
		return
	}

	_ = mgr.Stop(id)

	if err := db.Delete(&database.InstalledPlugin{}, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	keepData := strings.EqualFold(c.Query("keep_data"), "true") || c.Query("keep_data") == "1"
	pluginDir := mgr.PluginDir(id)
	if keepData {
		entries, err := os.ReadDir(pluginDir)
		if err == nil {
			for _, e := range entries {
				if e.Name() == "data" {
					continue
				}
				_ = os.RemoveAll(filepath.Join(pluginDir, e.Name()))
			}
		}
	} else {
		_ = os.RemoveAll(pluginDir)
	}

	_ = os.Remove(mgr.PluginGRPCSock(id))
	_ = os.Remove(mgr.PluginHTTPSock(id))

	c.JSON(http.StatusOK, gin.H{
		"status":    0,
		"msg":       "plugin uninstalled",
		"keep_data": keepData,
	})
}

// ProxyPluginHTTP reverse-proxies authenticated HTTP requests to the plugin's Unix Domain Socket
// with X-User-Id, X-Username, and X-User-Role headers injected.
func (ctl *Controller) ProxyPluginHTTP(c *gin.Context) {
	id := c.Param("id")
	if err := plugin.ValidatePluginID(id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	db := ctl.getDB()
	rec, err := database.GetInstalledPlugin(db, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "plugin not found"})
		return
	}
	if !rec.Enabled {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "plugin is disabled"})
		return
	}

	uidRaw, exists := c.Get("user_id")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"status": 1, "msg": "未登录，请先登录"})
		return
	}
	uid, _ := uidRaw.(uint)
	var user database.Manager
	if err := db.First(&user, "id = ?", uid).Error; err != nil || user.Status != 0 {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "用户不存在或已禁用"})
		return
	}
	role := "user"
	if user.IsAdmin {
		role = "admin"
	}

	sockPath := ctl.getManager().PluginHTTPSock(id)
	if _, err := os.Stat(sockPath); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"status": 1, "msg": "plugin HTTP socket unavailable"})
		return
	}

	target, _ := url.Parse("http://unix")
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		ResponseHeaderTimeout: 30 * time.Second,
	}

	subPath := c.Param("path")
	if subPath == "" {
		subPath = "/"
	}
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.URL.Path = subPath
		req.URL.RawPath = ""
		req.Host = "plugin-" + id
		// Strip any spoofed incoming identity headers before injecting verified ones.
		req.Header.Del("X-User-Id")
		req.Header.Del("X-Username")
		req.Header.Del("X-User-Role")
		req.Header.Set("X-User-Id", strconv.FormatUint(uint64(user.ID), 10))
		req.Header.Set("X-Username", user.UserName)
		req.Header.Set("X-User-Role", role)
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"status":1,"msg":"plugin upstream error"}`))
	}

	proxy.ServeHTTP(c.Writer, c.Request)
}

// ServePluginWeb safely serves static frontend assets from <pluginsDir>/<id>/web/.
func (ctl *Controller) ServePluginWeb(c *gin.Context) {
	id := c.Param("id")
	if err := plugin.ValidatePluginID(id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": err.Error()})
		return
	}

	webRoot := ctl.getManager().PluginWebDir(id)
	absRoot, err := filepath.Abs(webRoot)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "failed to resolve web root"})
		return
	}

	reqPath := c.Param("filepath")
	if strings.ContainsRune(reqPath, '\x00') || strings.ContainsRune(reqPath, '\\') {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "msg": "invalid path"})
		return
	}
	for _, seg := range strings.Split(reqPath, "/") {
		if seg == ".." {
			c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "path traversal is not allowed"})
			return
		}
	}

	cleanRel := strings.TrimPrefix(filepath.Clean("/"+reqPath), "/")
	if cleanRel == "" || cleanRel == "." {
		cleanRel = "index.html"
	}

	fullPath := filepath.Join(absRoot, filepath.FromSlash(cleanRel))
	absFull, err := filepath.Abs(fullPath)
	if err != nil || (absFull != absRoot && !strings.HasPrefix(absFull, absRoot+string(filepath.Separator))) {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "path outside plugin web directory"})
		return
	}

	info, err := os.Stat(absFull)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "asset not found"})
		return
	}
	if info.IsDir() {
		absFull = filepath.Join(absFull, "index.html")
		if _, err := os.Stat(absFull); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"status": 1, "msg": "asset not found"})
			return
		}
	}

	// Ensure resolved symlinks remain inside the plugin's web/ directory.
	realRoot, errRoot := filepath.EvalSymlinks(absRoot)
	realFile, errFile := filepath.EvalSymlinks(absFull)
	if errRoot == nil && errFile == nil {
		if !strings.HasPrefix(realFile, realRoot+string(filepath.Separator)) {
			c.JSON(http.StatusForbidden, gin.H{"status": 1, "msg": "symlink escapes plugin web directory"})
			return
		}
		absFull = realFile
	}

	c.File(absFull)
}

func (ctl *Controller) buildPluginDTO(rec *database.InstalledPlugin) PluginDTO {
	rt := ctl.getManager().GetRuntimeInfo(rec.ID)
	return PluginDTO{
		ID:          rec.ID,
		Name:        rec.Name,
		Version:     rec.Version,
		Description: rec.Description,
		Entrypoint:  rec.Entrypoint,
		Permissions: rec.GetPermissions(),
		UIRoute:     rec.GetUIRoute(),
		Enabled:     rec.Enabled,
		AutoStart:   rec.AutoStart,
		Status:      rt.Status,
		PID:         rt.PID,
		Restarts:    rt.Restarts,
		LastError:   rt.LastError,
		InstalledAt: rec.InstalledAt,
		UpdatedAt:   rec.UpdatedAt,
	}
}
