package replica

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

func (m *Manager) snapshot(ctx context.Context) error {
	source, err := m.cfg.Primary.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer rollback(source)
	target, err := m.cfg.Backup.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(target)
	if _, err := target.ExecContext(ctx, "UPDATE _clinic_control SET enabled=0 WHERE id=1"); err != nil {
		return err
	}
	if _, err := target.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return err
	}
	// Deferred foreign keys allow deleting/inserting in table-name order without
	// exposing an incomplete snapshot. Final constraints are checked at commit.
	for _, t := range m.tables {
		if _, err := target.ExecContext(ctx, "DELETE FROM "+quote(t.Name)); err != nil {
			return fmt.Errorf("clear backup table %s: %w", t.Name, err)
		}
	}
	for _, t := range m.tables {
		rows, err := source.QueryContext(ctx, "SELECT row_to_json(r)::text FROM "+quote(t.Name)+" r")
		if err != nil {
			return err
		}
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				rows.Close()
				return err
			}
			if err := applyChange(ctx, target, false, t, change{Table: t.Name, Kind: "INSERT", Body: json.RawMessage(body)}); err != nil {
				rows.Close()
				return fmt.Errorf("copy backup table %s: %w", t.Name, err)
			}
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	metadata, err := json.Marshal(m.tables)
	if err != nil {
		return err
	}
	if _, err := target.ExecContext(ctx, "INSERT INTO _clinic_meta(name,value) VALUES('schema',$1) ON CONFLICT(name) DO UPDATE SET value=excluded.value", string(metadata)); err != nil {
		return err
	}
	for name, value := range map[string]string{"signature": m.cfg.Signature, "origin": m.origin} {
		if _, err := target.ExecContext(ctx, "INSERT INTO _clinic_meta(name,value) VALUES($1,$2) ON CONFLICT(name) DO UPDATE SET value=excluded.value", name, value); err != nil {
			return err
		}
	}
	for _, t := range m.tables {
		for _, c := range t.Columns {
			if !c.Sequence {
				continue
			}
			var last sql.NullInt64
			if err := source.QueryRowContext(ctx, "SELECT pg_sequence_last_value(pg_get_serial_sequence($1,$2)::regclass)", t.Name, c.Name).Scan(&last); err != nil {
				return err
			}
			if last.Valid {
				result, err := target.ExecContext(ctx, "UPDATE sqlite_sequence SET seq=MAX(seq,$1) WHERE name=$2", last.Int64, t.Name)
				if err != nil {
					return err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if n == 0 {
					if _, err := target.ExecContext(ctx, "INSERT INTO sqlite_sequence(name,seq) VALUES($1,$2)", t.Name, last.Int64); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := source.Commit(); err != nil {
		return err
	}
	return target.Commit()
}
