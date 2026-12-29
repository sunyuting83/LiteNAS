package plugin

import (
	"LiteNAS/database"
	"LiteNAS/proto/pluginpb"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gorm.io/gorm"
)

const (
	// Runtime statuses returned by /api/plugins/installed.
	StatusRunning = "running"
	StatusStopped = "stopped"
	StatusCrashed = "crashed"

	defaultStopTimeout     = 5 * time.Second
	defaultMaxRetries      = 5
	defaultBaseBackoff     = time.Second
	defaultStableThreshold = 30 * time.Second
)

// RuntimeInfo describes live supervisor state for a plugin.
type RuntimeInfo struct {
	Status    string `json:"status"`
	PID       int    `json:"pid"`
	Restarts  int    `json:"restarts"`
	LastError string `json:"last_error,omitempty"`
}

type managedProcess struct {
	id            string
	status        string
	pid           int
	secret        string
	restarts      int
	lastError     string
	startedAt     time.Time
	stopRequested bool
	cmd           *exec.Cmd
	done          chan struct{}
	retryTimer    *time.Timer
	logFile       *os.File
}

// Manager supervises native gRPC plugin binaries over Unix Domain Sockets.
type Manager struct {
	mu           sync.Mutex
	db           *gorm.DB
	pluginsDir   string
	socketsDir   string
	logsDir      string
	coreSockPath string
	stopTimeout  time.Duration
	maxRetries   int
	baseBackoff  time.Duration
	procs        map[string]*managedProcess
}

var (
	defaultManagerMu sync.RWMutex
	defaultManager   *Manager
)

// NewManager constructs a plugin Manager with the standard Linux directories.
func NewManager(db *gorm.DB) *Manager {
	return &Manager{
		db:           db,
		pluginsDir:   DefaultPluginsDir,
		socketsDir:   DefaultSocketsDir,
		logsDir:      DefaultLogsDir,
		coreSockPath: filepath.Join(DefaultSocketsDir, "core.sock"),
		stopTimeout:  defaultStopTimeout,
		maxRetries:   defaultMaxRetries,
		baseBackoff:  defaultBaseBackoff,
		procs:        make(map[string]*managedProcess),
	}
}

// DefaultManager returns the global plugin Manager singleton.
func DefaultManager() *Manager {
	defaultManagerMu.RLock()
	m := defaultManager
	defaultManagerMu.RUnlock()
	if m != nil {
		return m
	}

	defaultManagerMu.Lock()
	defer defaultManagerMu.Unlock()
	if defaultManager == nil {
		defaultManager = NewManager(database.DB)
	}
	return defaultManager
}

// SetDefaultManager sets the global plugin Manager singleton.
func SetDefaultManager(m *Manager) {
	defaultManagerMu.Lock()
	defaultManager = m
	defaultManagerMu.Unlock()
}

// SetDB updates the database handle used by the manager (useful when DB initializes late).
func (m *Manager) SetDB(db *gorm.DB) {
	m.mu.Lock()
	m.db = db
	m.mu.Unlock()
}

func (m *Manager) getDB() *gorm.DB {
	if m.db != nil {
		return m.db
	}
	return database.DB
}

// PluginsDir returns the base directory containing installed plugins.
func (m *Manager) PluginsDir() string { return m.pluginsDir }

// SocketsDir returns the directory containing Core and plugin Unix Domain Sockets.
func (m *Manager) SocketsDir() string { return m.socketsDir }

// LogsDir returns the directory containing plugin stdout/stderr log files.
func (m *Manager) LogsDir() string { return m.logsDir }

// CoreSocketPath returns the Core gRPC Unix Domain Socket path.
func (m *Manager) CoreSocketPath() string { return m.coreSockPath }

// PluginDir returns <pluginsDir>/<id>.
func (m *Manager) PluginDir(id string) string {
	return filepath.Join(m.pluginsDir, id)
}

// PluginDataDir returns <pluginsDir>/<id>/data.
func (m *Manager) PluginDataDir(id string) string {
	return filepath.Join(m.pluginsDir, id, "data")
}

// PluginWebDir returns <pluginsDir>/<id>/web.
func (m *Manager) PluginWebDir(id string) string {
	return filepath.Join(m.pluginsDir, id, "web")
}

// PluginGRPCSock returns <socketsDir>/plugin-<id>.sock.
func (m *Manager) PluginGRPCSock(id string) string {
	return filepath.Join(m.socketsDir, "plugin-"+id+".sock")
}

// PluginHTTPSock returns <socketsDir>/plugin-<id>.http.sock.
func (m *Manager) PluginHTTPSock(id string) string {
	return filepath.Join(m.socketsDir, "plugin-"+id+".http.sock")
}

// PluginLogPath returns <logsDir>/<id>.log.
func (m *Manager) PluginLogPath(id string) string {
	return filepath.Join(m.logsDir, id+".log")
}

