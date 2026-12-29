package sharedriver

import (
	"LiteNAS/database"
	"errors"
	"fmt"
	"os"
	"strings"

	"gorm.io/gorm"
)

// AuthSyncer synchronizes Linux nologin users and Samba tdbsam credentials
// transactionally with SQLite user operations.
type AuthSyncer struct {
	runner  CommandRunner
	manager *Manager
}

// NewAuthSyncer creates an AuthSyncer with the given CommandRunner and share Manager.
func NewAuthSyncer(runner CommandRunner, manager *Manager) *AuthSyncer {
	if runner == nil {
		runner = execRunner{}
	}
	if manager == nil {
		manager = DefaultManager()
	}
	return &AuthSyncer{
		runner:  runner,
		manager: manager,
	}
}

var defaultAuthSyncer = NewAuthSyncer(execRunner{}, nil)

// EnsureLinuxUser ensures a non-interactive Linux nologin account exists for username.
func (s *AuthSyncer) EnsureLinuxUser(username string) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if err := s.runner.Run("id", "-u", username); err == nil {
		return nil
	}

	nologin := "/sbin/nologin"
	if _, err := os.Stat(nologin); err != nil {
		if _, altErr := os.Stat("/usr/sbin/nologin"); altErr == nil {
			nologin = "/usr/sbin/nologin"
		}
	}

	if _, err := s.runner.LookPath("useradd"); err == nil {
		return s.runner.Run("useradd", "-M", "-s", nologin, username)
	}
	if _, err := s.runner.LookPath("adduser"); err == nil {
		return s.runner.Run("adduser", "-D", "-H", "-s", nologin, username)
	}
	return errors.New("neither useradd nor adduser found")
}

// SetSambaPassword sets the Samba password for username via stdin (smbpasswd -s -a).
// The password is never passed on CLI arguments or interpolated into a shell command.
func (s *AuthSyncer) SetSambaPassword(username, password string) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if password == "" {
		return errors.New("samba password cannot be empty")
	}
	if strings.ContainsAny(password, "\r\n\x00") {
		return errors.New("samba password contains invalid control characters")
	}

	stdin := password + "\n" + password + "\n"
	return s.runner.RunWithStdin(stdin, "smbpasswd", "-s", "-a", username)
}

// SyncUserPassword ensures the Linux nologin account exists and sets the Samba password.
func (s *AuthSyncer) SyncUserPassword(username, password string) error {
	if err := s.EnsureLinuxUser(username); err != nil {
		return fmt.Errorf("ensure linux user %q: %w", username, err)
	}
	if err := s.SetSambaPassword(username, password); err != nil {
		return fmt.Errorf("set samba password for %q: %w", username, err)
	}
	return nil
}

// RemoveSambaUser deletes username from Samba's passdb (smbpasswd -x).
func (s *AuthSyncer) RemoveSambaUser(username string) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	return s.runner.Run("smbpasswd", "-x", username)
}

// RemoveUserFromShares strips username from allowed_users across all shares inside tx.
// Returns true if any SMB-enabled share was modified.
func RemoveUserFromShares(tx *gorm.DB, username string) (bool, error) {
	if tx == nil {
		return false, errors.New("database is not initialized")
	}
	var shares []database.Share
	if err := tx.Order("id asc").Find(&shares).Error; err != nil {
		return false, err
	}

	affectedSmb := false
	for i := range shares {
		users := shares[i].GetAllowedUsers()
		if len(users) == 0 {
			continue
		}
		filtered := make([]string, 0, len(users))
		removed := false
		for _, u := range users {
			if u == username {
				removed = true
				continue
			}
			filtered = append(filtered, u)
		}
		if !removed {
			continue
		}
		if err := shares[i].SetAllowedUsers(filtered); err != nil {
			return false, err
		}
		if err := tx.Model(&database.Share{}).Where("id = ?", shares[i].ID).Update("allowed_users", shares[i].AllowedUsers).Error; err != nil {
			return false, err
		}
		if shares[i].SmbEnabled {
			affectedSmb = true
		}
	}
	return affectedSmb, nil
}

// CreateUserWithSync inserts user into SQLite and syncs Linux/Samba credentials.
// If the Samba hook fails, the SQLite insert is rolled back.
func (s *AuthSyncer) CreateUserWithSync(db *gorm.DB, user *database.Manager, plainPassword string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if user == nil {
		return errors.New("user is nil")
	}
	if err := ValidateUsername(user.UserName); err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(user).Error; err != nil {
			return err
		}
		return s.SyncUserPassword(user.UserName, plainPassword)
	})
}

// ChangePasswordWithSync updates a user's password hash in SQLite and syncs Samba password.
// If the Samba hook fails, the SQLite update is rolled back.
func (s *AuthSyncer) ChangePasswordWithSync(db *gorm.DB, username, newPasswordHash, plainPassword string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if err := ValidateUsername(username); err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&database.Manager{}).Where("user_name = ?", username).Update("password", newPasswordHash)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return s.SyncUserPassword(username, plainPassword)
	})
}

// DeleteUserWithSync deletes a user from SQLite, removes them from all shares' allowed_users,
// and deletes their Samba credentials. If the Samba hook fails, the transaction is rolled back.
func (s *AuthSyncer) DeleteUserWithSync(db *gorm.DB, userID uint) error {
	if db == nil {
		return errors.New("database is not initialized")
	}

	var affectedSmb bool
	err := db.Transaction(func(tx *gorm.DB) error {
		var user database.Manager
		if err := tx.First(&user, "id = ?", userID).Error; err != nil {
			return err
		}
		if err := tx.Delete(&database.Manager{}, user.ID).Error; err != nil {
			return err
		}
		var err error
		affectedSmb, err = RemoveUserFromShares(tx, user.UserName)
		if err != nil {
			return err
		}
		return s.RemoveSambaUser(user.UserName)
	})
	if err != nil {
		return err
	}

	if affectedSmb {
		mgr := s.manager
		if mgr == nil {
			mgr = DefaultManager()
		}
		return mgr.RenderSambaAndReload(db)
	}
	return nil
}

// EnsureLinuxUser ensures a non-interactive Linux nologin account exists using the default syncer.
func EnsureLinuxUser(username string) error {
	return defaultAuthSyncer.EnsureLinuxUser(username)
}

// SetSambaPassword sets the Samba password via stdin using the default syncer.
func SetSambaPassword(username, password string) error {
	return defaultAuthSyncer.SetSambaPassword(username, password)
}

// SyncUserPassword syncs Linux nologin user and Samba password using the default syncer.
func SyncUserPassword(username, password string) error {
	return defaultAuthSyncer.SyncUserPassword(username, password)
}

// RemoveSambaUser removes a Samba user using the default syncer.
func RemoveSambaUser(username string) error {
	return defaultAuthSyncer.RemoveSambaUser(username)
}

// CreateUserWithSync creates a user transactionally with Samba sync using the default syncer.
func CreateUserWithSync(db *gorm.DB, user *database.Manager, plainPassword string) error {
	return defaultAuthSyncer.CreateUserWithSync(db, user, plainPassword)
}

// ChangePasswordWithSync updates a user's password transactionally with Samba sync using the default syncer.
func ChangePasswordWithSync(db *gorm.DB, username, newPasswordHash, plainPassword string) error {
	return defaultAuthSyncer.ChangePasswordWithSync(db, username, newPasswordHash, plainPassword)
}

// DeleteUserWithSync deletes a user transactionally with share cleanup and Samba removal.
func DeleteUserWithSync(db *gorm.DB, userID uint) error {
	return defaultAuthSyncer.DeleteUserWithSync(db, userID)
}
