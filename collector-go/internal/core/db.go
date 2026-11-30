package core

import (
	"database/sql"
	"fmt"
	"sync"

	_ "github.com/mattn/go-sqlite3"
)

// DB is the single SQLite connection the collector owns, with the same
// PRAGMAs as packages/core/src/db.ts. The Node collector touches SQLite only
// from its (single-threaded) event loop; here every caller holds Lock()
// around its synchronous DB section, which gives the same serialization.
type DB struct {
	sync.Mutex
	db    *sql.DB
	stmts map[string]*sql.Stmt
	inTx  bool
}

// OpenDB opens path with the collector's PRAGMAs.
func OpenDB(path string) (*DB, error) {
	sdb, err := sql.Open("sqlite3", "file:"+path+"?_foreign_keys=1")
	if err != nil {
		return nil, err
	}
	sdb.SetMaxOpenConns(1)
	sdb.SetMaxIdleConns(1)
	sdb.SetConnMaxLifetime(0)
	d := &DB{db: sdb, stmts: map[string]*sql.Stmt{}}
	for _, p := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_size_limit = 67108864",
		"PRAGMA cache_size = -65536",
		"PRAGMA analysis_limit = 400",
		"PRAGMA optimize = 0x10002",
	} {
		if _, err := sdb.Exec(p); err != nil {
			_ = sdb.Close()
			return nil, fmt.Errorf("%s: %w", p, err)
		}
	}
	return d, nil
}

func (d *DB) Close() error {
	for _, s := range d.stmts {
		_ = s.Close()
	}
	return d.db.Close()
}

func (d *DB) stmt(q string) (*sql.Stmt, error) {
	if s, ok := d.stmts[q]; ok {
		return s, nil
	}
	s, err := d.db.Prepare(q)
	if err != nil {
		return nil, err
	}
	d.stmts[q] = s
	return s, nil
}

// Exec runs DDL / multi-statement SQL without caching (db.exec()).
func (d *DB) ExecRaw(q string) error {
	_, err := d.db.Exec(q)
	return err
}

// Result of a write.
type Result struct {
	Changes      int64
	LastInsertID int64
}

// Run executes a cached prepared statement (stmt.run()). Panics on error,
// matching node:sqlite throwing into the caller's try/catch.
func (d *DB) Run(q string, args ...any) Result {
	s, err := d.stmt(q)
	if err != nil {
		panic(fmt.Errorf("prepare: %w: %s", err, q))
	}
	r, err := s.Exec(normArgs(args)...)
	if err != nil {
		panic(fmt.Errorf("exec: %w: %s", err, q))
	}
	n, _ := r.RowsAffected()
	id, _ := r.LastInsertId()
	return Result{n, id}
}

// Query runs a cached SELECT and returns rows as column-name maps with
// node:sqlite value types (int64/float64 → float64, TEXT → string, NULL → nil).
func (d *DB) Query(q string, args ...any) []Row {
	s, err := d.stmt(q)
	if err != nil {
		panic(fmt.Errorf("prepare: %w: %s", err, q))
	}
	rows, err := s.Query(normArgs(args)...)
	if err != nil {
		panic(fmt.Errorf("query: %w: %s", err, q))
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []Row
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			panic(err)
		}
		r := Row{cols: cols, vals: vals}
		for i, v := range vals {
			switch t := v.(type) {
			case int64:
				vals[i] = float64(t)
			case []byte:
				vals[i] = string(t)
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return out
}

// Get returns the first row or nil.
func (d *DB) Get(q string, args ...any) *Row {
	rs := d.Query(q, args...)
	if len(rs) == 0 {
		return nil
	}
	return &rs[0]
}

func normArgs(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		switch t := a.(type) {
		case NullF:
			out[i] = t.Any()
		case NullS:
			out[i] = t.Any()
		case bool:
			// node:sqlite rejects booleans; callers convert. Keep 1/0.
			if t {
				out[i] = int64(1)
			} else {
				out[i] = int64(0)
			}
		case float64:
			// node:sqlite binds JS numbers; integral values land as INTEGER
			// in INTEGER/REAL-affinity columns either way. Bind integral
			// values as int64 so TEXT-affinity columns see "5", not "5.0".
			if t == float64(int64(t)) && t > -9.2e18 && t < 9.2e18 {
				out[i] = int64(t)
			} else {
				out[i] = t
			}
		default:
			out[i] = a
		}
	}
	return out
}

// Row is one result row.
type Row struct {
	cols []string
	vals []any
}

func (r *Row) idx(c string) int {
	for i, n := range r.cols {
		if n == c {
			return i
		}
	}
	panic("no column " + c)
}

// V returns the raw value (nil, float64 or string).
func (r *Row) V(c string) any { return r.vals[r.idx(c)] }

// F returns a nullable number column.
func (r *Row) F(c string) NullF {
	switch t := r.vals[r.idx(c)].(type) {
	case float64:
		return F64(t)
	case string:
		return F64(StringToNumber(t))
	}
	return NullF{}
}

// S returns a nullable text column.
func (r *Row) S(c string) NullS {
	switch t := r.vals[r.idx(c)].(type) {
	case string:
		return S(t)
	case float64:
		return S(FormatNumber(t))
	}
	return NullS{}
}

// N returns a number column, 0 when NULL.
func (r *Row) N(c string) float64 { return r.F(c).V }

// Tx is withTransaction(): BEGIN IMMEDIATE ... COMMIT, joining an open
// transaction, rolling back on panic. Caller holds the lock.
func (d *DB) Tx(fn func()) {
	if d.inTx {
		fn()
		return
	}
	d.Run("BEGIN IMMEDIATE")
	d.inTx = true
	committed := false
	defer func() {
		if !committed {
			d.inTx = false
			func() {
				defer func() { _ = recover() }()
				d.Run("ROLLBACK")
			}()
		}
	}()
	fn()
	d.Run("COMMIT")
	d.inTx = false
	committed = true
}

// InTx reports whether a transaction is open.
func (d *DB) InTx() bool { return d.inTx }

// Begin/Commit/Rollback for loops that batch manually (BEGIN, not IMMEDIATE).
func (d *DB) Begin()    { d.Run("BEGIN"); d.inTx = true }
func (d *DB) Commit()   { d.Run("COMMIT"); d.inTx = false }
func (d *DB) Rollback() { d.inTx = false; d.Run("ROLLBACK") }
