// Package replica provides durable, ordered PostgreSQL/SQLite replication under
// a database/sql handle. Only a single application writer is supported.
package replica

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"clinic-backend/internal/database"
)

// Config contains startup-only replication settings. The caller owns both
// physical databases and must keep them open until the managed handle closes.
type Config struct {
	Primary  *sql.DB
	Backup   *sql.DB
	Timeout  time.Duration
	Interval time.Duration
	// Signature identifies the application schema supported by this binary.
	Signature string
	// Tables selects migrated tables and columns. Nil discovers all application
	// tables; callers with a model registry should supply that registry instead.
	Tables map[string][]string
}

type column struct {
	Name     string
	Type     string
	Key      int
	Sequence bool
}
type table struct {
	Name    string
	Columns []column
}
type change struct {
	Table string
	Kind  string
	Body  json.RawMessage
}
type batch struct {
	ID      string
	Changes []change
}

// Status describes replication without exposing SQL, journal contents or secrets.
type Status struct {
	Active  string `json:"active"`
	Pending int64  `json:"pending"`
	Error   string `json:"error,omitempty"`
}

// Manager owns switching and replay. All physical SQL work is serialized by gate;
// a separate mutex lets health reporting read status during recovery.
type Manager struct {
	cfg         Config
	gate        chan struct{}
	wake        chan struct{}
	recovered   chan struct{}
	mu          sync.RWMutex
	status      Status
	tables      []table
	initialized bool
	blocked     bool
	signature   string
	origin      string
}

