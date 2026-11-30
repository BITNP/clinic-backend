package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clinic-backend/internal/announcement"
	authservice "clinic-backend/internal/auth/service"
	"clinic-backend/internal/calendar"
	configservice "clinic-backend/internal/config/service"
	"clinic-backend/internal/database"
	"clinic-backend/internal/journal"
	recordmodel "clinic-backend/internal/record/model"
	recordservice "clinic-backend/internal/record/service"
	roomservice "clinic-backend/internal/room/service"
	schedulingservice "clinic-backend/internal/scheduling/service"
	staffservice "clinic-backend/internal/staff/service"
	taggingservice "clinic-backend/internal/tagging/service"
	"clinic-backend/internal/testutil"
)

func runtimeFixture(t *testing.T) map[string]string {
	t.Helper()
	dsn := os.Getenv("CLINIC_REPLICA_TEST_DSN")
	if dsn == "" {
		t.Skip("set CLINIC_REPLICA_TEST_DSN for PostgreSQL integration tests")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("runtime_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return map[string]string{"CLINIC_DB_DRIVER": "postgres", "CLINIC_DB_DSN": u.String(), "CLINIC_DB_BACKUP_PATH": filepath.Join(t.TempDir(), "backup.db"), "CLINIC_DB_SYNC_INTERVAL": "1h"}
}
func openRuntime(t *testing.T, settings map[string]string) *applicationDatabase {
	t.Helper()
	r, err := openConfiguredDatabase(context.Background(), func(k string) string { return settings[k] })
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func runtimeCount(t *testing.T, db *database.DB, q string, want int, args ...any) {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Fatalf("%s: %d != %d", q, n, want)
	}
}

func TestDatabaseRuntimeStartupFailoverAndRecovery(t *testing.T) {
	settings := runtimeFixture(t)
	r := openRuntime(t, settings)
	raw := r.raw
	config := configservice.NewConfigServiceWithRuntimeSettingsFile(raw, testutil.WriteRuntimeSettingsFile(t, testutil.RuntimeSettingsValues()))
	if err := config.EnsureRuntimeSettingsWithInitialValues(nil); err != nil {
		r.Close()
		t.Fatal(err)
	}
	tags := taggingservice.NewRecordTagService(raw)
	if _, err := tags.SeedDefault(); err != nil {
		r.Close()
		t.Fatal(err)
	}
	if err := tags.SeedCatalog(); err != nil {
		r.Close()
		t.Fatal(err)
	}
	audit := journal.NewService(raw)
	// Exercise a real service transaction, JSONB business history, and direct SQL
	// consumers before taking PostgreSQL offline.
	campus := roomservice.NewCampusService(raw)
	campus.SetJournalService(audit)
	enabled := true
	campusRecord, err := campus.CreateForActor(roomservice.CreateCampusInput{Name: "integration campus", NoShowBanPolicy: &roomservice.NoShowBanPolicyPatch{Enabled: &enabled}}, 1)
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	room, err := roomservice.NewRoomService(raw).Create(roomservice.CreateRoomInput{Name: "test room", Address: "test address", CampusID: campusRecord.ID})
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	day := calendar.DateInLocation(time.Now().Add(48*time.Hour), nil)
	if _, err := schedulingservice.NewServiceDateService(raw, nil).Create(schedulingservice.CreateServiceDateInput{Capacity: 10, RoomID: room.ID, Date: day, StartTime: day.Add(10 * time.Hour), EndTime: day.Add(12 * time.Hour), Title: "test shift"}); err != nil {
		r.Close()
		t.Fatal(err)
	}
	staff, err := staffservice.NewStaffService(raw).GetOrCreateByAccountID("test-account", "test staff", "staff@example.invalid", "")
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	token, _, err := authservice.NewSessionService(raw.DB, time.Hour).Create(staff.ID, "staff", "test-cas")
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	if _, err := announcement.NewAnnouncementService(raw.DB).Create(announcement.CreateAnnouncementInput{Title: "test", Content: "test", Brief: "test", ExpireDate: day}); err != nil {
		r.Close()
		t.Fatal(err)
	}
	if err := r.manager.Sync(context.Background()); err != nil {
		r.Close()
		t.Fatal(err)
	}
	originalDSN := settings["CLINIC_DB_DSN"]
	r.Close()
	settings["CLINIC_DB_DSN"] = "postgres://unused:unused@127.0.0.1:1/unused?connect_timeout=1&sslmode=disable"
	offline := openRuntime(t, settings)
	if offline.manager.Status().Active != "sqlite" {
		offline.Close()
		t.Fatal(offline.manager.Status())
	}
	if _, err := offline.raw.Exec("UPDATE clinic_campus SET name='offline campus' WHERE name='integration campus'"); err != nil {
		offline.Close()
		t.Fatal(err)
	}
	// Sessions and announcements must use the managed handle as well.
	if _, err := authservice.NewSessionService(offline.raw.DB, time.Hour).Get(token); err != nil {
		offline.Close()
		t.Fatal(err)
	}
	if _, err := announcement.NewAnnouncementService(offline.raw.DB).Create(announcement.CreateAnnouncementInput{Title: "offline", Content: "offline", Brief: "offline", ExpireDate: day}); err != nil {
		offline.Close()
		t.Fatal(err)
	}
	tickets := recordservice.NewTicketService(offline.raw, nil)
	tickets.SetDefaultTagID(tags.DefaultID())
	ticket, err := tickets.Create(recordservice.CreateTicketInput{User: "test-customer", Realname: "test customer", PhoneNum: "00000000000", Campus: room.Name, AppointmentTime: day, Description: "test issue", Model: "test model"})
	if err != nil {
		offline.Close()
		t.Fatal(err)
	}
	admin := recordservice.NewAdminRecordService(offline.raw)
	admin.SetJournalService(journal.NewService(offline.raw))
	if _, err := admin.MarkConfirmed(context.Background(), ticket.ID, uint(staff.ID)); err != nil {
		offline.Close()
		t.Fatal(err)
	}
	runtimeCount(t, offline.raw, "SELECT COUNT(*) FROM clinic_record WHERE id=$1 AND status=$2", 1, ticket.ID, recordmodel.RecordStatusConfirmed)
	runtimeCount(t, offline.raw, "SELECT COUNT(*) FROM clinic_campus WHERE name='offline campus'", 1)
	offline.Close()
	settings["CLINIC_DB_DSN"] = originalDSN
	recovered := openRuntime(t, settings)
	defer recovered.Close()
	runtimeCount(t, recovered.raw, "SELECT COUNT(*) FROM clinic_campus WHERE name='offline campus'", 1)
	runtimeCount(t, recovered.raw, "SELECT COUNT(*) FROM clinic_journal_event", 2)
	runtimeCount(t, recovered.raw, "SELECT COUNT(*) FROM clinic_record WHERE id=$1 AND status=$2", 1, ticket.ID, recordmodel.RecordStatusConfirmed)
	if _, err := authservice.NewSessionService(recovered.raw.DB, time.Hour).Get(token); err != nil {
		t.Fatal(err)
	}
	if recovered.manager.Status().Pending != 0 {
		t.Fatal(recovered.manager.Status())
	}
}

func TestDatabaseRuntimeRefusesUninitializedOfflineAndConcurrentOwner(t *testing.T) {
	settings := runtimeFixture(t)
	original := settings["CLINIC_DB_DSN"]
	settings["CLINIC_DB_DSN"] = "postgres://unused:unused@127.0.0.1:1/unused?connect_timeout=1&sslmode=disable"
	if r, err := openConfiguredDatabase(context.Background(), func(k string) string { return settings[k] }); err == nil {
		r.Close()
		t.Fatal("empty offline database accepted")
	}
	settings["CLINIC_DB_DSN"] = original
	r := openRuntime(t, settings)
	defer r.Close()
	if other, err := openConfiguredDatabase(context.Background(), func(k string) string { return settings[k] }); err == nil {
		other.Close()
		t.Fatal("concurrent backup ownership accepted")
	}
}

func TestDatabaseRuntimeConfigurationValidation(t *testing.T) {
	for _, settings := range []map[string]string{
		{"CLINIC_DB_DRIVER": "unknown"},
		{"CLINIC_DB_DRIVER": "sqlite", "CLINIC_DB_BACKUP_PATH": "backup.db"},
		{"CLINIC_DB_OPERATION_TIMEOUT": "0s"},
		{"CLINIC_DB_SYNC_INTERVAL": "garbage"},
	} {
		if r, err := openConfiguredDatabase(context.Background(), func(k string) string { return settings[k] }); err == nil {
			r.Close()
			t.Fatal("invalid settings accepted")
		}
	}
}

func TestRuntimeSettingsReloadAfterUncertainCommit(t *testing.T) {
	settings := runtimeFixture(t)
	r := openRuntime(t, settings)
	defer r.Close()
	config := configservice.NewConfigServiceWithRuntimeSettingsFile(r.raw, testutil.WriteRuntimeSettingsFile(t, testutil.RuntimeSettingsValues()))
	if err := config.EnsureRuntimeSettings(); err != nil {
		t.Fatal(err)
	}
	if err := config.InitializeRuntime(nil); err != nil {
		t.Fatal(err)
	}
	applied := make(chan int, 2)
	config.SetRuntimeApplyHook(func(s configservice.RuntimeSettings) { applied <- s.StaffVersion })
	r.watchRecovery(config.ReloadRuntime)
	if err := r.manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	var id uint
	if err := r.raw.QueryRow("SELECT id FROM clinic_config_item WHERE name='STAFF_VERSION'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	injectMarkerFailure(t, r)
	value := "9"
	if _, err := config.UpdateItem(id, configservice.UpdateItemInput{Value: &value}); !errors.Is(err, database.ErrCommitPending) {
		t.Fatalf("expected uncertain commit: %v", err)
	}

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for config.Current().StaffVersion != 9 {
		select {
		case <-applied:
		case <-deadline.C:
			t.Fatal("recovered settings were not applied")
		}
	}

	if config.Current().StaffVersion != 9 {
		t.Fatal(config.Current().StaffVersion)
	}
	clearMarkerFailure(t, r)
	if err := r.manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	runtimeCount(t, r.raw, "SELECT COUNT(*) FROM clinic_config_item WHERE name='STAFF_VERSION' AND value='9'", 1)
}
