package netdriver

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultTrialTimeout = 30 * time.Second
	defaultProcRoute    = "/proc/net/route"
)

var (
	ErrTransactionActive   = errors.New("a network configuration trial is already active")
	ErrTransactionNotFound = errors.New("network transaction not found or expired")
)

type pendingTx struct {
	TxID     string
	Config   *NetConfig
	Snapshot *Snapshot
	Timer    *time.Timer
}

// RollbackManager coordinates anti-lockout trial network changes with automatic
// rollback if not confirmed within the trial timeout.
type RollbackManager struct {
	mu           sync.Mutex
	driver       NetworkDriver
	trialTimeout time.Duration
	resolvPath   string
	routePath    string
	runner       CommandRunner
	active       *pendingTx
	onRollback   func(txID string, err error)
}

// NewRollbackManager creates a RollbackManager with the default 30s trial timeout.
func NewRollbackManager(driver NetworkDriver) *RollbackManager {
	return &RollbackManager{
		driver:       driver,
		trialTimeout: DefaultTrialTimeout,
		resolvPath:   defaultResolvPath,
		routePath:    defaultProcRoute,
		runner:       execRunner{},
	}
}

// HasActiveTransaction reports whether a trial transaction is currently pending confirmation.
func (m *RollbackManager) HasActiveTransaction() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

