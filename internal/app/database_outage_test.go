package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"clinic-backend/internal/announcement"
	llmservice "clinic-backend/internal/llm/service"
	recordservice "clinic-backend/internal/record/service"
	schedulingservice "clinic-backend/internal/scheduling/service"

	"github.com/gin-gonic/gin"
)

// This opt-in test owns its PostgreSQL container. It must never stop the database
// supplied through CLINIC_REPLICA_TEST_DSN, which other tests may be using.
func TestDatabaseRuntimeLiveContainerOutage(t *testing.T) {
	if os.Getenv("CLINIC_REPLICA_CONTAINER_TEST") != "1" {
		t.Skip("set CLINIC_REPLICA_CONTAINER_TEST=1 to test a real PostgreSQL container outage")
	}
	docker := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	// Choose an explicit host port: Docker may reassign an automatically
	// published port when the stopped container starts again.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	container := fmt.Sprintf("clinic-replica-outage-test-%d", time.Now().UnixNano())
	docker("run", "--detach", "--pull=never", "--name", container,
		"--publish", address+":5432", "--env", "POSTGRES_PASSWORD=outage-test",
		"postgres:18-trixie")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if output, err := exec.CommandContext(ctx, "docker", "rm", "--force", container).CombinedOutput(); err != nil {
			t.Errorf("remove test container: %v: %s", err, output)
		}
	})
	dsn := "postgres://postgres:outage-test@" + address + "/postgres?sslmode=disable&connect_timeout=1"
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = admin.PingContext(ctx)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("test PostgreSQL did not become ready: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Setenv("CLINIC_REPLICA_TEST_DSN", dsn)
	settings := runtimeFixture(t)
	settings["CLINIC_DB_SYNC_INTERVAL"] = "100ms"
	r := openRuntime(t, settings)
	defer r.Close()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := announcement.NewAnnouncementHandler(announcement.NewAnnouncementService(r.raw.DB))
	router.GET("/api/announcements", handler.List)
	router.POST("/api/announcements", handler.Create)
	router.GET("/healthz", redisHealthHandler(fakeRedisPinger{}, r.healthCheck()))
	request := func(method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s: status=%d body=%s", method, path, response.Code, response.Body)
		}
		return response.Body.String()
	}
	create := func(title string) {
		t.Helper()
		body := fmt.Sprintf(`{"title":%q,"content":"test","brief":"test","expireDate":%q}`,
			title, time.Now().Add(72*time.Hour).Format("2006-01-02"))
		request(http.MethodPost, "/api/announcements", body, http.StatusCreated)
	}
	assertActive := func(want string) {
		t.Helper()
		body := request(http.MethodGet, "/healthz", "", http.StatusOK)
		var health struct {
			Database struct{ Active string }
		}
		if err := json.Unmarshal([]byte(body), &health); err != nil {
			t.Fatal(err)
		}
		if health.Database.Active != want {
			t.Fatalf("health: %s; want active=%s", body, want)
		}
	}
	create("online")
	assertActive("postgres")
	request(http.MethodGet, "/api/announcements", "", http.StatusOK)

	// Kill real server connections while retaining the same running manager,
	// worker, managed SQL handle, and pooled PostgreSQL connections.
	docker("stop", "--time", "0", container)
	if err := admin.Ping(); err == nil {
		t.Fatal("test PostgreSQL is unexpectedly reachable")
	}
	// An API request, rather than a manual Sync call, must activate fallback.
	if body := request(http.MethodGet, "/api/announcements", "", http.StatusOK); !strings.Contains(body, "online") {
		t.Fatalf("fallback lost online data: %s", body)
	}
	assertActive("sqlite")
	create("offline")
	discovery := schedulingservice.ReminderDiscovery{DB: r.raw, LeadTimes: []time.Duration{time.Hour}}
	delivery := schedulingservice.ReminderDelivery{DB: r.raw}
	if err := discovery.Discover(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := delivery.Claim(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := delivery.Track(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := llmservice.NewManager(r.raw).ListModels(); err != nil {
		t.Fatal(err)
	}
	ticketDiscovery := recordservice.TicketReminderDiscovery{DB: r.raw, LeadTime: time.Hour}
	ticketDelivery := recordservice.TicketReminderDelivery{DB: r.raw}
	if _, err := ticketDiscovery.Discover(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := ticketDelivery.Claim(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if r.manager.Status().Pending == 0 {
		t.Fatal("offline mutation has no pending journal")
	}

	docker("start", container)
	deadline = time.Now().Add(30 * time.Second)
	for r.manager.Status().Active != "postgres" || r.manager.Status().Pending != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("background recovery failed: %+v", r.manager.Status())
		}
		time.Sleep(100 * time.Millisecond)
	}
	assertActive("postgres")
	var count int
	if err := r.primary.QueryRow("SELECT COUNT(*) FROM clinic_announcement WHERE title IN ('online','offline')").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("PostgreSQL recovered %d announcements, want 2", count)
	}
	if body := request(http.MethodGet, "/api/announcements", "", http.StatusOK); !strings.Contains(body, "offline") {
		t.Fatalf("recovered API lost offline data: %s", body)
	}
}