// New opens journal metadata. Initialize must be called before SQL is exposed.
// Backup must be an on-disk SQLite database using WAL, synchronous=FULL,
// and foreign_keys=ON.
func New(ctx context.Context, cfg Config) (*Manager, error) {
	if cfg.Primary == nil || cfg.Backup == nil {
		return nil, errors.New("replication requires both databases")
	}
	if cfg.Timeout <= 0 || cfg.Interval <= 0 {
		return nil, errors.New("replication timeouts must be positive")
	}
	m := &Manager{cfg: cfg, gate: make(chan struct{}, 1), wake: make(chan struct{}, 1), recovered: make(chan struct{}, 1), status: Status{Active: "starting"}}
	if err := m.localSchema(ctx); err != nil {
		return nil, fmt.Errorf("open replication journal: %w", err)
	}
	var metadata string
	err := cfg.Backup.QueryRowContext(ctx, "SELECT value FROM _clinic_meta WHERE name = 'schema'").Scan(&metadata)
	if err == nil {
		if err := json.Unmarshal([]byte(metadata), &m.tables); err != nil {
			return nil, fmt.Errorf("decode replication schema: %w", err)
		}
		m.initialized = true
		if err := cfg.Backup.QueryRowContext(ctx, "SELECT value FROM _clinic_meta WHERE name='signature'").Scan(&m.signature); err != nil {
			return nil, fmt.Errorf("read snapshot signature: %w", err)
		}
		if err := cfg.Backup.QueryRowContext(ctx, "SELECT value FROM _clinic_meta WHERE name='origin'").Scan(&m.origin); err != nil {
			return nil, fmt.Errorf("read snapshot origin: %w", err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return m, nil
}

func (m *Manager) localSchema(ctx context.Context) error {
	var mode string
	var synchronous int
	if err := m.cfg.Backup.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return err
	}
	if err := m.cfg.Backup.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return err
	}
	var foreignKeys int
	if err := m.cfg.Backup.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		return err
	}
	if foreignKeys != 1 {
		return errors.New("backup requires foreign_keys=ON")
	}
	if mode != "wal" || synchronous != 2 {
		return errors.New("backup requires journal_mode=WAL and synchronous=FULL")
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS _clinic_meta (name TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS _clinic_journal (seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE NOT NULL, payload TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS _clinic_applied (id TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS _clinic_capture (seq INTEGER PRIMARY KEY AUTOINCREMENT, table_name TEXT NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS _clinic_control (id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL)`,
		`INSERT OR IGNORE INTO _clinic_control VALUES (1,0)`,
	} {
		if _, err := m.cfg.Backup.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// Initialized reports whether a complete initial snapshot exists.
func (m *Manager) Initialized() bool { return m.initialized }

// Initialize resolves the existing journal before the caller runs migrations.
// An unavailable primary is allowed only with a previously completed snapshot.
func (m *Manager) Initialize(ctx context.Context) error {
	if !m.initialized {
		return nil
	}
	if err := m.replay(ctx, m.cfg.Backup, false); err != nil {
		return fmt.Errorf("recover backup journal: %w", err)
	}
	if err := m.probe(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if m.signature != m.cfg.Signature {
			return errors.New("backup schema differs from this binary; PostgreSQL is required for migration")
		}
		m.setStatus("sqlite", err)
		return nil
	}
	if err := m.primarySchema(ctx); err != nil {
		return err
	}
	if err := m.checkOrigin(ctx); err != nil {
		return err
	}
	if err := m.replay(ctx, m.cfg.Primary, true); err != nil {
		return fmt.Errorf("recover primary journal: %w", err)
	}
	if err := m.retire(ctx); err != nil {
		return err
	}
	m.setStatus("postgres", nil)
	return nil
}

// Ready installs capture after migration and creates the first snapshot, or
// refreshes it at startup only after all pending changes have been reconciled.
func (m *Manager) Ready(ctx context.Context) error {
	if m.Status().Active == "sqlite" {
		return m.installSQLiteCapture(ctx)
	}
	if err := m.primarySchema(ctx); err != nil {
		return err
	}
	if err := m.checkOrigin(ctx); err != nil {
		return err
	}
	tables, err := describe(ctx, m.cfg.Primary, m.cfg.Tables)
	if err != nil {
		return err
	}
	m.tables = tables
	if err := m.installPostgresCapture(ctx); err != nil {
		return err
	}
	if err := m.snapshot(ctx); err != nil {
		return err
	}
	if err := m.installSQLiteCapture(ctx); err != nil {
		return err
	}
	m.initialized = true
	m.setStatus("postgres", nil)
	return nil
}

func (m *Manager) lock(ctx context.Context) error {
	select {
	case m.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *Manager) unlock() { <-m.gate }
func (m *Manager) setStatus(active string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.Active = active
	// Driver errors can contain row values and DSNs. Expose only a generic state.
	m.status.Error = ""
	if err != nil {
		m.status.Error = "database synchronization unavailable"
	}
}

// Status returns a concurrency-safe snapshot of the last observed state.
func (m *Manager) Status() Status { m.mu.RLock(); defer m.mu.RUnlock(); return m.status }

// Readiness inspects whether operations are admitted without probing a database,
// replaying the journal, or changing the selected database.
func (m *Manager) Readiness(ctx context.Context) (Status, bool) {
	if err := m.lock(ctx); err != nil {
		return m.Status(), false
	}
	defer m.unlock()
	return m.Status(), m.initialized && !m.blocked
}

func (m *Manager) pending(ctx context.Context) error {
	var n int64
	if err := m.cfg.Backup.QueryRowContext(ctx, "SELECT COUNT(*) FROM _clinic_journal").Scan(&n); err != nil {
		return err
	}
	m.mu.Lock()
	m.status.Pending = n
	m.mu.Unlock()
	return nil
}

// Run replicates at Interval and stops when ctx is canceled. Its caller joins it
// before closing either physical database.
func (m *Manager) Run(ctx context.Context) {
	timer := time.NewTicker(m.cfg.Interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			m.runSync(ctx)
		case <-m.wake:
			m.runSync(ctx)
		}
	}
}

func (m *Manager) runSync(ctx context.Context) {
	if err := m.backgroundSync(ctx); err != nil && ctx.Err() == nil {
		log.Printf("database replication: synchronization failed; pending journal retained")
	}
}

// Sync catches up both databases and returns to PostgreSQL only on full success.
func (m *Manager) Sync(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	if err := m.lock(ctx); err != nil {
		return err
	}
	wasBlocked := m.blocked
	defer func() {
		recovered := wasBlocked && !m.blocked
		m.unlock()
		if recovered {
			select {
			case m.recovered <- struct{}{}:
			default:
			}
		}
	}()
	if err := m.replay(ctx, m.cfg.Backup, false); err != nil {
		m.blocked = true
		m.setStatus(m.Status().Active, err)
		return err
	}
	m.blocked = false
	if err := m.probe(ctx); err != nil {
		m.setStatus("sqlite", err)
		return err
	}
	if err := m.checkOrigin(ctx); err != nil {
		m.blocked = true
		m.setStatus("sqlite", err)
		return err
	}
	if err := m.replay(ctx, m.cfg.Primary, true); err != nil {
		m.setStatus("sqlite", err)
		return err
	}
	if err := m.retire(ctx); err != nil {
		m.setStatus(m.Status().Active, err)
		return err
	}
	m.setStatus("postgres", nil)
	return m.pending(ctx)
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// start pins the active database and holds the gate until commit/rollback.
func (m *Manager) start(ctx context.Context, opts *sql.TxOptions) (*transaction, error) {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	if err := m.lock(ctx); err != nil {
		cancel()
		return nil, err
	}
	fail := func(err error) (*transaction, error) { m.unlock(); cancel(); return nil, err }
	if !m.initialized {
		return fail(errors.New("database replication not initialized"))
	}
	if m.blocked {
		return fail(errors.New("replication recovery required before accepting database operations"))
	}
	primary := m.Status().Active == "postgres"
	if primary {
		if err := m.probe(ctx); err != nil {
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
			if err := m.replay(ctx, m.cfg.Backup, false); err != nil {
				m.blocked = true
				return fail(err)
			}
			primary = false
			m.setStatus("sqlite", errors.New("primary unavailable"))
		}
	}
	db := m.cfg.Backup
	if primary {
		db = m.cfg.Primary
	}
	// Capture needs internal writes even when application queries are read-only.
	actual := &sql.TxOptions{}
	if opts != nil {
		actual.Isolation = opts.Isolation
	}
	tx, err := db.BeginTx(ctx, actual)
	if err != nil {
		return fail(err)
	}
	q := "UPDATE _clinic_control SET enabled=1 WHERE id=1"
	if primary {
		q = "SET LOCAL clinic.capture = 'on'"
	}
	if _, err := tx.ExecContext(ctx, q); err != nil {
		rollback(tx)
		return fail(err)
	}
	return &transaction{manager: m, tx: tx, ctx: ctx, cancel: cancel, primary: primary}, nil
}

func rollback(tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		log.Printf("database replication: rollback failed")
	}
}

type transaction struct {
	manager *Manager
	tx      *sql.Tx
	ctx     context.Context
	cancel  context.CancelFunc
	primary bool
	done    bool
}

func (t *transaction) release() { t.done = true; t.cancel(); t.manager.unlock() }
func (t *transaction) Rollback() error {
	if t.done {
		return sql.ErrTxDone
	}
	defer t.release()
	return t.tx.Rollback()
}
func (t *transaction) Commit() error {
	if t.done {
		return sql.ErrTxDone
	}
	defer t.release()
	m := t.manager
	// Surface deferred constraint failures before preparing a durable batch.
	if t.primary {
		if _, err := t.tx.ExecContext(t.ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
			rollback(t.tx)
			return err
		}
	}
	changes, err := captured(t.ctx, t.tx)
	if err != nil {
		rollback(t.tx)
		return err
	}
	if len(changes) == 0 {
		if !t.primary {
			if _, err := t.tx.ExecContext(t.ctx, "UPDATE _clinic_control SET enabled=0 WHERE id=1"); err != nil {
				rollback(t.tx)
				return err
			}
		}
		return t.tx.Commit()
	}
	id, err := newID()
	if err != nil {
		rollback(t.tx)
		return err
	}
	b := batch{ID: id, Changes: changes}
	payload, err := json.Marshal(b)
	if err != nil {
		rollback(t.tx)
		return err
	}
	if t.primary {
		// This durable prepare is intentionally outside the uncommitted PG tx.
		_, err = m.cfg.Backup.ExecContext(t.ctx, "INSERT INTO _clinic_journal(id,payload) VALUES($1,$2)", id, string(payload))
	} else {
		_, err = t.tx.ExecContext(t.ctx, "INSERT INTO _clinic_journal(id,payload) VALUES($1,$2)", id, string(payload))
	}
	if err != nil {
		rollback(t.tx)
		// A local I/O error can also mean the prepare committed but its
		// acknowledgement was lost. Reconcile before allowing later writes.
		m.blocked = true
		m.wakeSync()
		m.setStatus(m.Status().Active, err)
		return fmt.Errorf("%w: persist replication journal: %w", database.ErrCommitPending, err)
	}
	if _, err = t.tx.ExecContext(t.ctx, "INSERT INTO _clinic_applied(id) VALUES($1)", id); err == nil {
		_, err = t.tx.ExecContext(t.ctx, "DELETE FROM _clinic_capture")
	}
	if err == nil && !t.primary {
		_, err = t.tx.ExecContext(t.ctx, "UPDATE _clinic_control SET enabled=0 WHERE id=1")
	}
	if err == nil {
		err = t.tx.Commit()
	} else {
		rollback(t.tx)
	}
	if err != nil {
		// No subsequent operation may overtake a prepared, uncertain transaction.
		m.blocked = true
		m.wakeSync()
		m.setStatus(m.Status().Active, err)
		err = fmt.Errorf("%w: %w", database.ErrCommitPending, err)
	}
	if err == nil {
		m.mu.Lock()
		m.status.Pending++
		m.mu.Unlock()
	}
	return err
}

// probe reserves most of the operation deadline for local catchup and failover.
func (m *Manager) probe(ctx context.Context) error {
	timeout := m.cfg.Timeout / 4
	if timeout > time.Second {
		timeout = time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return m.cfg.Primary.PingContext(probeCtx)
}

func (m *Manager) checkOrigin(ctx context.Context) error {
	var origin string
	if err := m.cfg.Primary.QueryRowContext(ctx, "SELECT id FROM _clinic_identity WHERE singleton=1").Scan(&origin); err != nil {
		return err
	}
	if m.origin != "" && m.origin != origin {
		return errors.New("PostgreSQL identity differs from the initialized backup")
	}
	m.origin = origin
	return nil
}

func (m *Manager) wakeSync() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// backgroundSync gives queued application operations a turn between batches.
// The final Sync drains any tail and switches under the same transaction gate.
func (m *Manager) backgroundSync(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	for {
		if err := m.lock(ctx); err != nil {
			return err
		}
		var payload string
		err := m.cfg.Backup.QueryRowContext(ctx, "SELECT payload FROM _clinic_journal ORDER BY seq LIMIT 1").Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) {
			m.unlock()
			return m.Sync(ctx)
		}
		if err == nil {
			var b batch
			err = json.Unmarshal([]byte(payload), &b)
			if err == nil {
				err = m.apply(ctx, m.cfg.Backup, false, b)
			}
			if err == nil {
				err = m.probe(ctx)
			}
			if err == nil {
				err = m.checkOrigin(ctx)
			}
			if err == nil {
				err = m.apply(ctx, m.cfg.Primary, true, b)
			}
			if err == nil {
				err = m.retireBatch(ctx, b.ID)
			}
		}
		m.unlock()
		if err != nil {
			// Catch up the complete local tail before a change of active DB.
			return m.Sync(ctx)
		}
	}
}

// Recovered signals when an uncertain transaction has been reconciled and
// managed database operations are available again. Notifications are coalesced.
// Consumers must reload derived state; they must not repeat external effects.
func (m *Manager) Recovered() <-chan struct{} { return m.recovered }
