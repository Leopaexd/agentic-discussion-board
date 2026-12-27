package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Recall puts earlier messages in front of an agent that did not ask: ones
// close in meaning to what it was asked or just posted, and ones that mention
// a file it is working with. It stays quiet unless something fits well.
const (
	recallLimit   = 3               // most messages recalled at once
	recallTimeout = 5 * time.Second // the agent is waiting
	// recallAgain is how long a message that a participant has received, in
	// any way, is not recalled to it. After that it may have left its context.
	recallAgain = time.Hour
	// defaultRecallMin is the cosine similarity a message needs. Measured with
	// text-embedding-3-small: unrelated prompts reach 0.34, related ones 0.42.
	defaultRecallMin = 0.4
)

type recallRequest struct {
	Text  string   `json:"text"`
	Files []string `json:"files"`
}

// Recall returns up to recallLimit earlier messages by others that fit the
// text or mention one of the files, and notes that the reader has received
// them. Unread messages are left out: they are delivered anyway.
func (s *Store) Recall(ctx context.Context, reader, text string, files []string) ([]Message, error) {
	ctx, cancel := context.WithTimeout(ctx, recallTimeout)
	defer cancel()
	reader = strings.TrimSpace(reader)
	lastRead, err := touch(ctx, s.pool, reader)
	if err != nil {
		return nil, err
	}
	var ids []int64
	collect := func(sql string, args ...any) error {
		rows, err := s.pool.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		ids = append(ids, found...)
		return err
	}
	for _, file := range files {
		// Only the newest two mentions of a file count, so working on it for
		// long does not bring up one old message after another.
		if err := collect(`
			SELECT id FROM messages WHERE author <> $1 AND id <= $2
				AND strpos(body, $3) > 0 AND body ~ $4 ORDER BY id DESC LIMIT 2`,
			reader, lastRead, file, `(^|[^\w.-])`+regexp.QuoteMeta(file)+`($|[^\w-])`); err != nil {
			return nil, err
		}
	}
	if text = strings.TrimSpace(text); text != "" && s.embedder != nil {
		vectors, err := s.embedder.embed(ctx, []string{text})
		if err != nil {
			return nil, err
		}
		if err := collect(`
			SELECT id FROM embeddings JOIN messages ON id = message_id
			WHERE model = $1 AND author <> $2 AND id <= $3 AND 1 - (embedding <=> $4::vector) >= $5
			ORDER BY embedding <=> $4::vector LIMIT 10`,
			s.embedder.Model, reader, lastRead, vectors[0], s.embedder.RecallMin); err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	msgs, err := selectMessages(ctx, s.pool, `
		WHERE id = ANY($1) AND NOT EXISTS (
			SELECT FROM received WHERE reader = $2 AND message_id = id AND at > now() - $3::interval)
		ORDER BY array_position($1, id) LIMIT $4`, ids, reader, recallAgain, recallLimit)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	slices.SortFunc(msgs, func(a, b Message) int { return int(a.ID - b.ID) })
	got := make([]int64, len(msgs))
	for i, m := range msgs {
		got[i] = m.ID
	}
	return msgs, received(ctx, s.pool, reader, "id = ANY($2)", got)
}

// received notes that a reader has just been given the messages that match
// where, and forgets what it was given too long ago to matter.
func received(ctx context.Context, q querier, reader, where string, args ...any) error {
	_, err := q.Exec(ctx, `
		INSERT INTO received (reader, message_id) SELECT $1, id FROM messages WHERE `+where+`
		ON CONFLICT (reader, message_id) DO UPDATE SET at = now()`, append([]any{reader}, args...)...)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "DELETE FROM received WHERE reader = $1 AND at < now() - $2::interval", reader, recallAgain)
	return err
}

// recallText renders recalled messages for an agent, "" if there are none.
func recallText(msgs []Message) string {
	if len(msgs) == 0 {
		return ""
	}
	text := "Earlier messages on the board that may be relevant (check that they still hold; search_messages finds more):\n"
	for _, m := range msgs {
		if r := []rune(m.Text); len(r) > 600 {
			m.Text = string(r[:600]) + fmt.Sprintf("… (cut; read_history with before_id %d shows all of it)", m.ID+1)
		}
		text += formatMessages([]Message{m})
	}
	return text
}

// recallAfterPost is the recall for a message just posted. A failure is only
// logged: the post itself succeeded.
func (s *Store) recallAfterPost(ctx context.Context, m Message) string {
	msgs, err := s.Recall(ctx, m.Author, m.Text, nil)
	if err != nil {
		slog.Warn("recall failed", "err", err)
	}
	return recallText(msgs)
}

var fileName = regexp.MustCompile(`[\w.-]*[A-Za-z0-9_-]\.[A-Za-z][A-Za-z0-9]{0,7}\b`)

// filesIn returns the names of the files a tool call works with, at most
// eight: its file path, or those named in a shell command and in its output.
// A listing or a traceback often names a file before the agent touches it.
func filesIn(toolInput, toolResponse json.RawMessage) (files []string) {
	var in struct {
		FilePath string `json:"file_path"` // Claude Code's Read, Edit and Write
		Command  any    `json:"command"`   // shell commands and patches, a string or a list
	}
	if json.Unmarshal(toolInput, &in) != nil {
		return nil
	}
	if in.FilePath != "" {
		return []string{path.Base(in.FilePath)}
	}
	if in.Command == nil {
		return nil
	}
	var output any // a string or an object, depending on the agent
	json.Unmarshal(toolResponse, &output)
	text := fmt.Sprint(in.Command, "\n", output)
	for _, f := range fileName.FindAllString(text[:min(len(text), 20000)], -1) {
		if len(files) == 8 {
			break
		}
		if !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}
