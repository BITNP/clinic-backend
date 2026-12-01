package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authhandler "clinic-backend/internal/auth/handler"

	"github.com/gin-gonic/gin"
)

func TestInfrastructureChecks(t *testing.T) {
	up := func(context.Context) error { return nil }
	down := func(context.Context) error { return errors.New("private DSN and password") }
	for _, tc := range []struct {
		name                            string
		checks                          InfrastructureChecks
		active                          string
		ready                           bool
		postgres, sqlite, redis, rustfs string
	}{
		{"healthy", InfrastructureChecks{Postgres: up, SQLite: up, Redis: up, RustFS: up}, "postgres", true, "up", "up", "up", "up"},
		{"fallback", InfrastructureChecks{Postgres: down, SQLite: up, Redis: up, RustFS: up}, "sqlite", true, "down", "up", "up", "up"},
		{"blocked", InfrastructureChecks{Postgres: up, SQLite: up, Redis: up, RustFS: up}, "postgres", false, "up", "up", "up", "up"},
		{"active down", InfrastructureChecks{Postgres: down, Redis: down, RustFS: down}, "postgres", true, "down", "not_configured", "down", "down"},
		{"sqlite only", InfrastructureChecks{SQLite: up}, "sqlite", true, "not_configured", "up", "not_configured", "not_configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.checks.DatabaseState = func(context.Context) (string, bool) { return tc.active, tc.ready }
			got := tc.checks.Check(context.Background())
			wantReady := tc.ready && ((tc.active == "postgres" && tc.postgres == "up") || (tc.active == "sqlite" && tc.sqlite == "up"))
			if got.Postgres.Status != tc.postgres || got.SQLite.Status != tc.sqlite || got.Redis.Status != tc.redis || got.RustFS.Status != tc.rustfs || got.DatabaseReady != wantReady {
				t.Fatalf("unexpected report: %+v", got)
			}
			if got.Postgres.InUse != (tc.active == "postgres") || got.SQLite.InUse != (tc.active == "sqlite") || got.Redis.InUse != (tc.checks.Redis != nil) || got.RustFS.InUse != (tc.checks.RustFS != nil) {
				t.Fatalf("unexpected selection: %+v", got)
			}
			body, err := json.Marshal(got)
			if err != nil || strings.Contains(string(body), "password") {
				t.Fatalf("unsafe response: %s %v", body, err)
			}
		})
	}
}

func TestInfrastructureChecksConcurrentAndBounded(t *testing.T) {
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	check := func(ctx context.Context) error {
		arrived <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	checks := InfrastructureChecks{Postgres: check, SQLite: check, Redis: check, RustFS: check}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan InfrastructureStatus, 1)
	go func() { done <- checks.Check(ctx) }()
	for range 4 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("checks did not run concurrently")
		}
	}
	cancel()
	select {
	case got := <-done:
		if got.Postgres.Status != "down" || got.SQLite.Status != "down" || got.Redis.Status != "down" || got.RustFS.Status != "down" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("checks ignored cancellation")
	}
}

