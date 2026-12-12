package localchat

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Config sets up a [Service].
type Config struct {
	// DB is the application's own database. Required.
	DB *sql.DB
	// Dialect of DB. Required.
	Dialect Dialect
	// Prefix of the table names. Default "chat_".
	Prefix string

	// Identity returns the signed-in user of a request, or nil for a guest
	// (answered with 401). Required by [Service.Handler].
	Identity func(r *http.Request) (*User, error)
	// Tenant returns the request's tenant. When set, every query is scoped
	// by it and another tenant's conversation is a 404.
	Tenant func(r *http.Request) (string, error)
	// Names returns display names for user IDs, shown as name on members
	// and messages. Optional.
	Names func(ctx context.Context, ids []string) (map[string]User, error)
	// Authorize is the app's policy hook. A non-nil error denies the action
	// with 403 (or the error's own status if it is an *Error).
	Authorize func(ctx context.Context, user User, action Action, conversationID string) error
	// Removed runs after a member was removed, for example to terminate
	// their Hibira connections with Client.TerminateUserConnections.
	Removed func(ctx context.Context, conversationID, userID string)

	// Publisher sends ephemeral typing hints. Stored changes always go
	// through the outbox and the [Worker]. Optional: without it typing is
	// a no-op.
	Publisher Publisher

	// MaxText is the longest message in characters. Default 4000.
	MaxText int
	// SendsPerMinute and ReadsPerMinute limit each user (defaults 30 and
	// 120; -1 turns a limit off).
	SendsPerMinute int
	ReadsPerMinute int

	// Now is the clock. Default time.Now.
	Now func() time.Time
}

// Service is a customer-managed chat backend over Config.DB.
type Service struct {
	cfg   Config
	limit *limiter
}

// New checks the configuration and returns the service.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, errors.New("localchat: Config.DB is required")
	}
	if cfg.Dialect < SQLite || cfg.Dialect > MySQL {
		return nil, errors.New("localchat: Config.Dialect is required")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "chat_"
	}
	for _, c := range cfg.Prefix {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return nil, fmt.Errorf("localchat: table prefix %q may only hold letters, digits and _", cfg.Prefix)
		}
	}
	if cfg.MaxText <= 0 {
		cfg.MaxText = 4000
	}
	if cfg.SendsPerMinute == 0 {
		cfg.SendsPerMinute = 30
	}
	if cfg.ReadsPerMinute == 0 {
		cfg.ReadsPerMinute = 120
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, limit: newLimiter()}, nil
}

// Config returns the service's configuration with defaults applied.
func (s *Service) Config() Config { return s.cfg }

