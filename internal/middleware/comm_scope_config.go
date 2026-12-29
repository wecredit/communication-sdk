package middleware

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

var ErrScopeForbidden = errors.New("access denied for this client")

const defaultSuperAdminRoles = "marketing"
const defaultClientRolePrefix = "marketing_"
const weCreditProcessOwnerRole = "marketing_wecredit_process"

type CommAdminScope struct {
	Username         string
	AllowedClients   []string
	AllowedProcesses []string
	ProcessOwner     bool
	Unrestricted     bool
}

type CommScopeConfig struct {
	SuperAdminRoles  []string
	ClientRolePrefix string
}

func NewCommScopeConfig(superAdminRolesCSV, clientRolePrefix string) CommScopeConfig {
	prefix := strings.ToLower(strings.TrimSpace(clientRolePrefix))
	if prefix == "" {
		prefix = defaultClientRolePrefix
	}

	superAdminRoles := parseCommaSeparated(superAdminRolesCSV)
	if len(superAdminRoles) == 0 {
		superAdminRoles = parseCommaSeparated(defaultSuperAdminRoles)
	}

	return CommScopeConfig{
		SuperAdminRoles:  superAdminRoles,
		ClientRolePrefix: prefix,
	}
}

func ResolveCommAdminScope(role, username string, cfg CommScopeConfig) (CommAdminScope, error) {
	role = strings.TrimSpace(role)
	username = strings.TrimSpace(username)
	if scope, ok := processOwnerScope(role); ok {
		return scope, nil
	}
	role = strings.ToLower(role)

	if scope, ok := scopeFromRole(role, cfg); ok {
		return scope, nil
	}

	if role == "" {
		if scope, ok := scopeFromUsername(username, cfg); ok {
			return scope, nil
		}
	}

	return CommAdminScope{}, ErrScopeForbidden
}

// processOwnerScope parses the signed identity role used by read-only template health users.
// The process may contain underscores and dashes; colon is reserved as a delimiter.
func processOwnerScope(role string) (CommAdminScope, bool) {
	// Resolve the read-only role before the general marketing_ client prefix.
	switch strings.ToLower(strings.TrimSpace(role)) {
	case weCreditProcessOwnerRole:
		return CommAdminScope{AllowedClients: []string{"wecredit"}, ProcessOwner: true}, true
	}

	parts := strings.SplitN(strings.TrimSpace(role), ":", 3)
	if len(parts) != 3 || !strings.EqualFold(strings.TrimSpace(parts[0]), "process_owner") {
		return CommAdminScope{}, false
	}
	client := strings.ToLower(strings.TrimSpace(parts[1]))
	process := strings.ToUpper(strings.TrimSpace(parts[2]))
	if client == "" || process == "" {
		return CommAdminScope{}, false
	}
	return CommAdminScope{AllowedClients: []string{client}, AllowedProcesses: []string{process}, ProcessOwner: true}, true
}

func EnforceProcessOwnerReadOnly(c *gin.Context) {
	scope, ok := GetCommAdminScope(c)
	if ok && scope.ProcessOwner {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"success": false, "error": gin.H{"code": "FORBIDDEN", "message": "process owner access is read-only"}})
		return
	}
	c.Next()
}

func ApplyTemplateProcessFilter(c *gin.Context, requested string) (string, error) {
	scope, ok := GetCommAdminScope(c)
	if !ok {
		return "", ErrScopeForbidden
	}
	requested = strings.ToUpper(strings.TrimSpace(requested))
	if scope.ProcessOwner && len(scope.AllowedProcesses) > 0 {
		process := scope.AllowedProcesses[0]
		if requested != "" && requested != process {
			return "", ErrScopeForbidden
		}
		return process, nil
	}
	return requested, nil
}

func EnforceTemplateHealthAccess(c *gin.Context, client, process string) error {
	if err := EnforceClientAccess(c, client); err != nil {
		return err
	}
	scope, ok := GetCommAdminScope(c)
	if !ok {
		return ErrScopeForbidden
	}
	if !scope.ProcessOwner {
		return nil
	}
	_, err := ApplyTemplateProcessFilter(c, process)
	return err
}

func scopeFromRole(role string, cfg CommScopeConfig) (CommAdminScope, bool) {
	if role == "" {
		return CommAdminScope{}, false
	}

	for _, superAdminRole := range cfg.SuperAdminRoles {
		if role == superAdminRole {
			return CommAdminScope{Unrestricted: true}, true
		}
	}

	if strings.HasPrefix(role, cfg.ClientRolePrefix) {
		client := strings.ToLower(strings.TrimPrefix(role, cfg.ClientRolePrefix))
		if client == "" {
			return CommAdminScope{}, false
		}

		return CommAdminScope{AllowedClients: []string{client}}, true
	}

	return CommAdminScope{}, false
}

func scopeFromUsername(username string, cfg CommScopeConfig) (CommAdminScope, bool) {
	if username == "" || !strings.Contains(username, "@") {
		return CommAdminScope{}, false
	}

	localPart := strings.ToLower(strings.SplitN(username, "@", 2)[0])
	if localPart == "" {
		return CommAdminScope{}, false
	}

	if localPart == weCreditProcessOwnerRole {
		return processOwnerScope(localPart)
	}
	return scopeFromRole(localPart, cfg)
}

func parseCommaSeparated(raw string) []string {
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))

	for _, part := range parts {
		value := strings.ToLower(strings.TrimSpace(part))
		if value != "" {
			values = append(values, value)
		}
	}

	return values
}

func clientAllowed(scope CommAdminScope, client string) bool {
	if scope.Unrestricted {
		return true
	}

	client = strings.ToLower(strings.TrimSpace(client))
	if client == "" {
		return false
	}

	for _, allowed := range scope.AllowedClients {
		if client == allowed {
			return true
		}
	}

	return false
}
