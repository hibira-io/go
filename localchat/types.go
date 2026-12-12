package localchat

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// User is the signed-in user as the app's identity resolver sees them. ID
// is the app's own key as a string (integer, UUID, ULID ... up to 64
// characters).
type User struct {
	ID        string  `json:"id"`
	Name      string  `json:"name,omitempty"`
	AvatarURL *string `json:"avatar_url,omitempty"`
}

// Member of a conversation.
type Member struct {
	UserID      string    `json:"user_id"`
	Role        string    `json:"role"`
	Name        string    `json:"name,omitempty"`
	LastReadSeq int64     `json:"last_read_seq"`
	JoinedAt    time.Time `json:"joined_at"`
}

// Conversation as the signed-in member sees it.
type Conversation struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	Title         *string         `json:"title"`
	Visibility    string          `json:"visibility"`
	Metadata      json.RawMessage `json:"metadata"`
	LastSeq       int64           `json:"last_seq"`
	Rev           int64           `json:"rev"`
	Unread        int64           `json:"unread"`
	LastReadSeq   int64           `json:"last_read_seq"`
	LastMessageAt *time.Time      `json:"last_message_at"`
	Muted         bool            `json:"muted"`
	Archived      bool            `json:"archived"`
	Role          string          `json:"role"`
	Channel       string          `json:"channel"`
	Members       []Member        `json:"members,omitempty"`

	tenant string
}

// Message in the shape of spec/openapi.yaml.
type Message struct {
	ID        string              `json:"id"`
	Seq       int64               `json:"seq"`
	Rev       int64               `json:"rev"`
	Sender    *string             `json:"sender"`
	Name      string              `json:"name,omitempty"`
	Kind      string              `json:"kind"`
	Text      string              `json:"text"`
	Metadata  json.RawMessage     `json:"metadata"`
	ReplyTo   *int64              `json:"reply_to"`
	ClientID  *string             `json:"client_id"`
	Reactions map[string][]string `json:"reactions"`
	CreatedAt time.Time           `json:"created_at"`
	EditedAt  *time.Time          `json:"edited_at"`
	DeletedAt *time.Time          `json:"deleted_at"`

	conversationID string
}

// Roles.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// Action names passed to [Config.Authorize].
type Action string

// Actions an app's policy hook may deny.
const (
	ActionCreate       Action = "conversation.create"
	ActionView         Action = "conversation.view"
	ActionUpdate       Action = "conversation.update"
	ActionAddMember    Action = "member.add"
	ActionRemoveMember Action = "member.remove"
	ActionSend         Action = "message.send"
	ActionEdit         Action = "message.edit"
	ActionDelete       Action = "message.delete"
	ActionReact        Action = "message.react"
)

// Error is an API error with the spec's code and HTTP status.
type Error struct {
	Status  int               `json:"-"`
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

func (e *Error) Error() string { return "localchat: " + e.Code + ": " + e.Message }

func errorf(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

var (
	// ErrNotFound is returned for a conversation or message that does not
	// exist or that the user is not a member of (never 403, so IDs cannot
	// be probed).
	ErrNotFound = errorf(http.StatusNotFound, "not_found", "Not found.")
	// ErrUnauthenticated is returned when the identity resolver finds no user.
	ErrUnauthenticated = errorf(http.StatusUnauthorized, "unauthenticated", "Sign in to use chat.")
)

func forbidden(msg string) *Error { return errorf(http.StatusForbidden, "forbidden", msg) }
func conflict(msg string) *Error  { return errorf(http.StatusConflict, "conflict", msg) }

func invalid(field, msg string) *Error {
	e := errorf(http.StatusUnprocessableEntity, "invalid", msg)
	e.Details = map[string]string{field: msg}
	return e
}

// StatusOf returns the HTTP status an error answers with.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return http.StatusInternalServerError
}

// ConversationChannel is the private channel of a conversation's hints.
func ConversationChannel(id string) string { return "private-chat." + id }

// UserChannel is the private channel of a user's conversation-list hints.
func UserChannel(userID string) string { return "private-chat-user." + userID }
