package database

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SystemSetting stores key-value system configuration in SQLite.
type SystemSetting struct {
	Key       string    `gorm:"primaryKey;size:128" json:"key"`
	Value     string    `gorm:"type:text" json:"value"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

// TableName specifies the SQLite table name for SystemSetting.
func (SystemSetting) TableName() string {
	return "system_settings"
}

// GetSystemSetting retrieves a setting value by key.
// Returns ("", false, nil) if the key does not exist.
func GetSystemSetting(key string) (string, bool, error) {
	if DB == nil {
		return "", false, errors.New("database is not initialized")
	}
	var setting SystemSetting
	if err := DB.First(&setting, "key = ?", key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	return setting.Value, true, nil
}

// SetSystemSetting inserts or updates a setting by key.
func SetSystemSetting(key, value string) error {
	if DB == nil {
		return errors.New("database is not initialized")
	}
	setting := SystemSetting{
		Key:       key,
		Value:     value,
		UpdatedAt: time.Now(),
	}
	return DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
	}).Create(&setting).Error
}