func TestInfrastructureRoutesAuthorization(t *testing.T) {
	var calls atomic.Int32
	var authCalls atomic.Int32
	checks := InfrastructureChecks{}.Check
	router := NewRouter(RouterConfig{
		MonitorToken: "test-monitor-token",
		Infrastructure: func() (InfrastructureStatus, bool) {
			calls.Add(1)
			return checks(context.Background()), true
		},
		AdminAuth: func(c *gin.Context) {
			authCalls.Add(1)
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
		path, role, token string
		code              int
	}{
		{"/api/admin/infrastructure", "", "", 401},
		{"/api/admin/infrastructure", "staff", "", 403},
		{"/api/admin/infrastructure", "admin", "", 200},
		{"/api/admin/infrastructure", "superadmin", "", 200},
		{"/api/admin/infrastructure", "", "Bearer test-monitor-token", 401},
		{"/internal/infrastructure", "", "", 401},
		{"/internal/infrastructure", "admin", "Bearer wrong", 401},
		{"/internal/infrastructure", "", "Basic test-monitor-token", 401},
		{"/internal/infrastructure", "", "Bearer test-monitor-token", 200},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("X-Test-Role", tc.role)
		req.Header.Set("Authorization", tc.token)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		if out.Code != tc.code {
			t.Fatalf("%+v: %d %s", tc, out.Code, out.Body)
		}
		if tc.code == 200 && out.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("report may be cached")
		}
	}
	if calls.Load() != 3 || authCalls.Load() != 5 {
		t.Fatalf("check calls=%d admin auth calls=%d", calls.Load(), authCalls.Load())
	}
	request := httptest.NewRequest(http.MethodGet, "/internal/infrastructure", nil)
	request.Header.Set("Authorization", "Bearer test-monitor-token")
	out := httptest.NewRecorder()
	NewRouter(RouterConfig{}).ServeHTTP(out, request)
	if out.Code != 404 {
		t.Fatalf("disabled route: %d", out.Code)
	}
}

func TestInfrastructureInspectionDoesNotSwitchDatabase(t *testing.T) {
	r := openRuntime(t, runtimeFixture(t))
	defer r.Close()
	tx, err := r.raw.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	status, ready := r.manager.Readiness(ctx)
	if ready || status.Active != "postgres" {
		t.Fatalf("busy state: %+v ready=%v", status, ready)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	status, ready = r.manager.Readiness(context.Background())
	if !ready || status.Active != "postgres" {
		t.Fatalf("ready state: %+v ready=%v", status, ready)
	}
	if err := r.primary.Close(); err != nil {
		t.Fatal(err)
	}
	report := r.infrastructureChecks(nil, nil).Check(context.Background())
	if report.Postgres.Status != "down" || report.DatabaseReady || !report.Postgres.InUse || r.manager.Status().Active != "postgres" {
		t.Fatalf("inspection changed state: %+v", report)
	}
}

func TestInfrastructureReportsBlockedRecovery(t *testing.T) {
	r := openRuntime(t, runtimeFixture(t))
	defer r.Close()
	if _, err := r.backup.Exec(`CREATE TRIGGER reject_infrastructure_replay BEFORE INSERT ON clinic_campus BEGIN SELECT RAISE(ABORT,'injected replay error'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec("INSERT INTO clinic_campus(name) VALUES('blocked replay')"); err != nil {
		t.Fatal(err)
	}
	if err := r.manager.Sync(context.Background()); err == nil {
		t.Fatal("expected local replay failure")
	}
	report := r.infrastructureChecks(nil, nil).Check(context.Background())
	if report.Postgres.Status != "up" || report.SQLite.Status != "up" || report.DatabaseReady {
		t.Fatalf("blocked but connected databases: %+v", report)
	}
	if _, err := r.backup.Exec("DROP TRIGGER reject_infrastructure_replay"); err != nil {
		t.Fatal(err)
	}
	if err := r.manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if report := r.infrastructureChecks(nil, nil).Check(context.Background()); !report.DatabaseReady {
		t.Fatalf("recovery not reflected: %+v", report)
	}
}

func TestInfrastructurePhysicalSQLiteAndStorage(t *testing.T) {
	settings := map[string]string{"CLINIC_DB_DRIVER": "sqlite", "CLINIC_DB_DSN": filepath.Join(t.TempDir(), "clinic.db")}
	r := openRuntime(t, settings)
	defer r.Close()
	var fail atomic.Bool
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.Method != http.MethodHead || req.URL.Path != "/test-photos" || !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			t.Error("storage probe must use authenticated HeadBucket")
		}
		if fail.Load() {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	storageSettings := map[string]string{"S3_ENDPOINT": server.URL, "S3_BUCKET": "test-photos", "S3_REGION": "us-east-1", "S3_ACCESS_KEY_ID": "test-access", "S3_SECRET_ACCESS_KEY": "test-secret"}
	storage, err := LoadStorageService(func(key string) string { return storageSettings[key] })
	if err != nil {
		t.Fatal(err)
	}
	report := r.infrastructureChecks(fakeRedisPinger{}, storage).Check(context.Background())
	if report.Postgres.Status != "not_configured" || report.SQLite.Status != "up" || !report.SQLite.InUse || !report.DatabaseReady || report.Redis.Status != "up" || report.RustFS.Status != "up" {
		t.Fatal(report)
	}
	fail.Store(true)
	report = r.infrastructureChecks(fakeRedisPinger{err: errors.New("private credentials")}, storage).Check(context.Background())
	if report.Redis.Status != "down" || report.RustFS.Status != "down" || !report.DatabaseReady || requests.Load() != 2 {
		t.Fatal(report)
	}
}
