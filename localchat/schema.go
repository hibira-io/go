package localchat

import (
	"context"
	"fmt"
	"strings"
)

// Schema returns the CREATE TABLE statements for spec/schema.md (Core
// tables plus reactions and the outbox) in the dialect, with the prefix.
// Framework packages ship the same tables as native migrations; apps
// without migrations call [Service.Migrate].
func Schema(d Dialect, prefix string) []string {
	id := "BIGINT PRIMARY KEY AUTO_INCREMENT"
	ts := "DATETIME(6)"
	text := "TEXT"
	json := "JSON"
	switch d {
	case SQLite:
		id, ts, json = "INTEGER PRIMARY KEY AUTOINCREMENT", "DATETIME", "TEXT"
	case Postgres:
		id, ts, json = "BIGSERIAL PRIMARY KEY", "TIMESTAMP(6)", "JSONB"
	case MySQL:
		text = "MEDIUMTEXT"
	}
	suffix := ""
	if d == MySQL {
		suffix = " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS {p}conversations (
	id VARCHAR(26) NOT NULL PRIMARY KEY,
	tenant_id VARCHAR(64) NULL,
	type VARCHAR(16) NOT NULL,
	direct_key VARCHAR(200) NULL,
	title VARCHAR(255) NULL,
	visibility VARCHAR(16) NOT NULL DEFAULT 'private',
	metadata {json} NULL,
	last_seq BIGINT NOT NULL DEFAULT 0,
	rev BIGINT NOT NULL DEFAULT 0,
	last_message_at {ts} NULL,
	created_by VARCHAR(64) NULL,
	created_at {ts} NOT NULL,
	updated_at {ts} NOT NULL
){suffix}`,
		`CREATE UNIQUE INDEX {p}conversations_direct_unique ON {p}conversations (direct_key)`,
		`CREATE INDEX {p}conversations_tenant_index ON {p}conversations (tenant_id)`,
		`CREATE INDEX {p}conversations_last_message_at_index ON {p}conversations (last_message_at)`,
		`CREATE TABLE IF NOT EXISTS {p}conversation_members (
	id {id},
	conversation_id VARCHAR(26) NOT NULL REFERENCES {p}conversations (id) ON DELETE CASCADE,
	user_id VARCHAR(64) NOT NULL,
	role VARCHAR(16) NOT NULL DEFAULT 'member',
	last_read_seq BIGINT NOT NULL DEFAULT 0,
	muted_until {ts} NULL,
	archived_at {ts} NULL,
	joined_at {ts} NOT NULL,
	left_at {ts} NULL
){suffix}`,
		`CREATE UNIQUE INDEX {p}conversation_members_unique ON {p}conversation_members (conversation_id, user_id)`,
		`CREATE INDEX {p}conversation_members_user_index ON {p}conversation_members (user_id, left_at)`,
		`CREATE TABLE IF NOT EXISTS {p}messages (
	id VARCHAR(26) NOT NULL PRIMARY KEY,
	conversation_id VARCHAR(26) NOT NULL REFERENCES {p}conversations (id) ON DELETE CASCADE,
	seq BIGINT NOT NULL,
	rev BIGINT NOT NULL,
	sender_id VARCHAR(64) NULL,
	kind VARCHAR(16) NOT NULL DEFAULT 'text',
	text {text} NOT NULL,
	metadata {json} NULL,
	reply_to_seq BIGINT NULL,
	forwarded_from {json} NULL,
	client_id VARCHAR(64) NULL,
	edited_at {ts} NULL,
	deleted_at {ts} NULL,
	created_at {ts} NOT NULL
){suffix}`,
		`CREATE UNIQUE INDEX {p}messages_seq_unique ON {p}messages (conversation_id, seq)`,
		`CREATE UNIQUE INDEX {p}messages_client_unique ON {p}messages (conversation_id, sender_id, client_id)`,
		`CREATE INDEX {p}messages_rev_index ON {p}messages (conversation_id, rev)`,
		`CREATE TABLE IF NOT EXISTS {p}reactions (
	id {id},
	message_id VARCHAR(26) NOT NULL REFERENCES {p}messages (id) ON DELETE CASCADE,
	user_id VARCHAR(64) NOT NULL,
	emoji VARCHAR(32) NOT NULL,
	created_at {ts} NOT NULL
){suffix}`,
		`CREATE UNIQUE INDEX {p}reactions_unique ON {p}reactions (message_id, user_id, emoji)`,
		`CREATE TABLE IF NOT EXISTS {p}outbox (
	id {id},
	channel VARCHAR(200) NOT NULL,
	event VARCHAR(100) NOT NULL,
	payload {json} NOT NULL,
	attempts INT NOT NULL DEFAULT 0,
	available_at {ts} NOT NULL,
	claimed_until {ts} NULL,
	published_at {ts} NULL,
	dead_at {ts} NULL,
	last_error VARCHAR(500) NULL,
	created_at {ts} NOT NULL
){suffix}`,
		`CREATE INDEX {p}outbox_pending_index ON {p}outbox (published_at, dead_at, available_at)`,
	}
	r := strings.NewReplacer("{p}", prefix, "{id}", id, "{ts}", ts, "{text}", text, "{json}", json, "{suffix}", suffix)
	for i, s := range stmts {
		stmts[i] = r.Replace(s)
	}
	return stmts
}

// Migrate creates the tables when they do not exist. It is for apps that
// have no migration tool; it never alters or drops anything.
func (s *Service) Migrate(ctx context.Context) error {
	var exists bool
	switch s.cfg.Dialect {
	case SQLite:
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM sqlite_master WHERE type = 'table' AND name = ?`, s.cfg.Prefix+"outbox").Scan(&exists)
		if err != nil {
			return err
		}
	case Postgres:
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, s.cfg.Prefix+"outbox").Scan(&exists)
		if err != nil {
			return err
		}
	case MySQL:
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, s.cfg.Prefix+"outbox").Scan(&exists)
		if err != nil {
			return err
		}
	}
	if exists {
		return nil
	}
	for _, stmt := range Schema(s.cfg.Dialect, s.cfg.Prefix) {
		if _, err := s.cfg.DB.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("localchat: migrate: %w", err)
		}
	}
	return nil
}
