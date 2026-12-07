package Network

import (
	"LiteNAS/database"
	"LiteNAS/middleware"
	"LiteNAS/service/netdriver"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type stubDriver struct {
	cfg        *netdriver.NetConfig
	ipv6Calls  map[string]bool
	permSaved  *netdriver.NetConfig
	tempApply  *netdriver.NetConfig
}

func (s *stubDriver) GetConfig(iface string) (*netdriver.NetConfig, error) {
	if s.cfg != nil && s.cfg.Interface == iface {
		cp := *s.cfg
		return &cp, nil
	}
	return &netdriver.NetConfig{Interface: iface, Mode: netdriver.ModeDHCP, DNS: []string{}}, nil
}

func (s *stubDriver) ApplyTemporary(cfg *netdriver.NetConfig) error {
	cp := *cfg
	s.tempApply = &cp
	return nil
}

func (s *stubDriver) SavePermanent(cfg *netdriver.NetConfig) error {
	cp := *cfg
	s.permSaved = &cp
	return nil
}

func (s *stubDriver) SetIPv6(iface string, enabled bool) error {
	if s.ipv6Calls == nil {
		s.ipv6Calls = make(map[string]bool)
	}
	s.ipv6Calls[iface] = enabled
	return nil
}

func TestIsPhysicalInterface(t *testing.T) {
	wantTrue := []string{"eth0", "eth1", "enp3s0", "eno1", "ens3", "wlan0", "wlp2s0"}
	for _, name := range wantTrue {
		if !IsPhysicalInterface(name) {
			t.Fatalf("expected %q to be treated as physical", name)
		}
	}

	wantFalse := []string{"lo", "docker0", "veth1a2b3c", "br-12345", "tun0", "tap0", "wg0", "tailscale0", "virbr0"}
	for _, name := range wantFalse {
		if IsPhysicalInterface(name) {
			t.Fatalf("expected %q to be filtered out", name)
		}
	}
}

func TestListInterfacesPayloadAndIPv6Priority(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()

	sysNet := filepath.Join(dir, "sys/class/net/eth0")
	procV6 := filepath.Join(dir, "proc/sys/net/ipv6/conf/eth0")
	routeFile := filepath.Join(dir, "route")
	resolvFile := filepath.Join(dir, "resolv.conf")
	_ = os.MkdirAll(sysNet, 0755)
	_ = os.MkdirAll(procV6, 0755)
	_ = os.WriteFile(filepath.Join(sysNet, "operstate"), []byte("up\n"), 0644)
	_ = os.WriteFile(filepath.Join(sysNet, "speed"), []byte("1000\n"), 0644)
	_ = os.WriteFile(filepath.Join(procV6, "disable_ipv6"), []byte("0\n"), 0644)
	_ = os.WriteFile(routeFile, []byte("Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\neth0\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\n"), 0644)
	_ = os.WriteFile(resolvFile, []byte("nameserver 114.114.114.114\n"), 0644)

	drv := &stubDriver{
		cfg: &netdriver.NetConfig{
			Interface: "eth0",
			Mode:      netdriver.ModeStatic,
			IP:        "192.168.1.100",
			Netmask:   "255.255.255.0",
			Gateway:   "192.168.1.1",
			DNS:       []string{"114.114.114.114", "8.8.8.8"},
		},
	}

	ctl := NewController(drv, nil)
	ctl.sysClassNet = filepath.Join(dir, "sys/class/net")
	ctl.procIPv6Dir = filepath.Join(dir, "proc/sys/net/ipv6/conf")
	ctl.procRoutePath = routeFile
	ctl.resolvPath = resolvFile
	ctl.listIfaces = func() ([]net.Interface, error) {
		return []net.Interface{
			{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
			{Name: "docker0", Flags: net.FlagUp},
			{Name: "vethabc", Flags: net.FlagUp},
			{Name: "eth0", HardwareAddr: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, Flags: net.FlagUp},
		}, nil
	}
	ctl.ifaceAddrs = func(i net.Interface) ([]net.Addr, error) {
		if i.Name != "eth0" {
			return nil, nil
		}
		_, v4Net, _ := net.ParseCIDR("192.168.1.100/24")
		_, fe80Net, _ := net.ParseCIDR("fe80::1/64")
		_, globalNet, _ := net.ParseCIDR("2001:db8::10/64")
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: fe80Net.Mask},
			&net.IPNet{IP: net.ParseIP("192.168.1.100"), Mask: v4Net.Mask},
			&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: globalNet.Mask},
		}, nil
	}

	r := gin.New()
	r.GET("/api/network/interfaces", ctl.ListInterfaces)

	req := httptest.NewRequest(http.MethodGet, "/api/network/interfaces", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Status int             `json:"status"`
		Data   []InterfaceInfo `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("expected 1 physical interface, got %+v", resp.Data)
	}
	eth := resp.Data[0]
	if eth.Name != "eth0" || eth.Status != "up" || eth.Speed != "1000Mb/s" || eth.MAC != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("unexpected interface metadata: %+v", eth)
	}
	if eth.IPv4.Mode != "static" || eth.IPv4.IP != "192.168.1.100" || eth.IPv4.Netmask != "255.255.255.0" || eth.IPv4.Gateway != "192.168.1.1" {
		t.Fatalf("unexpected IPv4 status: %+v", eth.IPv4)
	}
	if !eth.IPv6.Enabled || len(eth.IPv6.Addresses) != 2 || eth.IPv6.Addresses[0] != "2001:db8::10/64" || eth.IPv6.Addresses[1] != "fe80::1/64" {
		t.Fatalf("expected global unicast IPv6 prioritized over fe80::, got %+v", eth.IPv6)
	}
}

func TestIPv4TrialConfirmAndIPv6Endpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	drv := &stubDriver{}
	mgr := netdriver.NewRollbackManager(drv)
	ctl := NewController(drv, mgr)
	ctl.ifaceByName = func(name string) (*net.Interface, error) {
		return &net.Interface{Name: name}, nil
	}

	r := gin.New()
	r.POST("/api/network/ipv4", ctl.ConfigureIPv4)
	r.POST("/api/network/confirm", ctl.ConfirmNetwork)
	r.POST("/api/network/ipv6", ctl.ToggleIPv6)

	// 1. Invalid IPv4 request rejected
	badReq := httptest.NewRequest(http.MethodPost, "/api/network/ipv4", bytes.NewBufferString(`{"interface":"eth0;id","mode":"dhcp"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad interface, got %d", badRec.Code)
	}

	// 2. Valid static IPv4 starts trial
	payload := `{"interface":"eth0","mode":"static","ip":"192.168.1.100","netmask":"255.255.255.0","gateway":"192.168.1.1","dns":["114.114.114.114"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/network/ipv4", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	var trialResp struct {
		Status      int    `json:"status"`
		NeedConfirm bool   `json:"need_confirm"`
		TxID        string `json:"tx_id"`
		Timeout     int    `json:"timeout"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &trialResp); err != nil {
		t.Fatal(err)
	}
	if !trialResp.NeedConfirm || trialResp.TxID == "" || trialResp.Timeout != 30 {
		t.Fatalf("unexpected trial response: %+v", trialResp)
	}

	// 3. Concurrent trial rejected with 409
	req2 := httptest.NewRequest(http.MethodPost, "/api/network/ipv4", bytes.NewBufferString(payload))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("expected 409 for concurrent trial, got %d", rec2.Code)
	}

	// 4. Confirm transaction
	confirmBody, _ := json.Marshal(map[string]string{"tx_id": trialResp.TxID})
	confReq := httptest.NewRequest(http.MethodPost, "/api/network/confirm", bytes.NewReader(confirmBody))
	confReq.Header.Set("Content-Type", "application/json")
	confRec := httptest.NewRecorder()
	r.ServeHTTP(confRec, confReq)
	if confRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on confirm, got %d (%s)", confRec.Code, confRec.Body.String())
	}
	if drv.permSaved == nil || drv.permSaved.IP != "192.168.1.100" {
		t.Fatalf("expected SavePermanent called, got %+v", drv.permSaved)
	}

	// 5. Toggle IPv6 false and true
	for _, enabled := range []bool{false, true} {
		body, _ := json.Marshal(map[string]any{"interface": "eth0", "enabled": enabled})
		v6Req := httptest.NewRequest(http.MethodPost, "/api/network/ipv6", bytes.NewReader(body))
		v6Req.Header.Set("Content-Type", "application/json")
		v6Rec := httptest.NewRecorder()
		r.ServeHTTP(v6Rec, v6Req)
		if v6Rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on ipv6 toggle(%v), got %d (%s)", enabled, v6Rec.Code, v6Rec.Body.String())
		}
		if drv.ipv6Calls["eth0"] != enabled {
			t.Fatalf("expected SetIPv6(eth0, %v), got %v", enabled, drv.ipv6Calls["eth0"])
		}
	}
}

func TestAdminOnlyMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&database.Manager{}); err != nil {
		t.Fatal(err)
	}
	prevDB := database.DB
	database.DB = db
	t.Cleanup(func() { database.DB = prevDB })

	admin := database.Manager{UserName: "admin", IsAdmin: true, Status: 0}
	regular := database.Manager{UserName: "guest", IsAdmin: false, Status: 0}
	db.Create(&admin)
	db.Create(&regular)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-User") == "admin" {
			c.Set("user_id", admin.ID)
		} else if c.GetHeader("X-User") == "guest" {
			c.Set("user_id", regular.ID)
		}
		c.Next()
	})
	r.Use(middleware.AdminOnlyMiddleware())
	r.GET("/api/network/interfaces", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": 0})
	})

	// Non-admin rejected with 403
	reqGuest := httptest.NewRequest(http.MethodGet, "/api/network/interfaces", nil)
	reqGuest.Header.Set("X-User", "guest")
	recGuest := httptest.NewRecorder()
	r.ServeHTTP(recGuest, reqGuest)
	if recGuest.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", recGuest.Code)
	}

	// Admin allowed with 200
	reqAdmin := httptest.NewRequest(http.MethodGet, "/api/network/interfaces", nil)
	reqAdmin.Header.Set("X-User", "admin")
	recAdmin := httptest.NewRecorder()
	r.ServeHTTP(recAdmin, reqAdmin)
	if recAdmin.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin, got %d", recAdmin.Code)
	}
}

func TestUDPDiscoveryResponder(t *testing.T) {
	svc, err := StartDiscoveryWithOptions(13008, "127.0.0.1:0", false)
	if err != nil {
		t.Fatalf("StartDiscoveryWithOptions error: %v", err)
	}
	defer svc.Shutdown()

	client, err := net.Dial("udp4", svc.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial error: %v", err)
	}
	defer client.Close()

	if _, err := client.Write([]byte(DiscoveryMagic)); err != nil {
		t.Fatal(err)
	}

	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("failed to read UDP discovery reply: %v", err)
	}

	var info DiscoveryInfo
	if err := json.Unmarshal(buf[:n], &info); err != nil {
		t.Fatalf("invalid JSON discovery reply %q: %v", string(buf[:n]), err)
	}
	if info.Port != 13008 || info.Hostname == "" {
		t.Fatalf("unexpected discovery info: %+v", info)
	}
}
