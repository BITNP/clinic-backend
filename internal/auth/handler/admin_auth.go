package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	authservice "clinic-backend/internal/auth/service"
	"clinic-backend/internal/httpx"
	staffmodel "clinic-backend/internal/staff/model"
	staffservice "clinic-backend/internal/staff/service"

	"github.com/gin-gonic/gin"
)

const (
	staffContextKey     = "staff"
	staffRoleContextKey = "staff_role"
)

// StaffRole is the authorization level derived from identity-provider groups.
type StaffRole string

const (
	RoleSuperAdmin StaffRole = "superadmin"
	RoleAdmin      StaffRole = "admin"
	RoleStaff      StaffRole = "staff"
)

// ContextStaff extracts the ClinicStaff from the Gin context.
func ContextStaff(c *gin.Context) (staffmodel.ClinicStaff, bool) {
	v, ok := c.Get(staffContextKey)
	if !ok {
		return staffmodel.ClinicStaff{}, false
	}
	s, ok := v.(staffmodel.ClinicStaff)
	return s, ok
}

// ContextRole extracts the StaffRole from the Gin context.
func ContextRole(c *gin.Context) (StaffRole, bool) {
	v, ok := c.Get(staffRoleContextKey)
	if !ok {
		return "", false
	}
	r, ok := v.(StaffRole)
	return r, ok
}

// RequireStaff aborts with 403 unless the request has at least staff access.
func RequireStaff(c *gin.Context) {
	role, ok := ContextRole(c)
	if !ok || !hasStaffAccess(role) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	c.Next()
}

// RequireAdmin aborts with 403 unless the request has admin access.
func RequireAdmin(c *gin.Context) {
	role, ok := ContextRole(c)
	if !ok || !hasAdminAccess(role) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	c.Next()
}

func hasAdminAccess(role StaffRole) bool {
	return role == RoleAdmin || role == RoleSuperAdmin
}

// RequireSuperAdmin aborts with 403 unless the request has superadmin access.
func RequireSuperAdmin(c *gin.Context) {
	role, ok := ContextRole(c)
	if !ok || role != RoleSuperAdmin {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return
	}
	c.Next()
}

func hasStaffAccess(role StaffRole) bool {
	return role == RoleStaff || hasAdminAccess(role)
}

// determineRole preserves the legacy group-based role rules used as a fallback.
func determineRole(groups []string) StaffRole {
	hasManagement := false
	hasClinic := false
	for _, g := range groups {
		lg := strings.ToLower(g)
		if strings.Contains(lg, "management") {
			hasManagement = true
		}
		if strings.Contains(lg, "clinic") {
			hasClinic = true
		}
	}
	if hasManagement && hasClinic {
		return RoleAdmin
	}
	if hasClinic {
		return RoleStaff
	}
	return ""
}

// determineRealmRole maps any configured realm value to its elevated role.
// Superadmin roles are checked first so their precedence does not depend on the
// order Keycloak returns the claims.
func determineRealmRole(realms []string) StaffRole {
	for _, realm := range realms {
		switch strings.ToLower(strings.TrimSpace(realm)) {
		case "clinic-maintainer", "position-association-vice-chair-clinic", "position-clinic-head":
			return RoleSuperAdmin
		}
	}
	for _, realm := range realms {
		switch strings.ToLower(strings.TrimSpace(realm)) {
		case "position-clinic-advisor", "position-clinic-deputy-head":
			return RoleAdmin
		}
	}
	return ""
}

// determineKeycloakRole applies realm roles before falling back to the clinic
// group rule.
func determineKeycloakRole(realms []string, groups []string) StaffRole {
	if role := determineRealmRole(realms); role != "" {
		return role
	}
	if hasClinicGroup(groups) {
		return RoleStaff
	}
	return ""
}

// determineCASRole applies realm roles before preserving the legacy CAS group
// fallback.
func determineCASRole(realms []string, groups []string) StaffRole {
	if role := determineRealmRole(realms); role != "" {
		return role
	}
	return determineRole(groups)
}

func hasClinicGroup(groups []string) bool {
	for _, group := range groups {
		if strings.Contains(strings.ToLower(group), "clinic") {
			return true
		}
	}
	return false
}

// ExtractWorkYears parses group names of the form YYYY-XXXX and returns the
// year for each one. Groups that do not match the format are ignored.
func ExtractWorkYears(groups []string) []int {
	var years []int
	seen := make(map[int]bool)
	for _, g := range groups {
		year, ok := parseGroupYear(g)
		if !ok || seen[year] {
			continue
		}
		seen[year] = true
		years = append(years, year)
	}
	return years
}

// parseGroupYear extracts the leading year from a group named YYYY-XXXX.
func parseGroupYear(group string) (int, bool) {
	trimmed := strings.TrimSpace(group)
	trimmed = strings.TrimPrefix(trimmed, "/")
	parts := strings.Split(trimmed, "-")
	if len(parts) < 2 || parts[1] == "" {
		return 0, false
	}
	year, err := strconv.Atoi(parts[0])
	if err != nil || year < 1000 || year > 9999 {
		return 0, false
	}
	return year, true
}

