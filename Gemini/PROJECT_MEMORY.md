# LiteNAS Project Memory & Roadmap

## 1. Tech Stack & Target Environment
* **Backend**: Go + Gin + SQLite (`modernc.org/sqlite` recommended to avoid CGO issues) + KV Store (currently **BadgerDB**; future consideration: migrate to **Pebble** or **bbolt** behind a unified `service/kv/` wrapper for lower ARM memory footprint).
* **Target OS**: Linux embedded/server distributions — **Armbian / Debian / Ubuntu** and **Alpine Linux** (auto-detected via `/etc/os-release` using the Adapter Pattern).
* **Frontend Integration**: REST API + WebSocket (supports `?token=` query param for WS handshakes).

---

## 2. Completed Modules (Do Not Break)

### 2.1 Auth & Security
* **Login (`Users/Login.go`)**: Generates MD5 token, saves bidirectional mapping in BadgerDB (`user:token:<username>` -> raw token, `token:info:<raw_token>` -> JSON `CacheToken`), returns AES-encrypted `finalToken` to frontend.
* **Auth Middleware (`middleware/auth.go`)**: Extracts token from `Authorization: Bearer` or `?token=` -> **AES decrypts** first -> looks up `token:info:<raw_token>` in BadgerDB -> unmarshals JSON (`UserID`, `Token`) -> injects `user_id` into Gin context.
* **Path Safety**: Protected against directory traversal and system partition modification.

### 2.2 File Management (`controller/File/`)
* **Directory Listing (`GetList.go`)**: Reads `validated_path` relative to `/mnt`.
  * **Blacklist Filtering**: Case-insensitive filtering of `lost+found`, `$recycle.bin`, `system volume information`, `.ds_store`, `.thumbs.db`.
  * **Hidden Files Toggle**: Supports `?show_hidden=true` query param (still blocks `.DS_Store` even when enabled).
* **Transfer**: Streaming file upload (with progress) and safe download.

### 2.3 Disk, Storage & Monitoring (`controller/Storage/`)
* **Disk Topology (`Disk.go`)**: Parses `lsblk -J -p -b` output (`Size` typed as `int64`). Filters to physical `type == "disk"` only.
* **Lifecycle & LVM**: Partitioning (`parted`), formatting, mounting, LVM operations (create/extend/remove), and SMART health checks.
* **Realtime Monitoring**: WebSocket broadcast hub collecting CPU, RAM, and Disk IO metrics.

### 2.4 Network Management (`controller/Network/`, `service/netdriver/`)
* **Architecture**: Unified `NetworkDriver` interface with OS adapters (`debian.go` via `nmcli`/`netplan`, `alpine.go` via `/etc/network/interfaces`).
* **IPv4 / DNS**: Supports DHCP/Static, custom gateway (bypass router), and custom DNS. Strict validation (`net.ParseIP`, regex for interface names) + `sync.Mutex` concurrency guard.
* **IPv6**: Boolean auto-toggle only (`SLAAC`/`DHCPv6` via `sysctl`, persisted to `/etc/sysctl.d/99-litenas-ipv6.conf`). No manual static IPv6.
* **Anti-Lockout Rollback (`rollback.go`)**: Temporary apply -> 30s `time.Timer` -> reverts if frontend doesn't call `POST /api/network/confirm` with `tx_id`.
* **LAN Discovery (`Discovery.go`)**: Background mDNS (`litenas.local` via `zeroconf`) + UDP `:9999` responder (`LITENAS_DISCOVER`).

