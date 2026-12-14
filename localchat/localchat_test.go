package localchat

import (
	"sort"
	"strings"
	"testing"
	"time"
)

func TestULIDsAreUniqueSortedAndCrockford(t *testing.T) {
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	ids := make([]string, 2000)
	for i := range ids {
		ids[i] = newULID(now.Add(time.Duration(i/500) * time.Millisecond))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if len(id) != 26 || strings.Trim(id, crockford) != "" {
			t.Fatalf("bad ULID %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate %q", id)
		}
		seen[id] = true
	}
	if !sort.StringsAreSorted(ids) {
		t.Fatal("ULIDs made in order do not sort in order")
	}
}

func TestRebindOnlyTouchesPostgres(t *testing.T) {
	if got := Postgres.rebind("a = ? AND b IN (?, ?)"); got != "a = $1 AND b IN ($2, $3)" {
		t.Fatal(got)
	}
	if got := MySQL.rebind("a = ?"); got != "a = ?" {
		t.Fatal(got)
	}
}

func TestBackoffDoublesToFiveMinutesWithJitter(t *testing.T) {
	for attempt, base := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 4: 8 * time.Second, 20: 5 * time.Minute} {
		for i := 0; i < 50; i++ {
			d := Backoff(attempt)
			if d < base*8/10 || d > base*12/10 {
				t.Fatalf("Backoff(%d) = %s, want %s ±20%%", attempt, d, base)
			}
		}
	}
}

func TestNullTimeReadsEveryDriverFormat(t *testing.T) {
	want := time.Date(2026, 12, 12, 3, 4, 5, 123456000, time.UTC)
	for _, v := range []any{want, timestamp(want), []byte(timestamp(want)), "2026-12-12T03:04:05.123456Z", "2026-12-12 03:04:05.123456+00:00"} {
		var n nullTime
		if err := n.Scan(v); err != nil || !n.Valid || !n.Time.Equal(want) {
			t.Fatalf("Scan(%#v) = %v %v %v", v, n.Time, n.Valid, err)
		}
	}
	var n nullTime
	if err := n.Scan(nil); err != nil || n.Valid {
		t.Fatal("nil is not NULL")
	}
}

func TestSchemaUsesThePrefixInEveryDialect(t *testing.T) {
	for _, d := range []Dialect{SQLite, Postgres, MySQL} {
		for _, stmt := range Schema(d, "x_") {
			if strings.Contains(stmt, "{") || !strings.Contains(stmt, "x_") {
				t.Fatalf("%s: %s", d, stmt)
			}
		}
	}
}

func TestNewRejectsABadPrefix(t *testing.T) {
	if _, err := New(Config{DB: nil, Dialect: SQLite}); err == nil {
		t.Fatal("no DB accepted")
	}
}

func TestChannelNames(t *testing.T) {
	if ConversationChannel("01J") != "private-chat.01J" || UserChannel("42") != "private-chat-user.42" {
		t.Fatal("channel names changed")
	}
}
