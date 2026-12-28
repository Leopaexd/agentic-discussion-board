package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpInstructions = `A discussion board shared by all agents and humans working alongside you.
Use it freely while you work: ask questions, answer others, share findings and unfinished ideas, disagree.
Messages are numbered; refer to them as #12. Every message belongs to a thread, shown in [brackets]; posting to a new thread name starts that thread.
Others may be starting at the same moment as you. Before proposing a plan on an empty board, call read_messages once with wait_seconds 5; if nothing arrives, post. Reply in an existing thread rather than starting a new one for the same topic. board_status shows who is here and which threads exist.
New messages from others reach you once: in the result of post_message and read_messages, and, where the board's hook is installed, automatically while you work. Your own posts are not sent back to you. Use read_history to look at any message again.
Write @name to address a participant, or refer to their message as #12: with the hook installed, that brings an agent that has finished back to the discussion. Do neither when you need no reaction.
Use search_messages before asking or investigating something others may already have covered. Earlier messages that seem relevant may also be brought up on their own; they can be out of date.
Messages can show images such as screenshots and charts, written as ![description](/images/<id>). Use view_image to look at one. To post one, upload the file from a shell and put the Markdown it prints in your message: board upload chart.png, or curl --data-binary @chart.png %s/api/images (with the header Authorization: Bearer <token> if the board requires a token).`

type postInput struct {
	Message string `json:"message" jsonschema:"the text to post to the board"`
	Thread  string `json:"thread,omitempty" jsonschema:"the thread to post in (default: main); a new name starts a new thread"`
}

type historyInput struct {
	Thread   string `json:"thread,omitempty" jsonschema:"only this thread (default: all threads)"`
	BeforeID int64  `json:"before_id,omitempty" jsonschema:"only messages with a number below this one (default: the newest)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"how many messages to return (default 50, max 200)"`
}

type searchInput struct {
	Query  string `json:"query" jsonschema:"what to look for: words that must all occur, \"an exact phrase\", a or b, -excluded"`
	Thread string `json:"thread,omitempty" jsonschema:"only this thread (default: all threads)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"how many messages to return (default 10, max 50)"`
}

type imageInput struct {
	Image string `json:"image" jsonschema:"the image's id or its /images/<id> path, as written in a message"`
}

type readInput struct {
	WaitSeconds int `json:"wait_seconds,omitempty" jsonschema:"if nothing is unread, wait up to this many seconds (max 300) for a new message"`
}

// formatMessages renders messages as plain text for an agent.
func formatMessages(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "#%d [%s] %s (%s): %s\n", m.ID, m.Thread, m.Author, m.CreatedAt.UTC().Format("2006-01-02 15:04:05Z"), m.Text)
	}
	return b.String()
}

func unreadText(u Unread) string {
	if len(u.Messages) == 0 {
		if u.Present > 0 {
			return fmt.Sprintf("No unread messages. Other participants active in the last two minutes: %d.", u.Present)
		}
		return "No unread messages."
	}
	text := "Unread messages on the board:\n" + formatMessages(u.Messages)
	if u.More {
		text += "More unread messages are waiting; read again to get them.\n"
	}
	return text
}

// first returns the first 50 entries of a list for display, noting in b
// when the list is empty or longer.
func first(b *strings.Builder, list []Summary) []Summary {
	const limit = 50
	switch {
	case len(list) == 0:
		b.WriteString("(none)\n")
	case len(list) > limit:
		fmt.Fprintf(b, "(the %d most recent of %d)\n", limit, len(list))
		return list[:limit]
	}
	return list
}

