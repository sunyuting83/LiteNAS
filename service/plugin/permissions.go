package plugin

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// Risk levels for v1 plugin permission scopes.
	RiskBasic     = "basic"
	RiskNormal    = "normal"
	RiskSensitive = "sensitive"
	RiskHighRisk  = "high-risk"

	// v1 permission scope identifiers.
	ScopeAuthVerify = "auth:verify"
	ScopeWSPush     = "ws:push"
	ScopeSysInfo    = "sys:info"
	ScopeFsMntRO    = "fs:mnt_ro"
	ScopeFsMntRW    = "fs:mnt_rw"
	ScopeNetShare   = "net:share"
	ScopeSysDisk    = "sys:disk"
	ScopeSysExec    = "sys:exec"
)

// PermissionScope describes a single v1 plugin permission scope.
type PermissionScope struct {
	Scope       string `json:"scope"`
	Risk        string `json:"risk"`
	Description string `json:"description"`
}

var (
	pluginIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

	allScopes = []PermissionScope{
		{Scope: ScopeAuthVerify, Risk: RiskBasic, Description: "Verify user tokens via Core gRPC"},
		{Scope: ScopeWSPush, Risk: RiskBasic, Description: "Push events via Core WebSocket"},
		{Scope: ScopeSysInfo, Risk: RiskBasic, Description: "Read-only host info"},
		{Scope: ScopeFsMntRO, Risk: RiskNormal, Description: "Read-only /mnt access"},
		{Scope: ScopeFsMntRW, Risk: RiskSensitive, Description: "Read/write /mnt access"},
		{Scope: ScopeNetShare, Risk: RiskSensitive, Description: "Manage/query SMB/NFS shares"},
		{Scope: ScopeSysDisk, Risk: RiskHighRisk, Description: "Disk topology/SMART/mount info"},
		{Scope: ScopeSysExec, Risk: RiskHighRisk, Description: "Execute privileged system commands"},
	}

	scopeMap = func() map[string]PermissionScope {
		m := make(map[string]PermissionScope, len(allScopes))
		for _, s := range allScopes {
			m[s.Scope] = s
		}
		return m
	}()

	// MethodRequiredScope maps CoreService gRPC full method names to required permission scopes.
	MethodRequiredScope = map[string]string{
		"/litenas.plugin.v1.CoreService/VerifyToken":   ScopeAuthVerify,
		"/litenas.plugin.v1.CoreService/GetSystemInfo": ScopeSysInfo,
		"/litenas.plugin.v1.CoreService/EmitEvent":     ScopeWSPush,
	}
)

// ListPermissions returns a copy of all v1 permission scope definitions.
func ListPermissions() []PermissionScope {
	out := make([]PermissionScope, len(allScopes))
	copy(out, allScopes)
	return out
}

// IsValidScope reports whether scope is a known v1 permission scope.
func IsValidScope(scope string) bool {
	_, ok := scopeMap[scope]
	return ok
}

// ValidatePluginID ensures id is safe for directory, socket, and log filenames.
func ValidatePluginID(id string) error {
	if id == "" {
		return errors.New("plugin id cannot be empty")
	}
	if strings.Contains(id, "..") || !pluginIDRegex.MatchString(id) {
		return fmt.Errorf("invalid plugin id %q", id)
	}
	return nil
}

// ValidatePermissions validates and deduplicates a list of permission scopes.
func ValidatePermissions(perms []string) ([]string, error) {
	seen := make(map[string]struct{}, len(perms))
	normalized := make([]string, 0, len(perms))
	for _, raw := range perms {
		scope := strings.TrimSpace(raw)
		if scope == "" {
			return nil, errors.New("permission scope cannot be empty")
		}
		if !IsValidScope(scope) {
			return nil, fmt.Errorf("unknown permission scope %q", scope)
		}
		if _, ok := seen[scope]; !ok {
			seen[scope] = struct{}{}
			normalized = append(normalized, scope)
		}
	}
	return normalized, nil
}

// HasScope reports whether approved contains required.
func HasScope(approved []string, required string) bool {
	if required == "" {
		return false
	}
	for _, s := range approved {
		if s == required {
			return true
		}
	}
	return false
}
