package sharedriver

import "net"

// NewTestManager constructs a Manager configured with custom paths and a fixed LAN CIDR
// for unit tests across packages.
func NewTestManager(
	driver ShareDriver,
	dataRoot, smbConfPath, smbFragmentPath, exportsDir, nfsFragmentPath, lanCIDR string,
) *Manager {
	mgr := NewManager(driver)
	mgr.dataRoot = dataRoot
	mgr.smbConfPath = smbConfPath
	mgr.smbFragmentPath = smbFragmentPath
	mgr.exportsDir = exportsDir
	mgr.nfsFragmentPath = nfsFragmentPath
	mgr.procRoutePath = ""
	mgr.listIfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Name: "eth0", Flags: net.FlagUp}}, nil
	}
	mgr.ifaceAddrs = func(net.Interface) ([]net.Addr, error) {
		if lanCIDR == "" {
			return nil, nil
		}
		ip, ipNet, err := net.ParseCIDR(lanCIDR)
		if err != nil {
			return nil, err
		}
		return []net.Addr{&net.IPNet{IP: ip, Mask: ipNet.Mask}}, nil
	}
	return mgr
}
