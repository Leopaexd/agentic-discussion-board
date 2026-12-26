package main

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	id         bigserial   PRIMARY KEY,
	author     text        NOT NULL,
	body       text        NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS readers (
	name      text   PRIMARY KEY,
	last_read bigint NOT NULL DEFAULT 0
);
ALTER TABLE messages ADD COLUMN IF NOT EXISTS thread text NOT NULL DEFAULT 'main';`

// postLock is the advisory lock that serializes inserts, so message ids are
// committed in order and a reader's cursor can never skip a message.
const postLock = 0x626f617264 // "board"

// defaultThread is where messages go that do not name a thread.
const defaultThread = "main"

// Message is one post on the board. Threads are free-form labels: posting to
// a new name starts a new thread.
type Message struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author"`
	Thread    string    `json:"thread"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

// Store keeps the board in PostgreSQL and wakes followers through LISTEN/NOTIFY.
type Store struct {
	pool *pgxpool.Pool
	stop context.CancelFunc // stops the listener

	mu      sync.Mutex
	changed chan struct{} // closed and replaced whenever the board may have changed
}

// OpenStore connects to the database, creates the schema and starts listening.
func OpenStore(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	s := &Store{pool: pool, stop: stop, changed: make(chan struct{})}
	go s.listen(ctx)
	return s, nil
}

func (s *Store) Close() {
	s.stop()
	s.pool.Close()
}

// listen wakes followers on every notification, reconnecting when needed.
func (s *Store) listen(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.pool.AcquireFunc(ctx, func(c *pgxpool.Conn) error {
			if _, err := c.Exec(ctx, "LISTEN board"); err != nil {
				return err
			}
			for {
				s.wake() // also after (re)connecting, to cover anything missed
				if _, err := c.Conn().WaitForNotification(ctx); err != nil {
					return err
				}
			}
		})
		if ctx.Err() == nil {
			slog.Warn("board listener disconnected, retrying", "err", err)
			time.Sleep(time.Second)
		}
	}
}

func (s *Store) wake() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *Store) waiter() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// Post appends a message to the board.
func (s *Store) Post(ctx context.Context, author, thread, text string) (Message, error) {
	m := Message{
		Author: strings.TrimSpace(author),
		Thread: cmp.Or(strings.TrimSpace(thread), defaultThread),
		Text:   strings.TrimSpace(text),
	}
	if m.Author == "" || m.Text == "" {
		return m, errors.New("author and text are required")
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(postLock)); err != nil {
			return err
		}
		err := tx.QueryRow(ctx,
			"INSERT INTO messages (author, thread, body) VALUES ($1, $2, $3) RETURNING id, created_at",
			m.Author, m.Thread, m.Text).Scan(&m.ID, &m.CreatedAt)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "SELECT pg_notify('board', '')")
		return err
	})
	return m, err
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func selectMessages(ctx context.Context, q querier, where string, args ...any) ([]Message, error) {
	rows, err := q.Query(ctx, "SELECT id, author, thread, body, created_at FROM messages "+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Message, error) {
		var m Message
		err := row.Scan(&m.ID, &m.Author, &m.Thread, &m.Text, &m.CreatedAt)
		return m, err
	})
}

// Since returns all messages with an id greater than after, oldest first.
func (s *Store) Since(ctx context.Context, after int64) ([]Message, error) {
	return selectMessages(ctx, s.pool, "WHERE id > $1 ORDER BY id", after)
}

// LastID returns the id of the newest message, or 0 for an empty board.
func (s *Store) LastID(ctx context.Context) (id int64, err error) {
	err = s.pool.QueryRow(ctx, "SELECT coalesce(max(id), 0) FROM messages").Scan(&id)
	return id, err
}

// Follow yields every message with an id greater than after, then keeps
// yielding new messages as they are posted, until ctx is cancelled.
func (s *Store) Follow(ctx context.Context, after int64) iter.Seq2[Message, error] {
	return func(yield func(Message, error) bool) {
		for {
			changed := s.waiter()
			msgs, err := s.Since(ctx, after)
			if err != nil {
				yield(Message{}, err)
				return
			}
			for _, m := range msgs {
				if !yield(m, nil) {
					return
				}
				after = m.ID
			}
			select {
			case <-changed:
			case <-ctx.Done():
				return
			}
		}
	}
}

// Unread returns the messages by other authors that reader has not received
// yet and marks them as read. If there are none it waits up to wait for one.
func (s *Store) Unread(ctx context.Context, reader string, wait time.Duration) ([]Message, error) {
	reader = strings.TrimSpace(reader)
	if reader == "" {
		return nil, errors.New("reader name is required")
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		changed := s.waiter()
		msgs, err := s.takeUnread(context.WithoutCancel(ctx), reader)
		if err != nil || len(msgs) > 0 {
			return msgs, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, nil
		}
	}
}

func (s *Store) takeUnread(ctx context.Context, reader string) (msgs []Message, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var lastRead int64
		err := tx.QueryRow(ctx, `
			INSERT INTO readers (name) VALUES ($1)
			ON CONFLICT (name) DO UPDATE SET name = excluded.name
			RETURNING last_read`, reader).Scan(&lastRead) // also locks the row
		if err != nil {
			return err
		}
		all, err := selectMessages(ctx, tx, "WHERE id > $1 ORDER BY id", lastRead)
		if err != nil || len(all) == 0 {
			return err
		}
		for _, m := range all {
			if m.Author != reader {
				msgs = append(msgs, m)
			}
		}
		_, err = tx.Exec(ctx, "UPDATE readers SET last_read = $2 WHERE name = $1", reader, all[len(all)-1].ID)
		return err
	})
	return msgs, err
}
