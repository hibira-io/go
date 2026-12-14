# Changelog

## Unreleased

- New package `localchat` (Preview): customer-managed chat that stores conversations, members, messages, read receipts and reactions in your own database through `database/sql` (SQLite, PostgreSQL, MySQL/MariaDB), serves the Hibira Chat spec v1.1 routes for `@hibira-io/chat-ui`, and publishes hint-only events (`seq`, `rev`, user IDs) through a transactional outbox with leases, backoff and a dead letter. No new dependency in the core module.
- Live Chat's widget script now loads from `https://api.hibira.io/live-chat/w/v1.js`, Live Chat's new address. The old `https://chat.hibira.io/w/v1.js` keeps working; sites with a Content Security Policy should allow `https://api.hibira.io`.
- `approvals.Wait`: when the deadline passes during a request, it returns the last pending approval with the context's error instead of nil.

## 0.3.0

- `waitingroom.Guard.FailOpen`: let visitors without a pass through when
  the waiting page doesn't answer within `FailOpenTimeout` (default 1.5 s;
  a timeout, network error or 5xx), instead of sending them to a page that
  won't load. One check per room, shared and kept 15 seconds
  (`Guard.Reachable`). `Decision.FailOpen` and `OnFailOpen` report it.

- The Gin, Echo and Fiber modules moved to their own repositories before
  their first release: [hibira-io/gin](https://github.com/hibira-io/gin),
  [hibira-io/echo](https://github.com/hibira-io/echo) and
  [hibira-io/fiber](https://github.com/hibira-io/fiber)
  (`github.com/hibira-io/gin` and so on).

## v0.2.0

- New core package `github.com/hibira-io/go` (`hibira.Client`): publish
  events (`Trigger`, `Publish`, `TriggerBatch`), channel info (`Channels`,
  `Channel`, `Users`), `TerminateUserConnections`, channel authorization and
  user sign-in (`AuthorizeChannel`, `AuthenticateUser`), webhook
  verification, push notifications (`PushToInterests`, `PushToUsers`,
  `PushToken`, `DeletePushUser`) and the Chat API. `net/http` handlers
  `AuthHandler`, `UserAuthHandler` and `WebhookHandler`. `FromEnv` reads the
  `HIBIRA_*` settings. Still no dependencies.
- New `github.com/hibira-io/go/stream`: stream LLM output to a channel for
  `useStream()` (`io.Writer`, batching, size limit, final text).
- New `github.com/hibira-io/go/livechat`: `UserHash` and `Snippet` for Live
  Chat verified visitors.

## v0.1.0

- First release of `github.com/hibira-io/go`, the Go packages for Hibira,
  moved here from the `go/` folders of hibira-io/approvals and
  hibira-io/waiting-room (those were never tagged):
  - `github.com/hibira-io/go/approvals`: ask a person for a decision through
    the hosted approvals API and verify decision callbacks.
  - `github.com/hibira-io/go/waitingroom`: waiting room pass check,
    `SignUser` and a `net/http` middleware.
