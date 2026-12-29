# LiteNAS Task Workflow: App Market & gRPC Plugin Framework

## Step 0: Read Context First (Mandatory)
Before writing any code, **read `PROJECT_MEMORY.md`** in the project root.
Strictly adhere to the existing architecture:
* **Native Binaries Only**: Do **NOT** implement Docker or container support. Plugins are standalone compiled binaries (e.g., `arm64`/`amd64`).
* **Pure Go / No CGO**: Avoid CGO dependencies; never use `sh -c` with interpolated user inputs.
* **Auth**: Protect all `/api/market/*` and `/api/plugins/*` routes under the existing `private` router group (`AuthMiddleware`). Management endpoints are admin-only.

---

## 1. Module Scope
Implement the **App Market & Microkernel gRPC Plugin Framework** for **LiteNAS** (`controller/Market/` + `service/plugin/`):
1. **gRPC Plugin Runtime**: Launch/stop/restart/auto-restart native plugins over **Unix Domain Sockets (UDS)**.
2. **Permission Enforcement**: Enforce the v1 `permissions` scope contract in a gRPC interceptor before forwarding plugin requests to Core services.
3. **Multi-Source Registry**: Decoupled `registry.json` index + configurable download mirrors (default: GitHub; supports CF Worker / community mirrors / custom URL) with **mandatory SHA256 verification**.
4. **Management Server Health Check**: Async probe to the 0-server Cloudflare Worker management endpoint. Return HTTP `503` (never `404`) when unreachable for online market actions; **installed local plugins must keep running normally**.
5. **Developer-Gated Offline Upload**: Offline `.tar.gz` plugin upload requires a verified `DevToken` (cached locally after online verification) or a local debug flag (`LITENAS_DEV_MODE=1`).
6. **Reverse Proxy & UI Integration**: Forward `/api/plugins/:id/*path` to the plugin's local HTTP UDS socket and serve plugin static assets (`/plugins/:id/web/`).

---

## 2. Directory Structure
```text
LiteNAS/
├── proto/
│   └── plugin.proto         # CoreService & PluginService gRPC contract
├── controller/Market/
│   ├── Market.go            # Registry fetch, mirrors, install/update, offline upload, dev token
│   └── Plugin.go            # Lifecycle (start/stop/restart), installed list, HTTP reverse proxy
├── service/plugin/
│   ├── manager.go           # Process supervisor (PID, logs, SIGTERM, backoff restart)
│   ├── grpc_server.go       # CoreService gRPC server (UDS) + permission interceptor
│   ├── registry.go          # Registry fetching, mirror selection, SHA256 verify, tar.gz extract
│   └── permissions.go       # v1 permission scope definitions & validator
└── router/router.go         # Register /api/market/* and /api/plugins/* routes

```

---

## 3. gRPC Contract (`proto/plugin.proto`)

Use Unix Domain Socket:

* Core socket: `/var/run/litenas/core.sock`
* Per-plugin gRPC socket: `/var/run/litenas/plugin-<id>.sock`
* Per-plugin HTTP socket (optional web API): `/var/run/litenas/plugin-<id>.http.sock`

```protobuf
syntax = "proto3";
package litenas.plugin.v1;
option go_package = "LiteNAS/proto/pluginpb";

service CoreService {
  rpc VerifyToken(TokenRequest) returns (TokenResponse);          // scope: auth:verify
  rpc GetSystemInfo(Empty) returns (SystemInfoResponse);          // scope: sys:info
  rpc EmitEvent(EventRequest) returns (Empty);                    // scope: ws:push
}

service PluginService {
  rpc HealthCheck(Empty) returns (HealthResponse);
  rpc Shutdown(Empty) returns (Empty);
}

message Empty {}
message TokenRequest { string token = 1; }
message TokenResponse {
  bool valid = 1;
  uint64 user_id = 2;
  string username = 3;
  string role = 4;
}
message SystemInfoResponse {
  string hostname = 1;
  string arch = 2;
  string version = 3;
}
message EventRequest {
  string type = 1;
  string payload_json = 2;
}
message HealthResponse {
  bool ok = 1;
  string status = 2;
}

```

* **Interceptor Rule**: Pass plugin identity via gRPC metadata (`x-plugin-id` + per-launch random `x-plugin-secret`). Validate the plugin's approved `permissions` from SQLite before executing any `CoreService` method; return `codes.PermissionDenied` if missing.

---

## 4. Plugin Package & Permission Contract

### 4.1 Directory Layout (Extracted to `/var/lib/litenas/plugins/<id>/`)

```text
<id>/
├── manifest.json
├── bin/<entrypoint>     # Executable binary (chmod 0755)
├── web/                 # Optional static frontend assets
└── data/                # Persistent plugin data (preserved during updates)

```

### 4.2 `manifest.json` Schema

