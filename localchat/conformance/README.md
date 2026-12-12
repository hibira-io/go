# localchat conformance

A module of its own (so SQL drivers stay out of `github.com/hibira-io/go`):

- `go test ./...` runs the outbox, lease, dead-letter and concurrency tests
  against every database in `LOCALCHAT_DATABASES` (comma-separated:
  `sqlite::memory:`, `postgres://…`, `mysql://user:pass@tcp(host:3306)/db`).
- `go run ./server` serves localchat for the shared HTTP suite in
  [hibira-io/chat-ui spec/conformance](https://github.com/hibira-io/chat-ui/tree/main/spec/conformance):

```sh
DATABASE_URL=sqlite:/tmp/chat.db go run ./server &
CHAT_BASE_URL=http://127.0.0.1:8090/api/chat CHAT_TOKEN_A=token-a CHAT_TOKEN_B=token-b \
CHAT_TOKEN_C=token-c CHAT_TOKEN_T=token-t CHAT_AUTH_URL=http://127.0.0.1:8090/broadcasting/auth \
node --test ../chat-ui/spec/conformance/conformance.test.mjs
```

中文摘要：此模組用真實資料庫（SQLite、PostgreSQL、MySQL）測試 localchat 的 outbox、租約、dead letter 與併發，並提供跑共用相容性測試的伺服器。