// Start launches the plugin process identified by id with injected environment variables.
func (m *Manager) Start(id string) error {
	if err := ValidatePluginID(id); err != nil {
		return err
	}
	db := m.getDB()
	if db == nil {
		return errors.New("database is not initialized")
	}

	rec, err := database.GetInstalledPlugin(db, id)
	if err != nil {
		return fmt.Errorf("load plugin %q: %w", id, err)
	}

	m.mu.Lock()
	if existing, ok := m.procs[id]; ok {
		if existing.retryTimer != nil {
			existing.retryTimer.Stop()
			existing.retryTimer = nil
		}
		if existing.status == StatusRunning && existing.cmd != nil && existing.cmd.Process != nil {
			m.mu.Unlock()
			return nil
		}
	}
	m.mu.Unlock()

	return m.spawn(rec, 0)
}

func (m *Manager) spawn(rec *database.InstalledPlugin, attempt int) error {
	id := rec.ID
	pluginDir := m.PluginDir(id)
	binPath := filepath.Join(pluginDir, filepath.FromSlash(rec.Entrypoint))
	absPluginDir, err := filepath.Abs(pluginDir)
	if err != nil {
		return err
	}
	absBinPath, err := filepath.Abs(binPath)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(absBinPath, absPluginDir+string(filepath.Separator)) {
		return fmt.Errorf("plugin %q entrypoint escapes plugin directory", id)
	}
	info, err := os.Stat(absBinPath)
	if err != nil {
		return fmt.Errorf("plugin %q binary not found: %w", id, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("plugin %q binary is not a regular file", id)
	}
	if (info.Mode() & 0111) == 0 {
		_ = os.Chmod(absBinPath, 0755)
	}

	dataDir := m.PluginDataDir(id)
	grpcSock := m.PluginGRPCSock(id)
	httpSock := m.PluginHTTPSock(id)
	logPath := m.PluginLogPath(id)

	for _, dir := range []string{dataDir, m.socketsDir, m.logsDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create dir %s: %w", dir, err)
		}
	}

	// Clean stale Unix domain sockets before launching.
	_ = os.Remove(grpcSock)
	_ = os.Remove(httpSock)

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", logPath, err)
	}

	secret, err := generateSecret()
	if err != nil {
		_ = logFile.Close()
		return fmt.Errorf("generate plugin secret: %w", err)
	}

	cmd := exec.Command(absBinPath)
	cmd.Dir = absPluginDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(),
		"LITENAS_CORE_SOCK="+m.coreSockPath,
		"LITENAS_PLUGIN_ID="+id,
		"LITENAS_PLUGIN_SECRET="+secret,
		"LITENAS_PLUGIN_DATA="+dataDir,
		"LITENAS_PLUGIN_HTTP_SOCK="+httpSock,
		"LITENAS_PLUGIN_GRPC_SOCK="+grpcSock,
	)

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		m.mu.Lock()
		m.procs[id] = &managedProcess{
			id:        id,
			status:    StatusCrashed,
			restarts:  attempt,
			lastError: err.Error(),
		}
		m.mu.Unlock()
		return fmt.Errorf("start plugin %q: %w", id, err)
	}

	proc := &managedProcess{
		id:        id,
		status:    StatusRunning,
		pid:       cmd.Process.Pid,
		secret:    secret,
		restarts:  attempt,
		startedAt: time.Now(),
		cmd:       cmd,
		done:      make(chan struct{}),
		logFile:   logFile,
	}

	m.mu.Lock()
	m.procs[id] = proc
	m.mu.Unlock()

	go m.watch(proc)
	return nil
}

func (m *Manager) watch(proc *managedProcess) {
	waitErr := proc.cmd.Wait()
	_ = proc.logFile.Close()
	_ = os.Remove(m.PluginGRPCSock(proc.id))
	_ = os.Remove(m.PluginHTTPSock(proc.id))
	close(proc.done)

	m.mu.Lock()
	// Ignore if replaced by a newer process instance.
	if m.procs[proc.id] != proc {
		m.mu.Unlock()
		return
	}

	proc.secret = ""
	proc.pid = 0
	proc.cmd = nil

	if proc.stopRequested {
		proc.status = StatusStopped
		proc.lastError = ""
		m.mu.Unlock()
		return
	}

	proc.status = StatusCrashed
	if waitErr != nil {
		proc.lastError = waitErr.Error()
	} else {
		proc.lastError = "process exited unexpectedly"
	}

	nextAttempt := proc.restarts + 1
	if time.Since(proc.startedAt) >= defaultStableThreshold {
		nextAttempt = 1
	}
	if nextAttempt > m.maxRetries {
		log.Printf("[plugin] %s crashed and exceeded max retries (%d): %s", proc.id, m.maxRetries, proc.lastError)
		m.mu.Unlock()
		return
	}

	delay := m.baseBackoff << (nextAttempt - 1)
	log.Printf("[plugin] %s crashed (%s), scheduling restart %d/%d in %v", proc.id, proc.lastError, nextAttempt, m.maxRetries, delay)

	proc.retryTimer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		if m.procs[proc.id] != proc || proc.stopRequested {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()

		db := m.getDB()
		if db == nil {
			return
		}
		rec, err := database.GetInstalledPlugin(db, proc.id)
		if err != nil || !rec.Enabled {
			return
		}
		if err := m.spawn(rec, nextAttempt); err != nil {
			log.Printf("[plugin] restart %s attempt %d failed: %v", proc.id, nextAttempt, err)
		}
	})
	m.mu.Unlock()
}

