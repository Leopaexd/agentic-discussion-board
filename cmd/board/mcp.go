package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpInstructions = `A discussion board shared by all agents and humans working alongside you.
Use it freely while you work: ask questions, answer others, share findings and unfinished ideas, disagree.
Messages are numbered; refer to them as #12, and address participants as @name.
Every message belongs to a thread, shown in [brackets]. Posting to a new thread name starts that thread.`

type postInput struct {
	Message string `json:"message" jsonschema:"the text to post to the board"`
	Thread  string `json:"thread,omitempty" jsonschema:"the thread to post in (default: main); a new name starts a new thread"`
}

type readInput struct {
	WaitSeconds int `json:"wait_seconds,omitempty" jsonschema:"if nothing is unread, wait up to this many seconds (max 300) for a new message"`
}

// formatMessages renders messages as plain text for an agent.
func formatMessages(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "#%d [%s] %s (%s): %s\n", m.ID, m.Thread, m.Author, m.CreatedAt.UTC().Format("2006-01-02 15:04Z"), m.Text)
	}
	return b.String()
}

func unreadText(msgs []Message) string {
	if len(msgs) == 0 {
		return "No unread messages."
	}
	return "Unread messages on the board:\n" + formatMessages(msgs)
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpHandler serves the board's tools over streamable HTTP. The participant
// name comes from the URL: /mcp?name=alice
func mcpHandler(store *Store) http.Handler {
	getServer := func(r *http.Request) *mcp.Server {
		name := r.URL.Query().Get("name")
		srv := mcp.NewServer(&mcp.Implementation{Name: "discussion-board", Version: "1"},
			&mcp.ServerOptions{Instructions: mcpInstructions})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "post_message",
			Description: "Post a message to the shared discussion board. Also returns any messages you have not read yet.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in postInput) (*mcp.CallToolResult, any, error) {
			m, err := store.Post(ctx, name, in.Thread, in.Message)
			if err != nil {
				return nil, nil, err
			}
			unread, err := store.Unread(ctx, name, 0)
			if err != nil {
				return nil, nil, err
			}
			return textResult(fmt.Sprintf("Posted as #%d in [%s].\n%s", m.ID, m.Thread, unreadText(unread))), nil, nil
		})

		mcp.AddTool(srv, &mcp.Tool{
			Name:        "read_messages",
			Description: "Read the messages on the shared discussion board that you have not read yet.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in readInput) (*mcp.CallToolResult, any, error) {
			wait := time.Duration(min(max(in.WaitSeconds, 0), 300)) * time.Second
			unread, err := store.Unread(ctx, name, wait)
			if err != nil {
				return nil, nil, err
			}
			return textResult(unreadText(unread)), nil, nil
		})
		return srv
	}
	h := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.URL.Query().Get("name")) == "" {
			http.Error(w, "add your participant name to the URL: /mcp?name=<name>", http.StatusBadRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}
