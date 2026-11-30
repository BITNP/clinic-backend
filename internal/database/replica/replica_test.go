package replica

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"clinic-backend/internal/database"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"
)

func fixture(t *testing.T) (*Manager, *sql.DB, *sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("CLINIC_REPLICA_TEST_DSN")
	if dsn == "" {
		t.Skip("set CLINIC_REPLICA_TEST_DSN to a disposable PostgreSQL database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	schema := "replica_" + id
	if _, err := admin.Exec("CREATE SCHEMA " + quote(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + quote(schema) + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("default_query_exec_mode", "simple_protocol")
	u.RawQuery = q.Encode()
	dsn = u.String()
	pg, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	for _, q := range []string{
		`CREATE TABLE clinic_parent(id BIGSERIAL PRIMARY KEY,name TEXT NOT NULL UNIQUE,enabled BOOLEAN NOT NULL DEFAULT TRUE,day DATE NOT NULL DEFAULT '2026-01-01',at TIMESTAMPTZ NOT NULL DEFAULT NOW(),details JSONB NOT NULL DEFAULT '{}')`,
		`CREATE TABLE clinic_child(parent_id BIGINT NOT NULL REFERENCES clinic_parent(id) ON DELETE CASCADE,number INTEGER NOT NULL,body TEXT,PRIMARY KEY(parent_id,number))`,
		`INSERT INTO clinic_parent(name) VALUES('initial')`,
		`INSERT INTO clinic_child VALUES(1,1,'initial child')`,
	} {
		if _, err := pg.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	backup, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "backup.db")+"?_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	backup.SetMaxOpenConns(1)
	t.Cleanup(func() { backup.Close() })
	for _, q := range []string{
		`CREATE TABLE clinic_parent(id INTEGER PRIMARY KEY AUTOINCREMENT,name TEXT NOT NULL UNIQUE,enabled BOOLEAN NOT NULL DEFAULT TRUE,day DATE NOT NULL DEFAULT '2026-01-01',at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,details JSONB NOT NULL DEFAULT '{}')`,
		`CREATE TABLE clinic_child(parent_id BIGINT NOT NULL REFERENCES clinic_parent(id) ON DELETE CASCADE,number INTEGER NOT NULL,body TEXT,PRIMARY KEY(parent_id,number))`,
	} {
		if _, err := backup.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	m, err := New(context.Background(), Config{Primary: pg, Backup: backup, Timeout: 5 * time.Second, Interval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	managed := m.Open()
	t.Cleanup(func() { managed.Close() })
	return m, managed, backup, dsn
}

func requireCount(t *testing.T, db *sql.DB, q string, want int, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(q, args...).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s: got %d want %d", q, got, want)
	}
}
func syncOK(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDescribeSelectedSchema(t *testing.T) {
	m, _, _, _ := fixture(t)
	if _, err := m.cfg.Primary.Exec("CREATE TABLE clinic_retired_cache(value TEXT)"); err != nil {
		t.Fatal(err)
	}
	tables, err := describe(context.Background(), m.cfg.Primary, map[string][]string{
		"clinic_parent": {"id", "name"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 1 || tables[0].Name != "clinic_parent" || len(tables[0].Columns) != 2 {
		t.Fatalf("selected schema: %+v", tables)
	}
	for _, tc := range []struct {
		name     string
		selected map[string][]string
		want     string
	}{
		{"missing table", map[string][]string{"clinic_parent": {"id"}, "clinic_missing": {"id"}}, "migrated table clinic_missing missing"},
		{"missing column", map[string][]string{"clinic_parent": {"id", "missing"}}, "migrated column clinic_parent.missing missing"},
		{"excluded key", map[string][]string{"clinic_parent": {"name"}}, "unmanaged primary key column id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := describe(context.Background(), m.cfg.Primary, tc.selected); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("describe: %v; want %s", err, tc.want)
			}
		})
	}
}
func primaryDown(t *testing.T, m *Manager) func() {
	t.Helper()
	original := m.cfg.Primary
	down, err := sql.Open("pgx", "postgres://unused:unused@127.0.0.1:1/unused?connect_timeout=1&sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.Primary = down
	return func() { m.cfg.Primary = original; down.Close() }
}

func TestReplicationLifecycle(t *testing.T) {
	m, db, backup, _ := fixture(t)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent", 1)
	var id int
	if err := db.QueryRow("INSERT INTO clinic_parent(name,day) VALUES($1,$2) RETURNING id", "online", time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 1)
	syncOK(t, m)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent WHERE id=$1 AND name='online'", 1, id)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 0)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent WHERE day=$1", 1, time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC))
	restore := primaryDown(t, m)
	if _, err := db.Exec("UPDATE clinic_parent SET name='offline',enabled=FALSE WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if m.Status().Active != "sqlite" {
		t.Fatal(m.Status())
	}
	var offlineID int
	if err := db.QueryRow("INSERT INTO clinic_parent(name) VALUES('offline insert') RETURNING id").Scan(&offlineID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO clinic_child VALUES($1,1,'offline child')", offlineID); err != nil {
		t.Fatal(err)
	}
	restore()
	syncOK(t, m)
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE id=$1 AND name='offline' AND NOT enabled", 1, id)
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_child WHERE parent_id=$1", 1, offlineID)
	if m.Status().Active != "postgres" || m.Status().Pending != 0 {
		t.Fatal(m.Status())
	}
	var nextID int
	if err := db.QueryRow("INSERT INTO clinic_parent(name) VALUES('after recovery') RETURNING id").Scan(&nextID); err != nil {
		t.Fatal(err)
	}
	if nextID <= offlineID {
		t.Fatalf("sequence not advanced: %d <= %d", nextID, offlineID)
	}
	if _, err := db.Exec("DELETE FROM clinic_parent WHERE id=$1", offlineID); err != nil {
		t.Fatal(err)
	}
	syncOK(t, m)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_child WHERE parent_id=$1", 0, offlineID)
}

func TestCatchupBeforeFailoverAndRollback(t *testing.T) {
	m, db, backup, _ := fixture(t)
	if _, err := db.Exec("UPDATE clinic_parent SET name='unsynchronized' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO clinic_parent(name) VALUES('rollback')"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO clinic_parent(name) VALUES('unsynchronized')"); err == nil {
		t.Fatal("expected unique constraint failure")
	}
	if m.Status().Active != "postgres" {
		t.Fatal("constraint error caused failover")
	}
	restore := primaryDown(t, m)
	defer restore()
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='unsynchronized'", 1)
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='rollback'", 0)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 1)
}

func TestDurablePrepareBeforePrimaryCommit(t *testing.T) {
	m, db, backup, _ := fixture(t)
	tx, err := m.start(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.tx.Exec("UPDATE clinic_parent SET name='prepared' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	changes, err := captured(context.Background(), tx.tx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	b := batch{ID: id, Changes: changes}
	payload, _ := json.Marshal(b)
	if _, err := backup.Exec("INSERT INTO _clinic_journal(id,payload) VALUES($1,$2)", id, string(payload)); err != nil {
		t.Fatal(err)
	}
	// Crash after durable prepare but before PostgreSQL commit: source rolls back.
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE name='prepared'", 0)
	syncOK(t, m)
	syncOK(t, m)
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='prepared'", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 0)
}

func TestRestartWithOfflineJournalAndDuplicateReplay(t *testing.T) {
	m, db, backup, _ := fixture(t)
	restore := primaryDown(t, m)
	if _, err := db.Exec("UPDATE clinic_child SET body='offline' WHERE parent_id=1 AND number=1"); err != nil {
		t.Fatal(err)
	}
	cfg := m.cfg
	restarted, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if restarted.Status().Active != "sqlite" {
		t.Fatal(restarted.Status())
	}
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_child WHERE body='offline'", 1)
	restore()
	restarted.cfg.Primary = m.cfg.Primary
	// Commit at destination, lose the local acknowledgement, and restart again.
	if err := restarted.replay(context.Background(), restarted.cfg.Primary, true); err != nil {
		t.Fatal(err)
	}
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 1)
	final, err := New(context.Background(), restarted.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := final.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := final.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireCount(t, final.cfg.Primary, "SELECT COUNT(*) FROM clinic_child WHERE body='offline'", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 0)
}

func TestConcurrentTransactionsAndBufferedReturning(t *testing.T) {
	m, db, backup, _ := fixture(t)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tx, err := db.Begin()
			if err != nil {
				t.Error(err)
				return
			}
			defer tx.Rollback()
			rows, err := tx.Query("INSERT INTO clinic_parent(name) VALUES($1) RETURNING id", fmt.Sprintf("parallel-%d", i))
			if err != nil {
				t.Error(err)
				return
			}
			for rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					t.Error(err)
					return
				}
				if _, err := tx.Exec("INSERT INTO clinic_child VALUES($1,1,'nested')", id); err != nil {
					t.Error(err)
					return
				}
			}
			if err := rows.Close(); err != nil {
				t.Error(err)
				return
			}
			if err := tx.Commit(); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	syncOK(t, m)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_child", 13)
}

func TestReplayFailureRetainsJournalAndStopsFallback(t *testing.T) {
	m, db, backup, _ := fixture(t)
	if _, err := db.Exec("INSERT INTO clinic_parent(name) VALUES('pending')"); err != nil {
		t.Fatal(err)
	}
	// Simulate a local constraint problem. A partial batch must never be exposed.
	if _, err := backup.Exec(`CREATE TRIGGER reject_replay BEFORE INSERT ON clinic_parent WHEN NEW.name='pending' BEGIN SELECT RAISE(ABORT,'test fault'); END`); err != nil {
		t.Fatal(err)
	}
	restore := primaryDown(t, m)
	if _, err := db.Exec("UPDATE clinic_parent SET name='unsafe' WHERE id=1"); err == nil {
		t.Fatal("expected failover to stop on replay failure")
	}
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent WHERE name='pending'", 0)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 1)
	if _, err := backup.Exec("DROP TRIGGER reject_replay"); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(context.Background()); err == nil {
		t.Fatal("primary remains unavailable")
	}
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='pending'", 1)
	restore()
	syncOK(t, m)
}

func TestJournalFailurePreventsPrimaryCommit(t *testing.T) {
	m, db, backup, _ := fixture(t)
	if _, err := backup.Exec(`CREATE TRIGGER reject_journal BEFORE INSERT ON _clinic_journal BEGIN SELECT RAISE(ABORT,'disk fault'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE clinic_parent SET name='must not commit' WHERE id=1"); err == nil {
		t.Fatal("expected journal failure")
	}
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE name='initial'", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 0)
}

func TestTimestampAndJSONConversion(t *testing.T) {
	cases := []string{"2026-01-02T03:04:05.123456+08:00", "2026-01-02 03:04:05+00:00", "0001-01-01T00:00:00", "2026-01-02"}
	for _, s := range cases {
		if _, err := parseTime(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	if _, err := parseTime("bad"); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
	if got := backupSQL("SELECT * FROM clinic_parent FOR UPDATE SKIP LOCKED"); strings.Contains(got, "FOR UPDATE") {
		t.Fatal(got)
	}
}

func TestFailedSnapshotKeepsCompletedBackup(t *testing.T) {
	m, _, backup, _ := fixture(t)
	if _, err := m.cfg.Primary.Exec("UPDATE clinic_parent SET name='snapshot update' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Exec(`CREATE TRIGGER reject_snapshot BEFORE INSERT ON clinic_parent WHEN NEW.name='snapshot update' BEGIN SELECT RAISE(ABORT,'test snapshot fault'); END`); err != nil {
		t.Fatal(err)
	}
	if err := m.snapshot(context.Background()); err == nil {
		t.Fatal("expected snapshot failure")
	}
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent WHERE name='initial'", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_child", 1)
	var metadata string
	if err := backup.QueryRow("SELECT value FROM _clinic_meta WHERE name='schema'").Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	if metadata == "" {
		t.Fatal("completed metadata lost")
	}
}

func TestSnapshotPreservesDeletedIDHighWatermark(t *testing.T) {
	m, db, _, _ := fixture(t)
	if _, err := db.Exec("INSERT INTO clinic_parent(name) VALUES('deleted')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM clinic_parent WHERE name='deleted'"); err != nil {
		t.Fatal(err)
	}
	syncOK(t, m)
	if err := m.snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	restore := primaryDown(t, m)
	defer restore()
	var id int
	if err := db.QueryRow("INSERT INTO clinic_parent(name) VALUES('after deleted') RETURNING id").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id <= 2 {
		t.Fatalf("deleted primary ID reused: %d", id)
	}
}

func TestOfflineSchemaMismatchAndWrongPrimaryAreRejected(t *testing.T) {
	m, _, _, _ := fixture(t)
	restore := primaryDown(t, m)
	cfg := m.cfg
	cfg.Signature = "new-schema"
	restarted, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Initialize(context.Background()); err == nil {
		t.Fatal("incompatible offline startup accepted")
	}
	restore()
	if _, err := m.cfg.Primary.Exec("UPDATE _clinic_identity SET id='another-database'"); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(context.Background()); err == nil {
		t.Fatal("different primary accepted")
	}
}

func TestCanceledRequestDoesNotSwitchDatabase(t *testing.T) {
	m, db, _, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := db.ExecContext(ctx, "UPDATE clinic_parent SET name='canceled' WHERE id=1"); err == nil {
		t.Fatal("canceled request succeeded")
	}
	if m.Status().Active != "postgres" {
		t.Fatal(m.Status())
	}
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='initial'", 1)
}

func TestPendingCommitErrorAndRecoverySignal(t *testing.T) {
	m, db, backup, _ := fixture(t)
	if _, err := m.cfg.Primary.Exec(`CREATE FUNCTION reject_marker() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected marker fault'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.cfg.Primary.Exec(`CREATE TRIGGER reject_marker BEFORE INSERT ON _clinic_applied FOR EACH ROW EXECUTE FUNCTION reject_marker()`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE clinic_parent SET name='uncertain' WHERE id=1"); !errors.Is(err, database.ErrCommitPending) {
		t.Fatalf("expected pending commit error, got %v", err)
	}
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE name='initial'", 1)
	requireCount(t, backup, "SELECT COUNT(*) FROM _clinic_journal", 1)
	if err := m.Sync(context.Background()); err == nil {
		t.Fatal("primary marker fault remains")
	}
	requireCount(t, db, "SELECT COUNT(*) FROM clinic_parent WHERE name='uncertain'", 1)
	select {
	case <-m.Recovered():
	default:
		t.Fatal("no recovery notification")
	}
	if _, err := m.cfg.Primary.Exec("DROP TRIGGER reject_marker ON _clinic_applied"); err != nil {
		t.Fatal(err)
	}
	syncOK(t, m)
	requireCount(t, m.cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE name='uncertain'", 1)
}

func TestBackgroundReplicationDuringConcurrentWrites(t *testing.T) {
	m, db, backup, _ := fixture(t)
	m.cfg.Interval = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := db.Exec("INSERT INTO clinic_parent(name) VALUES($1)", fmt.Sprintf("background-%d", i)); err != nil {
				t.Error(err)
			}
			_ = m.Status()
		}(i)
	}
	wg.Wait()
	cancel()
	<-done
	syncOK(t, m)
	requireCount(t, backup, "SELECT COUNT(*) FROM clinic_parent", 21)
	if m.Status().Pending != 0 {
		t.Fatal(m.Status())
	}
}

func TestProcessCrashAfterDurablePrepare(t *testing.T) {
	if os.Getenv("CLINIC_REPLICA_CRASH_CHILD") == "1" {
		pg, err := sql.Open("pgx", os.Getenv("CLINIC_REPLICA_CRASH_DSN"))
		if err != nil {
			t.Fatal(err)
		}
		backup, err := sql.Open("sqlite3", os.Getenv("CLINIC_REPLICA_CRASH_PATH")+"?_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
		if err != nil {
			t.Fatal(err)
		}
		backup.SetMaxOpenConns(1)
		m, err := New(context.Background(), Config{Primary: pg, Backup: backup, Timeout: 5 * time.Second, Interval: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Initialize(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := m.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		tx, err := m.start(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.tx.Exec("UPDATE clinic_parent SET name='process crash' WHERE id=1"); err != nil {
			t.Fatal(err)
		}
		changes, err := captured(context.Background(), tx.tx)
		if err != nil {
			t.Fatal(err)
		}
		id, err := newID()
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(batch{ID: id, Changes: changes})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backup.Exec("INSERT INTO _clinic_journal(id,payload) VALUES($1,$2)", id, string(payload)); err != nil {
			t.Fatal(err)
		}
		// Exit without any deferred rollback/close: the journal must survive, while
		// PostgreSQL aborts the disconnected, uncommitted source transaction.
		os.Exit(73)
	}
	m, _, backup, dsn := fixture(t)
	var seq int
	var name, path string
	if err := backup.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := backup.Close(); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestProcessCrashAfterDurablePrepare$")
	cmd.Env = append(os.Environ(), "CLINIC_REPLICA_CRASH_CHILD=1", "CLINIC_REPLICA_CRASH_DSN="+dsn, "CLINIC_REPLICA_CRASH_PATH="+path)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 73 {
		t.Fatalf("child exit: %v: %s", err, output)
	}
	reopened, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.SetMaxOpenConns(1)
	cfg := m.cfg
	cfg.Backup = reopened
	recovered, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := recovered.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireCount(t, cfg.Primary, "SELECT COUNT(*) FROM clinic_parent WHERE name='process crash'", 1)
	requireCount(t, reopened, "SELECT COUNT(*) FROM clinic_parent WHERE name='process crash'", 1)
	requireCount(t, reopened, "SELECT COUNT(*) FROM _clinic_journal", 0)
}

func TestFallbackPlaceholderPositionsAndQuotedSQL(t *testing.T) {
	m, db, _, _ := fixture(t)
	restore := primaryDown(t, m)
	defer restore()
	var second, first int
	var literal string
	if err := db.QueryRow("SELECT $2,$1,'$1 FOR UPDATE'", 11, 22).Scan(&second, &first, &literal); err != nil {
		t.Fatal(err)
	}
	if second != 22 || first != 11 || literal != "$1 FOR UPDATE" {
		t.Fatal(second, first, literal)
	}
	if got := backupSQL("SELECT $2, $1 -- $3 FOR UPDATE\n/* $4 FOR UPDATE */"); got != "SELECT ?2, ?1 -- $3 FOR UPDATE\n/* $4 FOR UPDATE */" {
		t.Fatal(got)
	}
}
