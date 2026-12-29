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

### 2.6 Network Shares (SMB / NFS) (`controller/Shares/`, `service/sharedriver/`)
* **Architecture**: DB-backed (`shares` table in SQLite via `database/shares.go`) as source of truth — never regex-edits `/etc/samba/smb.conf`. Full template re-render to `/etc/litenas/smb_shares.conf` (via `include =` in `smb.conf`, inserted under `[global]`) and `/etc/exports.d/litenas.exports`, followed by OS-adapted hot-reload (`debian.go`: `smbcontrol` -> `systemctl`/`service`, `exportfs -ra`; `alpine.go`: `smbcontrol` -> OpenRC `rc-service`, `exportfs -ra`).
* **Endpoints (`/api/shares`, under `AuthMiddleware`)**: `GET /api/shares` (admin: all; user: owned or in `allowed_users`), `GET /api/shares/paths` (`{path: share_id}` map for File Manager badges), `POST /api/shares` (traversal/symlink safety under `/mnt`, exact-path `409` with `PATH_ALREADY_SHARED` / `PATH_SHARED_BY_OTHER`, nested parent/child `400` block, global name auto-suffix, auto-detected LAN CIDR for NFS — never `*`), `PUT /api/shares/:id`, `DELETE /api/shares/:id`, and `POST /api/shares/:id/join`.
* **User/Password Sync (`auth_sync.go`)**: Transactional hooks (`CreateUserWithSync`, `ChangePasswordWithSync`, `DeleteUserWithSync`) ensuring Linux nologin account (`useradd -M -s /sbin/nologin` / `adduser`) and setting Samba password via `smbpasswd -s -a` stdin (never CLI args). Ready to plug into upcoming User CRUD handlers.
* **NFS Subnet Hooks**: Wired `sharedriver.SyncNFSSubnet()` into `Network`'s `POST /api/network/confirm` callback (after `SavePermanent`) and once on startup in `main.go`.

### 2.7 App Market & gRPC Plugin Framework (`proto/`, `controller/Market/`, `service/plugin/`)
* **Architecture**: Native standalone binary plugins (no Docker/containers) communicating with Core over **Unix Domain Sockets (UDS)**: Core at `/var/run/litenas/core.sock`, per-plugin gRPC at `plugin-<id>.sock`, and optional plugin HTTP API at `plugin-<id>.http.sock`.
* **Contract (`proto/plugin.proto` -> `proto/pluginpb/`)**: `CoreService` (`VerifyToken`, `GetSystemInfo`, `EmitEvent`) and `PluginService` (`HealthCheck`, `Shutdown`), compiled with `protoc-gen-go` + `protoc-gen-go-grpc`.
* **Permission Enforcement (`permissions.go`, `grpc_server.go`)**: v1 scopes (`auth:verify`, `ws:push`, `sys:info`, `fs:mnt_ro`, `fs:mnt_rw`, `net:share`, `sys:disk`, `sys:exec`). Unary gRPC interceptor verifies `x-plugin-id` + per-launch random `x-plugin-secret` (constant-time) and checks SQLite `installed_plugins.permissions` before executing any RPC (`codes.PermissionDenied` if missing).
* **Registry & Package Safety (`registry.go`)**: Decoupled `registry.json` index filtered by `runtime.GOARCH`, configurable mirrors/mgmt URL/dev token in `system_settings`, strict SHA256 verification (deletes file on mismatch), Zip Slip-proof `.tar.gz` extraction (blocks traversal, absolute paths, symlinks/hardlinks, size caps), and `data/` preservation across upgrades.
* **Process Supervisor (`manager.go`)**: Injects `LITENAS_CORE_SOCK`, `LITENAS_PLUGIN_ID`, `LITENAS_PLUGIN_SECRET`, `LITENAS_PLUGIN_DATA`, `LITENAS_PLUGIN_HTTP_SOCK`, `LITENAS_PLUGIN_GRPC_SOCK`; redirects logs to `/var/log/litenas/plugins/<id>.log`; graceful stop (gRPC `Shutdown` -> `SIGTERM` -> 5s -> `SIGKILL`); exponential backoff auto-restart (max 5 retries); async `AutoStartAll` on Core startup (never blocks on remote server).
* **HTTP Endpoints**: Admin-only `/api/market/*` (`GET /registry` returning HTTP `503` when unreachable, `GET/PUT /settings`, `POST /install`, developer-gated `POST /upload` requiring `LITENAS_DEV_MODE=1` or valid `dev_token`); `/api/plugins/installed` (works offline); admin `POST /api/plugins/:id/action` & `DELETE /api/plugins/:id?keep_data=true`; authenticated `ANY /api/plugins/:id/*path` UDS reverse proxy (injecting verified `X-User-Id`, `X-Username`, `X-User-Role`); and static UI serving at `GET /plugins/:id/web/*filepath`.

---

## 3. Agreed Architecture Decisions (For Upcoming Work)

* **Cloud Drive as External gRPC Plugin**: Core Cloud Drive (MD5 deduplication pool) will be developed and distributed as an external native gRPC plugin rather than compiled into LiteNAS Core.

---

## 4. Pending Roadmap (Not Started)

1. **Cloud Drive Plugin (External gRPC Plugin)** — MD5 deduplication, sharded physical path (`/mnt/pool/ab/cd/<md5>`), instant upload (秒传) lookup table; built on top of Section 2.7 plugin framework.
2. **Multi-User & Granular ACL** — Non-admin user CRUD, disable/reset password, per-folder permissions (`ro`/`rw`/`hidden`) integrated with `FilePolicy` middleware (wire in `sharedriver.CreateUserWithSync` / `ChangePasswordWithSync` / `DeleteUserWithSync`).
3. **System Infrastructure & Maintenance (remaining)** — Log viewer (`dmesg`/`journalctl`/audit logs), self-update, DB backup/restore. (Power control, DB-backed hostname, and NTP/time sync completed — see Section 2.5.)
4. **Hardware Power & Automation** — HDD spindown (`hdparm`), lightweight Cron scheduler (auto-SMART, DB backup, temp cleanup).

---

## 5. Known Gotchas & Coding Rules
* **JSON Tags**: Always keep struct JSON tags aligned across packages (e.g., `CacheToken` uses explicit tags to avoid `UserID` defaulting to `0` on unmarshal).
* **Types**: `lsblk -b` returns numeric `size` -> always use `int64`, never `string`.
* **CGO**: Prefer pure Go drivers (`modernc.org/sqlite`, BadgerDB/Pebble/bbolt) to keep ARM cross-compilation clean.
* **KV Wrapper**: When touching KV storage, abstract operations behind `service/kv/` (`Get`, `Set`, `SetWithTTL`, `Delete`) so BadgerDB can later be swapped for Pebble/bbolt cleanly.