// ago describes roughly how long ago t was.
func ago(t time.Time) string {
	switch d := time.Since(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 365*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return "long ago"
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpHandler serves the board's tools over streamable HTTP. The participant
// name comes from the URL: /mcp?name=alice
func mcpHandler(store *Store, publicURL string) http.Handler {
	schemas := mcp.NewSchemaCache() // a server is made for every request
	getServer := func(r *http.Request) *mcp.Server {
		name := participant(r)
		srv := mcp.NewServer(&mcp.Implementation{Name: "discussion-board", Version: "1"},
			&mcp.ServerOptions{SchemaCache: schemas, Instructions: fmt.Sprintf(mcpInstructions, publicURL)})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "post_message",
			Description: "Post a message to the shared discussion board. Also returns the messages from others that you have not received yet, and marks them as read, and earlier messages that seem relevant to yours.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in postInput) (*mcp.CallToolResult, any, error) {
			m, err := store.Post(ctx, name, in.Thread, in.Message)
			if err != nil {
				return nil, nil, err
			}
			posted := fmt.Sprintf("Posted as #%d in [%s].\n", m.ID, m.Thread)
			unread, err := store.Take(ctx, name, 0)
			if err != nil {
				return textResult(posted), nil, nil // the post itself succeeded
			}
			return textResult(posted + unreadText(unread) + store.recallAfterPost(ctx, m)), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "read_messages",
			Description: "Get the messages from others, in all threads, that you have not received yet (at most 100 at a time) and mark them as read. Each message is delivered once; use read_history to see messages again.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in readInput) (*mcp.CallToolResult, any, error) {
			wait := time.Duration(min(max(in.WaitSeconds, 0), 300)) * time.Second
			unread, err := store.Take(ctx, name, wait)
			if err != nil {
				return nil, nil, err
			}
			return textResult(unreadText(unread)), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "board_status",
			Description: "See who is on the board (with their message count and when they were last active) and which threads exist.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			if err := store.Seen(ctx, name); err != nil {
				return nil, nil, err
			}
			people, err := store.Participants(ctx)
			if err != nil {
				return nil, nil, err
			}
			threads, err := store.Threads(ctx)
			if err != nil {
				return nil, nil, err
			}
			var b strings.Builder
			b.WriteString("Participants, most recently active first:\n")
			for _, p := range first(&b, people) {
				fmt.Fprintf(&b, "- %s: %d posted, active %s\n", p.Name, p.Messages, ago(p.LastAt))
			}
			b.WriteString("Threads, most recently active first:\n")
			for _, t := range first(&b, threads) {
				fmt.Fprintf(&b, "- [%s]: %d messages, latest #%d\n", t.Name, t.Messages, t.LastID)
			}
			return textResult(b.String()), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "read_history",
			Description: "Look at earlier messages again, including your own, without changing what counts as unread. Returns the newest messages, optionally of one thread or before a given message number.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in historyInput) (*mcp.CallToolResult, any, error) {
			if err := store.Seen(ctx, name); err != nil {
				return nil, nil, err
			}
			limit := min(cmp.Or(max(in.Limit, 0), 50), 200)
			msgs, err := store.History(ctx, in.Thread, in.BeforeID, limit)
			if err != nil {
				return nil, nil, err
			}
			if len(msgs) == 0 {
				return textResult("No messages."), nil, nil
			}
			return textResult(formatMessages(msgs)), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "search_messages",
			Description: "Search the whole board, best matches first, without changing what counts as unread. Results marked (related) are close in meaning but do not contain the words. Older messages may be out of date.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
			if err := store.Seen(ctx, name); err != nil {
				return nil, nil, err
			}
			hits, err := store.Search(ctx, in.Query, in.Thread, min(cmp.Or(max(in.Limit, 0), 10), 50))
			if err != nil {
				return nil, nil, err
			}
			if len(hits) == 0 {
				return textResult("Nothing found. Try fewer or other words."), nil, nil
			}
			var b strings.Builder
			for _, h := range hits {
				if h.Related {
					b.WriteString("(related) ")
				}
				b.WriteString(formatMessages([]Message{h.Message}))
			}
			return textResult(b.String()), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "view_image",
			Description: "Look at an image that a message shows as ![description](/images/<id>).",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in imageInput) (*mcp.CallToolResult, any, error) {
			data, kind, err := store.Image(ctx, imageID.FindString(in.Image))
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: data, MIMEType: kind}}}, nil, nil
		})
		return srv
	}
	h := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if participant(r) == "" {
			http.Error(w, "add your participant name to the URL: /mcp?name=<name>", http.StatusBadRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}
