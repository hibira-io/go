package localchat

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	hibira "github.com/hibira-io/go"
)

// SpecVersion is the chat specification version this package implements.
const SpecVersion = "1.1"

// Handler serves the routes of spec/openapi.yaml relative to where it is
// mounted (mount it with http.StripPrefix, for example at /api/chat).
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(s.serve)
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Hibira-Chat-Spec", SpecVersion)
	w.Header().Set("Cache-Control", "no-store, private")
	if s.cfg.Identity == nil {
		writeError(w, errors.New("localchat: Config.Identity is required"))
		return
	}
	user, err := s.cfg.Identity(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if user == nil || user.ID == "" {
		writeError(w, ErrUnauthenticated)
		return
	}
	sc := Scope{User: *user}
	if s.cfg.Tenant != nil {
		if sc.Tenant, err = s.cfg.Tenant(r); err != nil {
			writeError(w, err)
			return
		}
	}
	s.route(w, r, sc)
}

// Route dispatches one request for an already resolved scope. Framework
// packages that authenticate on their own call it instead of Handler.
func (s *Service) Route(w http.ResponseWriter, r *http.Request, sc Scope) {
	w.Header().Set("X-Hibira-Chat-Spec", SpecVersion)
	w.Header().Set("Cache-Control", "no-store, private")
	s.route(w, r, sc)
}

func (s *Service) route(w http.ResponseWriter, r *http.Request, sc Scope) {
	ctx := r.Context()
	path := strings.Trim(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	if path == "" {
		parts = nil
	}
	method := r.Method
	class := "read"
	if method != http.MethodGet && method != http.MethodHead {
		class = "write"
	}
	if len(parts) >= 3 && parts[0] == "conversations" && parts[2] == "messages" && method == http.MethodPost && len(parts) == 3 {
		class = "send"
	}
	if !s.limit.allow(sc.User.ID, class, s.cfg) {
		w.Header().Set("Retry-After", "60")
		writeError(w, errorf(http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again in a minute."))
		return
	}

	switch {
	case len(parts) == 1 && parts[0] == "me" && method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"user": sc.User, "user_channel": UserChannel(sc.User.ID)})

	case len(parts) == 1 && parts[0] == "conversations" && method == http.MethodGet:
		in := ListInput{Cursor: r.URL.Query().Get("cursor"), Limit: atoi(r.URL.Query().Get("limit"))}
		if v := r.URL.Query().Get("archived"); v != "" {
			b := v == "1" || v == "true"
			in.Archived = &b
		}
		list, next, err := s.List(ctx, sc, in)
		if err != nil {
			writeError(w, err)
			return
		}
		var cursor any
		if next != "" {
			cursor = next
		}
		writeJSON(w, http.StatusOK, map[string]any{"conversations": list, "next_cursor": cursor})

	case len(parts) == 1 && parts[0] == "conversations" && method == http.MethodPost:
		var in CreateInput
		if !decode(w, r, &in) {
			return
		}
		c, created, err := s.Create(ctx, sc, in)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, map[string]any{"conversation": c})

	case len(parts) == 2 && parts[0] == "attachments":
		writeError(w, ErrNotFound)

	case len(parts) >= 2 && parts[0] == "conversations":
		s.conversation(w, r, sc, parts[1], parts[2:])

	default:
		writeError(w, ErrNotFound)
	}
}

