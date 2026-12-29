# LiteNAS Task Workflow: SMB / Samba & NFS Share Management Module

## Step 0: Read Context First (Mandatory)
Before writing any code, **read `PROJECT_MEMORY.md`** in the project root.
Strictly adhere to the existing architecture:
* **Adapter Pattern** for OS differences (**Armbian/Debian/Ubuntu** vs. **Alpine Linux**) via `/etc/os-release`.
* **Auth**: All routes under the protected `private` router group (`AuthMiddleware`). Users manage their own shares; admins manage all shares.
* **Pure Go / No CGO**: Avoid CGO dependencies; never use `sh -c` with interpolated user input.

---

## 1. Module Scope
Implement **SMB (Samba) & NFS Share Management** (`controller/Shares/` + `service/sharedriver/`):
1. CRUD for shares (supports right-click "Share" from File Manager + centralized Share Management panel).
2. **DB as Source of Truth**: Store all share rules in SQLite (`shares` table). **Never** regex-parse or edit `/etc/samba/smb.conf` directly. Fully re-render fragment files and hot-reload services on every change.
3. **Transactional User/Password Hooks**: Sync Linux `nologin` user + Samba password (`smbpasswd`) on user create, password change, and delete.
4. **NFS Subnet Hooks**: Auto-detect LAN CIDR (never default to `*`); re-render NFS exports on `Network` confirmation (`SavePermanent`) and on LiteNAS startup.

---

## 2. Directory Structure
```text
LiteNAS/
├── controller/Shares/
│   └── Share.go          # Gin HTTP handlers (CRUD, list, check conflict)
├── service/sharedriver/
│   ├── driver.go         # ShareDriver interface, template renderer, conflict checker
│   ├── debian.go         # Debian/Ubuntu/Armbian reload (smbcontrol / exportfs)
│   ├── alpine.go         # Alpine Linux reload (rc-service / smbcontrol / exportfs)
│   └── auth_sync.go      # Transactional hooks for useradd + smbpasswd
└── router/router.go      # Register /api/shares routes (AuthMiddleware)

```

---

## 3. Database Schema (SQLite `shares` Table)

```sql
CREATE TABLE IF NOT EXISTS shares (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    share_name    TEXT UNIQUE NOT NULL,   -- Globally unique (auto-suffix on collision)
    path          TEXT NOT NULL,          -- Physical path under /mnt
    owner_user_id INTEGER NOT NULL,       -- Creator user ID
    allowed_users TEXT,                   -- JSON array of usernames (e.g., ["admin","alice"])
    smb_enabled   BOOLEAN DEFAULT 1,
    guest_ok      BOOLEAN DEFAULT 0,      -- SMB anonymous access
    browseable    BOOLEAN DEFAULT 1,      -- SMB List view visibility
    smb_read_only BOOLEAN DEFAULT 0,
    nfs_enabled   BOOLEAN DEFAULT 0,      -- NFS toggle (no username/password)
    nfs_cidr      TEXT,                   -- Auto-detected LAN CIDR (e.g., 192.168.1.0/24)
    nfs_read_only BOOLEAN DEFAULT 0,
    created_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
);

```

---

## 4. API Specs

### 4.1 List Shares (`GET /api/shares`)

* **Scope**: Admins receive all shares; normal users receive shares where `owner_user_id == current_user_id` or `current_username` is in `allowed_users`.
* **Payload**: List of `Share` records.

### 4.2 Create Share (`POST /api/shares`)

* **Request**:
```json
{
  "share_name": "Movies",
  "path": "/mnt/sda1/Movies",
  "smb_enabled": true,
  "guest_ok": false,
  "browseable": true,
  "smb_read_only": false,
  "nfs_enabled": false,
  "nfs_read_only": false
}

```


* **Validation & Conflict Rules**:
1. Verify `path` is under `/mnt`, exists, and is a directory (reject traversal `..`).
2. **Exact same path exists**:
* Owned by current user -> return `409` with existing `share_id` (prompt edit).
* Owned by another user -> check filesystem permission / admin role. If allowed, return `409` with `{ "code": "PATH_SHARED_BY_OTHER", "share_id": id, "owner": username }` so frontend can prompt joining `allowed_users`.


