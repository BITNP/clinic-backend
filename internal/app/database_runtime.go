package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"clinic-backend/internal/database"
	"clinic-backend/internal/database/replica"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

type applicationDatabase struct {
	raw          *database.DB
	primary      *sql.DB
	backup       *sql.DB
	lock         *sql.DB
	manager      *replica.Manager
	cancel       context.CancelFunc
	done         chan struct{}
	recoveryCtx  context.Context
	recoveryDone chan struct{}
}

func openDatabase(ctx context.Context) (*applicationDatabase, error) {
	return openConfiguredDatabase(ctx, os.Getenv)
}

func openConfiguredDatabase(ctx context.Context, getenv func(string) string) (_ *applicationDatabase, resultErr error) {
	driver := getenv("CLINIC_DB_DRIVER")
	if driver == "" {
		driver = "sqlite"
	}
	dsn := getenv("CLINIC_DB_DSN")
	if dsn == "" {
		dsn = "clinic.db"
	}
	path := getenv("CLINIC_DB_BACKUP_PATH")
	if driver != "sqlite" && driver != "postgres" {
		return nil, fmt.Errorf("invalid CLINIC_DB_DRIVER %q", driver)
	}
	if path != "" && driver != "postgres" {
		return nil, errors.New("CLINIC_DB_BACKUP_PATH requires CLINIC_DB_DRIVER=postgres")
	}
	duration := func(key string, defaultValue time.Duration) (time.Duration, error) {
		value := getenv(key)
		if value == "" {
			return defaultValue, nil
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("%s must be a positive duration", key)
		}
		return d, nil
	}
	timeout, err := duration("CLINIC_DB_OPERATION_TIMEOUT", 10*time.Second)
	if err != nil {
		return nil, err
	}
	interval, err := duration("CLINIC_DB_SYNC_INTERVAL", 30*time.Second)
	if err != nil {
		return nil, err
	}
	slowQuery, err := duration("DB_SLOW_QUERY", 500*time.Millisecond)
	if err != nil {
		return nil, err
	}
	startupTimeout, err := duration("CLINIC_DB_STARTUP_TIMEOUT", 2*time.Minute)
	if err != nil {
		return nil, err
	}
	startupCtx, cancelStartup := context.WithTimeout(ctx, startupTimeout)
	defer cancelStartup()
	resource := &applicationDatabase{}
	defer func() {
		if resultErr != nil {
			resource.Close()
		}
	}()
	var dialect gorm.Dialector
	if driver == "postgres" {
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, errors.New("invalid PostgreSQL DSN")
		}
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		cfg.ConnectTimeout = timeout
		if cfg.ConnectTimeout > 5*time.Second {
			cfg.ConnectTimeout = 5 * time.Second
		}
		resource.primary = stdlib.OpenDB(*cfg)
		dialect = postgres.New(postgres.Config{Conn: resource.primary})
	} else {
		dialect = sqlite.Open(dsn)
	}
	gormConfig := func() *gorm.Config {
		return &gorm.Config{DisableAutomaticPing: true, Logger: logger.New(log.New(os.Stdout, "", log.LstdFlags), logger.Config{SlowThreshold: slowQuery, LogLevel: logger.Warn, IgnoreRecordNotFoundError: true, Colorful: false})}
	}
	primary, err := gorm.Open(dialect, gormConfig())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	primary = primary.WithContext(startupCtx)
	if resource.primary == nil {
		resource.primary, err = primary.DB()
		if err != nil {
			return nil, err
		}
	}
	if path == "" {
		if err := migrateDatabase(primary); err != nil {
			return nil, err
		}
		resource.raw = database.Wrap(resource.primary, database.Driver(driver))
		if driver == "postgres" {
			log.Print("database: PostgreSQL only; SQLite failover disabled because CLINIC_DB_BACKUP_PATH is empty")
		} else {
			log.Print("database: SQLite only")
		}
		return resource, nil
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	for _, p := range []string{path, path + ".lock"} {
		file, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, fmt.Errorf("open backup file: %w", err)
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0600); err != nil {
			return nil, err
		}
	}
	// A separate SQLite lock file works across processes and operating systems.
	// Keep its exclusive transaction for the whole process lifetime.
	resource.lock, err = sql.Open("sqlite3", sqliteFileDSN(path+".lock", "_busy_timeout=0"))
	if err != nil {
		return nil, err
	}
	resource.lock.SetMaxOpenConns(1)
	if _, err := resource.lock.ExecContext(startupCtx, "BEGIN EXCLUSIVE"); err != nil {
		return nil, errors.New("backup file is already owned by another backend")
	}
	resource.backup, err = sql.Open("sqlite3", sqliteFileDSN(path, "_journal_mode=WAL&_synchronous=FULL&_foreign_keys=on&_busy_timeout=5000"))
	if err != nil {
		return nil, err
	}
	resource.backup.SetMaxOpenConns(1)
	var integrity string
	if err := resource.backup.QueryRowContext(startupCtx, "PRAGMA quick_check").Scan(&integrity); err != nil {
		return nil, fmt.Errorf("check backup integrity: %w", err)
	}
	if integrity != "ok" {
		return nil, errors.New("SQLite backup failed integrity check")
	}
	signature, err := databaseSignature()
	if err != nil {
		return nil, err
	}
	tables, err := databaseReplicationTables()
	if err != nil {
		return nil, err
	}
	manager, err := replica.New(startupCtx, replica.Config{Primary: resource.primary, Backup: resource.backup, Timeout: timeout, Interval: interval, Signature: signature, Tables: tables})
	if err != nil {
		return nil, err
	}
	resource.manager = manager
	if err := manager.Initialize(startupCtx); err != nil {
		return nil, err
	}
	if manager.Status().Active != "sqlite" {
		if err := resource.primary.PingContext(startupCtx); err != nil {
			return nil, errors.New("PostgreSQL unavailable and no completed backup exists")
		}
		if err := migrateDatabase(primary); err != nil {
			return nil, err
		}
		backup, err := gorm.Open(sqlite.New(sqlite.Config{Conn: resource.backup}), gormConfig())
		if err != nil {
			return nil, err
		}
		if err := migrateDatabase(backup.WithContext(startupCtx)); err != nil {
			return nil, err
		}
	}
	if err := manager.Ready(startupCtx); err != nil {
		return nil, fmt.Errorf("initialize database replication: %w", err)
	}
	resource.raw = database.Wrap(manager.Open(), database.DriverPostgres)
	log.Printf("database: SQLite failover enabled; active=%s backup=%s sync_interval=%s", manager.Status().Active, path, interval)
	workerCtx, cancel := context.WithCancel(ctx)
	resource.cancel = cancel
	resource.recoveryCtx = workerCtx
	resource.done = make(chan struct{})
	go func() { defer close(resource.done); manager.Run(workerCtx) }()
	return resource, nil
}

