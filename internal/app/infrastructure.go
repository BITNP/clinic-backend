package app

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"time"

	"clinic-backend/internal/database"

	"github.com/gin-gonic/gin"
)

// InfrastructureComponent separates connectivity from current selection.
type InfrastructureComponent struct {
	Status string `json:"status"`
	InUse  bool   `json:"in_use"`
}

// InfrastructureStatus is shared by the admin and machine endpoints.
type InfrastructureStatus struct {
	Postgres      InfrastructureComponent `json:"postgres"`
	SQLite        InfrastructureComponent `json:"sqlite"`
	Redis         InfrastructureComponent `json:"redis"`
	RustFS        InfrastructureComponent `json:"rustfs"`
	DatabaseReady bool                    `json:"database_ready"`
	CheckedAt     time.Time               `json:"checked_at"`
}

// InfrastructureChecks owns read-only checks against physical dependencies.
// Nil checks mean not configured. All callbacks must honor their context.
type InfrastructureChecks struct {
	Postgres, SQLite, Redis, RustFS func(context.Context) error
	DatabaseState                   func(context.Context) (active string, ready bool)
}

// Check gathers independent checks concurrently under one two-second deadline.
func (checks InfrastructureChecks) Check(ctx context.Context) InfrastructureStatus {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result InfrastructureStatus
	var active string
	var ready bool
	var workers sync.WaitGroup
	for _, item := range []struct {
		check func(context.Context) error
		out   *InfrastructureComponent
	}{
		{checks.Postgres, &result.Postgres}, {checks.SQLite, &result.SQLite},
		{checks.Redis, &result.Redis}, {checks.RustFS, &result.RustFS},
	} {
		item.out.Status = "not_configured"
		if item.check == nil {
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			item.out.Status = "down"
			if err := item.check(ctx); err == nil {
				item.out.Status = "up"
			}
		}()
	}
	if checks.DatabaseState != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			active, ready = checks.DatabaseState(ctx)
		}()
	}
	workers.Wait()
	result.CheckedAt = time.Now()
	result.Postgres.InUse = active == "postgres"
	result.SQLite.InUse = active == "sqlite"
	result.Redis.InUse = checks.Redis != nil
	result.RustFS.InUse = checks.RustFS != nil
	result.DatabaseReady = ready && ((result.Postgres.InUse && result.Postgres.Status == "up") ||
		(result.SQLite.InUse && result.SQLite.Status == "up"))
	return result
}

func (d *applicationDatabase) infrastructureChecks(redis redisPinger, storage interface{ Check(context.Context) error }) InfrastructureChecks {
	query := func(db *sql.DB) func(context.Context) error {
		if db == nil {
			return nil
		}
		return func(ctx context.Context) error {
			var one int
			return db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		}
	}
	checks := InfrastructureChecks{}
	if d.manager != nil {
		checks.Postgres, checks.SQLite = query(d.primary), query(d.backup)
		checks.DatabaseState = func(ctx context.Context) (string, bool) {
			status, ready := d.manager.Readiness(ctx)
			return status.Active, ready
		}
	} else {
		active := string(d.raw.Driver)
		if d.raw.Driver == database.DriverPostgres {
			checks.Postgres = query(d.primary)
		} else {
			checks.SQLite = query(d.primary)
		}
		checks.DatabaseState = func(context.Context) (string, bool) { return active, true }
	}
	if redis != nil {
		checks.Redis = func(ctx context.Context) error { return redis.Ping(ctx).Err() }
	}
	if storage != nil {
		checks.RustFS = storage.Check
	}
	return checks
}

// infrastructureHandler serves the last completed probe. It never probes, so a
// client read cannot change the report or bump the infrastructure counter.
func infrastructureHandler(snapshot func() (InfrastructureStatus, bool)) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if snapshot == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "infrastructure checks not configured"})
			return
		}
		status, ready := snapshot()
		if !ready {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "infrastructure checks not ready"})
			return
		}
		c.JSON(http.StatusOK, status)
	}
}

func monitorAuthentication(token string) gin.HandlerFunc {
	token = strings.TrimSpace(token)
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if token == "" {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		scheme, supplied, ok := strings.Cut(c.GetHeader("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) != 1 {
			c.Header("WWW-Authenticate", "Bearer")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}
