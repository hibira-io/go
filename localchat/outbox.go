package localchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"

	hibira "github.com/hibira-io/go"
)

// Publisher sends one hint to a Hibira channel. data is a JSON object.
type Publisher interface {
	Publish(ctx context.Context, channel, event string, data json.RawMessage) error
}

// PublisherFunc adapts a function to [Publisher].
type PublisherFunc func(ctx context.Context, channel, event string, data json.RawMessage) error

// Publish calls f.
func (f PublisherFunc) Publish(ctx context.Context, channel, event string, data json.RawMessage) error {
	return f(ctx, channel, event, data)
}

// ClientPublisher publishes through the Hibira REST API with c.
func ClientPublisher(c *hibira.Client) Publisher {
	return PublisherFunc(func(ctx context.Context, channel, event string, data json.RawMessage) error {
		return c.Trigger(ctx, channel, event, string(data))
	})
}

// Worker publishes outbox rows after their transaction committed.
// Several workers may run at once: each row is claimed with a lease, so two
// workers never publish it at the same time, and a crashed worker's rows
// are retried when the lease runs out. Delivery is at least once.
type Worker struct {
	Service   *Service
	Publisher Publisher

	// Batch is how many rows one pass claims. Default 100.
	Batch int
	// Lease is how long a claim lasts. Default 30 s.
	Lease time.Duration
	// MaxAttempts before a row is dead. Default 12.
	MaxAttempts int
	// Interval between passes when the outbox is empty. Default 1 s.
	Interval time.Duration
	// OnError is told about each failed publish (the row is retried).
	OnError func(id int64, err error)
}

// NewWorker returns a worker with the defaults.
func NewWorker(s *Service, p Publisher) *Worker { return &Worker{Service: s, Publisher: p} }

func (w *Worker) defaults() {
	if w.Batch <= 0 {
		w.Batch = 100
	}
	if w.Lease <= 0 {
		w.Lease = 30 * time.Second
	}
	if w.MaxAttempts <= 0 {
		w.MaxAttempts = 12
	}
	if w.Interval <= 0 {
		w.Interval = time.Second
	}
}

// Run publishes until ctx is done.
func (w *Worker) Run(ctx context.Context) error {
	w.defaults()
	for {
		n, err := w.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil || n == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(w.Interval):
			}
		}
	}
}

// RunOnce claims and publishes one batch and returns how many rows it
// published.
func (w *Worker) RunOnce(ctx context.Context) (int, error) {
	w.defaults()
	if w.Publisher == nil {
		return 0, errors.New("localchat: Worker.Publisher is required")
	}
	s := w.Service
	x := s.db()
	now := s.now()
	rows, err := x.query(ctx, `SELECT id FROM {p}outbox WHERE published_at IS NULL AND dead_at IS NULL AND available_at <= ? AND (claimed_until IS NULL OR claimed_until < ?) ORDER BY id LIMIT ?`,
		timestamp(now), timestamp(now), w.Batch)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	published := 0
	for _, id := range ids {
		lease := timestamp(now.Add(w.Lease))
		res, err := x.exec(ctx, `UPDATE {p}outbox SET claimed_until = ?, attempts = attempts + 1 WHERE id = ? AND published_at IS NULL AND dead_at IS NULL AND (claimed_until IS NULL OR claimed_until < ?)`,
			lease, id, timestamp(now))
		if err != nil {
			return published, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // another worker has it
		}
		var channel, event string
		var payload nullText
		var attempts int
		if err := x.row(ctx, `SELECT channel, event, payload, attempts FROM {p}outbox WHERE id = ?`, id).Scan(&channel, &event, &payload, &attempts); err != nil {
			return published, err
		}
		perr := w.Publisher.Publish(ctx, channel, event, json.RawMessage(payload.S))
		if perr == nil {
			if _, err := x.exec(ctx, `UPDATE {p}outbox SET published_at = ?, claimed_until = NULL, last_error = NULL WHERE id = ?`, timestamp(s.now()), id); err != nil {
				return published, err
			}
			published++
			continue
		}
		if w.OnError != nil {
			w.OnError(id, perr)
		}
		reason := errorReason(perr)
		if attempts >= w.MaxAttempts {
			_, err = x.exec(ctx, `UPDATE {p}outbox SET dead_at = ?, claimed_until = NULL, last_error = ? WHERE id = ?`, timestamp(s.now()), reason, id)
		} else {
			_, err = x.exec(ctx, `UPDATE {p}outbox SET available_at = ?, claimed_until = NULL, last_error = ? WHERE id = ?`, timestamp(s.now().Add(Backoff(attempts))), reason, id)
		}
		if err != nil {
			return published, err
		}
	}
	return published, nil
}

// Backoff is the wait before retry n (1-based): 1 s doubling to at most
// 5 min, with ±20% jitter.
func Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Second
	for i := 1; i < attempt && d < 5*time.Minute; i++ {
		d *= 2
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	jitter := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(d) * jitter)
}

// errorReason keeps the error's class or HTTP status only, never a body
// that could echo content.
func errorReason(err error) string {
	if st := hibira.StatusOf(err); st != 0 {
		return fmt.Sprintf("http %d", st)
	}
	msg := fmt.Sprintf("%T", err)
	var e interface{ StatusCode() int }
	if errors.As(err, &e) {
		msg = fmt.Sprintf("http %d", e.StatusCode())
	}
	if len(msg) > 500 {
		msg = msg[:500]
	}
	return strings.TrimSpace(msg)
}

// OutboxStats counts outbox rows.
type OutboxStats struct {
	Pending   int64 `json:"pending"`
	Dead      int64 `json:"dead"`
	Published int64 `json:"published"`
}

// Stats returns the outbox counts, for a diagnostics command.
func (s *Service) Stats(ctx context.Context) (OutboxStats, error) {
	var st OutboxStats
	err := s.db().row(ctx, `SELECT
		COALESCE(SUM(CASE WHEN published_at IS NULL AND dead_at IS NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN dead_at IS NOT NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN published_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		FROM {p}outbox`).Scan(&st.Pending, &st.Dead, &st.Published)
	return st, err
}

// Retry makes dead rows pending again and returns how many.
func (s *Service) Retry(ctx context.Context) (int64, error) {
	res, err := s.db().exec(ctx, `UPDATE {p}outbox SET dead_at = NULL, attempts = 0, available_at = ? WHERE dead_at IS NOT NULL`, timestamp(s.now()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Prune deletes outbox rows published before olderThan (default 24 h).
func (s *Service) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		olderThan = 24 * time.Hour
	}
	res, err := s.db().exec(ctx, `DELETE FROM {p}outbox WHERE published_at IS NOT NULL AND published_at < ?`, timestamp(s.now().Add(-olderThan)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
