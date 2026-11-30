package replica

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
)

// Open returns a managed SQL handle. It owns no physical connection; the caller
// closes it and joins Manager.Run before closing the primary and backup handles.
func (m *Manager) Open() *sql.DB { return sql.OpenDB(connector{m}) }

type connector struct{ m *Manager }

func (c connector) Connect(context.Context) (driver.Conn, error) { return &connection{m: c.m}, nil }
func (c connector) Driver() driver.Driver                        { return proxyDriver{c.m} }

type proxyDriver struct{ m *Manager }

func (d proxyDriver) Open(string) (driver.Conn, error) { return &connection{m: d.m}, nil }

type connection struct {
	m  *Manager
	tx *transaction
}

func (c *connection) Prepare(q string) (driver.Stmt, error) { return &statement{c: c, q: q}, nil }
func (c *connection) Close() error {
	if c.tx != nil && !c.tx.done {
		return c.tx.Rollback()
	}
	return nil
}
func (c *connection) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *connection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.tx != nil && !c.tx.done {
		return nil, errors.New("nested replication transaction")
	}
	tx, err := c.m.start(ctx, &sql.TxOptions{Isolation: sql.IsolationLevel(opts.Isolation), ReadOnly: opts.ReadOnly})
	if err != nil {
		return nil, err
	}
	c.tx = tx
	return tx, nil
}
func (c *connection) Ping(ctx context.Context) error {
	tx, err := c.m.start(ctx, nil)
	if err != nil {
		return err
	}
	return tx.Rollback()
}
func args(values []driver.NamedValue) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v.Value
	}
	return out
}
func (c *connection) operation(ctx context.Context) (*transaction, bool, error) {
	if c.tx != nil && !c.tx.done {
		return c.tx, false, nil
	}
	tx, err := c.m.start(ctx, nil)
	return tx, true, err
}

func backupSQL(q string) string {
	// SQLite's $n tokens are named parameters bound by occurrence, whereas
	// PostgreSQL numbers refer to argument positions. ?n preserves those
	// positions even when $2 appears before $1. Leave literals/comments intact.
	var out strings.Builder
	for i := 0; i < len(q); {
		if q[i] == '\'' || q[i] == '"' {
			delimiter := q[i]
			out.WriteByte(q[i])
			i++
			for i < len(q) {
				c := q[i]
				out.WriteByte(c)
				i++
				if c == delimiter {
					if i < len(q) && q[i] == delimiter {
						out.WriteByte(q[i])
						i++
						continue
					}
					break
				}
			}
			continue
		}
		if strings.HasPrefix(q[i:], "--") {
			end := strings.IndexByte(q[i:], '\n')
			if end < 0 {
				out.WriteString(q[i:])
				break
			}
			out.WriteString(q[i : i+end+1])
			i += end + 1
			continue
		}
		if strings.HasPrefix(q[i:], "/*") {
			end := strings.Index(q[i+2:], "*/")
			if end < 0 {
				out.WriteString(q[i:])
				break
			}
			end += 4
			out.WriteString(q[i : i+end])
			i += end
			continue
		}
		if q[i] == '$' && i+1 < len(q) && q[i+1] >= '0' && q[i+1] <= '9' {
			out.WriteByte('?')
			i++
			for i < len(q) && q[i] >= '0' && q[i] <= '9' {
				out.WriteByte(q[i])
				i++
			}
			continue
		}
		matched := false
		for _, replacement := range []struct{ from, to string }{
			{" FOR UPDATE SKIP LOCKED", ""}, {" FOR UPDATE", ""},
			{"d.date = r.appointment_time", "date(d.date) = date(r.appointment_time)"},
			{"d.date = $2", "date(d.date) = date(?2)"},
		} {
			if strings.HasPrefix(q[i:], replacement.from) {
				out.WriteString(replacement.to)
				i += len(replacement.from)
				matched = true
				break
			}
		}
		if !matched {
			out.WriteByte(q[i])
			i++
		}
	}
	return out.String()
}

func (c *connection) ExecContext(ctx context.Context, q string, values []driver.NamedValue) (driver.Result, error) {
	t, implicit, err := c.operation(ctx)
	if err != nil {
		return nil, err
	}
	if implicit {
		defer func() {
			if !t.done {
				rollback(t.tx)
				t.release()
			}
		}()
	}
	if !t.primary {
		q = backupSQL(q)
	}
	queryCtx, cancel := t.queryContext(ctx)
	defer cancel()
	result, err := t.tx.ExecContext(queryCtx, q, args(values)...)
	if err != nil {
		return nil, err
	}
	if implicit {
		if err := t.Commit(); err != nil {
			return nil, err
		}
	}
	return result, nil
}
func (c *connection) QueryContext(ctx context.Context, q string, values []driver.NamedValue) (driver.Rows, error) {
	t, implicit, err := c.operation(ctx)
	if err != nil {
		return nil, err
	}
	if implicit {
		defer func() {
			if !t.done {
				rollback(t.tx)
				t.release()
			}
		}()
	}
	if !t.primary {
		q = backupSQL(q)
	}
	queryCtx, cancel := t.queryContext(ctx)
	defer cancel()
	rows, err := t.tx.QueryContext(queryCtx, q, args(values)...)
	if err != nil {
		return nil, err
	}
	result, err := buffer(rows)
	if err != nil {
		return nil, err
	}
	// INSERT/UPDATE ... RETURNING must commit before successful results escape.
	if implicit {
		if err := t.Commit(); err != nil {
			return nil, err
		}
	}
	return result, nil
}

type bufferedRows struct {
	columns []string
	types   []string
	values  [][]driver.Value
	index   int
}

func buffer(rows *sql.Rows) (*bufferedRows, error) {
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	result := &bufferedRows{columns: columns, types: make([]string, len(types))}
	for i, t := range types {
		result.types[i] = t.DatabaseTypeName()
	}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range pointers {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		copied := make([]driver.Value, len(values))
		for i, v := range values {
			if b, ok := v.([]byte); ok {
				copied[i] = append([]byte(nil), b...)
			} else {
				copied[i] = v
			}
		}
		result.values = append(result.values, copied)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, rows.Close()
}
func (r *bufferedRows) Columns() []string { return r.columns }
func (r *bufferedRows) Close() error      { r.values = nil; return nil }
func (r *bufferedRows) Next(dest []driver.Value) error {
	if r.index >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}
func (r *bufferedRows) ColumnTypeDatabaseTypeName(i int) string { return r.types[i] }

type statement struct {
	c *connection
	q string
}

func (s *statement) Close() error  { return nil }
func (s *statement) NumInput() int { return -1 }
func named(v []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(v))
	for i, a := range v {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	return out
}
func (s *statement) Exec(v []driver.Value) (driver.Result, error) {
	return s.c.ExecContext(context.Background(), s.q, named(v))
}
func (s *statement) Query(v []driver.Value) (driver.Rows, error) {
	return s.c.QueryContext(context.Background(), s.q, named(v))
}
func (s *statement) ExecContext(ctx context.Context, v []driver.NamedValue) (driver.Result, error) {
	return s.c.ExecContext(ctx, s.q, v)
}
func (s *statement) QueryContext(ctx context.Context, v []driver.NamedValue) (driver.Rows, error) {
	return s.c.QueryContext(ctx, s.q, v)
}

func (t *transaction) queryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, _ := t.ctx.Deadline()
	return context.WithDeadline(ctx, deadline)
}
