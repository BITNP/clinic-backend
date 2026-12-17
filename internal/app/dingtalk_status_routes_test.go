package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authhandler "clinic-backend/internal/auth/handler"

	"github.com/gin-gonic/gin"
)

func TestDingTalkStatusRouteAuthorization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := NewRouter(RouterConfig{
		DingTalkStatus: func() DingTalkStatus {
			return DingTalkStatus{
				Enabled: true,
				Token: DingTalkAttempt{
					Status: dingTalkAttemptSuccess,
				},
				Message: DingTalkAttempt{
					Status: dingTalkAttemptFailed,
					Error:  "delivery failed",
				},
			}
		},
		AdminAuth: func(c *gin.Context) {
			role := c.GetHeader("X-Test-Role")
			if role == "" {
				c.AbortWithStatus(http.StatusUnauthorized)
				return
			}
			c.Set("staff_role", authhandler.StaffRole(role))
			c.Next()
		},
	})
	for _, tc := range []struct {
		role string
		code int
	}{
		{"", http.StatusUnauthorized},
		{"staff", http.StatusForbidden},
		{"admin", http.StatusOK},
		{"superadmin", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/admin/dingtalk/status", nil)
		req.Header.Set("X-Test-Role", tc.role)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != tc.code {
			t.Fatalf("role %q: got %d %s, want %d", tc.role, out.Code, out.Body, tc.code)
		}
		if tc.code == http.StatusOK && out.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("dingtalk status response may be cached")
		}
		if tc.code == http.StatusOK && !containsAll(out.Body.String(), `"enabled":true`, `"status":"success"`, `"status":"failed"`, `"error":"delivery failed"`) {
			t.Fatalf("unexpected status body: %s", out.Body)
		}
	}

	unconfigured := NewRouter(RouterConfig{
		AdminAuth: func(c *gin.Context) {
			c.Set("staff_role", authhandler.StaffRole("admin"))
			c.Next()
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/admin/dingtalk/status", nil)
	out := httptest.NewRecorder()
	unconfigured.ServeHTTP(out, req)
	if out.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured route: got %d %s, want 503", out.Code, out.Body)
	}
}

func TestDingTalkTokenAcquireRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	status := DingTalkStatus{
		Enabled: true,
		Token: DingTalkAttempt{
			Status: dingTalkAttemptFailed,
			Error:  "token failed",
		},
	}
	acquireCalls := 0
	router := NewRouter(RouterConfig{
		DingTalkStatus: func() DingTalkStatus { return status },
		DingTalkTokenAcquire: func(context.Context) error {
			acquireCalls++
			return errors.New("token failed")
		},
		AdminAuth: func(c *gin.Context) {
			role := c.GetHeader("X-Test-Role")
			if role == "" {
				c.AbortWithStatus(http.StatusUnauthorized)
				return
			}
			c.Set("staff_role", authhandler.StaffRole(role))
			c.Next()
		},
	})
	for _, tc := range []struct {
		role string
		code int
	}{
		{"", http.StatusUnauthorized},
		{"staff", http.StatusForbidden},
		{"admin", http.StatusForbidden},
		{"superadmin", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/admin/dingtalk/status/token", nil)
		req.Header.Set("X-Test-Role", tc.role)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != tc.code {
			t.Fatalf("role %q: got %d %s, want %d", tc.role, out.Code, out.Body, tc.code)
		}
		if tc.code == http.StatusOK {
			if out.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("token test response may be cached")
			}
			if !containsAll(out.Body.String(), `"status":"failed"`, `"error":"token failed"`) {
				t.Fatalf("unexpected token test body: %s", out.Body)
			}
		}
	}
	if acquireCalls != 1 {
		t.Fatalf("token acquire calls = %d, want 1", acquireCalls)
	}

	for _, tc := range []struct {
		name    string
		acquire func(context.Context) error
		code    int
	}{
		{"disabled", func(context.Context) error { return errDingTalkTokenAcquireDisabled }, http.StatusConflict},
		{"unavailable", func(context.Context) error { return errDingTalkTokenAcquireUnavailable }, http.StatusServiceUnavailable},
		{"not configured", nil, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter(RouterConfig{
				DingTalkStatus:       func() DingTalkStatus { return status },
				DingTalkTokenAcquire: tc.acquire,
				AdminAuth: func(c *gin.Context) {
					c.Set("staff_role", authhandler.StaffRole("superadmin"))
					c.Next()
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/admin/dingtalk/status/token", nil)
			out := httptest.NewRecorder()
			router.ServeHTTP(out, req)
			if out.Code != tc.code {
				t.Fatalf("got %d %s, want %d", out.Code, out.Body, tc.code)
			}
		})
	}
}

func containsAll(value string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}
