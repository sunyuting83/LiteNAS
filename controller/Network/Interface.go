package Network

import (
	"LiteNAS/service/netdriver"
	"LiteNAS/service/sharedriver"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

const (
	defaultSysClassNet = "/sys/class/net"
	defaultProcIPv6    = "/proc/sys/net/ipv6/conf"
	defaultProcRoute   = "/proc/net/route"
	defaultResolvPath  = "/etc/resolv.conf"
)

// InterfaceInfo is the JSON payload returned by GET /api/network/interfaces.
type InterfaceInfo struct {
	Name   string     `json:"name"`
	MAC    string     `json:"mac"`
	Status string     `json:"status"`
	Speed  string     `json:"speed"`
	IPv4   IPv4Status `json:"ipv4"`
	IPv6   IPv6Status `json:"ipv6"`
}

// IPv4Status represents IPv4 configuration and runtime state for an interface.
type IPv4Status struct {
	Mode    string   `json:"mode"`
	IP      string   `json:"ip"`
	Netmask string   `json:"netmask"`
	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`
}

// IPv6Status represents IPv6 state and addresses for an interface.
type IPv6Status struct {
	Enabled   bool     `json:"enabled"`
	Addresses []string `json:"addresses"`
}

// IPv6ToggleRequest is the request payload for POST /api/network/ipv6.
type IPv6ToggleRequest struct {
	Interface string `json:"interface" binding:"required"`
	Enabled   *bool  `json:"enabled" binding:"required"`
}

// ConfirmRequest is the request payload for POST /api/network/confirm.
type ConfirmRequest struct {
	TxID string `json:"tx_id" binding:"required"`
}

// Controller handles network management HTTP endpoints.
type Controller struct {
	driver        netdriver.NetworkDriver
	rollback      *netdriver.RollbackManager
	sysClassNet   string
	procIPv6Dir   string
	procRoutePath string
	resolvPath    string
	listIfaces    func() ([]net.Interface, error)
	ifaceByName   func(string) (*net.Interface, error)
	ifaceAddrs    func(net.Interface) ([]net.Addr, error)
	onConfirm     func()
}

var (
	defaultControllerOnce sync.Once
	defaultController     *Controller
)

// NewController constructs a Network Controller with the given driver and rollback manager.
func NewController(driver netdriver.NetworkDriver, rollback *netdriver.RollbackManager) *Controller {
	if rollback == nil && driver != nil {
		rollback = netdriver.NewRollbackManager(driver)
	}
	return &Controller{
		driver:        driver,
		rollback:      rollback,
		sysClassNet:   defaultSysClassNet,
		procIPv6Dir:   defaultProcIPv6,
		procRoutePath: defaultProcRoute,
		resolvPath:    defaultResolvPath,
		listIfaces:    net.Interfaces,
		ifaceByName:   net.InterfaceByName,
		ifaceAddrs:    func(i net.Interface) ([]net.Addr, error) { return i.Addrs() },
	}
}

// InitDefaultController initializes the singleton network controller using OS auto-detection.
func InitDefaultController() *Controller {
	defaultControllerOnce.Do(func() {
		drv, err := netdriver.NewDriver()
		if err != nil {
			log.Printf("[network] OS auto-detection fallback to Debian driver: %v", err)
			drv = netdriver.NewDebianDriver()
		}
		defaultController = NewController(drv, netdriver.NewRollbackManager(drv))
		defaultController.onConfirm = func() {
			if err := sharedriver.SyncNFSSubnet(); err != nil {
				log.Printf("[network] sync NFS subnet after confirm failed: %v", err)
			}
		}
	})
	return defaultController
}

// ListInterfaces handles GET /api/network/interfaces.
func ListInterfaces(c *gin.Context) {
	InitDefaultController().ListInterfaces(c)
}

// ConfigureIPv4 handles POST /api/network/ipv4.
func ConfigureIPv4(c *gin.Context) {
	InitDefaultController().ConfigureIPv4(c)
}

// ToggleIPv6 handles POST /api/network/ipv6.
func ToggleIPv6(c *gin.Context) {
	InitDefaultController().ToggleIPv6(c)
}

// ConfirmNetwork handles POST /api/network/confirm.
func ConfirmNetwork(c *gin.Context) {
	InitDefaultController().ConfirmNetwork(c)
}

// ListInterfaces enumerates physical network interfaces and their IPv4/IPv6 state.
func (ctl *Controller) ListInterfaces(c *gin.Context) {
	ifaces, err := ctl.listIfaces()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "获取网卡列表失败: " + err.Error()})
		return
	}

	dnsList := netdriver.ReadResolvConf(ctl.resolvPath)
	result := make([]InterfaceInfo, 0, len(ifaces))

	for _, iface := range ifaces {
		if !IsPhysicalInterface(iface.Name) {
			continue
		}

		info := InterfaceInfo{
			Name:   iface.Name,
			MAC:    iface.HardwareAddr.String(),
			Status: ctl.readOperState(iface),
			Speed:  ctl.readLinkSpeed(iface.Name),
			IPv4: IPv4Status{
				Mode: netdriver.ModeDHCP,
				DNS:  append([]string{}, dnsList...),
			},
			IPv6: IPv6Status{
				Enabled:   ctl.isIPv6Enabled(iface.Name),
				Addresses: []string{},
			},
		}

		if ctl.driver != nil {
			if cfg, err := ctl.driver.GetConfig(iface.Name); err == nil && cfg != nil {
				if cfg.Mode != "" {
					info.IPv4.Mode = cfg.Mode
				}
				info.IPv4.IP = cfg.IP
				info.IPv4.Netmask = cfg.Netmask
				info.IPv4.Gateway = cfg.Gateway
				if len(cfg.DNS) > 0 {
					info.IPv4.DNS = append([]string{}, cfg.DNS...)
				}
			}
		}

		if addrs, err := ctl.ifaceAddrs(iface); err == nil {
			var v6Global, v6Other, v6LinkLocal []string
			for _, addr := range addrs {
				ipNet, ok := addr.(*net.IPNet)
				if !ok {
					continue
				}
				if v4 := ipNet.IP.To4(); v4 != nil {
					if info.IPv4.IP == "" || info.IPv4.Mode == netdriver.ModeDHCP {
						info.IPv4.IP = v4.String()
						ones, _ := ipNet.Mask.Size()
						info.IPv4.Netmask = netdriver.CIDRToNetmask(ones)
					}
					continue
				}
				if ipNet.IP.To16() != nil && !ipNet.IP.IsLoopback() {
					formatted := ipNet.String()
					if ipNet.IP.IsLinkLocalUnicast() {
						v6LinkLocal = append(v6LinkLocal, formatted)
					} else if ipNet.IP.IsGlobalUnicast() {
						v6Global = append(v6Global, formatted)
					} else {
						v6Other = append(v6Other, formatted)
					}
				}
			}
			v6All := make([]string, 0, len(v6Global)+len(v6Other)+len(v6LinkLocal))
			v6All = append(v6All, v6Global...)
			v6All = append(v6All, v6Other...)
			v6All = append(v6All, v6LinkLocal...)
			info.IPv6.Addresses = v6All
		}

		if gw := netdriver.GetDefaultGateway(ctl.procRoutePath, iface.Name); gw != "" {
			info.IPv4.Gateway = gw
		}

		result = append(result, info)
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   result,
	})
}

// ConfigureIPv4 validates IPv4 settings and starts an anti-lockout trial transaction.
func (ctl *Controller) ConfigureIPv4(c *gin.Context) {
	var req netdriver.NetConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "参数解析失败: " + err.Error()})
		return
	}

	if err := netdriver.ValidateNetConfig(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}

	if !IsPhysicalInterface(req.Interface) {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": fmt.Sprintf("不支持修改非物理网卡 %q", req.Interface)})
		return
	}

	if _, err := ctl.ifaceByName(req.Interface); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": fmt.Sprintf("网卡 %q 不存在", req.Interface)})
		return
	}

	txID, timeout, err := ctl.rollback.StartTrial(&req)
	if err != nil {
		if errors.Is(err, netdriver.ErrTransactionActive) {
			c.JSON(http.StatusConflict, gin.H{"status": 1, "message": "已有正在进行的网络配置事务，请先确认或等待超时回滚"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":       0,
		"need_confirm": true,
		"tx_id":        txID,
		"timeout":      timeout,
	})
}

// ToggleIPv6 enables or disables IPv6 on a physical interface.
func (ctl *Controller) ToggleIPv6(c *gin.Context) {
	var req IPv6ToggleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "参数解析失败: " + err.Error()})
		return
	}

	if err := netdriver.ValidateInterfaceName(req.Interface); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
		return
	}
	if !IsPhysicalInterface(req.Interface) {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": fmt.Sprintf("不支持修改非物理网卡 %q", req.Interface)})
		return
	}
	if _, err := ctl.ifaceByName(req.Interface); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": fmt.Sprintf("网卡 %q 不存在", req.Interface)})
		return
	}

	if err := ctl.driver.SetIPv6(req.Interface, *req.Enabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "设置 IPv6 失败: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":    0,
		"message":   "IPv6 设置已更新",
		"interface": req.Interface,
		"enabled":   *req.Enabled,
	})
}

// ConfirmNetwork confirms an active trial transaction and saves configuration permanently.
func (ctl *Controller) ConfirmNetwork(c *gin.Context) {
	var req ConfirmRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "参数解析失败: " + err.Error()})
		return
	}

	if err := ctl.rollback.Confirm(req.TxID); err != nil {
		if errors.Is(err, netdriver.ErrTransactionNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"status": 1, "message": "事务不存在或已超时回滚"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "保存网络配置失败: " + err.Error()})
		return
	}

	if ctl.onConfirm != nil {
		ctl.onConfirm()
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": "网络配置已确认并永久保存",
	})
}

func (ctl *Controller) readOperState(iface net.Interface) string {
	path := filepath.Join(ctl.sysClassNet, iface.Name, "operstate")
	if data, err := os.ReadFile(path); err == nil {
		state := strings.ToLower(strings.TrimSpace(string(data)))
		if state == "up" || state == "down" {
			return state
		}
	}
	if (iface.Flags & net.FlagUp) != 0 {
		return "up"
	}
	return "down"
}

func (ctl *Controller) readLinkSpeed(ifaceName string) string {
	path := filepath.Join(ctl.sysClassNet, ifaceName, "speed")
	data, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	val, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || val <= 0 {
		return "unknown"
	}
	return fmt.Sprintf("%dMb/s", val)
}

func (ctl *Controller) isIPv6Enabled(ifaceName string) bool {
	path := filepath.Join(ctl.procIPv6Dir, ifaceName, "disable_ipv6")
	data, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(data)) == "0"
}

// IsPhysicalInterface filters out loopback, Docker/bridge, and VPN/TUN interfaces,
// returning true only for physical NIC naming patterns (eth*, enp*, eno*, ens*, enx*, wlan*, wlp*).
func IsPhysicalInterface(name string) bool {
	if name == "" || name == "lo" {
		return false
	}
	excludedPrefixes := []string{
		"docker", "veth", "br-", "virbr", "cni", "flannel",
		"tun", "tap", "wg", "tailscale", "zt", "ppp", "utun", "sit", "gre", "dummy",
	}
	for _, prefix := range excludedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	physicalPrefixes := []string{
		"eth", "enp", "eno", "ens", "enx", "wlan", "wlp",
	}
	for _, prefix := range physicalPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
