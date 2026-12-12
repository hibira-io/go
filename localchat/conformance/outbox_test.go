package conformance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibira-io/go/localchat"
)

type recorder struct {
	mu     sync.Mutex
	events []string
	fail   atomic.Int32
}

func (r *recorder) Publish(ctx context.Context, channel, event string, data json.RawMessage) error {
	if r.fail.Load() > 0 {
		r.fail.Add(-1)
		return errors.New("hibira down")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, channel+" "+event+" "+string(data))
	return nil
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

type env struct {
	db   *sql.DB
	svc  *localchat.Service
	now  time.Time
	a, b localchat.Scope
	conv string
}

func each(t *testing.T, fn func(t *testing.T, e *env)) {
	for _, url := range URLs() {
		url := url
		t.Run(strings.SplitN(url, ":", 2)[0], func(t *testing.T) {
			ctx := context.Background()
			prefix := fmt.Sprintf("t%d_", time.Now().UnixNano()%1e9)
			db, d, err := Fresh(ctx, url, prefix)
			if err != nil {
				t.Fatal(err)
			}
			e := &env{db: db, now: time.Now().UTC()}
			e.svc, err = localchat.New(localchat.Config{DB: db, Dialect: d, Prefix: prefix, SendsPerMinute: -1, ReadsPerMinute: -1, Now: func() time.Time { return e.now }})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.svc.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, tbl := range []string{"outbox", "reactions", "messages", "conversation_members", "conversations"} {
					_, _ = db.Exec("DROP TABLE IF EXISTS " + prefix + tbl)
				}
				db.Close()
			})
			e.a = localchat.Scope{User: localchat.User{ID: "1"}}
			e.b = localchat.Scope{User: localchat.User{ID: "2"}}
			c, _, err := e.svc.Create(ctx, e.a, localchat.CreateInput{Type: "direct", Members: []string{"2"}})
			if err != nil {
				t.Fatal(err)
			}
			e.conv = c.ID
			fn(t, e)
		})
	}
}

func drain(t *testing.T, w *localchat.Worker) {
	t.Helper()
	for i := 0; i < 20; i++ {
		n, err := w.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func TestHintsAreWrittenWithTheChangeAndCarryNoText(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		secret := "the launch code is 0000"
		m, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: secret, ClientID: "c1"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Edit(ctx, e.a, e.conv, m.Seq, secret+"!", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.React(ctx, e.b, e.conv, m.Seq, "👍", true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.svc.Read(ctx, e.b, e.conv, m.Seq); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Delete(ctx, e.a, e.conv, m.Seq); err != nil {
			t.Fatal(err)
		}
		rec := &recorder{}
		drain(t, localchat.NewWorker(e.svc, rec))
		got := strings.Join(rec.all(), "\n")
		for _, want := range []string{
			"private-chat." + e.conv + " message ",
			"private-chat." + e.conv + " message.updated ",
			"private-chat." + e.conv + " reaction ",
			"private-chat." + e.conv + " read ",
			"private-chat." + e.conv + " message.deleted ",
			"private-chat-user.2 conversation ",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in\n%s", want, got)
			}
		}
		if strings.Contains(got, "launch") {
			t.Fatalf("a hint carried message text:\n%s", got)
		}
		st, err := e.svc.Stats(ctx)
		if err != nil || st.Pending != 0 || st.Dead != 0 || st.Published == 0 {
			t.Fatalf("stats %+v %v", st, err)
		}
	})
}

func TestARolledBackChangeQueuesNothing(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		before, _ := e.svc.Stats(ctx)
		// reply_to a seq that does not exist fails before anything is stored
		bad := int64(99)
		if _, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: "x", ReplyTo: &bad}); localchat.StatusOf(err) != 422 {
			t.Fatalf("err %v", err)
		}
		// an outsider's send is a 404 and stores nothing
		if _, _, err := e.svc.Send(ctx, localchat.Scope{User: localchat.User{ID: "3"}}, e.conv, localchat.SendInput{Text: "x"}); localchat.StatusOf(err) != 404 {
			t.Fatalf("err %v", err)
		}
		after, _ := e.svc.Stats(ctx)
		if after != before {
			t.Fatalf("outbox changed: %+v -> %+v", before, after)
		}
	})
}

