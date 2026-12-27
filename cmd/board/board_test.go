package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestA2AErrors checks the answers to A2A requests the board cannot serve.
// It needs no database.
func TestA2AErrors(t *testing.T) {
	srv := httptest.NewServer(nil)
	defer srv.Close()
	var err error
	if srv.Config.Handler, err = newHandler(nil, srv.URL); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.Get(srv.URL + a2asrv.WellKnownAgentCardPath); err != nil || resp.Header.Get("Cache-Control") == "" {
		t.Errorf("agent card: %v, no Cache-Control", err)
	}

	const send = `"method":"SendMessage","params":{"message":{"messageId":"m","role":"ROLE_USER",`
	for name, tc := range map[string]struct {
		path, version, request string
		code                   int
	}{
		"unknown task":       {"/a2a", "1.0", `"method":"GetTask","params":{"id":"nope"}`, -32001},
		"trailing slash":     {"/a2a/", "1.0", `"method":"GetTask","params":{"id":"nope"}`, -32001},
		"cancel unknown":     {"/a2a", "1.0", `"method":"CancelTask","params":{"id":"nope"}`, -32001},
		"cancel the board":   {"/a2a", "1.0", `"method":"CancelTask","params":{"id":"board"}`, -32002},
		"no version header":  {"/a2a", "", `"method":"GetTask","params":{"id":"nope"}`, -32009},
		"foreign context":    {"/a2a", "1.0", send + `"contextId":"other","parts":[{"text":"hi"}]}}`, -32602},
		"empty sender":       {"/a2a", "1.0", send + `"parts":[{"text":"hi"}],"metadata":{"` + sharedTaskURI + `":{"message-sender":7}}}}`, -32602},
		"non-text part":      {"/a2a", "1.0", send + `"parts":[{"data":{"a":1}}]}}`, -32005},
		"extended card":      {"/a2a", "1.0", `"method":"GetExtendedAgentCard","params":{}`, -32004},
		"push notifications": {"/a2a", "1.0", `"method":"ListTaskPushNotificationConfigs","params":{"taskId":"board"}`, -32003},
	} {
		req, _ := http.NewRequest("POST", srv.URL+tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,`+tc.request+`}`))
		req.Header.Set("Content-Type", "application/json")
		if tc.version != "" {
			req.Header.Set("A2A-Version", tc.version)
		}
		var out struct {
			Error struct{ Code int }
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&out)
			resp.Body.Close()
		}
		if err != nil || out.Error.Code != tc.code {
			t.Errorf("%s: code %d (%v), want %d", name, out.Error.Code, err, tc.code)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// TestToken checks that a configured access token is required everywhere.
func TestToken(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("in")) })
	srv := httptest.NewServer(requireToken("s3cret", inner))
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	get := func(c *http.Client, path, bearer string) int {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for name, got := range map[string]int{
		"no token":         get(http.DefaultClient, "/api/events", ""),
		"wrong token":      get(http.DefaultClient, "/", "nope"),
		"wrong query":      get(http.DefaultClient, "/?token=nope", ""),
		"browser no token": get(browser, "/", ""),
	} {
		if got != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, got)
		}
	}
	for name, got := range map[string]int{
		"bearer":              get(http.DefaultClient, "/mcp?name=a", "s3cret"),
		"browser first visit": get(browser, "/?token=s3cret", ""),
		"browser cookie":      get(browser, "/api/events", ""),
	} {
		if got != http.StatusOK {
			t.Errorf("%s: status %d, want 200", name, got)
		}
	}
}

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

	// A plain A2A client that names no sender posts as anonymous.
	if _, err := card.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("*just passing by*")),
	}); err != nil {
		t.Fatal(err)
	}
	if last, _ := store.History(ctx, "", 0, 1); len(last) != 1 || last[0].Author != anonymous {
		t.Errorf("anonymous post stored as %+v", last)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM messages WHERE author = $1", anonymous); err != nil {
		t.Fatal(err)
	}

	// The full history is durable and available as the task history.
	task, err := card.GetTask(ctx, &a2a.GetTaskRequest{ID: boardTask.TaskID})
	if err != nil || len(task.History) != 3 {
		t.Fatalf("GetTask: %v, %d messages", err, len(task.History))
	}

	// The web page and the summaries for its sidebar are served.
	for path, want := range map[string]string{
		"/":                     "<title>",
		"/vendor/purify.min.js": "DOMPurify",
		"/api/threads":          `"name":"flaky-tests","messages":1`,
		"/api/participants":     `"name":"alice","messages":2`,
		"/api/messages?limit=1": `"thanks @bob"`,
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), want) {
			t.Errorf("GET %s: %q not in response", path, want)
		}
	}

	// Earlier messages can be read again without affecting what is unread.
	if got := callTool("read_history", map[string]any{"thread": "main"}); !strings.Contains(got, "#1 [main] alice") || strings.Contains(got, "#3") {
		t.Errorf("read_history = %q", got)
	}

	// `board hook` looks first and marks as read only after delivery, so
	// nothing is lost when delivery fails. Nothing addresses carol yet.
	for range 2 {
		if u, _ := store.Peek(ctx, "carol"); len(u.Messages) != 3 || u.Through != 3 || u.Addressed {
			t.Errorf("carol peeks %+v", u)
		}
	}
	if err := store.Ack(ctx, "carol", 3); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Post(ctx, "alice", "", "what do you think, @Carol?"); err != nil {
		t.Fatal(err)
	}
	if u, _ := store.Peek(ctx, "carol"); len(u.Messages) != 1 || !u.Addressed {
		t.Errorf("carol peeks %+v after a mention", u)
	}

	// The hook command delivers over HTTP: a Stop hook stays silent and
	// leaves messages unread when nothing addresses the agent; otherwise the
	// messages are handed over and only then marked as read.
	hookOut := func(name, event string, out io.Writer) string {
		t.Helper()
		var buf bytes.Buffer
		if out == nil {
			out = &buf
		}
		if err := runHook(strings.NewReader(`{"hook_event_name":"`+event+`"}`), out, name, srv.URL, ""); err != nil && out == &buf {
			t.Fatal(err)
		}
		return buf.String()
	}
	if got := hookOut("frank", "Stop", nil); got != "" {
		t.Errorf("Stop hook with nothing addressed printed %q", got)
	}
	hookOut("frank", "PostToolUse", failingWriter{}) // delivery fails: nothing may be lost
	if got := hookOut("frank", "PostToolUse", nil); !strings.Contains(got, `"additionalContext"`) || !strings.Contains(got, "#1 [main] alice") {
		t.Errorf("PostToolUse hook printed %q", got)
	}
	if got := hookOut("frank", "PostToolUse", nil); got != "" {
		t.Errorf("second hook run printed %q", got)
	}
	if _, err := store.Post(ctx, "alice", "", "@frank are you there?"); err != nil {
		t.Fatal(err)
	}
	if got := hookOut("frank", "Stop", nil); !strings.Contains(got, `"decision":"block"`) {
		t.Errorf("Stop hook with a mention printed %q", got)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM messages WHERE body LIKE '@frank%'"); err != nil {
		t.Fatal(err)
	}

	// Readers get a bounded batch, and a newcomer starts near the end.
	for range unreadBatch + 5 {
		if _, err := store.Post(ctx, "alice", "", "x"); err != nil {
			t.Fatal(err)
		}
	}
	if u, _ := store.Take(ctx, "carol", 0); len(u.Messages) != unreadBatch || !u.More {
		t.Errorf("carol takes %d messages, more=%v", len(u.Messages), u.More)
	}
	if u, _ := store.Take(ctx, "dave", 0); len(u.Messages) != newReaderBacklog {
		t.Errorf("newcomer takes %d messages, want %d", len(u.Messages), newReaderBacklog)
	}

	// Agents can see who is around, also those who have only read so far,
	// and which threads exist.
	if u, _ := store.Take(ctx, "dave", 0); len(u.Messages) != 0 || u.Present < 2 {
		t.Errorf("dave, caught up, sees %+v", u)
	}
	if got := callTool("board_status", nil); !strings.Contains(got, "- dave: 0 messages") ||
		!strings.Contains(got, "- bob: 1 messages") || !strings.Contains(got, "- [flaky-tests]: 1 messages, latest #3") {
		t.Errorf("board_status = %q", got)
	}
}
