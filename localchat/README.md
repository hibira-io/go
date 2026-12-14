# localchat: chat in your own database (Preview)

`github.com/hibira-io/go/localchat` is a **customer-managed** chat backend for
Go. Conversations, members, messages, read receipts and reactions live in
**your** database (SQLite, PostgreSQL or MySQL/MariaDB through
`database/sql`), your users sign in the way they already do, and Hibira only
carries small "something changed" hints on private channels. It needs a
Hibira Realtime app, not a Chat API subscription.

It implements the shared [Hibira Chat specification v1.1](https://github.com/hibira-io/chat-ui/tree/main/spec)
(routes, tables, delivery rules) and passes its conformance suite, so pages
built on [`@hibira-io/chat-ui`](https://github.com/hibira-io/chat-ui) work
unchanged. For chat that Hibira stores for you, use the Chat API client in
the root package instead (`client.SendMessage` …). The two are separate:
localchat never calls the Chat API and never falls back to it.

> Preview: the Go API may change before 1.0. The HTTP routes and tables
> follow the versioned spec.

## Set up

```go
import (
	hibira "github.com/hibira-io/go"
	"github.com/hibira-io/go/localchat"
)

svc, err := localchat.New(localchat.Config{
	DB:      db,                 // your *sql.DB
	Dialect: localchat.Postgres, // or localchat.SQLite, localchat.MySQL
	Identity: func(r *http.Request) (*localchat.User, error) {
		u := currentUser(r) // your session or token auth
		if u == nil {
			return nil, nil // 401
		}
		return &localchat.User{ID: strconv.FormatInt(u.ID, 10), Name: u.Name}, nil
	},
})
if err := svc.Migrate(ctx); err != nil { // or ship localchat.Schema(...) as your own migration
	log.Fatal(err)
}

client := hibira.FromEnv() // HIBIRA_APP_ID, HIBIRA_APP_KEY, HIBIRA_APP_SECRET
http.Handle("/api/chat/", http.StripPrefix("/api/chat", svc.Handler()))
http.Handle("/broadcasting/auth", svc.ChannelAuthHandler(client))

// Publish the outbox: run one or more workers next to your server.
go localchat.NewWorker(svc, localchat.ClientPublisher(client)).Run(ctx)
```

In the browser, point chat-ui (or any Pusher-protocol client) at Hibira with
`/broadcasting/auth` as the channel authorization endpoint and
`/api/chat` as the backend.

| Config | What it does |
| --- | --- |
| `Identity` | The signed-in user of a request. Required. IDs are strings (≤ 64), so integer, UUID and ULID keys all work. Packages never create a user table. |
| `Names` | Display names for user IDs, shown on members and messages. |
| `Tenant` | Scope every query by tenant; another tenant's conversation is a 404. |
| `Authorize` | Your policy hook: return an error to deny an action (`message.send`, `member.add`, …). |
| `Removed` | Runs after a member is removed, e.g. `client.TerminateUserConnections`. |
| `Prefix` | Table prefix, default `chat_`. |
| `MaxText`, `SendsPerMinute`, `ReadsPerMinute` | Defaults 4,000 characters, 30 sends and 120 reads per user per minute (`-1` turns a limit off). |

## How a message travels

1. `POST /api/chat/conversations/{id}/messages` checks the user is a member
   (non-members get **404**), then in **one transaction** allocates the next
   `seq` under the conversation's row lock, stores the message and writes an
   outbox row.
2. After commit, a `Worker` claims outbox rows with a lease and publishes
   `message {seq, from, rev}` on `private-chat.{id}` and
   `conversation {id, rev}` on each member's `private-chat-user.{userId}`.
   Failures retry with backoff (1 s doubling to 5 min, ±20% jitter) up to 12
   attempts, then the row is dead (kept for inspection).
3. Pages load what they have not seen from your API
   (`GET …/messages?after=&since_rev=`), which also returns edits, deletes and
   reactions they missed.

Hints carry `seq`, `rev` and user IDs only, **never message text, names or
attachments**. Realtime outages never lose messages: your database is the
source of truth, and pages poll as a fallback. Delivery of hints is at least
once; duplicates are harmless.

## Routes

All of [spec/openapi.yaml](https://github.com/hibira-io/chat-ui/blob/main/spec/openapi.yaml)
except attachments: `GET /me`, `GET|POST /conversations`,
`GET|PATCH /conversations/{id}`, `GET|POST /conversations/{id}/members`,
`DELETE /conversations/{id}/members/{user}`, `GET|POST …/messages`,
`PATCH|DELETE …/messages/{seq}`, `POST|DELETE …/messages/{seq}/reactions`,
`POST …/read`, `POST …/typing`, `GET …/search?q=`. Errors use
`{"error": {"code", "message"}}`.

Framework packages that authenticate on their own call `svc.Route(w, r,
localchat.Scope{User: …})`, and use `svc.AuthorizeChannel` in their
broadcasting auth.

## Operations

- `svc.Stats(ctx)`: pending, dead and published outbox rows.
- `svc.Retry(ctx)`: make dead rows pending again.
- `svc.Prune(ctx, 24*time.Hour)`: delete published rows (schedule it; nothing
  is pruned automatically).
- localchat never logs message bodies or tokens; a failed publish keeps only
  the HTTP status in `last_error`.

## Compatibility

| | Status |
| --- | --- |
| Direct + group conversations, roles, send, history, sync, edit, delete, read receipts, unread counts, typing, idempotent send (`client_id`), outbox | Yes |
| Reactions, replies (`reply_to`), metadata, search, archive/mute | Yes |
| Attachments, mentions, pins, forwarding, moderation, blocking, retention | Not yet |
| Push notifications, AI replies, translation | Not included (would send content out; off by design) |
| Databases | SQLite (modernc, mattn), PostgreSQL 13+, MySQL 8, MariaDB 10.6+ |
| Go | 1.21+ (no new dependency in your module) |

Tested in CI against SQLite, PostgreSQL and MySQL with the shared
conformance suite (see [conformance/](conformance/)).

## 中文摘要

`localchat` 是「客戶自管」的 Go 聊天後端：對話、成員、訊息、已讀、表情都存在你自己的資料庫（SQLite、PostgreSQL、MySQL/MariaDB，透過 `database/sql`），使用者用你原本的登入方式驗證，Hibira 只在私有頻道上傳「有變更」的提示（seq、rev、使用者 ID），不傳訊息內容。訊息與 outbox 在同一個交易中寫入，`Worker` 在 commit 後以租約、退避重試與 dead letter 發送提示；即時連線中斷也不會遺失訊息。不需要 Chat API 訂閱，也不會自動退回 Managed Chat。目前為 Preview。