func TestFailedPublishesBackOffThenGoDead(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		if _, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: "hi"}); err != nil {
			t.Fatal(err)
		}
		rec := &recorder{}
		rec.fail.Store(1 << 20)
		w := &localchat.Worker{Service: e.svc, Publisher: rec, MaxAttempts: 3}
		for i := 0; i < 3; i++ {
			if _, err := w.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			st, _ := e.svc.Stats(ctx)
			if i < 2 && (st.Dead != 0 || st.Pending == 0) {
				t.Fatalf("attempt %d: %+v", i+1, st)
			}
			// nothing is retried before its backoff ends
			if n, _ := w.RunOnce(ctx); n != 0 {
				t.Fatal("retried before the backoff")
			}
			e.now = e.now.Add(10 * time.Minute)
		}
		st, _ := e.svc.Stats(ctx)
		if st.Dead == 0 || st.Pending != 0 {
			t.Fatalf("not dead after max attempts: %+v", st)
		}
		var reason string
		_ = e.db.QueryRow("SELECT last_error FROM " + e.svc.Config().Prefix + "outbox WHERE dead_at IS NOT NULL LIMIT 1").Scan(&reason)
		if strings.Contains(reason, "hibira down") {
			t.Fatalf("last_error keeps the error text %q", reason)
		}
		if n, err := e.svc.Retry(ctx); err != nil || n == 0 {
			t.Fatalf("retry %d %v", n, err)
		}
		rec.fail.Store(0)
		drain(t, w)
		if st, _ := e.svc.Stats(ctx); st.Dead != 0 || st.Pending != 0 {
			t.Fatalf("after retry %+v", st)
		}
	})
}

func TestConcurrentWorkersPublishEachRowOnce(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		for i := 0; i < 15; i++ {
			if _, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: fmt.Sprint(i)}); err != nil {
				t.Fatal(err)
			}
		}
		rec := &recorder{}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := &localchat.Worker{Service: e.svc, Publisher: rec, Batch: 5}
				for j := 0; j < 20; j++ {
					if _, err := w.RunOnce(ctx); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		seen := map[string]int{}
		for _, ev := range rec.all() {
			seen[ev]++
		}
		st, _ := e.svc.Stats(ctx)
		if int64(len(rec.all())) != st.Published {
			t.Fatalf("published %d events for %d rows", len(rec.all()), st.Published)
		}
		for ev, n := range seen {
			if n > 1 && strings.Contains(ev, " message ") {
				t.Fatalf("%q published %d times", ev, n)
			}
		}
	})
}

func TestAnExpiredLeaseIsRetried(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		if _, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: "hi"}); err != nil {
			t.Fatal(err)
		}
		p := e.svc.Config().Prefix
		// a crashed worker left a claim behind
		if _, err := e.db.Exec("UPDATE " + p + "outbox SET claimed_until = '" + e.now.Add(time.Minute).Format("2006-01-02 15:04:05.000000") + "', attempts = 1"); err != nil {
			t.Fatal(err)
		}
		rec := &recorder{}
		w := localchat.NewWorker(e.svc, rec)
		if n, _ := w.RunOnce(ctx); n != 0 {
			t.Fatal("published a row someone else holds")
		}
		e.now = e.now.Add(2 * time.Minute)
		drain(t, w)
		if len(rec.all()) == 0 {
			t.Fatal("expired lease not retried")
		}
	})
}

func TestConcurrentSendsGetGapFreeSeqsAndOneMessagePerClientID(t *testing.T) {
	each(t, func(t *testing.T, e *env) {
		ctx := context.Background()
		var wg sync.WaitGroup
		seqs := make(chan int64, 40)
		for i := 0; i < 30; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				sc := e.a
				if i%2 == 1 {
					sc = e.b
				}
				m, _, err := e.svc.Send(ctx, sc, e.conv, localchat.SendInput{Text: fmt.Sprint(i), ClientID: fmt.Sprint("k", i)})
				if err != nil {
					t.Error(err)
					return
				}
				seqs <- m.Seq
			}(i)
		}
		// the same client_id sent 10 times at once stores one message
		dup := make(chan string, 10)
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m, _, err := e.svc.Send(ctx, e.a, e.conv, localchat.SendInput{Text: "once", ClientID: "same"})
				if err != nil {
					t.Error(err)
					return
				}
				dup <- m.ID
			}()
		}
		wg.Wait()
		close(seqs)
		close(dup)
		got := map[int64]bool{}
		for s := range seqs {
			got[s] = true
		}
		ids := map[string]bool{}
		for id := range dup {
			ids[id] = true
		}
		if len(ids) != 1 {
			t.Fatalf("one client_id stored %d messages", len(ids))
		}
		page, err := e.svc.Sync(ctx, e.a, e.conv, localchat.SyncInput{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Messages) != 31 || page.LastSeq != 31 {
			t.Fatalf("%d messages, last_seq %d", len(page.Messages), page.LastSeq)
		}
		for i, m := range page.Messages {
			if m.Seq != int64(i+1) {
				t.Fatalf("seq gap at %d: %d", i, m.Seq)
			}
		}
	})
}
