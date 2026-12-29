package plugin

import (
	"path/filepath"
	"time"

	"gorm.io/gorm"
)

// NewTestManager creates a Manager rooted in temp directories for unit tests.
func NewTestManager(db *gorm.DB, baseDir string) *Manager {
	socketsDir := filepath.Join(baseDir, "run")
	return &Manager{
		db:           db,
		pluginsDir:   filepath.Join(baseDir, "plugins"),
		socketsDir:   socketsDir,
		logsDir:      filepath.Join(baseDir, "logs"),
		coreSockPath: filepath.Join(socketsDir, "core.sock"),
		stopTimeout:  2 * time.Second,
		maxRetries:   2,
		baseBackoff:  100 * time.Millisecond,
		procs:        make(map[string]*managedProcess),
	}
}
