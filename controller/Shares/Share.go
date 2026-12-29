package Shares

import (
	"LiteNAS/database"
	"LiteNAS/middleware"
	"LiteNAS/service/sharedriver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ShareResponse is the API representation of a Share record.
type ShareResponse struct {
	ID           uint      `json:"id"`
	ShareName    string    `json:"share_name"`
	Path         string    `json:"path"`
	OwnerUserID  uint      `json:"owner_user_id"`
	AllowedUsers []string  `json:"allowed_users"`
	SmbEnabled   bool      `json:"smb_enabled"`
	GuestOK      bool      `json:"guest_ok"`
	Browseable   bool      `json:"browseable"`
	SmbReadOnly  bool      `json:"smb_read_only"`
	NfsEnabled   bool      `json:"nfs_enabled"`
	NfsCIDR      string    `json:"nfs_cidr"`
	NfsReadOnly  bool      `json:"nfs_read_only"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CreateShareRequest is the payload for POST /api/shares.
type CreateShareRequest struct {
	ShareName    string   `json:"share_name" binding:"required"`
	Path         string   `json:"path" binding:"required"`
	AllowedUsers []string `json:"allowed_users"`
	SmbEnabled   *bool    `json:"smb_enabled"`
	GuestOK      *bool    `json:"guest_ok"`
	Browseable   *bool    `json:"browseable"`
	SmbReadOnly  *bool    `json:"smb_read_only"`
	NfsEnabled   *bool    `json:"nfs_enabled"`
	NfsReadOnly  *bool    `json:"nfs_read_only"`
}

// UpdateShareRequest is the payload for PUT /api/shares/:id.
type UpdateShareRequest struct {
	ShareName    *string  `json:"share_name"`
	Path         *string  `json:"path"`
	AllowedUsers []string `json:"allowed_users"`
	SmbEnabled   *bool    `json:"smb_enabled"`
	GuestOK      *bool    `json:"guest_ok"`
	Browseable   *bool    `json:"browseable"`
	SmbReadOnly  *bool    `json:"smb_read_only"`
	NfsEnabled   *bool    `json:"nfs_enabled"`
	NfsReadOnly  *bool    `json:"nfs_read_only"`
}

// Controller handles SMB/NFS share management HTTP endpoints.
type Controller struct {
	db      *gorm.DB
	manager *sharedriver.Manager
}

// NewController constructs a Shares Controller with injectable DB and share Manager.
func NewController(db *gorm.DB, mgr *sharedriver.Manager) *Controller {
	return &Controller{
		db:      db,
		manager: mgr,
	}
}

func (ctl *Controller) getDB() *gorm.DB {
	if ctl.db != nil {
		return ctl.db
	}
	return database.DB
}

func (ctl *Controller) getManager() *sharedriver.Manager {
	if ctl.manager != nil {
		return ctl.manager
	}
	return sharedriver.DefaultManager()
}

// ListShares handles GET /api/shares.
func ListShares(c *gin.Context) {
	NewController(database.DB, nil).ListShares(c)
}

// ListSharePaths handles GET /api/shares/paths.
func ListSharePaths(c *gin.Context) {
	NewController(database.DB, nil).ListSharePaths(c)
}

// CreateShare handles POST /api/shares.
func CreateShare(c *gin.Context) {
	NewController(database.DB, nil).CreateShare(c)
}

// UpdateShare handles PUT /api/shares/:id.
func UpdateShare(c *gin.Context) {
	NewController(database.DB, nil).UpdateShare(c)
}

// DeleteShare handles DELETE /api/shares/:id.
func DeleteShare(c *gin.Context) {
	NewController(database.DB, nil).DeleteShare(c)
}

// JoinShare handles POST /api/shares/:id/join.
func JoinShare(c *gin.Context) {
	NewController(database.DB, nil).JoinShare(c)
}

// ListShares returns all shares for admins, or owned/allowed shares for normal users.
func (ctl *Controller) ListShares(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	shares, err := ctl.listVisibleShares(user)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "查询共享列表失败: " + err.Error()})
		return
	}

	resp := make([]ShareResponse, 0, len(shares))
	for i := range shares {
		resp = append(resp, toShareResponse(&shares[i]))
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   resp,
	})
}

// ListSharePaths returns a map of { path: share_id } for the current user's visible shares.
func (ctl *Controller) ListSharePaths(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	shares, err := ctl.listVisibleShares(user)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "查询共享路径失败: " + err.Error()})
		return
	}

	pathMap := make(map[string]uint, len(shares))
	for _, s := range shares {
		pathMap[s.Path] = s.ID
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   pathMap,
	})
}

// CreateShare validates path/name conflicts, detects NFS LAN CIDR, persists the share,
// re-renders config fragments, and hot-reloads affected services.
func (ctl *Controller) CreateShare(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	var req CreateShareRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "参数解析失败: " + err.Error()})
		return
	}

	baseName, err := sharedriver.ValidateShareName(req.ShareName)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}

	mgr := ctl.getManager()
	realPath, err := mgr.ValidateSharePath(req.Path)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}

	// Non-admin users can only create shares on directories they can access.
	if !canUserAccessPath(user, realPath, false) {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "无权访问该目录"})
		return
	}

	db := ctl.getDB()
	var existing []database.Share
	if err := db.Order("id asc").Find(&existing).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "检查共享冲突失败: " + err.Error()})
		return
	}

	if conflict := sharedriver.CheckPathConflict(existing, realPath, 0); conflict != nil {
		ctl.respondConflict(c, db, user, realPath, conflict)
		return
	}

	finalName := sharedriver.ResolveUniqueShareName(baseName, user.UserName, existing, 0)

	smbEnabled := true
	if req.SmbEnabled != nil {
		smbEnabled = *req.SmbEnabled
	}
	guestOK := false
	if req.GuestOK != nil {
		guestOK = *req.GuestOK
	}
	browseable := true
	if req.Browseable != nil {
		browseable = *req.Browseable
	}
	smbReadOnly := false
	if req.SmbReadOnly != nil {
		smbReadOnly = *req.SmbReadOnly
	}
	nfsEnabled := false
	if req.NfsEnabled != nil {
		nfsEnabled = *req.NfsEnabled
	}
	nfsReadOnly := false
	if req.NfsReadOnly != nil {
		nfsReadOnly = *req.NfsReadOnly
	}

	allowedUsers, err := sanitizeAllowedUsers(req.AllowedUsers, user.UserName)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}

	var nfsCIDR string
	if nfsEnabled {
		cidr, err := mgr.DetectLANCIDR()
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "无法自动检测局域网网段，拒绝启用 NFS 共享: " + err.Error()})
			return
		}
		if err := sharedriver.ValidateNFSCIDR(cidr); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
			return
		}
		nfsCIDR = cidr
	}

	share := database.Share{
		ShareName:   finalName,
		Path:        realPath,
		OwnerUserID: user.ID,
		SmbEnabled:  smbEnabled,
		GuestOK:     guestOK,
		Browseable:  browseable,
		SmbReadOnly: smbReadOnly,
		NfsEnabled:  nfsEnabled,
		NfsCIDR:     nfsCIDR,
		NfsReadOnly: nfsReadOnly,
	}
	if err := share.SetAllowedUsers(allowedUsers); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "序列化访问用户失败: " + err.Error()})
		return
	}

	if err := ctl.applyWithRollback(db, mgr, existing, smbEnabled, nfsEnabled, func(tx *gorm.DB) error {
		return tx.Create(&share).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "创建共享失败: " + err.Error()})
		return
	}

	c.JSON(http.StatusCreated, gin.H{
		"status": 0,
		"data":   toShareResponse(&share),
	})
}

// UpdateShare updates an existing share owned by the caller (or any share for admins).
func (ctl *Controller) UpdateShare(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	shareID, ok := parseShareID(c)
	if !ok {
		return
	}

	var req UpdateShareRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "参数解析失败: " + err.Error()})
		return
	}

	db := ctl.getDB()
	mgr := ctl.getManager()

	var allShares []database.Share
	if err := db.Order("id asc").Find(&allShares).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "查询共享失败: " + err.Error()})
		return
	}

	share, found := findShareByID(allShares, shareID)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": "共享不存在"})
		return
	}

	if !user.IsAdmin && share.OwnerUserID != user.ID {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "无权修改他人的共享"})
		return
	}

	prevSmb := share.SmbEnabled
	prevNfs := share.NfsEnabled
	updated := share

	if req.ShareName != nil {
		baseName, err := sharedriver.ValidateShareName(*req.ShareName)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
			return
		}
		if baseName != updated.ShareName {
			updated.ShareName = sharedriver.ResolveUniqueShareName(baseName, user.UserName, allShares, updated.ID)
		}
	}

	if req.Path != nil {
		realPath, err := mgr.ValidateSharePath(*req.Path)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
			return
		}
		if !canUserAccessPath(user, realPath, false) {
			c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "无权访问该目录"})
			return
		}
		if conflict := sharedriver.CheckPathConflict(allShares, realPath, updated.ID); conflict != nil {
			ctl.respondConflict(c, db, user, realPath, conflict)
			return
		}
		updated.Path = realPath
	}

	if req.AllowedUsers != nil {
		ownerName := user.UserName
		if updated.OwnerUserID != user.ID {
			var owner database.Manager
			if err := db.First(&owner, "id = ?", updated.OwnerUserID).Error; err == nil {
				ownerName = owner.UserName
			} else {
				ownerName = ""
			}
		}
		cleanUsers, err := sanitizeAllowedUsers(req.AllowedUsers, ownerName)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
			return
		}
		if err := updated.SetAllowedUsers(cleanUsers); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "序列化访问用户失败: " + err.Error()})
			return
		}
	}

	if req.SmbEnabled != nil {
		updated.SmbEnabled = *req.SmbEnabled
	}
	if req.GuestOK != nil {
		updated.GuestOK = *req.GuestOK
	}
	if req.Browseable != nil {
		updated.Browseable = *req.Browseable
	}
	if req.SmbReadOnly != nil {
		updated.SmbReadOnly = *req.SmbReadOnly
	}
	if req.NfsEnabled != nil {
		updated.NfsEnabled = *req.NfsEnabled
	}
	if req.NfsReadOnly != nil {
		updated.NfsReadOnly = *req.NfsReadOnly
	}

	if updated.NfsEnabled {
		if updated.NfsCIDR == "" || !prevNfs {
			cidr, err := mgr.DetectLANCIDR()
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "无法自动检测局域网网段，拒绝启用 NFS 共享: " + err.Error()})
				return
			}
			if err := sharedriver.ValidateNFSCIDR(cidr); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
				return
			}
			updated.NfsCIDR = cidr
		}
	} else {
		updated.NfsCIDR = ""
	}

	reloadSmb := prevSmb || updated.SmbEnabled
	reloadNfs := prevNfs || updated.NfsEnabled

	if err := ctl.applyWithRollback(db, mgr, allShares, reloadSmb, reloadNfs, func(tx *gorm.DB) error {
		return tx.Model(&database.Share{}).Where("id = ?", updated.ID).Select(
			"share_name", "path", "allowed_users",
			"smb_enabled", "guest_ok", "browseable", "smb_read_only",
			"nfs_enabled", "nfs_cidr", "nfs_read_only",
		).Updates(&updated).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "更新共享失败: " + err.Error()})
		return
	}

	var refreshed database.Share
	if err := db.First(&refreshed, "id = ?", updated.ID).Error; err == nil {
		updated = refreshed
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   toShareResponse(&updated),
	})
}

// DeleteShare deletes a share owned by the caller (or any share for admins) and reloads services.
func (ctl *Controller) DeleteShare(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	shareID, ok := parseShareID(c)
	if !ok {
		return
	}

	db := ctl.getDB()
	mgr := ctl.getManager()

	var allShares []database.Share
	if err := db.Order("id asc").Find(&allShares).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "查询共享失败: " + err.Error()})
		return
	}

	share, found := findShareByID(allShares, shareID)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": "共享不存在"})
		return
	}

	if !user.IsAdmin && share.OwnerUserID != user.ID {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "无权删除他人的共享"})
		return
	}

	if err := ctl.applyWithRollback(db, mgr, allShares, share.SmbEnabled, share.NfsEnabled, func(tx *gorm.DB) error {
		return tx.Delete(&database.Share{}, share.ID).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "删除共享失败: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": "共享已删除",
	})
}

// JoinShare appends the current user to an existing share's allowed_users if they have
// filesystem access (or are an admin), then re-renders and reloads Samba.
func (ctl *Controller) JoinShare(c *gin.Context) {
	user, ok := ctl.requireUser(c)
	if !ok {
		return
	}

	shareID, ok := parseShareID(c)
	if !ok {
		return
	}

	if err := sharedriver.ValidateUsername(user.UserName); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}

	db := ctl.getDB()
	mgr := ctl.getManager()

	var allShares []database.Share
	if err := db.Order("id asc").Find(&allShares).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "查询共享失败: " + err.Error()})
		return
	}

	share, found := findShareByID(allShares, shareID)
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": "共享不存在"})
		return
	}

	if !canUserAccessPath(user, share.Path, false) {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "无权访问该共享目录"})
		return
	}

	if share.HasAllowedUser(user.UserName) {
		c.JSON(http.StatusOK, gin.H{
			"status":  0,
			"message": "已在共享访问列表中",
			"data":    toShareResponse(&share),
		})
		return
	}

	users := append(share.GetAllowedUsers(), user.UserName)
	if err := share.SetAllowedUsers(users); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "序列化访问用户失败: " + err.Error()})
		return
	}

	if err := ctl.applyWithRollback(db, mgr, allShares, share.SmbEnabled, false, func(tx *gorm.DB) error {
		return tx.Model(&database.Share{}).Where("id = ?", share.ID).Update("allowed_users", share.AllowedUsers).Error
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "加入共享失败: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": "已加入共享",
		"data":    toShareResponse(&share),
	})
}

func (ctl *Controller) applyWithRollback(
	db *gorm.DB,
	mgr *sharedriver.Manager,
	snapshot []database.Share,
	reloadSmb, reloadNfs bool,
	mutate func(tx *gorm.DB) error,
) error {
	var renderAttempted bool
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := mutate(tx); err != nil {
			return err
		}
		if !reloadSmb && !reloadNfs {
			return nil
		}
		var current []database.Share
		if err := tx.Order("id asc").Find(&current).Error; err != nil {
			return err
		}
		renderAttempted = true
		return mgr.RenderAndReload(current, reloadSmb, reloadNfs)
	})
	if err != nil && renderAttempted {
		// Best-effort restore of config fragments to match rolled-back SQLite state.
		_ = mgr.RenderAndReload(snapshot, reloadSmb, reloadNfs)
	}
	return err
}

func (ctl *Controller) respondConflict(
	c *gin.Context,
	db *gorm.DB,
	user *database.Manager,
	realPath string,
	conflict *sharedriver.PathConflict,
) {
	if conflict.Kind == sharedriver.ConflictNested {
		c.JSON(http.StatusBadRequest, gin.H{
			"status":   1,
			"code":     "PATH_NESTED_CONFLICT",
			"share_id": conflict.Share.ID,
			"message":  fmt.Sprintf("该路径与已有共享 %q (%s) 存在父子目录嵌套关系，请直接管理现有共享", conflict.Share.ShareName, conflict.Share.Path),
		})
		return
	}

	if conflict.Share.OwnerUserID == user.ID {
		c.JSON(http.StatusConflict, gin.H{
			"status":   1,
			"code":     "PATH_ALREADY_SHARED",
			"share_id": conflict.Share.ID,
			"message":  "您已共享此目录，请直接编辑现有共享",
		})
		return
	}

	if !canUserAccessPath(user, realPath, false) {
		c.JSON(http.StatusForbidden, gin.H{
			"status":  1,
			"message": "该目录已被其他用户共享且您无访问权限",
		})
		return
	}

	ownerName := ""
	var owner database.Manager
	if err := db.First(&owner, "id = ?", conflict.Share.OwnerUserID).Error; err == nil {
		ownerName = owner.UserName
	}
	c.JSON(http.StatusConflict, gin.H{
		"status":   1,
		"code":     "PATH_SHARED_BY_OTHER",
		"share_id": conflict.Share.ID,
		"owner":    ownerName,
		"message":  "该目录已被其他用户共享，可请求加入访问列表",
	})
}

func (ctl *Controller) requireUser(c *gin.Context) (*database.Manager, bool) {
	uidRaw, exists := c.Get("user_id")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"status": 1, "message": "未登录，请先登录"})
		return nil, false
	}
	uid, ok := uidRaw.(uint)
	if !ok || uid == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"status": 1, "message": "无效的用户会话"})
		return nil, false
	}
	db := ctl.getDB()
	if db == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "数据库未初始化"})
		return nil, false
	}
	var user database.Manager
	if err := db.First(&user, "id = ?", uid).Error; err != nil || user.Status != 0 {
		c.JSON(http.StatusForbidden, gin.H{"status": 1, "message": "用户不存在或已禁用"})
		return nil, false
	}
	return &user, true
}

func (ctl *Controller) listVisibleShares(user *database.Manager) ([]database.Share, error) {
	db := ctl.getDB()
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	var all []database.Share
	if err := db.Order("id asc").Find(&all).Error; err != nil {
		return nil, err
	}
	if user.IsAdmin {
		return all, nil
	}
	visible := make([]database.Share, 0)
	for i := range all {
		if all[i].OwnerUserID == user.ID || all[i].HasAllowedUser(user.UserName) {
			visible = append(visible, all[i])
		}
	}
	return visible, nil
}

func parseShareID(c *gin.Context) (uint, bool) {
	raw := c.Param("id")
	parsed, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "无效的共享 ID"})
		return 0, false
	}
	return uint(parsed), true
}

func findShareByID(shares []database.Share, id uint) (database.Share, bool) {
	for i := range shares {
		if shares[i].ID == id {
			return shares[i], true
		}
	}
	return database.Share{}, false
}

func sanitizeAllowedUsers(input []string, ensureUser string) ([]string, error) {
	seen := make(map[string]struct{}, len(input)+1)
	out := make([]string, 0, len(input)+1)

	add := func(u string) error {
		trimmed := strings.TrimSpace(u)
		if trimmed == "" {
			return nil
		}
		if err := sharedriver.ValidateUsername(trimmed); err != nil {
			return err
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
		return nil
	}

	for _, u := range input {
		if err := add(u); err != nil {
			return nil, err
		}
	}
	if ensureUser != "" {
		if err := add(ensureUser); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func canUserAccessPath(user *database.Manager, targetPath string, requireWrite bool) bool {
	if user == nil || user.Status != 0 {
		return false
	}
	if user.IsAdmin {
		return true
	}
	cleanTarget := filepath.Clean(targetPath)
	var perms []middleware.UserPermission
	if err := json.Unmarshal([]byte(user.UserPath), &perms); err != nil {
		return false
	}
	for _, p := range perms {
		authPath := filepath.Clean(p.Path)
		if authPath == "" || authPath == "." {
			continue
		}
		if cleanTarget == authPath || strings.HasPrefix(cleanTarget, authPath+string(filepath.Separator)) {
			if requireWrite && !p.Write {
				continue
			}
			if !requireWrite && !p.Read {
				continue
			}
			return true
		}
	}
	return false
}

func toShareResponse(s *database.Share) ShareResponse {
	return ShareResponse{
		ID:           s.ID,
		ShareName:    s.ShareName,
		Path:         s.Path,
		OwnerUserID:  s.OwnerUserID,
		AllowedUsers: s.GetAllowedUsers(),
		SmbEnabled:   s.SmbEnabled,
		GuestOK:      s.GuestOK,
		Browseable:   s.Browseable,
		SmbReadOnly:  s.SmbReadOnly,
		NfsEnabled:   s.NfsEnabled,
		NfsCIDR:      s.NfsCIDR,
		NfsReadOnly:  s.NfsReadOnly,
		CreatedAt:    s.CreatedAt,
		UpdatedAt:    s.UpdatedAt,
	}
}
