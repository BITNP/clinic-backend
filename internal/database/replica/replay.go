package replica

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func (m *Manager) replay(ctx context.Context, db *sql.DB, primary bool) error {
	// Fetch one batch at a time: bounded memory and no SQLite read cursor held
	// across a replay transaction. Stop at the first failed batch.
	var after int64
	for {
		var seq int64
		var payload string
		err := m.cfg.Backup.QueryRowContext(ctx, "SELECT seq,payload FROM _clinic_journal WHERE seq>$1 ORDER BY seq LIMIT 1", after).Scan(&seq, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return m.pending(ctx)
		}
		if err != nil {
			return err
		}
		var b batch
		if err := json.Unmarshal([]byte(payload), &b); err != nil {
			return fmt.Errorf("decode replication batch: %w", err)
		}
		if err := m.apply(ctx, db, primary, b); err != nil {
			return fmt.Errorf("replay replication batch: %w", err)
		}
		after = seq
	}
}

func (m *Manager) apply(ctx context.Context, db *sql.DB, primary bool, b batch) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var exists int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM _clinic_applied WHERE id=$1", b.ID).Scan(&exists)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if primary {
		if _, err := tx.ExecContext(ctx, "SET LOCAL clinic.capture = 'off'"); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, "UPDATE _clinic_control SET enabled=0 WHERE id=1"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
			return err
		}
	}
	for _, c := range b.Changes {
		var schema *table
		for i := range m.tables {
			if m.tables[i].Name == c.Table {
				schema = &m.tables[i]
				break
			}
		}
		if schema == nil {
			return fmt.Errorf("unknown replicated table %s", c.Table)
		}
		if err := applyChange(ctx, tx, primary, *schema, c); err != nil {
			return err
		}
	}
	if primary {
		if err := m.advanceSequences(ctx, tx, b.Changes); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO _clinic_applied(id) VALUES($1)", b.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func applyChange(ctx context.Context, tx *sql.Tx, primary bool, t table, c change) error {
	var row map[string]any
	decoder := json.NewDecoder(bytes.NewReader(c.Body))
	decoder.UseNumber()
	if err := decoder.Decode(&row); err != nil {
		return err
	}
	var names, keys, updates, predicates, params []string
	var values, keyValues []any
	for _, col := range t.Columns {
		v, ok := row[col.Name]
		if !ok {
			return fmt.Errorf("replication row missing %s.%s", t.Name, col.Name)
		}
		converted, err := convert(v, col.Type, primary)
		if err != nil {
			return fmt.Errorf("convert %s.%s: %w", t.Name, col.Name, err)
		}
		values = append(values, converted)
		names = append(names, quote(col.Name))
		params = append(params, fmt.Sprintf("$%d", len(values)))
		if col.Key > 0 {
			keys = append(keys, quote(col.Name))
			keyValues = append(keyValues, converted)
			predicates = append(predicates, fmt.Sprintf("%s=$%d", quote(col.Name), len(keyValues)))
		} else {
			updates = append(updates, quote(col.Name)+"=excluded."+quote(col.Name))
		}
	}
	switch c.Kind {
	case "DELETE":
		_, err := tx.ExecContext(ctx, "DELETE FROM "+quote(t.Name)+" WHERE "+strings.Join(predicates, " AND "), keyValues...)
		return err
	case "INSERT", "UPDATE":
		action := "DO NOTHING"
		if len(updates) > 0 {
			action = "DO UPDATE SET " + strings.Join(updates, ",")
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO "+quote(t.Name)+" ("+strings.Join(names, ",")+") VALUES ("+strings.Join(params, ",")+") ON CONFLICT ("+strings.Join(keys, ",")+") "+action, values...)
		return err
	default:
		return fmt.Errorf("unsupported replication operation %q", c.Kind)
	}
}

func convert(v any, typ string, primary bool) (any, error) {
	if v == nil {
		return nil, nil
	}
	if typ == "boolean" {
		switch b := v.(type) {
		case bool:
			return b, nil
		case json.Number:
			n, err := b.Int64()
			return n != 0, err
		}
	}
	if typ == "jsonb" || typ == "json" {
		if s, ok := v.(string); ok {
			return s, nil
		}
		raw, err := json.Marshal(v)
		return string(raw), err
	}
	if n, ok := v.(json.Number); ok {
		if strings.Contains(typ, "int") {
			return n.Int64()
		}
		return strconv.ParseFloat(n.String(), 64)
	}
	if s, ok := v.(string); ok && (typ == "date" || strings.HasPrefix(typ, "timestamp")) {
		parsed, err := parseTime(s)
		if err != nil {
			return nil, err
		}
		if typ == "date" {
			if !primary {
				return parsed, nil
			}
			return parsed.Format("2006-01-02"), nil
		}
		// Bind time.Time in SQLite so date equality and time comparisons use the
		// same representation as values written by the normal SQLite driver.
		if !primary {
			return parsed.UTC(), nil
		}
		if strings.Contains(typ, "without time zone") {
			return parsed.Format("2006-01-02 15:04:05.999999"), nil
		}
		return parsed.Format(time.RFC3339Nano), nil
	}
	return v, nil
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid replicated timestamp")
}

func (m *Manager) advanceSequences(ctx context.Context, tx *sql.Tx, changes []change) error {
	for _, t := range m.tables {
		for _, c := range t.Columns {
			if c.Sequence {
				var high int64
				for _, change := range changes {
					if change.Table != t.Name {
						continue
					}
					var row map[string]json.RawMessage
					if err := json.Unmarshal(change.Body, &row); err != nil {
						return err
					}
					var n int64
					if err := json.Unmarshal(row[c.Name], &n); err != nil {
						return err
					}
					if n > high {
						high = n
					}
				}
				// Never lower a sequence: rolled-back PostgreSQL inserts consume IDs too.
				q := "SELECT setval(pg_get_serial_sequence($1,$2),GREATEST($3::bigint+1,(SELECT COALESCE(MAX(" + quote(c.Name) + "),0)+1 FROM " + quote(t.Name) + "),nextval(pg_get_serial_sequence($1,$2))),false)"
				if _, err := tx.ExecContext(ctx, q, t.Name, c.Name, high); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (m *Manager) retire(ctx context.Context) error {
	// Both markers must exist before local journal removal. A lost acknowledgement
	// retains the batch; subsequent replay checks the marker in the target tx.
	for {
		var id string
		err := m.cfg.Backup.QueryRowContext(ctx, `SELECT j.id FROM _clinic_journal j JOIN _clinic_applied a ON a.id=j.id ORDER BY j.seq LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if err := m.retireBatch(ctx, id); err != nil {
			return err
		}
	}
	// Markers left by a crash after local retirement are safe to remove only when
	// no pending journals exist. Under gate, no new prepare can race this cleanup.
	var n int64
	if err := m.cfg.Backup.QueryRowContext(ctx, "SELECT COUNT(*) FROM _clinic_journal").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := m.cfg.Primary.ExecContext(ctx, "DELETE FROM _clinic_applied"); err != nil {
			return err
		}
	}
	return m.pending(ctx)
}

func (m *Manager) retireBatch(ctx context.Context, id string) error {
	var applied int
	if err := m.cfg.Primary.QueryRowContext(ctx, "SELECT 1 FROM _clinic_applied WHERE id=$1", id).Scan(&applied); err != nil {
		return err
	}
	tx, err := m.cfg.Backup.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM _clinic_journal WHERE id=$1", id); err == nil {
		_, err = tx.ExecContext(ctx, "DELETE FROM _clinic_applied WHERE id=$1", id)
	}
	if err != nil {
		rollback(tx)
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := m.cfg.Primary.ExecContext(ctx, "DELETE FROM _clinic_applied WHERE id=$1", id); err != nil {
		return err
	}
	return m.pending(ctx)
}