### 2.5 System & Power Management (basic) (`controller/System/Power.go`, `service/sysdriver/`)
* **Architecture**: Unified `SystemDriver` interface with OS auto-detection adapters (`debian.go` via `timedatectl`/`reboot`/`poweroff`, `alpine.go` via `/etc/localtime` symlink + `/etc/timezone` + OpenRC `rc-service`/`rc-update`). All routes under `/api/system/*` (excluding WS `/monitor`) enforce `AuthMiddleware` + `AdminOnlyMiddleware`.
* **Host Overview & Time**: `GET /api/system/info`, `POST /api/system/time` (validated against `/usr/share/zoneinfo` with traversal/symlink-escape protection), and `GET /api/system/timezones` (`timedatectl list-timezones` with zoneinfo walk fallback).
* **Hostname (DB-backed)**: `POST /api/system/hostname` persists the display name in SQLite `system_settings` (`key`, `value`, `updated_at`) without modifying OS hostname files; `GET /api/system/info` reads DB value with `os.Hostname()` fallback.
* **Power Control**: `POST /api/system/power` validates `reboot` | `shutdown`, responds immediately with HTTP 200, and executes `sync` + power command asynchronously after a 2-second delay.

---

## 3. Agreed Architecture Decisions (For Upcoming Work)

### 3.1 SMB / Samba & NFS Shares (Next Priority)
* **Source of Truth**: Store all share rules in SQLite `shares` table. Never parse/regex-edit `/etc/samba/smb.conf` directly. Always fully re-render `/etc/litenas/smb_shares.conf` (included via `include =` in `smb.conf`) and `/etc/exports.d/litenas.exports`, then hot-reload (`smbcontrol all reload-config` / `exportfs -ra`).
* **User/Password Sync Hook**: Since Samba uses its own `tdbsam` DB, add transactional hooks on **User Create**, **Password Change**, and **User Delete** to sync Linux nologin account (`useradd -M -s /sbin/nologin`) and Samba password (`smbpasswd -s -a` / `smbpasswd -x`). Roll back DB action if hook fails.
* **UI/UX Flow**: Right-click "Share" in file manager + centralized Share Management panel (users manage own; admins manage all).
  * **SMB options**: `share_name` (globally unique, auto-suffix on collision), `guest_ok`, `browseable` (List view), `read_only`.
  * **NFS options**: Checkbox to enable alongside SMB; **no username/password**. Restrict to local LAN CIDR (auto-detected, never default to `*`), plus `read_only` toggle.
* **NFS Subnet Change Hooks**:
  1. Primary hook inside `Network` module's `POST /api/network/confirm` (`SavePermanent`) callback.
  2. Fallback check on LiteNAS startup (for DHCP subnet changes).
* **Conflict & Nesting Rules**:
  * Exact same physical path: If owned by self -> edit; if owned by another user -> check filesystem permission/admin status and prompt to append user to `AllowedUsers`.
  * Parent/child nested paths: **Block** and instruct user to manage the existing share (prevents privilege escalation).

---

## 4. Pending Roadmap (Not Started)

1. **Network Shares (SMB / NFS)** — Design finalized (see Section 3.1 above).
2. **Core Cloud Drive (MD5 Storage Pool)** — Deduplication, sharded physical path (`/mnt/pool/ab/cd/<md5>`), instant upload (秒传) lookup table.
3. **Multi-User & Granular ACL** — Non-admin user CRUD, disable/reset password, per-folder permissions (`ro`/`rw`/`hidden`) integrated with `FilePolicy` middleware.
4. **System Infrastructure & Maintenance (remaining)** — Log viewer (`dmesg`/`journalctl`/audit logs), self-update, DB backup/restore. (Power control, DB-backed hostname, and NTP/time sync completed — see Section 2.5.)
5. **Hardware Power & Automation** — HDD spindown (`hdparm`), lightweight Cron scheduler (auto-SMART, DB backup, temp cleanup).
6. **App Market** — Docker container management.

---

## 5. Known Gotchas & Coding Rules
* **JSON Tags**: Always keep struct JSON tags aligned across packages (e.g., `CacheToken` uses explicit tags to avoid `UserID` defaulting to `0` on unmarshal).
* **Types**: `lsblk -b` returns numeric `size` -> always use `int64`, never `string`.
* **CGO**: Prefer pure Go drivers (`modernc.org/sqlite`, BadgerDB/Pebble/bbolt) to keep ARM cross-compilation clean.
* **KV Wrapper**: When touching KV storage, abstract operations behind `service/kv/` (`Get`, `Set`, `SetWithTTL`, `Delete`) so BadgerDB can later be swapped for Pebble/bbolt cleanly.