```json
{
  "id": "com.litenas.clouddrive",
  "name": "Cloud Drive",
  "version": "1.0.0",
  "description": "MD5 deduplicated storage pool",
  "arch": ["arm64", "amd64"],
  "entrypoint": "bin/clouddrive",
  "permissions": ["auth:verify", "ws:push", "fs:mnt_rw"],
  "ui_route": { "title": "Cloud Drive", "path": "/plugins/com.litenas.clouddrive/web/" }
}

```

### 4.3 v1 Permission Scopes (`service/plugin/permissions.go`)

* `auth:verify` (basic) — Verify user tokens via Core gRPC
* `ws:push` (basic) — Push events via Core WebSocket
* `sys:info` (basic) — Read-only host info
* `fs:mnt_ro` (normal) — Read-only `/mnt` access
* `fs:mnt_rw` (sensitive) — Read/write `/mnt` access
* `net:share` (sensitive) — Manage/query SMB/NFS shares
* `sys:disk` (high-risk) — Disk topology/SMART/mount info
* `sys:exec` (high-risk) — Execute privileged system commands

---

## 5. Database Schema (SQLite `installed_plugins` & `market_settings`)

```sql
CREATE TABLE IF NOT EXISTS installed_plugins (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    version      TEXT NOT NULL,
    description  TEXT,
    entrypoint   TEXT NOT NULL,
    permissions  TEXT NOT NULL,         -- JSON array of approved scopes
    ui_route     TEXT,                  -- JSON object {title, path}
    enabled      BOOLEAN DEFAULT 1,
    auto_start   BOOLEAN DEFAULT 1,
    installed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);

```

Store market settings (`market_mirror_url`, `market_mgmt_url`, `dev_token`, `dev_token_verified_at`) in existing SQLite `system_settings` table.

---

## 6. API Specs

### 6.1 Market & Settings

* `GET /api/market/registry` — Probe management server / fetch `registry.json` (filter by `runtime.GOARCH`). **If unreachable, return HTTP `503`** with `{ "status": 503, "msg": "Unable to reach management server" }`.
* `GET /api/market/settings` & `PUT /api/market/settings` — Get/set active mirror URL (default: GitHub), management server URL, and optional `dev_token` (verify against management server when updated).
* `POST /api/market/install` — `{ "id": "..." }`. Download `.tar.gz` from active mirror, **verify SHA256 strictly against official `registry.json`** (abort & delete if mismatch), validate `manifest.json` + permissions, extract (preserve `data/` on upgrade), save to DB, start plugin.
* `POST /api/market/upload` — Offline `.tar.gz` upload. **Gate**: Allow only if `LITENAS_DEV_MODE=1` OR a valid cached `dev_token` exists (re-check online if expired). Return `403` otherwise.

### 6.2 Installed Plugins & Lifecycle

* `GET /api/plugins/installed` — List installed plugins with live runtime status (`running`/`stopped`/`crashed`), PID, `ui_route`, and approved `permissions`. **Must work even when management server is offline.**
* `POST /api/plugins/:id/action` — `{ "action": "start" | "stop" | "restart" | "enable" | "disable" }`.
* `DELETE /api/plugins/:id` — Stop process, remove DB row and files (optional `?keep_data=true`).
* `ANY /api/plugins/:id/*path` — After `AuthMiddleware`, reverse proxy to plugin's local HTTP UDS socket with `X-User-Id`, `X-Username`, `X-User-Role` headers.
* `GET /plugins/:id/web/*filepath` — Serve static frontend assets from `/var/lib/litenas/plugins/<id>/web/`.

---

## 7. Process Supervisor Rules (`service/plugin/manager.go`)

1. Inject env vars when spawning plugin: `LITENAS_CORE_SOCK`, `LITENAS_PLUGIN_ID`, `LITENAS_PLUGIN_SECRET`, `LITENAS_PLUGIN_DATA`, `LITENAS_PLUGIN_HTTP_SOCK`, `LITENAS_PLUGIN_GRPC_SOCK`.
2. Redirect `stdout`/`stderr` to `/var/log/litenas/plugins/<id>.log`.
3. Stop gracefully via gRPC `Shutdown()` or `SIGTERM` (5s timeout -> `SIGKILL`).
4. Auto-restart crashed plugins with exponential backoff (max 5 retries).
5. On Core startup, auto-start all DB plugins where `enabled = 1 AND auto_start = 1` **asynchronously** (never block Core startup on remote management server checks).

---

## 8. Verification & Update Memory

1. Compile cleanly (`go build ./...`).
2. Confirm no path traversal on `.tar.gz` extraction (validate every tar entry stays inside target directory — prevent Zip Slip).
3. Update `PROJECT_MEMORY.md` to record the new **App Market & gRPC Plugin Framework** as Completed, and note that Cloud Drive will be built as an external gRPC plugin.