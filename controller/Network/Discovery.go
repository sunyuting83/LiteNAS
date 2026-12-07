package Network

import (
	"encoding/json"
	"log"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/grandcat/zeroconf"
)

const (
	DiscoveryMagic     = "LITENAS_DISCOVER"
	DefaultUDPDiscover = ":9999"
)

// DiscoveryInfo is the unicast JSON reply sent to UDP discovery probes.
type DiscoveryInfo struct {
	Hostname string   `json:"hostname"`
	IPs      []string `json:"ips"`
	MAC      string   `json:"mac"`
	Port     int      `json:"port"`
}

// DiscoveryService manages the mDNS server and UDP broadcast responder.
type DiscoveryService struct {
	mdnsServer *zeroconf.Server
	udpConn    net.PacketConn
	closeOnce  sync.Once
	done       chan struct{}
}

// StartDiscovery launches both mDNS (litenas.local) and UDP :9999 discovery responders.
func StartDiscovery(httpPort int) (*DiscoveryService, error) {
	return StartDiscoveryWithOptions(httpPort, DefaultUDPDiscover, true)
}

// StartDiscoveryWithOptions launches discovery responders with configurable UDP bind address and mDNS toggle.
func StartDiscoveryWithOptions(httpPort int, udpAddr string, enableMDNS bool) (*DiscoveryService, error) {
	svc := &DiscoveryService{
		done: make(chan struct{}),
	}

	if enableMDNS {
		info := CollectDiscoveryInfo(httpPort)
		var (
			mdns *zeroconf.Server
			err  error
		)
		if len(info.IPs) > 0 {
			mdns, err = zeroconf.RegisterProxy(
				"LiteNAS",
				"_http._tcp",
				"local",
				httpPort,
				"litenas",
				info.IPs,
				[]string{"app=litenas"},
				nil,
			)
		} else {
			mdns, err = zeroconf.Register(
				"LiteNAS",
				"_http._tcp",
				"local.",
				httpPort,
				[]string{"app=litenas"},
				nil,
			)
		}
		if err != nil {
			log.Printf("[discovery] mDNS registration failed (continuing with UDP responder): %v", err)
		} else {
			svc.mdnsServer = mdns
			log.Printf("[discovery] mDNS service registered as litenas.local on port %d", httpPort)
		}
	}

	conn, err := net.ListenPacket("udp4", udpAddr)
	if err != nil {
		if svc.mdnsServer != nil {
			svc.mdnsServer.Shutdown()
		}
		return nil, err
	}
	svc.udpConn = conn

	go svc.serveUDP(httpPort)
	log.Printf("[discovery] UDP discovery responder listening on %s", conn.LocalAddr().String())
	return svc, nil
}

// Addr returns the bound UDP address, useful when listening on :0 in tests.
func (s *DiscoveryService) Addr() net.Addr {
	if s.udpConn == nil {
		return nil
	}
	return s.udpConn.LocalAddr()
}

// Shutdown stops the mDNS server and UDP responder.
func (s *DiscoveryService) Shutdown() {
	s.closeOnce.Do(func() {
		close(s.done)
		if s.udpConn != nil {
			_ = s.udpConn.Close()
		}
		if s.mdnsServer != nil {
			s.mdnsServer.Shutdown()
		}
	})
}

func (s *DiscoveryService) serveUDP(httpPort int) {
	buf := make([]byte, 1024)
	for {
		n, remoteAddr, err := s.udpConn.ReadFrom(buf)
		if err != nil {
			select {
			case <-s.done:
				return
			default:
				continue
			}
		}

		if strings.TrimSpace(string(buf[:n])) != DiscoveryMagic {
			continue
		}

		payload, err := json.Marshal(CollectDiscoveryInfo(httpPort))
		if err != nil {
			continue
		}
		if _, err := s.udpConn.WriteTo(payload, remoteAddr); err != nil {
			log.Printf("[discovery] failed to send UDP reply to %s: %v", remoteAddr, err)
		}
	}
}

// CollectDiscoveryInfo gathers hostname, active IPv4 addresses, primary MAC, and HTTP port.
func CollectDiscoveryInfo(httpPort int) DiscoveryInfo {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "litenas"
	}

	info := DiscoveryInfo{
		Hostname: hostname,
		IPs:      []string{},
		Port:     httpPort,
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return info
	}

	var fallbackIPs []string
	var fallbackMAC string

	for _, iface := range ifaces {
		if (iface.Flags&net.FlagLoopback) != 0 || (iface.Flags&net.FlagUp) == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		var v4Addrs []string
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if v4 := ipNet.IP.To4(); v4 != nil && !v4.IsLoopback() {
					v4Addrs = append(v4Addrs, v4.String())
				}
			}
		}
		if len(v4Addrs) == 0 {
			continue
		}

		mac := iface.HardwareAddr.String()
		if IsPhysicalInterface(iface.Name) {
			info.IPs = append(info.IPs, v4Addrs...)
			if info.MAC == "" && mac != "" {
				info.MAC = mac
			}
		} else {
			fallbackIPs = append(fallbackIPs, v4Addrs...)
			if fallbackMAC == "" && mac != "" {
				fallbackMAC = mac
			}
		}
	}

	if len(info.IPs) == 0 {
		info.IPs = fallbackIPs
		info.MAC = fallbackMAC
	}

	return info
}
