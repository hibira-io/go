package localchat

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Dialect is the SQL flavour of the database.
type Dialect int

const (
	// SQLite (modernc.org/sqlite, mattn/go-sqlite3). Enable a busy timeout
	// (for example _pragma=busy_timeout(5000)) so concurrent writers wait.
	SQLite Dialect = iota + 1
	// Postgres (pgx stdlib, lib/pq).
	Postgres
	// MySQL 8 and MariaDB 10.6+ (go-sql-driver/mysql). Add parseTime=true
	// or leave it out: both are read.
	MySQL
)

func (d Dialect) String() string {
	switch d {
	case SQLite:
		return "sqlite"
	case Postgres:
		return "postgres"
	case MySQL:
		return "mysql"
	}
	return "unknown"
}

// ParseDialect reads "sqlite", "postgres"/"pgsql" or "mysql"/"mariadb".
func ParseDialect(s string) (Dialect, error) {
	switch strings.ToLower(s) {
	case "sqlite", "sqlite3":
		return SQLite, nil
	case "postgres", "postgresql", "pgsql", "pgx":
		return Postgres, nil
	case "mysql", "mariadb":
		return MySQL, nil
	}
	return 0, fmt.Errorf("localchat: unknown dialect %q", s)
}

// rebind turns ? placeholders into $n for PostgreSQL. Queries in this
// package never contain a literal question mark.
func (d Dialect) rebind(q string) string {
	if d != Postgres {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// q is a querier that rewrites placeholders and table names.
type q struct {
	s  *Service
	db querier
}

func (x q) sql(query string) string {
	return x.s.cfg.Dialect.rebind(strings.ReplaceAll(query, "{p}", x.s.cfg.Prefix))
}

func (x q) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return x.db.ExecContext(ctx, x.sql(query), args...)
}

func (x q) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return x.db.QueryContext(ctx, x.sql(query), args...)
}

func (x q) row(ctx context.Context, query string, args ...any) *sql.Row {
	return x.db.QueryRowContext(ctx, x.sql(query), args...)
}

// timestamp writes times as UTC without a zone so every dialect and every
// ORM's timestamp column type accepts them.
func timestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

// nullTime scans timestamps whatever the driver returns.
type nullTime struct {
	Time  time.Time
	Valid bool
}

var timeLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
}

func (n *nullTime) Scan(v any) error {
	n.Valid = false
	switch t := v.(type) {
	case nil:
		return nil
	case time.Time:
		n.Time, n.Valid = t.UTC(), true
		return nil
	case []byte:
		return n.parse(string(t))
	case string:
		return n.parse(t)
	case int64:
		n.Time, n.Valid = time.Unix(t, 0).UTC(), true
		return nil
	}
	return fmt.Errorf("localchat: cannot scan %T as a time", v)
}

func (n *nullTime) parse(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			n.Time, n.Valid = t.UTC(), true
			return nil
		}
	}
	return fmt.Errorf("localchat: cannot parse time %q", s)
}

func (n nullTime) ptr() *time.Time {
	if !n.Valid {
		return nil
	}
	t := n.Time
	return &t
}

// nullText scans text and JSON columns that may come back as []byte.
type nullText struct {
	S     string
	Valid bool
}

func (n *nullText) Scan(v any) error {
	switch t := v.(type) {
	case nil:
		n.S, n.Valid = "", false
	case []byte:
		n.S, n.Valid = string(t), true
	case string:
		n.S, n.Valid = t, true
	default:
		n.S, n.Valid = fmt.Sprint(t), true
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ULIDs: 48-bit milliseconds + 80 random bits, Crockford base32, monotonic
// within a millisecond so IDs made by one process sort by creation.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var ulidState struct {
	sync.Mutex
	ms   uint64
	rand [10]byte
}

func newULID(now time.Time) string {
	ms := uint64(now.UnixMilli())
	ulidState.Lock()
	if ms == ulidState.ms {
		// increment the 80-bit random part
		for i := 9; i >= 0; i-- {
			ulidState.rand[i]++
			if ulidState.rand[i] != 0 {
				break
			}
		}
	} else {
		ulidState.ms = ms
		if _, err := rand.Read(ulidState.rand[:]); err != nil {
			panic(err)
		}
	}
	var b [16]byte
	var t [8]byte
	binary.BigEndian.PutUint64(t[:], ms)
	copy(b[:6], t[2:])
	copy(b[6:], ulidState.rand[:])
	ulidState.Unlock()

	out := make([]byte, 26)
	// 128 bits -> 26 chars; the first char holds 3 bits.
	bits := b
	for i := 25; i >= 0; i-- {
		// take 5 bits from the end
		out[i] = crockford[shiftRight5(&bits)]
	}
	return string(out)
}

// shiftRight5 returns the lowest 5 bits of the 128-bit big-endian value and
// shifts it right by 5.
func shiftRight5(b *[16]byte) byte {
	v := b[15] & 0x1f
	var carry byte
	for i := 0; i < 16; i++ {
		next := b[i] & 0x1f
		b[i] = b[i]>>5 | carry<<3
		carry = next
	}
	return v
}

var errNotFound = errors.New("not found")