// Scope is who is acting: the signed-in user and their tenant.
type Scope struct {
	User   User
	Tenant string
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

func (s *Service) db() q { return q{s: s, db: s.cfg.DB} }

func (s *Service) tx(ctx context.Context, fn func(x q) error) error {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(q{s: s, db: tx}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Service) authorize(ctx context.Context, sc Scope, action Action, conv string) error {
	if s.cfg.Authorize == nil {
		return nil
	}
	if err := s.cfg.Authorize(ctx, sc.User, action, conv); err != nil {
		var e *Error
		if errors.As(err, &e) {
			return e
		}
		return forbidden("This action is not allowed.")
	}
	return nil
}

func (s *Service) outbox(ctx context.Context, x q, channel, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	now := timestamp(s.now())
	_, err = x.exec(ctx, `INSERT INTO {p}outbox (channel, event, payload, attempts, available_at, created_at) VALUES (?, ?, ?, 0, ?, ?)`, channel, event, string(data), now, now)
	return err
}

// hintMembers queues a conversation hint on every current member's user channel.
func (s *Service) hintMembers(ctx context.Context, x q, conv string, rev int64) error {
	ids, err := s.memberIDs(ctx, x, conv)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.outbox(ctx, x, UserChannel(id), "conversation", map[string]any{"id": conv, "rev": rev}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) memberIDs(ctx context.Context, x q, conv string) ([]string, error) {
	rows, err := x.query(ctx, `SELECT user_id FROM {p}conversation_members WHERE conversation_id = ? AND left_at IS NULL ORDER BY id`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// bump raises the conversation's rev (and seq when message is true) and
// returns the new values. As the first write of a transaction it also
// takes the conversation's row lock (the database lock on SQLite), so seqs
// are allocated one at a time.
func (s *Service) bump(ctx context.Context, x q, conv string, message bool) (seq, rev int64, err error) {
	now := timestamp(s.now())
	if message {
		_, err = x.exec(ctx, `UPDATE {p}conversations SET last_seq = last_seq + 1, rev = rev + 1, last_message_at = ?, updated_at = ? WHERE id = ?`, now, now, conv)
	} else {
		_, err = x.exec(ctx, `UPDATE {p}conversations SET rev = rev + 1, updated_at = ? WHERE id = ?`, now, conv)
	}
	if err != nil {
		return 0, 0, err
	}
	err = x.row(ctx, `SELECT last_seq, rev FROM {p}conversations WHERE id = ?`, conv).Scan(&seq, &rev)
	return seq, rev, err
}

func isUnique(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique") || strings.Contains(m, "duplicate") || strings.Contains(m, "23505") || strings.Contains(m, "1062")
}

// ---- conversations ----

type convRow struct {
	Conversation
	createdAt time.Time
	memberID  int64
}

const convColumns = `c.id, c.tenant_id, c.type, c.title, c.visibility, c.metadata, c.last_seq, c.rev, c.last_message_at, c.created_at,
	m.id, m.role, m.last_read_seq, m.muted_until, m.archived_at,
	(SELECT COUNT(*) FROM {p}messages x WHERE x.conversation_id = c.id AND x.seq > m.last_read_seq AND x.kind = 'text' AND x.deleted_at IS NULL AND x.sender_id <> m.user_id)`

func (s *Service) scanConv(row interface{ Scan(...any) error }) (*convRow, error) {
	var c convRow
	var tenant, title, meta nullText
	var last, created, muted, archived nullTime
	err := row.Scan(&c.ID, &tenant, &c.Type, &title, &c.Visibility, &meta, &c.LastSeq, &c.Rev, &last, &created,
		&c.memberID, &c.Role, &c.LastReadSeq, &muted, &archived, &c.Unread)
	if err != nil {
		return nil, err
	}
	c.tenant = tenant.S
	if title.Valid {
		t := title.S
		c.Title = &t
	}
	if meta.Valid && meta.S != "" && meta.S != "null" {
		c.Metadata = json.RawMessage(meta.S)
	}
	c.LastMessageAt = last.ptr()
	c.createdAt = created.Time
	c.Muted = muted.Valid && muted.Time.After(s.now())
	c.Archived = archived.Valid
	c.Channel = ConversationChannel(c.ID)
	return &c, nil
}

func (s *Service) tenantClause(sc Scope, args *[]any) string {
	if s.cfg.Tenant == nil {
		return ""
	}
	*args = append(*args, sc.Tenant)
	return " AND c.tenant_id = ?"
}

// member returns the conversation as sc's user sees it, or ErrNotFound when
// they are not a current member (or it is another tenant's).
func (s *Service) member(ctx context.Context, x q, sc Scope, conv string) (*convRow, error) {
	args := []any{conv, sc.User.ID}
	where := s.tenantClause(sc, &args)
	c, err := s.scanConv(x.row(ctx, `SELECT `+convColumns+` FROM {p}conversation_members m JOIN {p}conversations c ON c.id = m.conversation_id
		WHERE c.id = ? AND m.user_id = ? AND m.left_at IS NULL`+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// CreateInput starts a conversation.
type CreateInput struct {
	Type       string          `json:"type"`
	Members    []string        `json:"members"`
	Title      *string         `json:"title"`
	Visibility string          `json:"visibility"`
	Metadata   json.RawMessage `json:"metadata"`
}

func directKey(tenant string, a, b string) string {
	ids := []string{a, b}
	sort.Strings(ids)
	return tenant + "|" + ids[0] + "|" + ids[1]
}

// Create starts a conversation with sc's user as owner. A direct
// conversation with the same person is returned (created false) instead of
// a second one.
func (s *Service) Create(ctx context.Context, sc Scope, in CreateInput) (*Conversation, bool, error) {
	if in.Type != "direct" && in.Type != "group" {
		return nil, false, invalid("type", "Type must be direct or group.")
	}
	if in.Visibility == "" {
		in.Visibility = "private"
	}
	if in.Visibility != "private" && in.Visibility != "public" {
		return nil, false, invalid("visibility", "Visibility must be private or public.")
	}
	if err := checkObject("metadata", in.Metadata); err != nil {
		return nil, false, err
	}
	if in.Title != nil && utf8.RuneCountInString(*in.Title) > 255 {
		return nil, false, invalid("title", "The title may be at most 255 characters.")
	}
	others := []string{}
	seen := map[string]bool{sc.User.ID: true}
	for _, id := range in.Members {
		if id == "" || len(id) > 64 {
			return nil, false, invalid("members", "Member IDs are 1 to 64 characters.")
		}
		if !seen[id] {
			seen[id] = true
			others = append(others, id)
		}
	}
	if len(others) > 500 {
		return nil, false, invalid("members", "A conversation starts with at most 500 members.")
	}
	if err := s.authorize(ctx, sc, ActionCreate, ""); err != nil {
		return nil, false, err
	}
	key := ""
	if in.Type == "direct" {
		if len(others) != 1 {
			return nil, false, invalid("members", "A direct conversation has exactly one other member.")
		}
		key = directKey(sc.Tenant, sc.User.ID, others[0])
		if c, err := s.reopenDirect(ctx, sc, key); err != nil || c != nil {
			return c, false, err
		}
	}
	id := newULID(s.now())
	now := timestamp(s.now())
	err := s.tx(ctx, func(x q) error {
		_, err := x.exec(ctx, `INSERT INTO {p}conversations (id, tenant_id, type, direct_key, title, visibility, metadata, last_seq, rev, created_by, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, 1, ?, ?, ?)`,
			id, nullable(sc.Tenant), in.Type, nullable(key), in.Title, in.Visibility, rawOrNil(in.Metadata), sc.User.ID, now, now)
		if err != nil {
			return err
		}
		for i, uid := range append([]string{sc.User.ID}, others...) {
			role := RoleMember
			if i == 0 && in.Type == "group" {
				role = RoleOwner
			}
			if _, err := x.exec(ctx, `INSERT INTO {p}conversation_members (conversation_id, user_id, role, last_read_seq, joined_at) VALUES (?, ?, ?, 0, ?)`, id, uid, role, now); err != nil {
				return err
			}
		}
		return s.hintMembers(ctx, x, id, 1)
	})
	if err != nil {
		if key != "" && isUnique(err) {
			c, err := s.reopenDirect(ctx, sc, key)
			if err == nil && c != nil {
				return c, false, nil
			}
		}
		return nil, false, err
	}
	c, err := s.Get(ctx, sc, id)
	return c, true, err
}

// reopenDirect returns the existing direct conversation for key, adding
// back either person who had left.
func (s *Service) reopenDirect(ctx context.Context, sc Scope, key string) (*Conversation, error) {
	var id string
	err := s.db().row(ctx, `SELECT id FROM {p}conversations WHERE direct_key = ?`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := s.db().exec(ctx, `UPDATE {p}conversation_members SET left_at = NULL WHERE conversation_id = ? AND left_at IS NOT NULL`, id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := s.tx(ctx, func(x q) error {
			_, rev, err := s.bump(ctx, x, id, false)
			if err != nil {
				return err
			}
			return s.hintMembers(ctx, x, id, rev)
		}); err != nil {
			return nil, err
		}
	}
	return s.Get(ctx, sc, id)
}

// Get returns one conversation with its members.
func (s *Service) Get(ctx context.Context, sc Scope, conv string) (*Conversation, error) {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sc, ActionView, conv); err != nil {
		return nil, err
	}
	members, err := s.Members(ctx, sc, conv)
	if err != nil {
		return nil, err
	}
	c.Members = members
	return &c.Conversation, nil
}

// ListInput pages through a user's conversations.
type ListInput struct {
	Cursor   string
	Limit    int
	Archived *bool
}

// List returns sc's user's conversations, latest activity first, and the
// cursor of the next page ("" at the end).
func (s *Service) List(ctx context.Context, sc Scope, in ListInput) ([]Conversation, string, error) {
	limit := clampLimit(in.Limit, 50)
	offset := 0
	if in.Cursor != "" {
		n, err := decodeCursor(in.Cursor)
		if err != nil {
			return nil, "", invalid("cursor", "The cursor is not valid.")
		}
		offset = n
	}
	args := []any{sc.User.ID}
	where := s.tenantClause(sc, &args)
	if in.Archived != nil {
		if *in.Archived {
			where += " AND m.archived_at IS NOT NULL"
		} else {
			where += " AND m.archived_at IS NULL"
		}
	}
	args = append(args, limit+1, offset)
	rows, err := s.db().query(ctx, `SELECT `+convColumns+` FROM {p}conversation_members m JOIN {p}conversations c ON c.id = m.conversation_id
		WHERE m.user_id = ? AND m.left_at IS NULL`+where+`
		ORDER BY COALESCE(c.last_message_at, c.created_at) DESC, c.id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []Conversation{}
	for rows.Next() {
		c, err := s.scanConv(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, c.Conversation)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeCursor(offset + limit)
	}
	return out, next, nil
}

// Members returns the current members of a conversation sc's user is in.
func (s *Service) Members(ctx context.Context, sc Scope, conv string) ([]Member, error) {
	if _, err := s.member(ctx, s.db(), sc, conv); err != nil {
		return nil, err
	}
	rows, err := s.db().query(ctx, `SELECT user_id, role, last_read_seq, joined_at FROM {p}conversation_members WHERE conversation_id = ? AND left_at IS NULL ORDER BY id`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	var ids []string
	for rows.Next() {
		var m Member
		var joined nullTime
		if err := rows.Scan(&m.UserID, &m.Role, &m.LastReadSeq, &joined); err != nil {
			return nil, err
		}
		m.JoinedAt = joined.Time
		out = append(out, m)
		ids = append(ids, m.UserID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names, err := s.names(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Name = names[out[i].UserID].Name
	}
	return out, nil
}

func (s *Service) names(ctx context.Context, ids []string) (map[string]User, error) {
	if s.cfg.Names == nil || len(ids) == 0 {
		return map[string]User{}, nil
	}
	m, err := s.cfg.Names(ctx, ids)
	if m == nil {
		m = map[string]User{}
	}
	return m, err
}

// UpdateInput changes a conversation. Title and Metadata need owner or
// admin; MutedUntil and Archived are the member's own.
type UpdateInput struct {
	Title      *string         `json:"title"`
	Metadata   json.RawMessage `json:"metadata"`
	MutedUntil *string         `json:"muted_until"`
	Archived   *bool           `json:"archived"`

	muteSet bool
}

// Update applies in and returns the conversation.
func (s *Service) Update(ctx context.Context, sc Scope, conv string, in UpdateInput) (*Conversation, error) {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return nil, err
	}
	if err := checkObject("metadata", in.Metadata); err != nil {
		return nil, err
	}
	shared := in.Title != nil || len(in.Metadata) > 0
	if shared {
		if c.Role == RoleMember {
			return nil, forbidden("Only an owner or admin can change the conversation.")
		}
		if err := s.authorize(ctx, sc, ActionUpdate, conv); err != nil {
			return nil, err
		}
	}
	var muted any
	if in.muteSet && in.MutedUntil != nil {
		t, err := time.Parse(time.RFC3339, *in.MutedUntil)
		if err != nil {
			return nil, invalid("muted_until", "muted_until must be an RFC 3339 time.")
		}
		muted = timestamp(t)
	}
	err = s.tx(ctx, func(x q) error {
		if in.muteSet {
			if _, err := x.exec(ctx, `UPDATE {p}conversation_members SET muted_until = ? WHERE id = ?`, muted, c.memberID); err != nil {
				return err
			}
		}
		if in.Archived != nil {
			var at any
			if *in.Archived {
				at = timestamp(s.now())
			}
			if _, err := x.exec(ctx, `UPDATE {p}conversation_members SET archived_at = ? WHERE id = ?`, at, c.memberID); err != nil {
				return err
			}
		}
		if !shared {
			return nil
		}
		if in.Title != nil {
			if _, err := x.exec(ctx, `UPDATE {p}conversations SET title = ? WHERE id = ?`, *in.Title, conv); err != nil {
				return err
			}
		}
		if len(in.Metadata) > 0 {
			if _, err := x.exec(ctx, `UPDATE {p}conversations SET metadata = ? WHERE id = ?`, rawOrNil(in.Metadata), conv); err != nil {
				return err
			}
		}
		_, rev, err := s.bump(ctx, x, conv, false)
		if err != nil {
			return err
		}
		return s.hintMembers(ctx, x, conv, rev)
	})
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, sc, conv)
}

// AddMember adds userID to a group (owner or admin only).
func (s *Service) AddMember(ctx context.Context, sc Scope, conv, userID, role string) error {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return err
	}
	if userID == "" || len(userID) > 64 {
		return invalid("user_id", "user_id is 1 to 64 characters.")
	}
	if role == "" {
		role = RoleMember
	}
	if role != RoleMember && role != RoleAdmin {
		return invalid("role", "Role must be admin or member.")
	}
	if c.Type != "group" {
		return forbidden("Members can only be added to a group.")
	}
	if c.Role == RoleMember {
		return forbidden("Only an owner or admin can add members.")
	}
	if err := s.authorize(ctx, sc, ActionAddMember, conv); err != nil {
		return err
	}
	return s.tx(ctx, func(x q) error {
		now := timestamp(s.now())
		res, err := x.exec(ctx, `UPDATE {p}conversation_members SET left_at = NULL, role = ?, joined_at = ? WHERE conversation_id = ? AND user_id = ? AND left_at IS NOT NULL`, role, now, conv, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var exists int
			if err := x.row(ctx, `SELECT COUNT(*) FROM {p}conversation_members WHERE conversation_id = ? AND user_id = ?`, conv, userID).Scan(&exists); err != nil {
				return err
			}
			if exists > 0 {
				return nil
			}
			if _, err := x.exec(ctx, `INSERT INTO {p}conversation_members (conversation_id, user_id, role, last_read_seq, joined_at) VALUES (?, ?, ?, 0, ?)`, conv, userID, role, now); err != nil {
				return err
			}
		}
		_, rev, err := s.bump(ctx, x, conv, false)
		if err != nil {
			return err
		}
		return s.hintMembers(ctx, x, conv, rev)
	})
}

// RemoveMember removes userID (owner/admin), or lets sc's user leave. The
// removed user's API calls and channel auth fail at once.
func (s *Service) RemoveMember(ctx context.Context, sc Scope, conv, userID string) error {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return err
	}
	if userID != sc.User.ID {
		if c.Role == RoleMember {
			return forbidden("Only an owner or admin can remove members.")
		}
		var role string
		err := s.db().row(ctx, `SELECT role FROM {p}conversation_members WHERE conversation_id = ? AND user_id = ? AND left_at IS NULL`, conv, userID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if role == RoleOwner || (role == RoleAdmin && c.Role != RoleOwner) {
			return forbidden("You cannot remove this member.")
		}
	}
	if err := s.authorize(ctx, sc, ActionRemoveMember, conv); err != nil {
		return err
	}
	err = s.tx(ctx, func(x q) error {
		if _, err := x.exec(ctx, `UPDATE {p}conversation_members SET left_at = ? WHERE conversation_id = ? AND user_id = ? AND left_at IS NULL`, timestamp(s.now()), conv, userID); err != nil {
			return err
		}
		_, rev, err := s.bump(ctx, x, conv, false)
		if err != nil {
			return err
		}
		if err := s.outbox(ctx, x, ConversationChannel(conv), "member.removed", map[string]any{"user": userID}); err != nil {
			return err
		}
		if err := s.outbox(ctx, x, UserChannel(userID), "conversation.removed", map[string]any{"id": conv}); err != nil {
			return err
		}
		return s.hintMembers(ctx, x, conv, rev)
	})
	if err == nil && s.cfg.Removed != nil {
		s.cfg.Removed(ctx, conv, userID)
	}
	return err
}

// ---- messages ----

const msgColumns = `id, conversation_id, seq, rev, sender_id, kind, text, metadata, reply_to_seq, client_id, created_at, edited_at, deleted_at`

func scanMsg(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var sender, meta, client nullText
	var reply sql.NullInt64
	var created, edited, deleted nullTime
	if err := row.Scan(&m.ID, &m.conversationID, &m.Seq, &m.Rev, &sender, &m.Kind, &m.Text, &meta, &reply, &client, &created, &edited, &deleted); err != nil {
		return nil, err
	}
	if sender.Valid {
		v := sender.S
		m.Sender = &v
	}
	if meta.Valid && meta.S != "" && meta.S != "null" {
		m.Metadata = json.RawMessage(meta.S)
	}
	if reply.Valid {
		v := reply.Int64
		m.ReplyTo = &v
	}
	if client.Valid {
		v := client.S
		m.ClientID = &v
	}
	m.CreatedAt = created.Time
	m.EditedAt = edited.ptr()
	m.DeletedAt = deleted.ptr()
	m.Reactions = map[string][]string{}
	return &m, nil
}

func (s *Service) messages(ctx context.Context, x q, query string, args ...any) ([]Message, error) {
	rows, err := x.query(ctx, `SELECT `+msgColumns+` FROM {p}messages WHERE `+query, args...)
	if err != nil {
		return nil, err
	}
	out := []Message{}
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, *m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.decorate(ctx, x, out)
}

// decorate adds reactions and sender names.
func (s *Service) decorate(ctx context.Context, x q, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	index := map[string]int{}
	ids := make([]any, 0, len(msgs))
	senders := map[string]bool{}
	for i := range msgs {
		index[msgs[i].ID] = i
		ids = append(ids, msgs[i].ID)
		if msgs[i].Sender != nil {
			senders[*msgs[i].Sender] = true
		}
	}
	for start := 0; start < len(ids); start += 200 {
		end := start + 200
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		rows, err := x.query(ctx, `SELECT message_id, emoji, user_id FROM {p}reactions WHERE message_id IN (?`+strings.Repeat(", ?", len(chunk)-1)+`) ORDER BY id`, chunk...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var mid, emoji, uid string
			if err := rows.Scan(&mid, &emoji, &uid); err != nil {
				rows.Close()
				return err
			}
			m := &msgs[index[mid]]
			m.Reactions[emoji] = append(m.Reactions[emoji], uid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	list := make([]string, 0, len(senders))
	for id := range senders {
		list = append(list, id)
	}
	sort.Strings(list)
	names, err := s.names(ctx, list)
	if err != nil {
		return err
	}
	for i := range msgs {
		if msgs[i].Sender != nil {
			msgs[i].Name = names[*msgs[i].Sender].Name
		}
	}
	return nil
}

func (s *Service) message(ctx context.Context, x q, conv string, seq int64) (*Message, error) {
	msgs, err := s.messages(ctx, x, `conversation_id = ? AND seq = ?`, conv, seq)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, ErrNotFound
	}
	return &msgs[0], nil
}

// SendInput is a new message.
type SendInput struct {
	Text     string          `json:"text"`
	ClientID string          `json:"client_id"`
	ReplyTo  *int64          `json:"reply_to"`
	Metadata json.RawMessage `json:"metadata"`
}

// Send stores a message from sc's user. A send with a client_id the same
// sender already used returns that message (created false).
func (s *Service) Send(ctx context.Context, sc Scope, conv string, in SendInput) (*Message, bool, error) {
	if strings.TrimSpace(in.Text) == "" {
		return nil, false, invalid("text", "The message is empty.")
	}
	if utf8.RuneCountInString(in.Text) > s.cfg.MaxText {
		return nil, false, invalid("text", fmt.Sprintf("The message may be at most %d characters.", s.cfg.MaxText))
	}
	if len(in.ClientID) > 64 {
		return nil, false, invalid("client_id", "client_id may be at most 64 characters.")
	}
	if err := checkObject("metadata", in.Metadata); err != nil {
		return nil, false, err
	}
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return nil, false, err
	}
	if err := s.authorize(ctx, sc, ActionSend, conv); err != nil {
		return nil, false, err
	}
	if in.ClientID != "" {
		if m, err := s.byClientID(ctx, conv, sc.User.ID, in.ClientID); err != nil || m != nil {
			return m, false, err
		}
	}
	if in.ReplyTo != nil && (*in.ReplyTo < 1 || *in.ReplyTo > c.LastSeq) {
		return nil, false, invalid("reply_to", "reply_to is not a message of this conversation.")
	}
	id := newULID(s.now())
	var seq int64
	err = s.tx(ctx, func(x q) error {
		var rev int64
		var err error
		seq, rev, err = s.bump(ctx, x, conv, true)
		if err != nil {
			return err
		}
		_, err = x.exec(ctx, `INSERT INTO {p}messages (id, conversation_id, seq, rev, sender_id, kind, text, metadata, reply_to_seq, client_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'text', ?, ?, ?, ?, ?)`,
			id, conv, seq, rev, sc.User.ID, in.Text, rawOrNil(in.Metadata), in.ReplyTo, nullable(in.ClientID), timestamp(s.now()))
		if err != nil {
			return err
		}
		if err := s.outbox(ctx, x, ConversationChannel(conv), "message", map[string]any{"seq": seq, "from": sc.User.ID, "rev": rev}); err != nil {
			return err
		}
		return s.hintMembers(ctx, x, conv, rev)
	})
	if err != nil {
		if in.ClientID != "" && isUnique(err) {
			if m, err2 := s.byClientID(ctx, conv, sc.User.ID, in.ClientID); err2 == nil && m != nil {
				return m, false, nil
			}
		}
		return nil, false, err
	}
	m, err := s.message(ctx, s.db(), conv, seq)
	return m, true, err
}

func (s *Service) byClientID(ctx context.Context, conv, sender, clientID string) (*Message, error) {
	msgs, err := s.messages(ctx, s.db(), `conversation_id = ? AND sender_id = ? AND client_id = ?`, conv, sender, clientID)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	return &msgs[0], nil
}

// SyncInput reads messages: Before for history, otherwise After and SinceRev.
type SyncInput struct {
	After    int64
	SinceRev *int64
	Before   int64
	Limit    int
}

// Page is the answer of [Service.Sync].
type Page struct {
	Messages []Message `json:"messages"`
	Changes  []Message `json:"changes"`
	Rev      int64     `json:"rev"`
	LastSeq  int64     `json:"last_seq"`
	HasMore  bool      `json:"has_more"`
}

// Sync returns the messages after a seq plus the older ones that changed
// since a rev (edits, deletes, reactions), or a page of history.
func (s *Service) Sync(ctx context.Context, sc Scope, conv string, in SyncInput) (*Page, error) {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sc, ActionView, conv); err != nil {
		return nil, err
	}
	limit := clampLimit(in.Limit, 50)
	p := &Page{Rev: c.Rev, LastSeq: c.LastSeq, Changes: []Message{}}
	x := s.db()
	if in.Before > 0 {
		msgs, err := s.messages(ctx, x, `conversation_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`, conv, in.Before, limit+1)
		if err != nil {
			return nil, err
		}
		if len(msgs) > limit {
			msgs, p.HasMore = msgs[:limit], true
		}
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
		p.Messages = msgs
		return p, nil
	}
	msgs, err := s.messages(ctx, x, `conversation_id = ? AND seq > ? ORDER BY seq LIMIT ?`, conv, in.After, limit+1)
	if err != nil {
		return nil, err
	}
	if len(msgs) > limit {
		msgs, p.HasMore = msgs[:limit], true
	}
	p.Messages = msgs
	if in.SinceRev != nil && in.After > 0 {
		const max = 100
		changes, err := s.messages(ctx, x, `conversation_id = ? AND seq <= ? AND rev > ? AND rev <= ? ORDER BY rev LIMIT ?`, conv, in.After, *in.SinceRev, c.Rev, max+1)
		if err != nil {
			return nil, err
		}
		if len(changes) > max {
			changes = changes[:max]
			p.Rev = changes[max-1].Rev
			p.HasMore = true
		}
		p.Changes = changes
	}
	return p, nil
}

func (s *Service) change(ctx context.Context, conv string, seq int64, fn func(x q, m *Message, rev int64) (event string, err error)) (*Message, error) {
	var event string
	var rev int64
	err := s.tx(ctx, func(x q) error {
		m, err := s.message(ctx, x, conv, seq)
		if err != nil {
			return err
		}
		_, rev, err = s.bump(ctx, x, conv, false)
		if err != nil {
			return err
		}
		event, err = fn(x, m, rev)
		if err != nil || event == "" {
			return err
		}
		if _, err := x.exec(ctx, `UPDATE {p}messages SET rev = ? WHERE id = ?`, rev, m.ID); err != nil {
			return err
		}
		if err := s.outbox(ctx, x, ConversationChannel(conv), event, map[string]any{"seq": seq, "rev": rev}); err != nil {
			return err
		}
		return s.hintMembers(ctx, x, conv, rev)
	})
	if errors.Is(err, errUnchanged) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return s.message(ctx, s.db(), conv, seq)
}

// errUnchanged rolls back a change that turned out to change nothing.
var errUnchanged = errors.New("unchanged")

// Edit changes the text (and metadata) of sc's user's own message.
func (s *Service) Edit(ctx context.Context, sc Scope, conv string, seq int64, text string, metadata json.RawMessage) (*Message, error) {
	if strings.TrimSpace(text) == "" {
		return nil, invalid("text", "The message is empty.")
	}
	if utf8.RuneCountInString(text) > s.cfg.MaxText {
		return nil, invalid("text", fmt.Sprintf("The message may be at most %d characters.", s.cfg.MaxText))
	}
	if err := checkObject("metadata", metadata); err != nil {
		return nil, err
	}
	if _, err := s.member(ctx, s.db(), sc, conv); err != nil {
		return nil, err
	}
	m, err := s.message(ctx, s.db(), conv, seq)
	if err != nil {
		return nil, err
	}
	if m.Sender == nil || *m.Sender != sc.User.ID {
		return nil, forbidden("Only the sender can edit a message.")
	}
	if m.DeletedAt != nil {
		return nil, conflict("The message was deleted.")
	}
	if err := s.authorize(ctx, sc, ActionEdit, conv); err != nil {
		return nil, err
	}
	return s.change(ctx, conv, seq, func(x q, m *Message, rev int64) (string, error) {
		if m.DeletedAt != nil {
			return "", conflict("The message was deleted.")
		}
		query := `UPDATE {p}messages SET text = ?, edited_at = ? WHERE id = ?`
		args := []any{text, timestamp(s.now()), m.ID}
		if len(metadata) > 0 {
			query = `UPDATE {p}messages SET text = ?, edited_at = ?, metadata = ? WHERE id = ?`
			args = []any{text, timestamp(s.now()), rawOrNil(metadata), m.ID}
		}
		_, err := x.exec(ctx, query, args...)
		return "message.updated", err
	})
}

// Delete withdraws a message (its sender, or an owner/admin). It keeps its
// seq and clears text, metadata and reactions.
func (s *Service) Delete(ctx context.Context, sc Scope, conv string, seq int64) (*Message, error) {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return nil, err
	}
	m, err := s.message(ctx, s.db(), conv, seq)
	if err != nil {
		return nil, err
	}
	own := m.Sender != nil && *m.Sender == sc.User.ID
	if !own && c.Role == RoleMember {
		return nil, forbidden("Only the sender or an admin can delete a message.")
	}
	if err := s.authorize(ctx, sc, ActionDelete, conv); err != nil {
		return nil, err
	}
	if m.DeletedAt != nil {
		return m, nil
	}
	return s.change(ctx, conv, seq, func(x q, m *Message, rev int64) (string, error) {
		if m.DeletedAt != nil {
			return "", errUnchanged
		}
		if _, err := x.exec(ctx, `UPDATE {p}messages SET text = '', metadata = NULL, deleted_at = ? WHERE id = ?`, timestamp(s.now()), m.ID); err != nil {
			return "", err
		}
		_, err := x.exec(ctx, `DELETE FROM {p}reactions WHERE message_id = ?`, m.ID)
		return "message.deleted", err
	})
}

// React adds (add true) or removes sc's user's reaction. Both are idempotent.
func (s *Service) React(ctx context.Context, sc Scope, conv string, seq int64, emoji string, add bool) (*Message, error) {
	if emoji == "" || len(emoji) > 32 {
		return nil, invalid("emoji", "emoji is 1 to 32 bytes.")
	}
	if _, err := s.member(ctx, s.db(), sc, conv); err != nil {
		return nil, err
	}
	m, err := s.message(ctx, s.db(), conv, seq)
	if err != nil {
		return nil, err
	}
	if add && m.DeletedAt != nil {
		return nil, conflict("The message was deleted.")
	}
	if err := s.authorize(ctx, sc, ActionReact, conv); err != nil {
		return nil, err
	}
	has := false
	for _, uid := range m.Reactions[emoji] {
		if uid == sc.User.ID {
			has = true
		}
	}
	if has == add {
		return m, nil
	}
	return s.change(ctx, conv, seq, func(x q, m *Message, rev int64) (string, error) {
		var res sql.Result
		var err error
		if add {
			res, err = x.exec(ctx, `INSERT INTO {p}reactions (message_id, user_id, emoji, created_at) VALUES (?, ?, ?, ?)`, m.ID, sc.User.ID, emoji, timestamp(s.now()))
			if isUnique(err) {
				return "", errUnchanged
			}
		} else {
			res, err = x.exec(ctx, `DELETE FROM {p}reactions WHERE message_id = ? AND user_id = ? AND emoji = ?`, m.ID, sc.User.ID, emoji)
		}
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return "", errUnchanged
		}
		return "reaction", nil
	})
}

// Read marks sc's user's messages read up to seq; it never moves back. It
// returns the read position and the unread count.
func (s *Service) Read(ctx context.Context, sc Scope, conv string, seq int64) (int64, int64, error) {
	c, err := s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return 0, 0, err
	}
	if seq > c.LastSeq {
		seq = c.LastSeq
	}
	if seq > c.LastReadSeq {
		err := s.tx(ctx, func(x q) error {
			res, err := x.exec(ctx, `UPDATE {p}conversation_members SET last_read_seq = ? WHERE id = ? AND last_read_seq < ?`, seq, c.memberID, seq)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			if err := s.outbox(ctx, x, ConversationChannel(conv), "read", map[string]any{"user": sc.User.ID, "seq": seq}); err != nil {
				return err
			}
			return s.outbox(ctx, x, UserChannel(sc.User.ID), "conversation", map[string]any{"id": conv, "rev": c.Rev})
		})
		if err != nil {
			return 0, 0, err
		}
	}
	c, err = s.member(ctx, s.db(), sc, conv)
	if err != nil {
		return 0, 0, err
	}
	return c.LastReadSeq, c.Unread, nil
}

// Typing sends an ephemeral typing hint straight to the conversation's
// channel (not stored, not through the outbox).
func (s *Service) Typing(ctx context.Context, sc Scope, conv, step string) error {
	if _, err := s.member(ctx, s.db(), sc, conv); err != nil {
		return err
	}
	if s.cfg.Publisher == nil {
		return nil
	}
	data := map[string]any{"from": sc.User.ID}
	if step != "" && len(step) <= 32 {
		data["step"] = step
	}
	payload, _ := json.Marshal(data)
	return s.cfg.Publisher.Publish(ctx, ConversationChannel(conv), "typing", payload)
}

// Search finds messages of the conversation containing q.
func (s *Service) Search(ctx context.Context, sc Scope, conv, query string) ([]Message, error) {
	if utf8.RuneCountInString(strings.TrimSpace(query)) < 2 {
		return nil, invalid("q", "Search for at least 2 characters.")
	}
	if _, err := s.member(ctx, s.db(), sc, conv); err != nil {
		return nil, err
	}
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(query)) + "%"
	msgs, err := s.messages(ctx, s.db(), `conversation_id = ? AND deleted_at IS NULL AND LOWER(text) LIKE ? ESCAPE '\' ORDER BY seq DESC LIMIT 50`, conv, like)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// AuthorizeChannel tells whether userID may subscribe to channel:
// private-chat.{id} for current members, private-chat-user.{id} for that
// user. Use it in the framework's /broadcasting/auth.
func (s *Service) AuthorizeChannel(ctx context.Context, sc Scope, channel string) (bool, error) {
	if sc.User.ID == "" {
		return false, nil
	}
	if id, ok := strings.CutPrefix(channel, "private-chat-user."); ok {
		return id == sc.User.ID, nil
	}
	if id, ok := strings.CutPrefix(channel, "private-chat."); ok {
		_, err := s.member(ctx, s.db(), sc, id)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	return false, nil
}

// ---- helpers ----

func checkObject(field string, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] != '{' || !json.Valid(raw) {
		return invalid(field, field+" must be a JSON object.")
	}
	if len(raw) > 16*1024 {
		return invalid(field, field+" may be at most 16 KB.")
	}
	return nil
}

func rawOrNil(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return string(raw)
}

func clampLimit(n, def int) int {
	if n <= 0 {
		return def
	}
	if n > 100 {
		return 100
	}
	return n
}
