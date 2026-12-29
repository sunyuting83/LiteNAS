# LiteNAS Task Workflow: System & Power Management Module

## Step 0: Read Context First (Mandatory)
Before writing any code, **read `PROJECT_MEMORY.md`** in the project root.
Strictly adhere to the existing architecture:
* **Adapter Pattern** for OS differences (**Armbian/Debian/Ubuntu** vs. **Alpine Linux**) via `/etc/os-release`.
* **Auth**: All routes must be under the protected `private` router group (`AuthMiddleware`, admin-only).
* **Safety**: Strict input validation to prevent command injection; never break existing Auth, File, Storage, or Network modules.

---

## 1. Module Scope
Implement **Host & Power Management** for **LiteNAS** (`controller/System/` + `service/sysdriver/`):
1. Host overview (display name from DB, OS info, uptime, timezone, current time).
2. Power control (reboot, shutdown).
3. Device display name / hostname configuration (stored in **SQLite**, do **NOT** modify OS hostname).
4. Timezone & NTP sync configuration.

---

## 2. Directory Structure
```text
LiteNAS/
├── controller/System/
│   └── Power.go         # Gin HTTP handlers for system/power endpoints
├── service/sysdriver/
│   ├── driver.go        # SystemDriver interface & OS auto-detect factory
│   ├── debian.go        # Debian/Ubuntu/Armbian impl (timedatectl, systemctl)
│   └── alpine.go        # Alpine Linux impl (setup-timezone/ln, rc-service)
└── router/router.go     # Register /api/system routes (AuthMiddleware + admin-only)

```

---

## 3. API Specs

### 3.1 Get System Info (`GET /api/system/info`)

* **Hostname Source**: Read `device_name` (or `hostname`) from the SQLite `system_settings` table; fallback to OS hostname (`os.Hostname()`) if not set yet.
* **Return**:
```json
{
  "status": 0,
  "data": {
    "hostname": "litenas",
    "os": "Armbian 24.x (Debian 12)",
    "kernel": "6.1.y",
    "arch": "arm64",
    "uptime_seconds": 86400,
    "timezone": "Asia/Shanghai",
    "current_time": "2026-12-29T04:47:00+08:00",
    "ntp_enabled": true
  }
}

```



### 3.2 Power Control (`POST /api/system/power`)

* **Request**: `{ "action": "reboot" | "shutdown" }`
* **Execution Flow**:
1. Validate `action` against strict enum (`reboot` or `shutdown`).
2. Respond immediately with `HTTP 200` (`{ "status": 0, "message": "System will reboot shortly" }`).
3. Trigger command asynchronously in a goroutine after a **2-second delay** (`time.Sleep(2 * time.Second)`) so the HTTP response flushes cleanly to the frontend.
4. Flush disk buffers (`sync`) before executing `reboot` / `poweroff` (or `shutdown -r now` / `shutdown -h now`).



### 3.3 Update Hostname / Display Name (`POST /api/system/hostname`)

* **Database Table**: Create a new key-value table in SQLite (e.g., `system_settings` with columns: `key TEXT PRIMARY KEY`, `value TEXT`, `updated_at DATETIME`) using AutoMigrate / schema init.
* **Request**: `{ "hostname": "my-nas" }`
* **Validation**: Trim whitespace; ensure non-empty and reasonable length (e.g., 1–64 chars). No OS-level RFC 1123 restriction required since it is only stored in DB (allow letters, numbers, `-`, `_`, or optional friendly names if desired).
* **Action**:
* **Do NOT** run `hostnamectl` or modify `/etc/hostname` or `/etc/hosts`.
* Upsert `{ key: "hostname", value: req.Hostname }` into SQLite `system_settings`.
* Return HTTP 200 with `{ "status": 0, "message": "Hostname updated", "data": { "hostname": req.Hostname } }`.



### 3.4 Timezone & NTP Sync (`POST /api/system/time`)

* **Request**:
```json
{
  "timezone": "Asia/Shanghai", // optional
  "ntp_enabled": true          // optional
}

```


* **Validation**: Verify `timezone` exists as a valid file under `/usr/share/zoneinfo/<timezone>` (reject any `..` path traversal).
* **Action**:
* **Debian/Armbian**: `timedatectl set-timezone <tz>` and `timedatectl set-ntp <true|false>`.
* **Alpine**: Symlink `/usr/share/zoneinfo/<tz>` -> `/etc/localtime` + write `<tz>` to `/etc/timezone`; manage `ntpd` / `chronyd` via `rc-service` and `rc-update`.



### 3.5 List Available Timezones (`GET /api/system/timezones`)

* Walk `/usr/share/zoneinfo` (or run `timedatectl list-timezones` with fallback to directory walk) and return a sorted `[]string` of common IANA timezones (e.g., `UTC`, `Asia/Shanghai`, `America/New_York`).

---

## 4. Driver Interface (`service/sysdriver/driver.go`)

```go
type SystemInfo struct {
    Hostname      string `json:"hostname"`
    OS            string `json:"os"`
    Kernel        string `json:"kernel"`
    Arch          string `json:"arch"`
    UptimeSeconds int64  `json:"uptime_seconds"`
    Timezone      string `json:"timezone"`
    CurrentTime   string `json:"current_time"`
    NtpEnabled    bool   `json:"ntp_enabled"`
}

type SystemDriver interface {
    GetInfo() (*SystemInfo, error)
    SetTimezone(tz string) error
    SetNTP(enabled bool) error
    Reboot() error
    Shutdown() error
}

```

*(Note: `Hostname` is managed at the controller/database layer via `system_settings`, so `SetHostname` is intentionally excluded from `SystemDriver`.)*

---

## 5. Verification & Update Memory

1. Verify compilation cleanly (`go build ./...`).
2. Confirm no raw shell string interpolation (`sh -c`) is used for user inputs—pass arguments directly to `exec.Command`.
3. Update `PROJECT_MEMORY.md` to move **System & Power Management (basic)** from Pending to Completed, noting that `hostname` is DB-backed (`system_settings`).