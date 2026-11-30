package app

import (
	"context"
	"testing"
)

func TestDatabaseRuntimeIgnoresObsoleteSchema(t *testing.T) {
	settings := runtimeFixture(t)
	path := settings["CLINIC_DB_BACKUP_PATH"]
	delete(settings, "CLINIC_DB_BACKUP_PATH")
	legacy := openRuntime(t, settings)
	for _, query := range []string{
		`CREATE TABLE clinic_record_tag_prompt(id BIGSERIAL PRIMARY KEY, prompt TEXT NOT NULL)`,
		`INSERT INTO clinic_record_tag_prompt(prompt) VALUES('preserved legacy prompt')`,
		// Reproduce the capture trigger left by a failed first snapshot.
		`CREATE FUNCTION _clinic_capture_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
		`CREATE TRIGGER _clinic_capture_row AFTER INSERT OR UPDATE OR DELETE ON clinic_record_tag_prompt FOR EACH ROW EXECUTE FUNCTION _clinic_capture_row()`,
		`ALTER TABLE clinic_campus ADD COLUMN legacy_note TEXT NOT NULL DEFAULT 'preserved legacy column'`,
		`INSERT INTO clinic_campus(name) VALUES('before backup')`,
	} {
		if _, err := legacy.primary.Exec(query); err != nil {
			legacy.Close()
			t.Fatal(err)
		}
	}
	legacy.Close()
	settings["CLINIC_DB_BACKUP_PATH"] = path
	r := openRuntime(t, settings)
	runtimeCount(t, r.raw, "SELECT COUNT(*) FROM clinic_campus WHERE name='before backup'", 1)
	var count int
	if err := r.primary.QueryRow("SELECT COUNT(*) FROM pg_trigger WHERE tgrelid='clinic_record_tag_prompt'::regclass AND tgname='_clinic_capture_row'").Scan(&count); err != nil || count != 0 {
		r.Close()
		t.Fatalf("obsolete capture trigger was not removed: count=%d err=%v", count, err)
	}
	if err := r.backup.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='clinic_record_tag_prompt'").Scan(&count); err != nil || count != 0 {
		r.Close()
		t.Fatalf("obsolete table should not be replicated: count=%d err=%v", count, err)
	}
	if err := r.backup.QueryRow("SELECT COUNT(*) FROM pragma_table_info('clinic_campus') WHERE name='legacy_note'").Scan(&count); err != nil || count != 0 {
		r.Close()
		t.Fatalf("obsolete column should not be replicated: count=%d err=%v", count, err)
	}
	originalDSN := settings["CLINIC_DB_DSN"]
	r.Close()
	settings["CLINIC_DB_DSN"] = "postgres://unused:unused@127.0.0.1:1/unused?connect_timeout=1&sslmode=disable"
	offline := openRuntime(t, settings)
	if _, err := offline.raw.Exec("INSERT INTO clinic_campus(name) VALUES('offline campus')"); err != nil {
		offline.Close()
		t.Fatal(err)
	}
	offline.Close()
	settings["CLINIC_DB_DSN"] = originalDSN
	recovered := openRuntime(t, settings)
	defer recovered.Close()
	if err := recovered.manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	runtimeCount(t, recovered.raw, "SELECT COUNT(*) FROM clinic_campus WHERE name='offline campus'", 1)
	if err := recovered.primary.QueryRow("SELECT COUNT(*) FROM clinic_record_tag_prompt WHERE prompt='preserved legacy prompt'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy PostgreSQL table changed: count=%d err=%v", count, err)
	}
	if err := recovered.primary.QueryRow("SELECT COUNT(*) FROM clinic_campus WHERE legacy_note='preserved legacy column'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("legacy PostgreSQL column changed: count=%d err=%v", count, err)
	}
}