func sqliteFileDSN(path, options string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	return u.String() + "?" + options
}

// databaseSignature detects incompatible binaries during offline startup. Bump
// the migration version when changing migrations without changing model tags.
func databaseSignature() (string, error) {
	descriptors := []string{"migration-version:1", "replication-schema:models-v1"}
	for _, model := range databaseModels() {
		parsed, err := schema.Parse(model, &sync.Map{}, schema.NamingStrategy{})
		if err != nil {
			return "", err
		}
		descriptors = append(descriptors, parsed.Table)
		for _, f := range parsed.Fields {
			descriptors = append(descriptors, f.DBName+":"+f.FieldType.String()+":"+string(f.StructField.Tag))
		}
	}
	data, err := json.Marshal(descriptors)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// databaseReplicationTables uses exactly the model registry that AutoMigrate
// uses. PostgreSQL may retain obsolete tables and columns from older binaries.
func databaseReplicationTables() (map[string][]string, error) {
	tables := make(map[string][]string)
	for _, model := range databaseModels() {
		parsed, err := schema.Parse(model, &sync.Map{}, schema.NamingStrategy{})
		if err != nil {
			return nil, err
		}
		tables[parsed.Table] = append([]string(nil), parsed.DBNames...)
	}
	return tables, nil
}

func (d *applicationDatabase) Close() {
	if d.cancel != nil {
		d.cancel()
		<-d.done
		if d.recoveryDone != nil {
			<-d.recoveryDone
		}
		d.cancel = nil
	}
	if d.raw != nil && d.raw.DB != d.primary {
		if err := d.raw.Close(); err != nil {
			log.Printf("close managed database: %v", err)
		}
	}
	for _, db := range []*sql.DB{d.primary, d.backup, d.lock} {
		if db != nil {
			if err := db.Close(); err != nil {
				log.Printf("close database: %v", err)
			}
		}
	}
}

func (d *applicationDatabase) healthCheck() DatabaseHealthCheck {
	if d.manager == nil {
		return nil
	}
	return func(ctx context.Context) (replica.Status, error) {
		err := d.raw.PingContext(ctx)
		status := d.manager.Status()
		if err != nil {
			status.Error = "active database unavailable"
		}
		return status, err
	}
}

// watchRecovery refreshes in-memory settings outside the database gate. Config
// mutations acquire their own mutex before SQL; callbacks under the gate would
// reverse that order and deadlock. Close joins this watcher after cancellation.
func (d *applicationDatabase) watchRecovery(reload func(context.Context) error) {
	if d.manager == nil {
		return
	}
	d.recoveryDone = make(chan struct{})

	go func() {
		defer close(d.recoveryDone)
		// Refresh once on startup too: a previous process may have crashed
		// after a durable prepare but before publishing cache invalidations.
		for {
			for {
				if d.recoveryCtx.Err() != nil {
					return
				}
				if err := reload(d.recoveryCtx); err == nil {
					break
				}
				log.Printf("database recovery: derived state reload failed; retrying")
				timer := time.NewTimer(time.Second)
				select {
				case <-d.recoveryCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			select {
			case <-d.recoveryCtx.Done():
				return
			case <-d.manager.Recovered():
			}
		}
	}()
}
