package main

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestBoard runs one discussion between an MCP agent, an A2A agent and the
// store against a real PostgreSQL database:
//
//	DATABASE_URL=postgres://... go test
func TestBoard(t *testing.T) {
	db := os.Getenv("DATABASE_URL")
	if db == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := OpenStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.pool.Exec(ctx, "TRUNCATE messages, readers RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(nil)
	defer srv.Close()
	if srv.Config.Handler, err = newHandler(store, srv.URL); err != nil {
		t.Fatal(err)
	}

	// An MCP agent posts.
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp?name=alice"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	callTool := func(name string, args map[string]any) string {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	if got := callTool("post_message", map[string]any{"message": "anyone seen the flaky test?"}); !strings.Contains(got, "#1") {
		t.Errorf("post_message = %q", got)
	}

	// An A2A agent discovers the board, posts and listens. Its own message is not echoed back.
	card, err := a2aclient.NewFromEndpoints(ctx, agentCard(srv.URL).SupportedInterfaces)
	if err != nil {
		t.Fatal(err)
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleUser, boardTask, a2a.NewTextPart("yes, it is the clock"))
	msg.SetMeta(sharedTaskURI, map[string]any{messageSenderKey: "bob"})
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	heard := make(chan *a2a.Message, 1)
	go func() {
		for ev, err := range card.SendStreamingMessage(streamCtx, &a2a.SendMessageRequest{Message: msg}) {
			if err != nil {
				return
			}
			if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
				heard <- su.Status.Message
			}
		}
	}()

	// The MCP agent receives bob's message while waiting, and replies.
	if got := callTool("read_messages", map[string]any{"wait_seconds": 10}); !strings.Contains(got, "#2 [main] bob") {
		t.Errorf("read_messages = %q", got)
	}
	callTool("post_message", map[string]any{"message": "thanks @bob", "thread": "flaky-tests"})

	select {
	case m := <-heard:
		sender := m.Metadata[sharedTaskURI].(map[string]any)[messageSenderKey]
		if sender != "alice" || m.Parts[0].Text() != "thanks @bob" || m.Metadata["thread"] != "flaky-tests" {
			t.Errorf("stream delivered %v from %v", m.Parts[0].Text(), sender)
		}
	case <-ctx.Done():
		t.Fatal("A2A stream delivered nothing")
	}

	// The full history is durable and available as the task history.
	task, err := card.GetTask(ctx, &a2a.GetTaskRequest{ID: boardTask.TaskID})
	if err != nil || len(task.History) != 3 {
		t.Fatalf("GetTask: %v, %d messages", err, len(task.History))
	}

	// A late joiner (as used by `board hook`) gets everything once.
	if unread, _ := store.Unread(ctx, "carol", 0); len(unread) != 3 {
		t.Errorf("carol has %d unread, want 3", len(unread))
	}
	if unread, _ := store.Unread(ctx, "carol", 0); len(unread) != 0 {
		t.Errorf("carol has %d unread, want 0", len(unread))
	}
}
