package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// searchSchema indexes the words of every message. PostgreSQL limits the size
// of one indexed text, so of a huge message only the beginning is searchable.
const searchSchema = `
CREATE INDEX IF NOT EXISTS messages_words ON messages
	USING gin (to_tsvector('english', left(body, 100000)));`

// embeddingSchema is only applied when semantic search is configured, because
// it needs the pgvector extension. The column has no fixed dimension, so any
// model works; a board is small enough to compare exactly, without an index.
const embeddingSchema = `
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE IF NOT EXISTS embeddings (
	message_id bigint NOT NULL REFERENCES messages ON DELETE CASCADE,
	model      text   NOT NULL,
	embedding  vector NOT NULL,
	PRIMARY KEY (model, message_id)
);`

// Hit is a message found by a search.
type Hit struct {
	Message
	// Related marks a message that is close in meaning but does not contain
	// the words searched for.
	Related bool `json:"related"`
}

// Search returns the messages that best match a query, best first. Words are
// matched with PostgreSQL full-text search: all of them, "a phrase", a or b,
// -not. With an embedder, messages close in meaning are ranked in as well.
func (s *Store) Search(ctx context.Context, query, thread string, limit int) ([]Hit, error) {
	if query = strings.TrimSpace(query); query == "" {
		return nil, errors.New("a search query is required")
	}
	const words = `
		SELECT id, row_number() OVER (ORDER BY rank DESC, id DESC) AS place, false AS related FROM (
			SELECT id, ts_rank(to_tsvector('english', left(body, 100000)), q) AS rank
			FROM messages, websearch_to_tsquery('english', $1) q
			WHERE to_tsvector('english', left(body, 100000)) @@ q AND ($2 = '' OR thread = $2)
			ORDER BY rank DESC, id DESC LIMIT 100) w`
	const meaning = `
		SELECT id, row_number() OVER (ORDER BY distance) AS place, true AS related FROM (
			SELECT id, embedding <=> $4::vector AS distance
			FROM embeddings JOIN messages ON id = message_id
			WHERE model = $5 AND ($2 = '' OR thread = $2)
			ORDER BY distance LIMIT $3) v`

	found, args := words, []any{query, strings.TrimSpace(thread), limit}
	if s.embedder != nil {
		vectors, err := s.embedder.embed(ctx, []string{query})
		if err != nil {
			slog.Warn("semantic search unavailable, matching words only", "err", err)
		} else {
			found += " UNION ALL " + meaning
			args = append(args, vectors[0], s.embedder.Model)
		}
	}
	// Reciprocal rank fusion: a message's score is the sum of 1/(60+place)
	// over the lists it is in, so agreement counts and scales do not matter.
	rows, err := s.pool.Query(ctx, `
		SELECT m.id, author, thread, body, created_at, related FROM messages m JOIN (
			SELECT id, sum(1.0 / (60 + place)) AS score, bool_and(related) AS related
			FROM (`+found+`) found GROUP BY id
		) f ON f.id = m.id ORDER BY score DESC, m.id DESC LIMIT $3`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (h Hit, err error) {
		err = row.Scan(&h.ID, &h.Author, &h.Thread, &h.Text, &h.CreatedAt, &h.Related)
		return h, err
	})
}

// Embedder turns texts into vectors through an OpenAI-compatible embeddings
// API, which OpenAI, Ollama, vLLM and others offer.
type Embedder struct {
	URL   string // base URL, e.g. https://api.openai.com/v1
	Model string
	Key   string // sent as a bearer token if set
	// RecallMin is the cosine similarity a message needs to be recalled.
	// 0 turns recall by meaning off.
	RecallMin float64
}

// embed returns one vector per text, in pgvector's text form.
func (e *Embedder) embed(ctx context.Context, texts []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	input := make([]string, len(texts))
	for i, t := range texts {
		// A token is at least one byte, so this fits the usual 8192-token limit.
		input[i] = strings.ToValidUTF8(t[:min(len(t), 8000)], "")
	}
	body, err := json.Marshal(map[string]any{"model": e.Model, "input": input})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(e.URL, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.Key != "" {
		req.Header.Set("Authorization", "Bearer "+e.Key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reason, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("embeddings API answered %s: %s", resp.Status, reason)
	}
	var out struct {
		Data []struct {
			Index     int             `json:"index"`
			Embedding json.RawMessage `json:"embedding"` // a JSON array is also pgvector's input form
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	vectors := make([]string, len(texts))
	for _, d := range out.Data {
		if d.Index >= 0 && d.Index < len(vectors) {
			vectors[d.Index] = string(d.Embedding)
		}
	}
	for _, v := range vectors {
		if v == "" {
			return nil, errors.New("embeddings API left out a result")
		}
	}
	return vectors, nil
}

// EnableSemanticSearch prepares the database and starts embedding messages in
// the background: first those already on the board, then new ones as they
// arrive. Posting never waits for it.
func (s *Store) EnableSemanticSearch(ctx context.Context, e *Embedder) error {
	if _, err := s.pool.Exec(ctx, embeddingSchema); err != nil {
		return fmt.Errorf("semantic search needs the pgvector extension: %w", err)
	}
	s.embedder = e
	go func() {
		for s.ctx.Err() == nil {
			changed := s.waiter()
			n, err := s.embedSome(s.ctx)
			switch {
			case err != nil && s.ctx.Err() == nil:
				slog.Warn("embedding messages failed, retrying in a minute", "err", err)
				select {
				case <-time.After(time.Minute):
				case <-s.ctx.Done():
				}
			case n == 0:
				select {
				case <-changed:
				case <-s.ctx.Done():
				}
			}
		}
	}()
	return nil
}

// embedSome embeds the newest messages that have no vector yet and reports how many.
func (s *Store) embedSome(ctx context.Context) (int, error) {
	msgs, err := selectMessages(ctx, s.pool, `
		WHERE NOT EXISTS (SELECT FROM embeddings WHERE model = $1 AND message_id = id)
		ORDER BY id DESC LIMIT 32`, s.embedder.Model)
	if err != nil || len(msgs) == 0 {
		return 0, err
	}
	ids, texts := make([]int64, len(msgs)), make([]string, len(msgs))
	for i, m := range msgs {
		ids[i], texts[i] = m.ID, m.Text
	}
	vectors, err := s.embedder.embed(ctx, texts)
	if err != nil {
		return 0, err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO embeddings (message_id, model, embedding)
		SELECT id, $1, v::vector FROM unnest($2::bigint[], $3::text[]) AS t(id, v)
		ON CONFLICT DO NOTHING`, s.embedder.Model, ids, vectors)
	return len(msgs), err
}
