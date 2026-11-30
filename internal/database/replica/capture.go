package replica

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

func quote(name string) string    { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
func literal(value string) string { return `'` + strings.ReplaceAll(value, `'`, `''`) + `'` }

func describe(ctx context.Context, db *sql.DB, selected map[string][]string) ([]table, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.relname,a.attname,pg_catalog.format_type(a.atttypid,a.atttypmod),
 COALESCE(array_position(i.indkey::smallint[],a.attnum),-1)+1,
 pg_get_serial_sequence(quote_ident(n.nspname)||'.'||quote_ident(c.relname),a.attname) IS NOT NULL
 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
 LEFT JOIN pg_index i ON i.indrelid=c.oid AND i.indisprimary
 WHERE n.nspname=current_schema() AND c.relkind='r'
 AND (left(c.relname,7)='clinic_' OR c.relname='auth_session')
 ORDER BY c.relname,a.attnum`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []table
	for rows.Next() {
		var name string
		var col column
		if err := rows.Scan(&name, &col.Name, &col.Type, &col.Key, &col.Sequence); err != nil {
			return nil, err
		}
		if selected != nil {
			columns, ok := selected[name]
			if !ok {
				continue
			}
			if !slices.Contains(columns, col.Name) {
				if col.Key > 0 {
					return nil, fmt.Errorf("replicated table %s has unmanaged primary key column %s", name, col.Name)
				}
				continue
			}
		}
		if len(tables) == 0 || tables[len(tables)-1].Name != name {
			tables = append(tables, table{Name: name})
		}
		tables[len(tables)-1].Columns = append(tables[len(tables)-1].Columns, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("no application tables found")
	}
	for name, columns := range selected {
		index := slices.IndexFunc(tables, func(t table) bool { return t.Name == name })
		if index < 0 {
			return nil, fmt.Errorf("migrated table %s missing from PostgreSQL", name)
		}
		for _, name := range columns {
			if !slices.ContainsFunc(tables[index].Columns, func(c column) bool { return c.Name == name }) {
				return nil, fmt.Errorf("migrated column %s.%s missing from PostgreSQL", tables[index].Name, name)
			}
		}
	}
	for _, t := range tables {
		keys := 0
		for _, c := range t.Columns {
			if c.Key > 0 {
				keys++
			}
		}
		if keys == 0 {
			return nil, fmt.Errorf("replicated table %s has no primary key", t.Name)
		}
	}
	return tables, nil
}

func (m *Manager) primarySchema(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS _clinic_identity (singleton INTEGER PRIMARY KEY CHECK(singleton=1), id TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS _clinic_applied (id TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS _clinic_capture (seq BIGSERIAL PRIMARY KEY, table_name TEXT NOT NULL, kind TEXT NOT NULL, body TEXT NOT NULL)`,
		`CREATE OR REPLACE FUNCTION _clinic_capture_row() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF current_setting('clinic.capture',true) = 'on' THEN
   IF TG_OP = 'DELETE' THEN
    INSERT INTO _clinic_capture(table_name,kind,body) VALUES(TG_TABLE_NAME,TG_OP,to_jsonb(OLD)::text);
   ELSE
    IF TG_OP = 'UPDATE' AND EXISTS (
     SELECT 1 FROM pg_index i JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=ANY(i.indkey)
     WHERE i.indrelid=TG_RELID AND i.indisprimary AND to_jsonb(OLD)->a.attname IS DISTINCT FROM to_jsonb(NEW)->a.attname
    ) THEN RAISE EXCEPTION 'replication does not support primary key updates'; END IF;
    INSERT INTO _clinic_capture(table_name,kind,body) VALUES(TG_TABLE_NAME,TG_OP,to_jsonb(NEW)::text);
   END IF;
  END IF;
  RETURN NULL;
 END $$`,
	} {
		if _, err := m.cfg.Primary.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("install primary journal: %w", err)
		}
	}
	id, err := newID()
	if err != nil {
		return err
	}
	if _, err := m.cfg.Primary.ExecContext(ctx, "INSERT INTO _clinic_identity(singleton,id) VALUES(1,$1) ON CONFLICT(singleton) DO NOTHING", id); err != nil {
		return err
	}
	return nil
}
func (m *Manager) installPostgresCapture(ctx context.Context) error {
	tx, err := m.cfg.Primary.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	// A previous binary or a failed first snapshot may have installed capture
	// on obsolete tables. Remove only triggers owned by our capture function.
	rows, err := tx.QueryContext(ctx, `SELECT c.relname FROM pg_trigger t
 JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=current_schema() AND t.tgname='_clinic_capture_row'
 AND t.tgfoid='_clinic_capture_row()'::regprocedure AND NOT t.tgisinternal`)
	if err != nil {
		return err
	}
	var previous []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		previous = append(previous, name)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	for _, name := range previous {
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER _clinic_capture_row ON "+quote(name)); err != nil {
			return err
		}
	}
	for _, t := range m.tables {
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS _clinic_capture_row ON "+quote(t.Name)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "CREATE TRIGGER _clinic_capture_row AFTER INSERT OR UPDATE OR DELETE ON "+quote(t.Name)+" FOR EACH ROW EXECUTE FUNCTION _clinic_capture_row()"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (m *Manager) installSQLiteCapture(ctx context.Context) error {
	tx, err := m.cfg.Backup.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	for _, t := range m.tables {
		var keys []string
		for _, c := range t.Columns {
			if c.Key > 0 {
				keys = append(keys, "OLD."+quote(c.Name)+" IS NOT NEW."+quote(c.Name))
			}
		}
		name := quote("_clinic_pk_" + t.Name)
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "CREATE TRIGGER "+name+" BEFORE UPDATE ON "+quote(t.Name)+" WHEN (SELECT enabled FROM _clinic_control WHERE id=1)=1 AND ("+strings.Join(keys, " OR ")+") BEGIN SELECT RAISE(ABORT,'replication does not support primary key updates'); END"); err != nil {
			return err
		}
		for _, kind := range []string{"INSERT", "UPDATE", "DELETE"} {
			alias := "NEW"
			if kind == "DELETE" {
				alias = "OLD"
			}
			var fields []string
			for _, c := range t.Columns {
				fields = append(fields, literal(c.Name), alias+"."+quote(c.Name))
			}
			name := quote("_clinic_capture_" + t.Name + "_" + kind)
			if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+name); err != nil {
				return err
			}
			q := "CREATE TRIGGER " + name + " AFTER " + kind + " ON " + quote(t.Name) + " WHEN (SELECT enabled FROM _clinic_control WHERE id=1)=1 BEGIN INSERT INTO _clinic_capture(table_name,kind,body) VALUES(" + literal(t.Name) + "," + literal(kind) + ",json_object(" + strings.Join(fields, ",") + ")); END"
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("install backup capture %s: %w", t.Name, err)
			}
		}
	}
	return tx.Commit()
}

func captured(ctx context.Context, tx *sql.Tx) ([]change, error) {
	rows, err := tx.QueryContext(ctx, "SELECT table_name,kind,body FROM _clinic_capture ORDER BY seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changes []change
	for rows.Next() {
		var c change
		var body string
		if err := rows.Scan(&c.Table, &c.Kind, &body); err != nil {
			return nil, err
		}
		c.Body = json.RawMessage(body)
		changes = append(changes, c)
	}
	return changes, rows.Err()
}
