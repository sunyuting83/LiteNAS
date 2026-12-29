package database

import (
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UIRoute describes the optional frontend menu entry exposed by a plugin.
type UIRoute struct {
	Title string `json:"title"`
	Path  string `json:"path"`
}

// InstalledPlugin represents a native gRPC plugin registered in SQLite.
type InstalledPlugin struct {
	ID          string    `gorm:"primaryKey;size:128" json:"id"`
	Name        string    `gorm:"not null;size:128" json:"name"`
	Version     string    `gorm:"not null;size:64" json:"version"`
	Description string    `gorm:"type:text" json:"description"`
	Entrypoint  string    `gorm:"not null;size:256" json:"entrypoint"`
	Permissions string    `gorm:"type:text;not null" json:"permissions"`
	UIRoute     string    `gorm:"column:ui_route;type:text" json:"ui_route"`
	Enabled     bool      `gorm:"default:true" json:"enabled"`
	AutoStart   bool      `gorm:"column:auto_start;default:true" json:"auto_start"`
	InstalledAt time.Time `gorm:"column:installed_at;autoCreateTime" json:"installed_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName specifies the SQLite table name for InstalledPlugin.
func (InstalledPlugin) TableName() string {
	return "installed_plugins"
}

// GetPermissions decodes the approved permissions JSON array.
func (p *InstalledPlugin) GetPermissions() []string {
	if p == nil || p.Permissions == "" {
		return []string{}
	}
	var perms []string
	if err := json.Unmarshal([]byte(p.Permissions), &perms); err != nil {
		return []string{}
	}
	if perms == nil {
		return []string{}
	}
	return perms
}

// SetPermissions encodes a deduplicated JSON array of approved permission scopes.
func (p *InstalledPlugin) SetPermissions(perms []string) error {
	if p == nil {
		return errors.New("plugin is nil")
	}
	seen := make(map[string]struct{}, len(perms))
	dedup := make([]string, 0, len(perms))
	for _, s := range perms {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			dedup = append(dedup, s)
		}
	}
	data, err := json.Marshal(dedup)
	if err != nil {
		return err
	}
	p.Permissions = string(data)
	return nil
}

// HasPermission reports whether the plugin holds the given approved scope.
func (p *InstalledPlugin) HasPermission(scope string) bool {
	if scope == "" {
		return false
	}
	for _, s := range p.GetPermissions() {
		if s == scope {
			return true
		}
	}
	return false
}

// GetUIRoute parses the optional ui_route JSON object.
func (p *InstalledPlugin) GetUIRoute() *UIRoute {
	if p == nil || p.UIRoute == "" {
		return nil
	}
	var route UIRoute
	if err := json.Unmarshal([]byte(p.UIRoute), &route); err != nil {
		return nil
	}
	if route.Title == "" && route.Path == "" {
		return nil
	}
	return &route
}

// SetUIRoute encodes the optional ui_route JSON object.
func (p *InstalledPlugin) SetUIRoute(route *UIRoute) error {
	if p == nil {
		return errors.New("plugin is nil")
	}
	if route == nil {
		p.UIRoute = ""
		return nil
	}
	data, err := json.Marshal(route)
	if err != nil {
		return err
	}
	p.UIRoute = string(data)
	return nil
}

// ListInstalledPlugins returns all installed plugins ordered by ID ascending.
func ListInstalledPlugins(db *gorm.DB) ([]InstalledPlugin, error) {
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	var plugins []InstalledPlugin
	if err := db.Order("id asc").Find(&plugins).Error; err != nil {
		return nil, err
	}
	return plugins, nil
}

// GetInstalledPlugin fetches a single plugin record by ID.
func GetInstalledPlugin(db *gorm.DB, id string) (*InstalledPlugin, error) {
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	var p InstalledPlugin
	if err := db.First(&p, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

// UpsertInstalledPlugin inserts or updates an installed plugin record while preserving installed_at.
func UpsertInstalledPlugin(db *gorm.DB, p *InstalledPlugin) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"name", "version", "description", "entrypoint", "permissions", "ui_route", "enabled", "auto_start", "updated_at"}),
	}).Create(p).Error
}
