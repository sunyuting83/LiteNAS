package System

import (
	"LiteNAS/database"
	"LiteNAS/service/sysdriver"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const (
	hostnameSettingKey = "hostname"
	maxHostnameRunes   = 64
	defaultPowerDelay  = 2 * time.Second
)

// PowerRequest is the request payload for POST /api/system/power.
type PowerRequest struct {
	Action string `json:"action" binding:"required"`
}

// HostnameRequest is the request payload for POST /api/system/hostname.
type HostnameRequest struct {
	Hostname string `json:"hostname" binding:"required"`
}

// TimeUpdateRequest is the request payload for POST /api/system/time.
type TimeUpdateRequest struct {
	Timezone   *string `json:"timezone"`
	NtpEnabled *bool   `json:"ntp_enabled"`
}

// Controller handles host & power management HTTP endpoints.
type Controller struct {
	driver        sysdriver.SystemDriver
	getSetting    func(key string) (string, bool, error)
	setSetting    func(key, value string) error
	listTimezones func() ([]string, error)
	osHostname    func() (string, error)
	zoneinfoDir   string
	powerDelay    time.Duration
}

var (
	defaultControllerOnce sync.Once
	defaultController     *Controller
)

// NewController constructs a System Controller with the given driver.
func NewController(driver sysdriver.SystemDriver) *Controller {
	return &Controller{
		driver:        driver,
		getSetting:    database.GetSystemSetting,
		setSetting:    database.SetSystemSetting,
		listTimezones: sysdriver.ListTimezones,
		osHostname:    os.Hostname,
		zoneinfoDir:   sysdriver.DefaultZoneinfoDir,
		powerDelay:    defaultPowerDelay,
	}
}

// InitDefaultController initializes the singleton system controller using OS auto-detection.
func InitDefaultController() *Controller {
	defaultControllerOnce.Do(func() {
		drv, err := sysdriver.NewDriver()
		if err != nil {
			log.Printf("[system] OS auto-detection fallback to Debian driver: %v", err)
			drv = sysdriver.NewDebianDriver()
		}
		defaultController = NewController(drv)
	})
	return defaultController
}

// GetInfo handles GET /api/system/info.
func GetInfo(c *gin.Context) {
	InitDefaultController().GetInfo(c)
}

// PowerControl handles POST /api/system/power.
func PowerControl(c *gin.Context) {
	InitDefaultController().PowerControl(c)
}

// UpdateHostname handles POST /api/system/hostname.
func UpdateHostname(c *gin.Context) {
	InitDefaultController().UpdateHostname(c)
}

// UpdateTime handles POST /api/system/time.
func UpdateTime(c *gin.Context) {
	InitDefaultController().UpdateTime(c)
}

// ListTimezones handles GET /api/system/timezones.
func ListTimezones(c *gin.Context) {
	InitDefaultController().ListTimezones(c)
}

// GetInfo returns host overview information, preferring the DB-backed hostname setting.
func (ctl *Controller) GetInfo(c *gin.Context) {
	info, err := ctl.driver.GetInfo()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "Failed to get system info: " + err.Error()})
		return
	}

	if ctl.getSetting != nil {
		if val, found, err := ctl.getSetting(hostnameSettingKey); err == nil && found {
			if trimmed := strings.TrimSpace(val); trimmed != "" {
				info.Hostname = trimmed
			}
		}
	}
	if info.Hostname == "" && ctl.osHostname != nil {
		if h, err := ctl.osHostname(); err == nil {
			info.Hostname = h
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   info,
	})
}

// PowerControl validates the requested power action and executes it asynchronously after a short delay.
func (ctl *Controller) PowerControl(c *gin.Context) {
	var req PowerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Invalid request payload: " + err.Error()})
		return
	}

	var msg string
	switch req.Action {
	case "reboot":
		msg = "System will reboot shortly"
	case "shutdown":
		msg = "System will shut down shortly"
	default:
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Invalid action: must be 'reboot' or 'shutdown'"})
		return
	}

	delay := ctl.powerDelay
	action := req.Action
	go func() {
		time.Sleep(delay)
		var err error
		if action == "reboot" {
			err = ctl.driver.Reboot()
		} else {
			err = ctl.driver.Shutdown()
		}
		if err != nil {
			log.Printf("[system] power action %q failed: %v", action, err)
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": msg,
	})
}

// UpdateHostname persists the device display name in SQLite without modifying the OS hostname.
func (ctl *Controller) UpdateHostname(c *gin.Context) {
	var req HostnameRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Invalid request payload: " + err.Error()})
		return
	}

	name := strings.TrimSpace(req.Hostname)
	runeCount := utf8.RuneCountInString(name)
	if runeCount < 1 || runeCount > maxHostnameRunes {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Hostname must be between 1 and 64 characters"})
		return
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Hostname must not contain control characters"})
			return
		}
	}

	if err := ctl.setSetting(hostnameSettingKey, name); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "Failed to save hostname: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": "Hostname updated",
		"data": gin.H{
			"hostname": name,
		},
	})
}

// UpdateTime updates timezone and/or NTP sync configuration.
func (ctl *Controller) UpdateTime(c *gin.Context) {
	var req TimeUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "Invalid request payload: " + err.Error()})
		return
	}

	if req.Timezone == nil && req.NtpEnabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": "At least one of timezone or ntp_enabled must be provided"})
		return
	}

	var tz string
	if req.Timezone != nil {
		tz = strings.TrimSpace(*req.Timezone)
		if err := sysdriver.ValidateTimezone(ctl.zoneinfoDir, tz); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"status": 1, "message": err.Error()})
			return
		}
	}

	if req.Timezone != nil {
		if err := ctl.driver.SetTimezone(tz); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "Failed to set timezone: " + err.Error()})
			return
		}
	}

	if req.NtpEnabled != nil {
		if err := ctl.driver.SetNTP(*req.NtpEnabled); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "Failed to update NTP setting: " + err.Error()})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"status":  0,
		"message": "Time settings updated",
	})
}

// ListTimezones returns a sorted list of available IANA timezones.
func (ctl *Controller) ListTimezones(c *gin.Context) {
	zones, err := ctl.listTimezones()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "message": "Failed to list timezones: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   zones,
	})
}