// Stop gracefully stops a running plugin via gRPC Shutdown(), then SIGTERM, then SIGKILL.
func (m *Manager) Stop(id string) error {
	m.mu.Lock()
	proc, ok := m.procs[id]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	proc.stopRequested = true
	if proc.retryTimer != nil {
		proc.retryTimer.Stop()
		proc.retryTimer = nil
	}
	cmd := proc.cmd
	done := proc.done
	if cmd == nil || cmd.Process == nil {
		proc.status = StatusStopped
		proc.secret = ""
		proc.pid = 0
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	// Attempt graceful gRPC Shutdown first if the plugin exposes its gRPC socket.
	grpcSock := m.PluginGRPCSock(id)
	if _, err := os.Stat(grpcSock); err == nil {
		m.callPluginShutdown(grpcSock)
		select {
		case <-done:
			return nil
		case <-time.After(1500 * time.Millisecond):
		}
	}

	// Send SIGTERM and wait up to stopTimeout (default 5s), then force SIGKILL.
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return nil
	case <-time.After(m.stopTimeout):
		_ = cmd.Process.Kill()
		<-done
		return nil
	}
}

func (m *Manager) callPluginShutdown(sockPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, err := grpc.DialContext(
		ctx,
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}),
	)
	if err != nil {
		return
	}
	defer conn.Close()

	client := pluginpb.NewPluginServiceClient(conn)
	_, _ = client.Shutdown(ctx, &pluginpb.Empty{})
}

// Restart stops and restarts the plugin identified by id.
func (m *Manager) Restart(id string) error {
	if err := m.Stop(id); err != nil {
		return err
	}
	return m.Start(id)
}

// AutoStartAll asynchronously starts all plugins where enabled = 1 AND auto_start = 1.
// It never blocks Core startup or probes the remote management server.
func (m *Manager) AutoStartAll(db *gorm.DB) {
	if db == nil {
		return
	}
	m.SetDB(db)

	go func() {
		var plugins []database.InstalledPlugin
		if err := db.Where("enabled = ? AND auto_start = ?", true, true).Order("id asc").Find(&plugins).Error; err != nil {
			log.Printf("[plugin] auto-start query failed: %v", err)
			return
		}
		for _, p := range plugins {
			if err := m.Start(p.ID); err != nil {
				log.Printf("[plugin] auto-start %s failed: %v", p.ID, err)
			}
		}
	}()
}

// StopAll gracefully stops all managed plugins.
func (m *Manager) StopAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.procs))
	for id := range m.procs {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(pluginID string) {
			defer wg.Done()
			_ = m.Stop(pluginID)
		}(id)
	}
	wg.Wait()
}

// GetRuntimeInfo returns live status, PID, restart count, and last error for plugin id.
func (m *Manager) GetRuntimeInfo(id string) RuntimeInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	proc, ok := m.procs[id]
	if !ok {
		return RuntimeInfo{Status: StatusStopped}
	}
	return RuntimeInfo{
		Status:    proc.status,
		PID:       proc.pid,
		Restarts:  proc.restarts,
		LastError: proc.lastError,
	}
}

// VerifySecret validates a plugin's per-launch gRPC metadata secret in constant time.
func (m *Manager) VerifySecret(id, secret string) bool {
	if id == "" || secret == "" {
		return false
	}
	m.mu.Lock()
	proc, ok := m.procs[id]
	var expected string
	if ok && proc.status == StatusRunning {
		expected = proc.secret
	}
	m.mu.Unlock()

	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(secret)) == 1
}

// CheckHealth calls PluginService.HealthCheck on plugin id's gRPC socket.
func (m *Manager) CheckHealth(ctx context.Context, id string) (*pluginpb.HealthResponse, error) {
	sockPath := m.PluginGRPCSock(id)
	conn, err := grpc.DialContext(
		ctx,
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}),
	)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	return pluginpb.NewPluginServiceClient(conn).HealthCheck(ctx, &pluginpb.Empty{})
}

func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
