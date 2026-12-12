// Package localchat is a customer-managed chat backend: conversations,
// members, messages, read receipts and reactions live in your own database,
// and Hibira only carries small "something changed" hints on private
// channels.
//
// It implements the shared Hibira Chat specification v1.1
// (https://github.com/hibira-io/chat-ui/tree/main/spec): the HTTP routes in
// spec/openapi.yaml, the tables in spec/schema.md, and the delivery rules in
// spec/README.md. Any page built on @hibira-io/chat-ui talks to it unchanged.
//
// It uses database/sql only, so it works with SQLite, PostgreSQL and MySQL
// through the driver your application already imports, and it adds no
// dependency to your module. Framework packages (Gin, Echo, Fiber, Laravel
// Go) wrap the same [Service].
//
//	svc, err := localchat.New(localchat.Config{
//		DB:       db,
//		Dialect:  localchat.Postgres,
//		Identity: func(r *http.Request) (*localchat.User, error) { return currentUser(r), nil },
//	})
//	http.Handle("/api/chat/", http.StripPrefix("/api/chat", svc.Handler()))
//	go localchat.NewWorker(svc, localchat.ClientPublisher(hibira.FromEnv())).Run(ctx)
//
// Every change and its hint are written in one transaction (the outbox), and
// the [Worker] publishes hints after commit with retries, leases and a dead
// letter. Hints carry seq, rev and user IDs only, never message text. A
// failure is returned as an error: localchat never falls back to Hibira's
// Managed Chat API.
//
// Preview: the API may change before 1.0.
package localchat