// AdminAuthConfig configures the combined session + JWT authentication middleware.
type AdminAuthConfig struct {
	SessionService     *authservice.SessionService
	StaffService       *staffservice.StaffService
	KeycloakAuth       *KeycloakAuthenticator
	CookieName         string
	StaffVersion       int
	StaffVersionGetter func() int
}

// NewAdminAuthMiddleware returns a Gin middleware that accepts either a CAS session
// cookie or a Keycloak Bearer JWT. It populates the existing staff/staff_role context
// keys so that RequireStaff and RequireAdmin continue to work unchanged.
func NewAdminAuthMiddleware(cfg AdminAuthConfig) gin.HandlerFunc {
	m := &adminAuthMiddleware{
		sessionSvc:         cfg.SessionService,
		staffSvc:           cfg.StaffService,
		kcAuth:             cfg.KeycloakAuth,
		cookieName:         cfg.CookieName,
		staffVersion:       cfg.StaffVersion,
		staffVersionGetter: cfg.StaffVersionGetter,
	}
	return m.handle
}

type adminAuthMiddleware struct {
	sessionSvc         *authservice.SessionService
	staffSvc           *staffservice.StaffService
	kcAuth             *KeycloakAuthenticator
	cookieName         string
	staffVersion       int
	staffVersionGetter func() int
}

func (m *adminAuthMiddleware) currentStaffVersion() int {
	if m.staffVersionGetter != nil {
		return m.staffVersionGetter()
	}
	return m.staffVersion
}

func (m *adminAuthMiddleware) handle(c *gin.Context) {
	auth := c.GetHeader("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		m.handleBearer(c, strings.TrimPrefix(auth, "Bearer "))
		return
	}
	m.handleSession(c)
}

func (m *adminAuthMiddleware) handleBearer(c *gin.Context, token string) {
	if m.kcAuth == nil || !m.kcAuth.Configured() {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "bearer authentication not configured"})
		return
	}
	staff, role, err := m.kcAuth.Authenticate(token)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}
	c.Set(staffContextKey, staff)
	c.Set(staffRoleContextKey, role)
	c.Next()
}

func (m *adminAuthMiddleware) handleSession(c *gin.Context) {
	if m.sessionSvc == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}

	token, err := c.Cookie(m.cookieName)
	if err != nil || token == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}

	sess, err := m.sessionSvc.Get(token)
	if err != nil {
		if errors.Is(err, authservice.ErrSessionNotFound) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "session error"})
		return
	}

	staff, err := m.staffSvc.GetByID(sess.StaffID)
	if err != nil {
		if errors.Is(err, staffservice.ErrStaffNotFound) {
			_ = m.sessionSvc.Delete(token)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve staff"})
		return
	}

	if staff.Version != m.currentStaffVersion() {
		_ = m.sessionSvc.Delete(token)
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}

	if httpx.IsMutatingMethod(c.Request.Method) {
		csrfHeader := c.GetHeader("X-CSRF-Token")
		if csrfHeader == "" || !m.sessionSvc.ValidateCSRF(token, csrfHeader) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "invalid or missing csrf token"})
			return
		}
	}

	c.Set(staffContextKey, staff)
	c.Set(staffRoleContextKey, StaffRole(sess.Role))
	c.Next()
}

// NewOptionalAdminAuthMiddleware returns a Gin middleware that tries to
// authenticate via Bearer JWT or session cookie but never aborts the request.
// If no credentials are found or they are invalid, the request continues as
// anonymous (no staff/role in context).
func NewOptionalAdminAuthMiddleware(cfg AdminAuthConfig) gin.HandlerFunc {
	m := &adminAuthMiddleware{
		sessionSvc:         cfg.SessionService,
		staffSvc:           cfg.StaffService,
		kcAuth:             cfg.KeycloakAuth,
		cookieName:         cfg.CookieName,
		staffVersion:       cfg.StaffVersion,
		staffVersionGetter: cfg.StaffVersionGetter,
	}
	return m.optionalHandle
}

func (m *adminAuthMiddleware) optionalHandle(c *gin.Context) {
	auth := c.GetHeader("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		m.optionalTryBearer(c, strings.TrimPrefix(auth, "Bearer "))
	} else {
		m.optionalTrySession(c)
	}
	c.Next()
}

func (m *adminAuthMiddleware) optionalTryBearer(c *gin.Context, token string) {
	if m.kcAuth == nil || !m.kcAuth.Configured() {
		return
	}
	staff, role, err := m.kcAuth.Authenticate(token)
	if err != nil {
		return
	}
	c.Set(staffContextKey, staff)
	c.Set(staffRoleContextKey, role)
}

func (m *adminAuthMiddleware) optionalTrySession(c *gin.Context) {
	if m.sessionSvc == nil {
		return
	}

	token, err := c.Cookie(m.cookieName)
	if err != nil || token == "" {
		return
	}

	sess, err := m.sessionSvc.Get(token)
	if err != nil {
		return
	}

	staff, err := m.staffSvc.GetByID(sess.StaffID)
	if err != nil {
		return
	}

	if staff.Version != m.currentStaffVersion() {
		_ = m.sessionSvc.Delete(token)
		return
	}

	c.Set(staffContextKey, staff)
	c.Set(staffRoleContextKey, StaffRole(sess.Role))
}
