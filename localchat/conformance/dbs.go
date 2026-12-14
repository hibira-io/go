// Package conformance runs localchat against real databases: Go tests for
// the outbox and concurrency, and a server for the shared HTTP conformance
// suite (chat-ui spec/conformance). It is a module of its own so the SQL
// drivers stay out of github.com/hibira-io/go.
package conformance

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/hibira-io/go/localchat"
)

// Open connects to the database named by url: sqlite:<file or :memory:>,
// postgres://..., or mysql://user:pass@tcp(host:port)/db.
func Open(url string) (*sql.DB, localchat.Dialect, error) {
	switch {
	case strings.HasPrefix(url, "sqlite:"):
		path := strings.TrimPrefix(url, "sqlite:")
		if path == "" || path == ":memory:" {
			path = fmt.Sprintf("file:mem%d?mode=memory&cache=shared", time.Now().UnixNano())
		} else {
			path = "file:" + path + "?"
		}
		sep := "&"
		if strings.HasSuffix(path, "?") {
			sep = ""
		}
		db, err := sql.Open("sqlite", path+sep+"_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_txlock=immediate")
		if err != nil {
			return nil, 0, err
		}
		return db, localchat.SQLite, nil
	case strings.HasPrefix(url, "postgres://"), strings.HasPrefix(url, "postgresql://"):
		db, err := sql.Open("pgx", url)
		return db, localchat.Postgres, err
	case strings.HasPrefix(url, "mysql://"):
		db, err := sql.Open("mysql", strings.TrimPrefix(url, "mysql://"))
		return db, localchat.MySQL, err
	}
	return nil, 0, fmt.Errorf("unknown database url %q", url)
}

// Fresh opens url and recreates the chat tables with prefix.
func Fresh(ctx context.Context, url, prefix string) (*sql.DB, localchat.Dialect, error) {
	db, d, err := Open(url)
	if err != nil {
		return nil, 0, err
	}
	for _, t := range []string{"outbox", "reactions", "messages", "conversation_members", "conversations"} {
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+prefix+t); err != nil {
			return nil, 0, err
		}
	}
	return db, d, nil
}

// URLs lists the databases to test from LOCALCHAT_DATABASES
// (comma-separated); SQLite in memory when unset.
func URLs() []string {
	v := os.Getenv("LOCALCHAT_DATABASES")
	if v == "" {
		return []string{"sqlite::memory:"}
	}
	return strings.Split(v, ",")
}