// StartTrial snapshots the current interface state, applies cfg temporarily, and starts
// the 30-second anti-lockout rollback timer.
func (m *RollbackManager) StartTrial(cfg *NetConfig) (string, int, error) {
	if err := ValidateNetConfig(cfg); err != nil {
		return "", 0, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active != nil {
		return "", 0, ErrTransactionActive
	}

	snap, err := m.captureSnapshot(cfg.Interface)
	if err != nil {
		return "", 0, fmt.Errorf("snapshot failed: %w", err)
	}

	trialCfg := cloneNetConfig(cfg)
	if err := m.driver.ApplyTemporary(trialCfg); err != nil {
		_ = m.restoreSnapshot(snap)
		return "", 0, fmt.Errorf("apply temporary config failed: %w", err)
	}

	txID := uuid.NewString()
	timer := time.AfterFunc(m.trialTimeout, func() {
		m.rollbackByTxID(txID)
	})

	m.active = &pendingTx{
		TxID:     txID,
		Config:   trialCfg,
		Snapshot: snap,
		Timer:    timer,
	}

	timeoutSec := int(m.trialTimeout.Seconds())
	if timeoutSec <= 0 {
		timeoutSec = 1
	}
	return txID, timeoutSec, nil
}

// Confirm stops the rollback timer for txID and persists the configuration permanently.
func (m *RollbackManager) Confirm(txID string) error {
	if strings.TrimSpace(txID) == "" {
		return ErrTransactionNotFound
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active == nil || m.active.TxID != txID {
		return ErrTransactionNotFound
	}

	tx := m.active
	tx.Timer.Stop()
	m.active = nil

	if err := m.driver.SavePermanent(tx.Config); err != nil {
		return fmt.Errorf("save permanent config failed: %w", err)
	}
	return nil
}

func (m *RollbackManager) rollbackByTxID(txID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active == nil || m.active.TxID != txID {
		return
	}

	snap := m.active.Snapshot
	m.active = nil

	err := m.restoreSnapshot(snap)
	if err != nil {
		log.Printf("[netdriver] rollback for tx %s (%s) encountered errors: %v", txID, snap.Interface, err)
	} else {
		log.Printf("[netdriver] rolled back unconfirmed network config for tx %s (%s)", txID, snap.Interface)
	}

	if m.onRollback != nil {
		m.onRollback(txID, err)
	}
}

func (m *RollbackManager) captureSnapshot(iface string) (*Snapshot, error) {
	snap := &Snapshot{
		Interface: iface,
		DefaultGW: GetDefaultGateway(m.routePath, iface),
		Files:     make(map[string][]byte),
	}

	if netIf, err := net.InterfaceByName(iface); err == nil {
		if addrs, err := netIf.Addrs(); err == nil {
			for _, a := range addrs {
				if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
					snap.RuntimeCIDRs = append(snap.RuntimeCIDRs, ipNet.String())
				}
			}
		}
	}

	if data, err := os.ReadFile(m.resolvPath); err == nil {
		snap.ResolvConf = data
		snap.HasResolvConf = true
	}

	if drvCfg, err := m.driver.GetConfig(iface); err == nil && drvCfg != nil {
		snap.RuntimeConfig = cloneNetConfig(drvCfg)
	} else {
		snap.RuntimeConfig = &NetConfig{
			Interface: iface,
			Mode:      ModeDHCP,
			DNS:       ReadResolvConf(m.resolvPath),
		}
	}

	// Enrich RuntimeConfig with active runtime IP/mask/gateway if missing.
	if len(snap.RuntimeCIDRs) > 0 && snap.RuntimeConfig.IP == "" {
		if ip, ipNet, err := net.ParseCIDR(snap.RuntimeCIDRs[0]); err == nil && ip.To4() != nil {
			snap.RuntimeConfig.IP = ip.String()
			ones, _ := ipNet.Mask.Size()
			snap.RuntimeConfig.Netmask = CIDRToNetmask(ones)
		}
	}
	if snap.DefaultGW != "" && snap.RuntimeConfig.Gateway == "" {
		snap.RuntimeConfig.Gateway = snap.DefaultGW
	}

	if backupDrv, ok := m.driver.(ConfigBackupDriver); ok {
		files, created, err := backupDrv.BackupFiles(iface)
		if err != nil {
			return nil, err
		}
		snap.Files = files
		snap.CreatedFiles = created
	}

	return snap, nil
}

func (m *RollbackManager) restoreSnapshot(snap *Snapshot) error {
	if snap == nil {
		return nil
	}

	var errs []string

	if snap.HasResolvConf {
		if err := os.MkdirAll(filepath.Dir(m.resolvPath), 0755); err != nil {
			errs = append(errs, err.Error())
		} else if err := os.WriteFile(m.resolvPath, snap.ResolvConf, 0644); err != nil {
			errs = append(errs, err.Error())
		}
	}

	if backupDrv, ok := m.driver.(ConfigBackupDriver); ok {
		if err := backupDrv.RestoreConfig(snap); err != nil {
			errs = append(errs, err.Error())
		}
	} else if err := restoreFilesFromSnapshot(snap); err != nil {
		errs = append(errs, err.Error())
	}

	// Restore runtime IPv4 addresses and default gateway.
	if err := m.restoreRuntimeState(snap); err != nil {
		errs = append(errs, err.Error())
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (m *RollbackManager) restoreRuntimeState(snap *Snapshot) error {
	if snap.RuntimeConfig != nil {
		if snap.RuntimeConfig.Mode == ModeDHCP ||
			(snap.RuntimeConfig.Mode == ModeStatic && snap.RuntimeConfig.IP != "" && snap.RuntimeConfig.Netmask != "") {
			return m.driver.ApplyTemporary(snap.RuntimeConfig)
		}
	}

	if len(snap.RuntimeCIDRs) == 0 && snap.DefaultGW == "" {
		return nil
	}

	if err := m.runner.Run("ip", "-4", "addr", "flush", "dev", snap.Interface); err != nil {
		return err
	}
	for _, cidr := range snap.RuntimeCIDRs {
		if err := m.runner.Run("ip", "addr", "add", cidr, "dev", snap.Interface); err != nil {
			return err
		}
	}
	_ = m.runner.Run("ip", "route", "del", "default", "dev", snap.Interface)
	if snap.DefaultGW != "" {
		if err := m.runner.Run("ip", "route", "replace", "default", "via", snap.DefaultGW, "dev", snap.Interface); err != nil {
			return err
		}
	}
	return nil
}

func restoreFilesFromSnapshot(snap *Snapshot) error {
	if snap == nil {
		return nil
	}
	for path, content := range snap.Files {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		perm := os.FileMode(0644)
		if strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml") {
			perm = 0600
		}
		if err := os.WriteFile(path, content, perm); err != nil {
			return err
		}
	}
	for _, path := range snap.CreatedFiles {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func cloneNetConfig(cfg *NetConfig) *NetConfig {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	if cfg.DNS != nil {
		cp.DNS = append([]string{}, cfg.DNS...)
	} else {
		cp.DNS = []string{}
	}
	return &cp
}

// GetDefaultGateway parses /proc/net/route and returns the IPv4 default gateway for iface.
func GetDefaultGateway(routePath, iface string) string {
	data, err := os.ReadFile(routePath)
	if err != nil {
		return ""
	}
	return ParseProcNetRoute(string(data), iface)
}

// ParseProcNetRoute extracts the default IPv4 gateway for iface from /proc/net/route content.
func ParseProcNetRoute(content, iface string) string {
	scanner := bufio.NewScanner(strings.NewReader(content))
	firstLine := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if firstLine {
			firstLine = false
			continue
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[0] != iface {
			continue
		}
		if fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 64)
		if err != nil || (flags&0x2) == 0 {
			// RTF_GATEWAY (0x2) indicates a gateway route; fall back if destination is default.
			if err != nil {
				continue
			}
		}
		gwBytes, err := hex.DecodeString(fields[2])
		if err != nil || len(gwBytes) != 4 {
			continue
		}
		// /proc/net/route stores IPv4 addresses in host-endian hex on little-endian Linux (reversed byte order).
		ip := net.IPv4(gwBytes[3], gwBytes[2], gwBytes[1], gwBytes[0])
		if ip.Equal(net.IPv4zero) {
			continue
		}
		return ip.String()
	}
	return ""
}
