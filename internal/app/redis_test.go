package app

import (
	"clinic-backend/internal/database/replica"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

type fakeRedisPinger struct {
	err error
}

func (f fakeRedisPinger) Ping(context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("PONG", f.err)
}

func TestRedisHealthHandlerResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name       string
		pingErr    error
		wantCode   int
		wantStatus string
	}{
		{
			name:       "redis available",
			wantCode:   http.StatusOK,
			wantStatus: "ok",
		},
		{
			name:       "redis unavailable",
			pingErr:    errors.New("redis unavailable"),
			wantCode:   http.StatusServiceUnavailable,
			wantStatus: "unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			router.GET("/healthz", redisHealthHandler(fakeRedisPinger{err: tt.pingErr}))

			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			router.ServeHTTP(recorder, request)

			if recorder.Code != tt.wantCode {
				t.Fatalf("status code = %d, want %d", recorder.Code, tt.wantCode)
			}

			var body map[string]string
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body["status"] != tt.wantStatus {
				t.Errorf("status = %q, want %q", body["status"], tt.wantStatus)
			}
			if _, ok := body["redis"]; ok {
				t.Error("response unexpectedly contains redis status")
			}
			if len(body) != 1 {
				t.Errorf("response fields = %v, want only status", body)
			}
		})
	}
}

func TestReplicationHealthResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct {
		name   string
		active string
		err    error
		code   int
	}{
		{"primary", "postgres", nil, 200},
		{"fallback", "sqlite", nil, 200},
		{"unavailable", "sqlite", errors.New("disk unavailable"), 503},
	} {
		t.Run(test.name, func(t *testing.T) {
			router := gin.New()
			check := DatabaseHealthCheck(func(context.Context) (replica.Status, error) {
				return replica.Status{Active: test.active, Pending: 3}, test.err
			})
			router.GET("/healthz", redisHealthHandler(fakeRedisPinger{}, check))
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest("GET", "/healthz", nil))
			if response.Code != test.code {
				t.Fatal(response.Code, response.Body.String())
			}
			var body struct {
				Status   string         `json:"status"`
				Database replica.Status `json:"database"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Database.Active != test.active || body.Database.Pending != 3 {
				t.Fatal(body)
			}
		})
	}
}
