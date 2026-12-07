# LiteNAS Network Management Module Spec

## 1. Overview & Architecture
Implement network management for **LiteNAS** (Go + Gin): interface status, IPv4 DHCP/Static (custom gateway/DNS), automated IPv6 toggle, anti-lockout rollback state machine, and LAN discovery.

### Core Principles
* **Adapter Pattern**: Avoid monolithic OS conditionals. Define a unified `NetworkDriver` interface and auto-load the distro adapter via `/etc/os-release` at startup (target: **Armbian/Debian/Ubuntu** and **Alpine Linux**).
* **Anti-Lockout Rollback**: Apply network changes via a 30s trial timer; revert automatically if the frontend fails to confirm via the new IP.

---

## 2. Directory Structure
```text
LiteNAS/
├── controller/Network/
│   ├── Interface.go   # Interface status, IPv4/IPv6/DNS endpoints
│   └── Discovery.go   # Background UDP broadcast & mDNS service
├── service/netdriver/
│   ├── driver.go      # NetworkDriver interface & OS detection factory
│   ├── debian.go      # Debian/Ubuntu/Armbian adapter (nmcli / netplan)
│   ├── alpine.go      # Alpine adapter (/etc/network/interfaces)
│   └── rollback.go    # Trial state machine & auto-revert timer
└── router/router.go   # Register /api/network routes (under AuthMiddleware)

```

---

## 3. API & Functional Specs

### 3.1 List Interfaces (`GET /api/network/interfaces`)

* **Source**: `net.Interfaces()`, `/sys/class/net/<iface>/{operstate,speed}`, and routing table.
* **Filter**: Exclude `lo`, Docker bridges (`docker0`, `veth*`, `br-*`), and VPN/TUN interfaces. Return physical NICs only (`eth*`, `enp*`, `wlan*`).
* **Payload**:
* `name`, `mac`, `status` (`up`|`down`), `speed` (e.g., `1000Mb/s`)
* `ipv4`: `{ mode: "dhcp"|"static", ip, netmask, gateway, dns: []string }`
* `ipv6`: `{ enabled: bool, addresses: []string }` (prioritize global unicast over `fe80::`)



### 3.2 Configure IPv4 & DNS (`POST /api/network/ipv4`)

* **Request**:
```json
{
  "interface": "eth0",
  "mode": "static",
  "ip": "192.168.1.100",
  "netmask": "255.255.255.0",
  "gateway": "192.168.1.1",
  "dns": ["114.114.114.114", "8.8.8.8"]
}

```


* **Flow**: Validate inputs, snapshot current state, apply temporarily, and trigger the **3.4 Rollback State Machine**.

### 3.3 IPv6 Auto Toggle (`POST /api/network/ipv6`)

* **Scope**: Boolean toggle only (no manual static IPv6).
* **Request**: `{ "interface": "eth0", "enabled": true }`
* **Action**: Set `net.ipv6.conf.<iface>.disable_ipv6` (`0` for enabled + `accept_ra=1` for SLAAC/DHCPv6; `1` for disabled) via `sysctl` and persist to `/etc/sysctl.d/99-litenas-ipv6.conf`.

### 3.4 Anti-Lockout Trial & Confirm (`POST /api/network/confirm`)

1. **Snapshot**: Backup active runtime IP/route state and current OS config file.
2. **Trial Apply**: Execute `driver.ApplyTemporary(cfg)` and start a **30s `time.Timer**` with a unique `tx_id`.
3. **Response**: Return `{ "status": 0, "need_confirm": true, "tx_id": "<uuid>", "timeout": 30 }`.
4. **Resolution**:
* **Confirmed**: Frontend calls `/confirm` with `tx_id` within 30s -> stop timer, execute `driver.SavePermanent(cfg)`, clear snapshot.
* **Timeout**: Timer expires -> restore backup snapshot automatically.



### 3.5 LAN Discovery (Startup Goroutines)

1. **mDNS**: Register `litenas.local` HTTP service via `github.com/grandcat/zeroconf`.
2. **UDP Responder**: Listen on UDP `:9999`. Upon receiving magic payload `LITENAS_DISCOVER`, unicast JSON reply `{ hostname, ips, mac, port }` back to sender.

---

## 4. Driver Interface & OS Adapters

### 4.1 `service/netdriver/driver.go`

```go
type NetConfig struct {
    Interface string   `json:"interface"`
    Mode      string   `json:"mode"` // dhcp | static
    IP        string   `json:"ip"`
    Netmask   string   `json:"netmask"`
    Gateway   string   `json:"gateway"`
    DNS       []string `json:"dns"`
}

type NetworkDriver interface {
    GetConfig(iface string) (*NetConfig, error)
    ApplyTemporary(cfg *NetConfig) error
    SavePermanent(cfg *NetConfig) error
    SetIPv6(iface string, enabled bool) error
}

```

### 4.2 OS Implementations

* **Alpine (`alpine.go`)**: Parse/render `/etc/network/interfaces` (preserve `lo`, update target NIC block) and `/etc/resolv.conf`. Use `ip addr`/`ip route` for temporary apply; `rc-service networking restart` for permanent save.
* **Debian/Ubuntu/Armbian (`debian.go`)**: Detect `nmcli` first (`nmcli con mod`); fallback to `/etc/netplan/*.yaml` rendering + `netplan apply`.

---

## 5. Security & Constraints

1. **Strict Validation**: Validate all IPs/masks/gateways/DNS with `net.ParseIP()`. Sanitize `interface` names against `^[a-zA-Z0-9_-]+$` before passing to `exec.Command` to prevent command injection.
2. **Concurrency Guard**: Use `sync.Mutex` to allow only one active network trial transaction at a time.
3. **Auth**: Protect all `/api/network/*` routes with `AuthMiddleware` (admin-only).