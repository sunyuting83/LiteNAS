package database

import (
	"encoding/json"
	"errors"
	"time"
)

// Share represents an SMB/NFS share rule stored in SQLite (source of truth).
type Share struct {
	ID           uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	ShareName    string    `gorm:"column:share_name;uniqueIndex;not null" json:"share_name"`
	Path         string    `gorm:"column:path;not null" json:"path"`
	OwnerUserID  uint      `gorm:"column:owner_user_id;not null;index" json:"owner_user_id"`
	AllowedUsers string    `gorm:"column:allowed_users;type:text" json:"allowed_users"`
	SmbEnabled   bool      `gorm:"column:smb_enabled;default:true" json:"smb_enabled"`
	GuestOK      bool      `gorm:"column:guest_ok;default:false" json:"guest_ok"`
	Browseable   bool      `gorm:"column:browseable;default:true" json:"browseable"`
	SmbReadOnly  bool      `gorm:"column:smb_read_only;default:false" json:"smb_read_only"`
	NfsEnabled   bool      `gorm:"column:nfs_enabled;default:false" json:"nfs_enabled"`
	NfsCIDR      string    `gorm:"column:nfs_cidr;type:text" json:"nfs_cidr"`
	NfsReadOnly  bool      `gorm:"column:nfs_read_only;default:false" json:"nfs_read_only"`
	CreatedAt    time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt    time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName specifies the SQLite table name for Share.
func (Share) TableName() string {
	return "shares"
}

// GetAllowedUsers parses AllowedUsers JSON array into a string slice.
func (s *Share) GetAllowedUsers() []string {
	if s == nil || s.AllowedUsers == "" {
		return []string{}
	}
	var users []string
	if err := json.Unmarshal([]byte(s.AllowedUsers), &users); err != nil {
		return []string{}
	}
	if users == nil {
		return []string{}
	}
	return users
}

// SetAllowedUsers encodes users as a deduplicated JSON array string.
func (s *Share) SetAllowedUsers(users []string) error {
	if s == nil {
		return errors.New("share is nil")
	}
	seen := make(map[string]struct{}, len(users))
	dedup := make([]string, 0, len(users))
	for _, u := range users {
		if u == "" {
			continue
		}
		if _, ok := seen[u]; !ok {
			seen[u] = struct{}{}
			dedup = append(dedup, u)
		}
	}
	data, err := json.Marshal(dedup)
	if err != nil {
		return err
	}
	s.AllowedUsers = string(data)
	return nil
}

// HasAllowedUser reports whether username is present in AllowedUsers.
func (s *Share) HasAllowedUser(username string) bool {
	if username == "" {
		return false
	}
	for _, u := range s.GetAllowedUsers() {
		if u == username {
			return true
		}
	}
	return false
}

// ListAllShares returns all share records ordered by ID ascending.
func ListAllShares() ([]Share, error) {
	if DB == nil {
		return nil, errors.New("database is not initialized")
	}
	var shares []Share
	if err := DB.Order("id asc").Find(&shares).Error; err != nil {
		return nil, err
	}
	return shares, nil
}

// GetShareByID returns a share by primary key.
func GetShareByID(id uint) (*Share, error) {
	if DB == nil {
		return nil, errors.New("database is not initialized")
	}
	var share Share
	if err := DB.First(&share, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &share, nil
}
