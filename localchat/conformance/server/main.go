// Command server serves localchat for the shared conformance suite.
//
//	DATABASE_URL=sqlite:/tmp/chat.db ADDR=127.0.0.1:8090 go run ./server
//
// Bearer tokens token-a, token-b, token-c (tenant t1) and token-t (tenant
// t2) are users 1, 2, 3 and 4. /broadcasting/auth signs with HIBIRA_APP_*
// (defaults are fine for the suite). With HIBIRA_HOST set, a worker
// publishes the outbox to that Hibira server.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"

	hibira "github.com/hibira-io/go"
	"github.com/hibira-io/go/localchat"
	"github.com/hibira-io/go/localchat/conformance"
)

var users = map[string]struct{ id, name, tenant string }{
	"token-a": {"1", "Ada", "t1"},
	"token-b": {"2", "Bo", "t1"},
	"token-c": {"3", "Cy", "t1"},
	"token-t": {"4", "Tia", "t2"},
}

func token(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func main() {
	ctx := context.Background()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "sqlite::memory:"
	}
	db, dialect, err := conformance.Fresh(ctx, url, "chat_")
	if err != nil {
		log.Fatal(err)
	}
	client := hibira.FromEnv()
	if client.AppID == "" {
		client = &hibira.Client{AppID: "1", Key: "key", Secret: "secret"}
	}
	svc, err := localchat.New(localchat.Config{
		DB:      db,
		Dialect: dialect,
		Identity: func(r *http.Request) (*localchat.User, error) {
			u, ok := users[token(r)]
			if !ok {
				return nil, nil
			}
			return &localchat.User{ID: u.id, Name: u.name}, nil
		},
		Tenant: func(r *http.Request) (string, error) { return users[token(r)].tenant, nil },
		Names: func(ctx context.Context, ids []string) (map[string]localchat.User, error) {
			out := map[string]localchat.User{}
			for _, u := range users {
				out[u.id] = localchat.User{ID: u.id, Name: u.name}
			}
			return out, nil
		},
		Publisher: localchat.ClientPublisher(client),
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := svc.Migrate(ctx); err != nil {
		log.Fatal(err)
	}
	if os.Getenv("HIBIRA_HOST") != "" {
		go func() { _ = localchat.NewWorker(svc, localchat.ClientPublisher(client)).Run(ctx) }()
	}
	mux := http.NewServeMux()
	mux.Handle("/api/chat/", http.StripPrefix("/api/chat", svc.Handler()))
	mux.Handle("/broadcasting/auth", svc.ChannelAuthHandler(client))
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	log.Printf("localchat conformance server on http://%s/api/chat (%s)", addr, dialect)
	log.Fatal(http.ListenAndServe(addr, mux))
}
