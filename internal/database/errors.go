package database

import (
	"errors"
	"strings"
)

// ErrCommitPending indicates an uncertain write whose durable journal may be
// completed during recovery. Callers must preserve external objects referenced
// by that write and reconcile state before retrying the business operation.
var ErrCommitPending = errors.New("database commit pending recovery")

// IsUniqueViolation detects unique-constraint violations across the supported drivers
// (Postgres code "23505" / message "unique constraint"; SQLite "UNIQUE constraint failed").
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "23505") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(strings.ToLower(msg), "unique constraint")
}
