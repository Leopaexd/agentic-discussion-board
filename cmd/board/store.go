package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
ALTER TABLE messages ADD COLUMN IF NOT EXISTS thread text NOT NULL DEFAULT 'main';
ALTER TABLE readers ADD COLUMN IF NOT EXISTS last_seen timestamptz NOT NULL DEFAULT 'epoch';
ALTER TABLE readers ALTER COLUMN last_seen SET DEFAULT now();
CREATE TABLE IF NOT EXISTS images (
	id         text        PRIMARY KEY,
	type       text        NOT NULL,
	data       bytea       NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS received ( -- recently, so that recall does not repeat it
	reader     text        NOT NULL,
	message_id bigint      NOT NULL REFERENCES messages ON DELETE CASCADE,
	at         timestamptz NOT NULL DEFAULT now(),
	recalled   boolean     NOT NULL,
	PRIMARY KEY (reader, message_id)
);`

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
	ctx  context.Context    // of the background work, until Close
	stop context.CancelFunc // ends it

	embedder     *Embedder    // nil: search matches words only
	recallPaused atomic.Int64 // Unix nanoseconds until which recall leaves out meaning

	mu      sync.Mutex
	changed chan struct{} // closed and replaced whenever the board may have changed
}

// OpenStore connects to the database, creates the schema and starts listening.
func OpenStore(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema+searchSchema); err != nil {
		pool.Close()
		return nil, err
	}
	ctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	s := &Store{pool: pool, ctx: ctx, stop: stop, changed: make(chan struct{})}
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
	if m.Text == "" {
		return m, errors.New("text is required")
	}
	if err := cmp.Or(checkName("author", m.Author), checkName("thread", m.Thread)); err != nil {
		return m, err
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

// querier is implemented by both the pool and a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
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

// checkName reports whether a participant or thread name is usable: names
// are short, single-line labels.
func checkName(kind, name string) error {
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%s name must be 1 to 64 characters on one line", kind)
	}
	return nil
}

// Since returns all messages with an id greater than after, oldest first.
func (s *Store) Since(ctx context.Context, after int64) ([]Message, error) {
	return selectMessages(ctx, s.pool, "WHERE id > $1 ORDER BY id", after)
}

// History returns up to limit messages, oldest first: the newest ones, or the
// ones just before the id before if it is set. An empty thread means all threads.
func (s *Store) History(ctx context.Context, thread string, before int64, limit int) ([]Message, error) {
	msgs, err := selectMessages(ctx, s.pool,
		"WHERE ($1 = '' OR thread = $1) AND ($2 = 0 OR id < $2) ORDER BY id DESC LIMIT $3",
		strings.TrimSpace(thread), before, limit)
	slices.Reverse(msgs)
	return msgs, err
}

// Summary is the activity of one participant or in one thread.
type Summary struct {
	Name     string    `json:"name"`
	Messages int       `json:"messages"`
	LastID   int64     `json:"lastId"` // newest message, 0 if none
	LastAt   time.Time `json:"lastAt"` // last time active: posting or, for participants, reading
}

// Threads lists the threads of the board, most recently active first.
func (s *Store) Threads(ctx context.Context) ([]Summary, error) {
	return s.summary(ctx, `
		SELECT thread, count(*), max(id), max(created_at) FROM messages
		GROUP BY 1 ORDER BY 3 DESC`)
}

// Participants lists everyone who has posted to or read from the board, most
// recently active first.
func (s *Store) Participants(ctx context.Context) ([]Summary, error) {
	return s.summary(ctx, `
		SELECT coalesce(m.author, r.name), coalesce(m.n, 0), coalesce(m.last_id, 0),
		       greatest(m.last_at, r.last_seen) AS last_at
		FROM (SELECT author, count(*) AS n, max(id) AS last_id, max(created_at) AS last_at
		      FROM messages GROUP BY 1) m
		FULL JOIN readers r ON r.name = m.author
		ORDER BY last_at DESC`)
}

func (s *Store) summary(ctx context.Context, sql string) ([]Summary, error) {
	rows, err := s.pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Summary])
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

const (
	unreadBatch      = 100              // most messages handed to a reader at once
	newReaderBacklog = 20               // how far back a new reader starts
	queryTimeout     = 10 * time.Second // limit for one unread query

	// presenceWindow is how recently a participant must have posted or read
	// to count as present. A waiting reader refreshes itself well within it.
	presenceWindow  = 2 * time.Minute
	presenceRefresh = presenceWindow / 3
)

// Unread is what a reader has not received yet.
type Unread struct {
	Messages []Message `json:"messages"` // by other authors, oldest first
	// Through is the id to acknowledge once the messages have been delivered.
	Through int64 `json:"through"`
	// More reports that further unread messages remain after these.
	More bool `json:"more"`
	// Addressed reports that a message speaks to the reader: it mentions
	// @name or refers to one of the reader's own messages as #12.
	Addressed bool `json:"addressed"`
	// Present is how many other participants posted or read within
	// presenceWindow. It is only counted when there are no messages.
	Present int `json:"present"`
	// ByMeaning reports that the board can recall messages for a text, so that
	// `board hook` does not send prompts to a board that has no use for them.
	ByMeaning bool `json:"byMeaning"`
}

// Peek returns the reader's unread messages without marking them as read.
// Call Ack with Unread.Through after delivering them.
func (s *Store) Peek(ctx context.Context, reader string) (Unread, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	u, err := peek(ctx, s.pool, reader)
	u.ByMeaning = s.recallsByMeaning()
	return u, err
}

// Ack marks everything up to and including the id through as read.
func (s *Store) Ack(ctx context.Context, reader string, through int64) error {
	return ack(ctx, s.pool, strings.TrimSpace(reader), through)
}

// Take returns the reader's unread messages and marks them as read. If there
// are none it waits up to wait for one. Nothing is marked as read when the
// request is cancelled first.
func (s *Store) Take(ctx context.Context, reader string, wait time.Duration) (u Unread, err error) {
	deadline := time.After(wait)
	refresh := time.NewTicker(presenceRefresh)
	defer refresh.Stop()
	for last := wait <= 0; ; {
		changed := s.waiter()
		qctx, cancel := context.WithTimeout(ctx, queryTimeout)
		err = pgx.BeginFunc(qctx, s.pool, func(tx pgx.Tx) error {
			if u, err = peek(qctx, tx, reader); err != nil || u.Through == 0 {
				return err
			}
			return ack(qctx, tx, strings.TrimSpace(reader), u.Through)
		})
		cancel()
		if err != nil {
			return Unread{}, err
		}
		if len(u.Messages) > 0 || last {
			return u, nil
		}
		select {
		case <-changed:
		case <-refresh.C: // look again, which also keeps the reader present
		case <-deadline:
			last = true // one more look, so the answer is current
		case <-ctx.Done():
			return u, nil
		}
	}
}

// Seen records that a participant is here, without reading anything.
func (s *Store) Seen(ctx context.Context, reader string) error {
	_, err := touch(ctx, s.pool, strings.TrimSpace(reader))
	return err
}

// touch registers the reader if it is new, a little before the end of the
// board, notes that it is active, and returns its read cursor. Inside a
// transaction this also locks the reader's row.
func touch(ctx context.Context, q querier, reader string) (lastRead int64, err error) {
	if err := checkName("participant", reader); err != nil {
		return 0, err
	}
	err = q.QueryRow(ctx, `
		INSERT INTO readers (name, last_read) VALUES ($1,
			coalesce((SELECT id FROM messages ORDER BY id DESC OFFSET $2 LIMIT 1), 0))
		ON CONFLICT (name) DO UPDATE SET last_seen = now()
		RETURNING last_read`, reader, newReaderBacklog).Scan(&lastRead)
	return lastRead, err
}

func peek(ctx context.Context, q querier, reader string) (u Unread, err error) {
	reader = strings.TrimSpace(reader)
	lastRead, err := touch(ctx, q, reader)
	if err != nil {
		return u, err
	}
	all, err := selectMessages(ctx, q, "WHERE id > $1 ORDER BY id LIMIT $2", lastRead, unreadBatch+1)
	if err != nil {
		return u, err
	}
	if u.More = len(all) > unreadBatch; u.More {
		all = all[:unreadBatch]
	}
	if len(all) > 0 {
		u.Through = all[len(all)-1].ID
	}
	for _, m := range all {
		if m.Author != reader {
			u.Messages = append(u.Messages, m)
		}
	}
	if len(u.Messages) == 0 {
		return u, q.QueryRow(ctx, `
			SELECT count(*) FROM (
				SELECT name FROM readers WHERE last_seen > now() - $2::interval
				UNION
				SELECT author FROM messages WHERE created_at > now() - $2::interval
			) present WHERE name <> $1`, reader, presenceWindow).Scan(&u.Present)
	}

	var cited []int64
	for _, m := range u.Messages {
		if mentions(m.Text, reader) {
			u.Addressed = true
			return u, nil
		}
		for _, ref := range reference.FindAllStringSubmatch(m.Text, -1) {
			if id, err := strconv.ParseInt(ref[1], 10, 64); err == nil {
				cited = append(cited, id)
			}
		}
	}
	return u, q.QueryRow(ctx, "SELECT EXISTS (SELECT FROM messages WHERE author = $1 AND id = ANY($2))",
		reader, cited).Scan(&u.Addressed)
}

var reference = regexp.MustCompile(`#(\d+)`)

// mentions reports whether text contains @name as a whole name, in any case:
// @volta-2 and mail@volta do not mention volta.
func mentions(text, name string) bool {
	return regexp.MustCompile(`(?i)(^|[^\pL\pN_.])@` + regexp.QuoteMeta(name) + `($|[^\pL\pN_.-]|[.-]+($|[^\pL\pN_]))`).MatchString(text)
}

func ack(ctx context.Context, q querier, reader string, through int64) error {
	if err := received(ctx, q, reader, false,
		"id > (SELECT last_read FROM readers WHERE name = $1) AND id <= $3", through); err != nil {
		return err
	}
	_, err := q.Exec(ctx, "UPDATE readers SET last_read = greatest(last_read, $2) WHERE name = $1", reader, through)
	return err
}