func (s *Service) conversation(w http.ResponseWriter, r *http.Request, sc Scope, conv string, rest []string) {
	ctx := r.Context()
	method := r.Method
	switch {
	case len(rest) == 0 && method == http.MethodGet:
		c, err := s.Get(ctx, sc, conv)
		respond(w, http.StatusOK, "conversation", c, err)

	case len(rest) == 0 && method == http.MethodPatch:
		var raw map[string]json.RawMessage
		if !decode(w, r, &raw) {
			return
		}
		var in UpdateInput
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &in)
		_, in.muteSet = raw["muted_until"]
		c, err := s.Update(ctx, sc, conv, in)
		respond(w, http.StatusOK, "conversation", c, err)

	case len(rest) == 1 && rest[0] == "members" && method == http.MethodGet:
		m, err := s.Members(ctx, sc, conv)
		respond(w, http.StatusOK, "members", m, err)

	case len(rest) == 1 && rest[0] == "members" && method == http.MethodPost:
		var in struct {
			UserID string `json:"user_id"`
			Role   string `json:"role"`
		}
		if !decode(w, r, &in) {
			return
		}
		if err := s.AddMember(ctx, sc, conv, in.UserID, in.Role); err != nil {
			writeError(w, err)
			return
		}
		m, err := s.Members(ctx, sc, conv)
		respond(w, http.StatusCreated, "members", m, err)

	case len(rest) == 2 && rest[0] == "members" && method == http.MethodDelete:
		if err := s.RemoveMember(ctx, sc, conv, rest[1]); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case len(rest) == 1 && rest[0] == "messages" && method == http.MethodGet:
		qv := r.URL.Query()
		in := SyncInput{After: atoi64(qv.Get("after")), Before: atoi64(qv.Get("before")), Limit: atoi(qv.Get("limit"))}
		if v := qv.Get("since_rev"); v != "" {
			n := atoi64(v)
			in.SinceRev = &n
		}
		p, err := s.Sync(ctx, sc, conv, in)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, p)

	case len(rest) == 1 && rest[0] == "messages" && method == http.MethodPost:
		var in SendInput
		if !decode(w, r, &in) {
			return
		}
		m, created, err := s.Send(ctx, sc, conv, in)
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		respond(w, status, "message", m, err)

	case len(rest) == 2 && rest[0] == "messages":
		seq := atoi64(rest[1])
		if seq < 1 {
			writeError(w, ErrNotFound)
			return
		}
		switch method {
		case http.MethodPatch:
			var in struct {
				Text     string          `json:"text"`
				Metadata json.RawMessage `json:"metadata"`
			}
			if !decode(w, r, &in) {
				return
			}
			m, err := s.Edit(ctx, sc, conv, seq, in.Text, in.Metadata)
			respond(w, http.StatusOK, "message", m, err)
		case http.MethodDelete:
			m, err := s.Delete(ctx, sc, conv, seq)
			respond(w, http.StatusOK, "message", m, err)
		default:
			writeError(w, errorf(http.StatusMethodNotAllowed, "invalid", "Method not allowed."))
		}

	case len(rest) == 3 && rest[0] == "messages" && rest[2] == "reactions":
		seq := atoi64(rest[1])
		if seq < 1 {
			writeError(w, ErrNotFound)
			return
		}
		var emoji string
		add := method == http.MethodPost
		if add {
			var in struct {
				Emoji string `json:"emoji"`
			}
			if !decode(w, r, &in) {
				return
			}
			emoji = in.Emoji
		} else if method == http.MethodDelete {
			emoji = r.URL.Query().Get("emoji")
		} else {
			writeError(w, errorf(http.StatusMethodNotAllowed, "invalid", "Method not allowed."))
			return
		}
		m, err := s.React(ctx, sc, conv, seq, emoji, add)
		respond(w, http.StatusOK, "message", m, err)

	case len(rest) == 1 && rest[0] == "read" && method == http.MethodPost:
		var in struct {
			Seq int64 `json:"seq"`
		}
		if !decode(w, r, &in) {
			return
		}
		last, unread, err := s.Read(ctx, sc, conv, in.Seq)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"last_read_seq": last, "unread": unread})

	case len(rest) == 1 && rest[0] == "typing" && method == http.MethodPost:
		var in struct {
			Step string `json:"step"`
		}
		if r.ContentLength != 0 && !decode(w, r, &in) {
			return
		}
		if err := s.Typing(ctx, sc, conv, in.Step); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case len(rest) == 1 && rest[0] == "search" && method == http.MethodGet:
		m, err := s.Search(ctx, sc, conv, r.URL.Query().Get("q"))
		respond(w, http.StatusOK, "messages", m, err)

	default:
		writeError(w, ErrNotFound)
	}
}

func respond(w http.ResponseWriter, status int, key string, v any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, map[string]any{key: v})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024+1))
	if err != nil {
		writeError(w, invalid("body", "The request body could not be read."))
		return false
	}
	if len(body) > 64*1024 {
		writeError(w, errorf(http.StatusRequestEntityTooLarge, "too_large", "The request body is too large."))
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		body = []byte("{}")
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeError(w, invalid("body", "The request body must be a JSON object."))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes err in the spec's error shape. Errors that are not an
// *Error answer 500 without their text, and are logged.
func WriteError(w http.ResponseWriter, err error) { writeError(w, err) }

func writeError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		slog.Error("localchat: request failed", "error", err)
		e = errorf(http.StatusInternalServerError, "error", "Something went wrong.")
	}
	writeJSON(w, e.Status, map[string]any{"error": e})
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(offset)))
}

func decodeCursor(c string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || !strings.HasPrefix(string(b), "o:") {
		return 0, errors.New("bad cursor")
	}
	n, err := strconv.Atoi(string(b[2:]))
	if err != nil || n < 0 {
		return 0, errors.New("bad cursor")
	}
	return n, nil
}

// limiter is a fixed one-minute window per user and request class.
type limiter struct {
	mu     sync.Mutex
	window int64
	counts map[string]int
}

func newLimiter() *limiter { return &limiter{counts: map[string]int{}} }

func (l *limiter) allow(user, class string, cfg Config) bool {
	max := cfg.ReadsPerMinute
	if class == "send" {
		max = cfg.SendsPerMinute
	}
	if max < 0 {
		return true
	}
	if class == "write" {
		max = cfg.ReadsPerMinute
		if max < 0 {
			return true
		}
	}
	window := cfg.Now().Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	if window != l.window {
		l.window, l.counts = window, map[string]int{}
	}
	key := class + "\x00" + user
	if l.counts[key] >= max {
		return false
	}
	l.counts[key]++
	return true
}

// ChannelAuthHandler answers pusher-js/Echo channel authorization for the
// chat channels (private-chat.{id} for members, private-chat-user.{id} for
// that user), signing with c. Other channels are refused; put your own
// handler in front for them.
func (s *Service) ChannelAuthHandler(c *hibira.Client) http.Handler {
	return c.AuthHandler(func(r *http.Request, channel string) (bool, *hibira.Member) {
		if s.cfg.Identity == nil {
			return false, nil
		}
		user, err := s.cfg.Identity(r)
		if err != nil || user == nil {
			return false, nil
		}
		sc := Scope{User: *user}
		if s.cfg.Tenant != nil {
			if sc.Tenant, err = s.cfg.Tenant(r); err != nil {
				return false, nil
			}
		}
		ok, err := s.AuthorizeChannel(r.Context(), sc, channel)
		if err != nil {
			slog.Error("localchat: channel auth failed", "error", err)
			return false, nil
		}
		return ok, nil
	})
}
