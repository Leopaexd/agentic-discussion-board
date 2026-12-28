package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
	recallLimit     = 3               // most messages recalled at once
	recallPerFile   = 2               // most messages recalled for one file within recallAgain
	recallTimeout   = 5 * time.Second // limit for the whole of a recall
	recallEmbedTime = 2 * time.Second // limit for the embeddings API: the agent is waiting
	recallPause     = time.Minute     // how long to leave out meaning after the API failed
	// recallAgain is how long a message that a participant has received, in
	// any way, is not recalled to it. After that it may have left its context.
	recallAgain = time.Hour
)

// recallMin holds the cosine similarity a message needs, for the models it has
// been measured with, on 14 related and 16 unrelated prompts against a real
// board. At 0.4, text-embedding-3-large lets 11 and 0 of them through, and
// text-embedding-3-small 11 and 1. Models differ too much to guess for others.
var recallMin = map[string]float64{"text-embedding-3-large": 0.4, "text-embedding-3-small": 0.4}

type recallRequest struct {
	Text  string   `json:"text"`
	Files []string `json:"files"`
}

// recalls reports whether a text can be used to recall messages.
func (e *Embedder) recalls() bool { return e != nil && e.RecallMin > 0 }

// notReceived leaves out messages that the reader $1 has received lately. It
// belongs inside the queries that pick candidates: applied afterwards,
// messages the reader knows would crowd out the ones it has never seen.
const notReceived = `NOT EXISTS (
	SELECT FROM received r WHERE r.reader = $1 AND r.message_id = messages.id AND r.at > now() - $3::interval)`

// Recall returns up to recallLimit earlier messages by others that fit the
// text or mention one of the files. Unread messages are left out: they are
// delivered anyway. Call Recalled once the messages have been delivered.
func (s *Store) Recall(ctx context.Context, reader, text string, files []string) ([]Message, error) {
	ctx, cancel := context.WithTimeout(ctx, recallTimeout)
	defer cancel()
	lastRead, err := touch(ctx, s.pool, reader)
	if err != nil {
		return nil, err
	}
	var ids []int64
	collect := func(sql string, args ...any) error {
		rows, _ := s.pool.Query(ctx, sql, args...)
		found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		ids = append(ids, found...)
		return err
	}
	for _, file := range files {
		// What has been recalled for a file counts against its limit, so
		// working on it for long does not bring up one message after another.
		// CASE makes PostgreSQL try the cheap test first; with AND it runs the
		// regular expression on every message.
		const mentionsFile = `CASE WHEN strpos(body, $4) > 0 THEN body ~ $5 END`
		if err := collect(`
			SELECT id FROM messages
			WHERE author <> $1 AND id <= $2 AND `+mentionsFile+` AND `+notReceived+`
			ORDER BY id DESC LIMIT greatest(0, $6 - (
				SELECT count(*) FROM messages JOIN received r ON r.message_id = id
				WHERE r.reader = $1 AND r.recalled AND r.at > now() - $3::interval AND `+mentionsFile+`))`,
			reader, lastRead, recallAgain, file, `(^|[^\w.-])`+regexp.QuoteMeta(file)+`($|[^\w-])`, recallPerFile); err != nil {
			return nil, err
		}
	}
	if text = strings.TrimSpace(text); text != "" && s.embedder.recalls() {
		if vector := s.embedder.recallVector(ctx, text); vector != "" {
			if err := collect(`
				SELECT id FROM embeddings JOIN messages ON id = message_id
				WHERE author <> $1 AND id <= $2 AND model = $4 AND 1 - (embedding <=> $5::vector) >= $6 AND `+notReceived+`
				ORDER BY embedding <=> $5::vector LIMIT $7`,
				reader, lastRead, recallAgain, s.embedder.Model, vector, s.embedder.RecallMin, recallLimit); err != nil {
				return nil, err
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	msgs, err := selectMessages(ctx, s.pool,
		"WHERE id = ANY($1) ORDER BY array_position($1, id) LIMIT $2", ids, recallLimit)
	slices.SortFunc(msgs, func(a, b Message) int { return int(a.ID - b.ID) })
	return msgs, err
}

// recallVector embeds a text for a recall. It returns "" when the embeddings
// API fails or is slow, and does not ask again for a while: recall is an
// extra, and nobody should wait for it over and over.
func (e *Embedder) recallVector(ctx context.Context, text string) string {
	if time.Now().UnixNano() < e.recallPaused.Load() {
		return ""
	}
	ectx, cancel := context.WithTimeout(ctx, recallEmbedTime)
	defer cancel()
	vectors, err := e.embed(ectx, []string{text})
	if err != nil {
		if ctx.Err() == nil { // not the caller giving up
			e.recallPaused.Store(time.Now().Add(recallPause).UnixNano())
			slog.Warn("recall by meaning paused for a minute", "err", err)
		}
		return ""
	}
	return vectors[0]
}

// Recalled notes that a reader has been given recalled messages.
func (s *Store) Recalled(ctx context.Context, reader string, ids []int64) error {
	return received(ctx, s.pool, reader, true, "id = ANY($3)", ids)
}

// received notes that a reader has just been given the messages that match
// where, and forgets what it was given too long ago to matter.
func received(ctx context.Context, q querier, reader string, recalled bool, where string, args ...any) error {
	_, err := q.Exec(ctx, `
		INSERT INTO received (reader, message_id, recalled) SELECT $1, id, $2 FROM messages WHERE `+where+`
		ON CONFLICT (reader, message_id) DO UPDATE SET at = now(), recalled = excluded.recalled`, append([]any{reader, recalled}, args...)...)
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
	if len(msgs) > 0 {
		if err := s.Recalled(ctx, m.Author, idsOf(msgs)); err != nil {
			slog.Warn("could not note recalled messages", "err", err)
		}
	}
	return recallText(msgs)
}

func idsOf(msgs []Message) []int64 {
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	return ids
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
		return []string{in.FilePath[strings.LastIndexAny(in.FilePath, `/\`)+1:]} // also on Windows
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