3. **Parent/child nested path exists** (`strings.HasPrefix` check): **Block** with `400` and instruct user to manage the existing share (prevents privilege escalation).
4. **Share name collision**: If `share_name` is already taken globally, auto-append suffix (e.g., `_<username>` or `_2`).
5. **NFS CIDR**: If `nfs_enabled` is true, auto-detect active physical NIC IPv4 subnet (`net.IPNet`) and store as `nfs_cidr`. **Never default to `*`**.


* **Action**: Insert into SQLite -> re-render config files -> hot-reload services.

### 4.3 Update / Delete Share (`PUT /api/shares/:id`, `DELETE /api/shares/:id`)

* Verify caller is owner or admin.
* Update/delete row in SQLite -> re-render config files -> hot-reload services.

### 4.4 Join Existing Share (`POST /api/shares/:id/join`)

* Verify caller has filesystem access (or is admin).
* Append current username to `allowed_users` -> re-render `smb_shares.conf` -> hot-reload Samba.

### 4.5 File Manager Helper (`GET /api/shares/paths`)

* Returns a lightweight list/map of `{ path: share_id }` for the current user so the File Manager UI can render a "shared" badge on folders.

---

## 5. Config Rendering & Hot-Reload

### 5.1 Samba Fragment (`/etc/litenas/smb_shares.conf`)

* Ensure `/etc/samba/smb.conf` contains `include = /etc/litenas/smb_shares.conf` (append once on init if missing).
* Render template from all DB rows where `smb_enabled = 1`:
```ini
[{{.ShareName}}]
    path = {{.Path}}
    browseable = {{if .Browseable}}yes{{else}}no{{end}}
    read only = {{if .SmbReadOnly}}yes{{else}}no{{end}}
    guest ok = {{if .GuestOK}}yes{{else}}no{{end}}
    {{if not .GuestOK}}valid users = {{join .AllowedUsers " "}}{{end}}

```


* Hot-reload: `smbcontrol all reload-config` (fallback to service reload if Samba isn't running yet).

### 5.2 NFS Fragment (`/etc/exports.d/litenas.exports`)

* Ensure `/etc/exports.d` exists.
* Render template from all DB rows where `nfs_enabled = 1`:
```text
"{{.Path}}" {{.NfsCIDR}}({{if .NfsReadOnly}}ro{{else}}rw{{end}},sync,no_subtree_check)

```


* Hot-reload: `exportfs -ra`.

---

## 6. Required Hooks

### 6.1 User / Password Sync (`service/sharedriver/auth_sync.go`)

Integrate into existing User Create, Password Change, and User Delete handlers:

* **Create / Password Change**:
1. Ensure Linux nologin user exists (`useradd -M -s /sbin/nologin <username>` if missing).
2. Set Samba password via stdin (`cmd.Stdin = strings.NewReader(pw + "\n" + pw + "\n")` passed to `smbpasswd -s -a <username>`). **Never pass password on CLI args.**


* **Delete User**: Run `smbpasswd -x <username>` and remove from `allowed_users` across shares.
* **Transactional**: If the Samba hook fails, roll back the SQLite user operation and return an error.

### 6.2 NFS Subnet Change Hooks

1. **Primary**: Call `sharedriver.SyncNFSSubnet()` inside the Network module's `POST /api/network/confirm` callback after `SavePermanent` succeeds.
2. **Fallback**: Call `sharedriver.SyncNFSSubnet()` once on LiteNAS startup (handles DHCP subnet changes).

---

## 7. Verification & Update Memory

1. Verify clean build (`go build ./...`).
2. Confirm no password strings are passed as CLI arguments and no `sh -c` shell interpolation is used.
3. Update `PROJECT_MEMORY.md` to move **Network Shares (SMB / NFS)** from Pending to Completed.