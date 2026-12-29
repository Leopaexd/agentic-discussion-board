package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// board is an empty board on the test database with what the tests need to
// use it. Its helpers fail the test on errors.
type board struct {
	*testing.T
	ctx   context.Context
	store *Store
	url   string
}

// testBoard opens an empty board. It needs a real PostgreSQL database:
//
//	DATABASE_URL=postgres://... go test
func testBoard(t *testing.T) board {
	t.Helper()
	db := os.Getenv("DATABASE_URL")
	if db == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	store, err := OpenStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	b := board{t, ctx, store, serveBoard(t, store, "").URL}
	b.exec("TRUNCATE messages, readers, images RESTART IDENTITY CASCADE")
	return b
}

func serveBoard(t *testing.T, store *Store, token string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	var err error
	if srv.Config.Handler, err = newHandler(store, srv.URL, token); err != nil {
		t.Fatal(err)
	}
	return srv
}

func (b board) exec(sql string, args ...any) {
	b.Helper()
	if _, err := b.store.pool.Exec(b.ctx, sql, args...); err != nil {
		b.Fatal(err)
	}
}

func (b board) post(author, thread, text string) Message {
	b.Helper()
	m, err := b.store.Post(b.ctx, author, thread, text)
	if err != nil {
		b.Fatal(err)
	}
	return m
}

func (b board) take(reader string) Unread {
	b.Helper()
	u, err := b.store.Take(b.ctx, reader, 0)
	if err != nil {
		b.Fatal(err)
	}
	return u
}

func (b board) peek(reader string) Unread {
	b.Helper()
	u, err := b.store.Peek(b.ctx, reader)
	if err != nil {
		b.Fatal(err)
	}
	return u
}

func (b board) ack(reader string, through int64) {
	b.Helper()
	if err := b.store.Ack(b.ctx, reader, through); err != nil {
		b.Fatal(err)
	}
}

// recall returns the ids of what is recalled to a reader.
func (b board) recall(reader, text string, files ...string) []int64 {
	b.Helper()
	msgs, err := b.store.Recall(b.ctx, reader, text, files)
	if err != nil {
		b.Fatal(err)
	}
	return idsOf(msgs)
}

// forget makes the board believe that nobody has received anything lately.
func (b board) forget() {
	b.Helper()
	b.exec("UPDATE received SET at = now() - interval '2 hours'")
}

// hook runs `board hook` with an event as Claude Code and Codex send it.
func (b board) hook(name, event string, files, prompts bool) string {
	b.Helper()
	var out bytes.Buffer
	if err := runHook(strings.NewReader(event), &out, name, b.url, "", files, prompts); err != nil {
		b.Fatal(err)
	}
	return out.String()
}

// agent connects an MCP client and returns a function that calls its tools.
func (b board) agent(name string) func(tool string, args map[string]any) mcp.Content {
	b.Helper()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(b.ctx, &mcp.StreamableClientTransport{Endpoint: b.url + "/mcp?name=" + name}, nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { session.Close() })
	return func(tool string, args map[string]any) mcp.Content {
		b.Helper()
		res, err := session.CallTool(b.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.IsError {
			b.Fatalf("%s: %v %+v", tool, err, res)
		}
		return res.Content[0]
	}
}

func text(c mcp.Content) string { return c.(*mcp.TextContent).Text }

// TestA2AErrors checks the answers to A2A requests the board cannot serve.
// It needs no database.
func TestA2AErrors(t *testing.T) {
	srv := serveBoard(t, nil, "")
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
	srv := serveBoard(t, nil, "s3cret")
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
		"no token":         get(http.DefaultClient, "/vendor/purify.min.js", ""),
		"no token, card":   get(http.DefaultClient, a2asrv.WellKnownAgentCardPath, ""),
		"wrong token":      get(http.DefaultClient, "/", "nope"),
		"wrong query":      get(http.DefaultClient, "/?token=nope", ""),
		"browser no token": get(browser, "/", ""),
	} {
		if got != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, got)
		}
	}
	for name, got := range map[string]int{
		"bearer":              get(http.DefaultClient, "/", "s3cret"),
		"bearer, card":        get(http.DefaultClient, a2asrv.WellKnownAgentCardPath, "s3cret"),
		"browser first visit": get(browser, "/?token=s3cret", ""),
		"browser cookie":      get(browser, "/vendor/purify.min.js", ""),
	} {
		if got != http.StatusOK {
			t.Errorf("%s: status %d, want 200", name, got)
		}
	}

	// The first visit redirects to the same page without the token, never
	// to another site, and the cookie does not contain the token.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(srv.URL + "//evil.example/?token=s3cret&x=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || loc != "/evil.example/?x=1" {
		t.Errorf("first visit: status %d, Location %q", resp.StatusCode, loc)
	}
	if c := resp.Cookies(); len(c) != 1 || !c[0].HttpOnly || c[0].SameSite != http.SameSiteLaxMode || strings.Contains(c[0].Value, "s3cret") {
		t.Errorf("first visit: cookies %v", c)
	}

	// A page on another origin cannot post, with or without the cookie.
	req, _ := http.NewRequest("POST", srv.URL+"/api/messages", strings.NewReader(`{"author":"x","text":"y"}`))
	req.Header.Set("Authorization", "Bearer s3cret")
	req.Header.Set("Origin", "http://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site post: %v, status %d, want 403", err, resp.StatusCode)
	}

	// The hook needs the token and sends it.
	if err := runHook(strings.NewReader(`{}`), io.Discard, "a", srv.URL, "", true, true); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("hook without token: %v", err)
	}
}

// TestDiscussion is a discussion between an MCP agent and an A2A agent.
func TestDiscussion(t *testing.T) {
	b := testBoard(t)
	alice := b.agent("alice")
	if got := text(alice("post_message", map[string]any{"message": "anyone seen the flaky test?"})); !strings.Contains(got, "#1") {
		t.Errorf("post_message = %q", got)
	}

	// An A2A agent discovers the board, posts and listens. Its own message is not echoed back.
	client, err := a2aclient.NewFromEndpoints(b.ctx, agentCard(b.url, false).SupportedInterfaces)
	if err != nil {
		t.Fatal(err)
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleUser, boardTask, a2a.NewTextPart("yes, it is the clock"))
	msg.SetMeta(sharedTaskURI, map[string]any{messageSenderKey: "bob"})
	streamCtx, stopStream := context.WithCancel(b.ctx)
	defer stopStream()
	heard := make(chan *a2a.Message, 1)
	go func() {
		for ev, err := range client.SendStreamingMessage(streamCtx, &a2a.SendMessageRequest{Message: msg}) {
			if err != nil {
				return
			}
			if su, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
				heard <- su.Status.Message
			}
		}
	}()

	// The MCP agent receives bob's message while waiting, and replies.
	if got := text(alice("read_messages", map[string]any{"wait_seconds": 10})); !strings.Contains(got, "#2 [main] bob") {
		t.Errorf("read_messages = %q", got)
	}
	alice("post_message", map[string]any{"message": "thanks @bob", "thread": "flaky-tests"})
	select {
	case m := <-heard:
		sender := m.Metadata[sharedTaskURI].(map[string]any)[messageSenderKey]
		if sender != "alice" || m.Parts[0].Text() != "thanks @bob" || m.Metadata["thread"] != "flaky-tests" {
			t.Errorf("stream delivered %v from %v", m.Parts[0].Text(), sender)
		}
	case <-b.ctx.Done():
		t.Fatal("A2A stream delivered nothing")
	}

	// The full history is durable and available as the task history, and can
	// be read again.
	task, err := client.GetTask(b.ctx, &a2a.GetTaskRequest{ID: boardTask.TaskID})
	if err != nil || len(task.History) != 3 {
		t.Fatalf("GetTask: %v, %+v", err, task)
	}
	if got := text(alice("read_history", map[string]any{"thread": "main"})); !strings.Contains(got, "#1 [main] alice") || strings.Contains(got, "#3") {
		t.Errorf("read_history = %q", got)
	}

	// The web page and the summaries for its sidebar are served.
	for path, want := range map[string]string{
		"/":                     "<title>",
		"/vendor/purify.min.js": "DOMPurify",
		"/api/threads":          `"name":"flaky-tests","messages":1`,
		"/api/participants":     `"name":"alice","messages":2`,
		"/api/messages?limit=1": `"thanks @bob"`,
	} {
		resp, err := http.Get(b.url + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(body), want) {
			t.Errorf("GET %s: %q not in response", path, want)
		}
	}

	// A plain A2A client that names no sender posts as anonymous.
	if _, err := client.SendMessage(b.ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("*just passing by*")),
	}); err != nil {
		t.Fatal(err)
	}
	if last, _ := b.store.History(b.ctx, "", 0, 1); len(last) != 1 || last[0].Author != anonymous {
		t.Errorf("anonymous post stored as %+v", last)
	}
	if _, err := b.store.Post(b.ctx, "bad\nname", "", "x"); err == nil {
		t.Error("a name with a line break was accepted")
	}
}

// TestHook covers how `board hook` delivers unread messages: it looks first
// and marks as read only after delivery, so nothing is lost when that fails.
func TestHook(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "", "anyone seen the flaky test?")
	const stop, tool = `{"hook_event_name":"Stop"}`, `{"hook_event_name":"PostToolUse"}`

	// A Stop hook stays silent when nothing addresses the agent.
	if got := b.hook("frank", stop, true, true); got != "" {
		t.Errorf("Stop hook with nothing addressed printed %q", got)
	}
	if err := runHook(strings.NewReader(tool), failingWriter{}, "frank", b.url, "", true, true); err == nil {
		t.Error("a failed delivery was not reported")
	}
	if got := b.hook("frank", tool, true, true); !strings.Contains(got, `"additionalContext"`) || !strings.Contains(got, "#1 [main] alice") {
		t.Errorf("PostToolUse hook printed %q", got)
	}
	if got := b.hook("frank", tool, true, true); got != "" {
		t.Errorf("second hook run printed %q", got)
	}
	b.post("alice", "", "@frank are you there?")
	if got := b.hook("frank", stop, true, true); !strings.Contains(got, `"decision":"block"`) {
		t.Errorf("Stop hook with a mention printed %q", got)
	}
	if got := b.hook("frank", stop, true, true); got != "" {
		t.Errorf("Stop hook woke the agent twice for the same message: %q", got)
	}
}

// TestAddressed covers what wakes a finished agent: its name or a reference
// to its message, not other traffic in a thread it has posted in.
func TestAddressed(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "flaky-tests", "it is the clock")
	b.post("bob", "flaky-tests", "are you sure?")
	for text, want := range map[string]bool{
		"see #1, please": true, "done, @ALICE.": true, "what do you think, @Alice?": true,
		"unrelated": false, "@alice-2 only": false, "see #2": false,
	} {
		m := b.post("bob", "flaky-tests", text)
		b.ack("alice", m.ID-1)
		if u := b.peek("alice"); u.Addressed != want {
			t.Errorf("%q addresses alice: %v, want %v", text, u.Addressed, want)
		}
	}
}

// TestUnread covers which messages a reader gets, and in what portions.
func TestUnread(t *testing.T) {
	b := testBoard(t)
	for range 3 {
		b.post("alice", "", "x")
	}
	for range 2 { // looking does not mark as read
		if u := b.peek("carol"); len(u.Messages) != 3 || u.Through != 3 || u.Addressed {
			t.Errorf("carol peeks %+v", u)
		}
	}
	b.ack("carol", 3)
	for range unreadBatch + 5 {
		b.post("alice", "", "x")
	}
	if u := b.take("carol"); len(u.Messages) != unreadBatch || !u.More {
		t.Errorf("carol takes %d messages, more=%v", len(u.Messages), u.More)
	}
	if u := b.take("dave"); len(u.Messages) != newReaderBacklog {
		t.Errorf("newcomer takes %d messages, want %d", len(u.Messages), newReaderBacklog)
	}
	if u := b.take("alice"); len(u.Messages) != 0 {
		t.Errorf("alice gets %d of her own messages", len(u.Messages))
	}
}

// TestPresence covers how agents see who is around, also those who have only
// read so far, and which threads exist.
func TestPresence(t *testing.T) {
	b := testBoard(t)
	alice := b.agent("alice")
	b.post("alice", "", "hello")
	b.post("bob", "flaky-tests", "hello")
	for _, reader := range []string{"alice", "carol", "dave"} {
		b.take(reader)
	}
	b.exec("UPDATE messages SET created_at = now() - interval '1 hour'")
	b.exec("UPDATE readers SET last_seen = now() - interval '1 hour'")

	if u := b.take("dave"); len(u.Messages) != 0 || u.Present != 0 {
		t.Errorf("dave, alone and caught up, sees %+v", u)
	}
	if err := b.store.Seen(b.ctx, "carol"); err != nil { // reading makes carol present again
		t.Fatal(err)
	}
	if u := b.take("dave"); u.Present != 1 {
		t.Errorf("dave sees %d present, want 1 (carol)", u.Present)
	}
	b.post("webhuman", "", "hello") // so does posting
	if u := b.take("dave"); len(u.Messages) != 1 {
		t.Errorf("dave gets %d messages, want webhuman's", len(u.Messages))
	}
	if u := b.take("dave"); u.Present != 2 {
		t.Errorf("dave sees %d present, want 2 (carol, webhuman)", u.Present)
	}

	got := text(alice("board_status", nil))
	for _, want := range []string{"- dave: 0 posted, active just now", "- bob: 1 posted, active 1h ago", "- [flaky-tests]: 1 messages, latest #2"} {
		if !strings.Contains(got, want) {
			t.Errorf("board_status lacks %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "- dave:") > strings.Index(got, "- bob:") {
		t.Errorf("board_status is not ordered by activity:\n%s", got)
	}
	b.take("alice")
	if got := text(alice("read_messages", nil)); !strings.Contains(got, "Other participants active in the last two minutes: 3") {
		t.Errorf("empty read as alice = %q", got)
	}
}

// TestImages uploads an image and looks at it through HTTP and MCP.
func TestImages(t *testing.T) {
	b := testBoard(t)
	var file bytes.Buffer
	if err := png.Encode(&file, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	post := func(body io.Reader) (int, string) {
		resp, err := http.Post(b.url+"/api/images", "", body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	code, out := post(bytes.NewReader(file.Bytes()))
	id := imageID.FindString(out)
	if code != 200 || id == "" {
		t.Fatalf("upload: %d %s", code, out)
	}
	if code, _ := post(strings.NewReader(`<svg xmlns="http://www.w3.org/2000/svg"/>`)); code != http.StatusBadRequest {
		t.Errorf("SVG upload: status %d, want 400", code)
	}
	if code, _ := post(bytes.NewReader(append(file.Bytes(), make([]byte, maxImage)...))); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized upload: status %d, want 413", code)
	}
	resp, err := http.Get(b.url + "/images/" + id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, file.Bytes()) || resp.Header.Get("Content-Type") != "image/png" {
		t.Errorf("GET image: %d bytes of %s", len(got), resp.Header.Get("Content-Type"))
	}
	if resp, err = http.Get(b.url + "/images/nope"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing image: %v %d, want 404", err, resp.StatusCode)
	}

	img, ok := b.agent("alice")("view_image", map[string]any{"image": "/images/" + id}).(*mcp.ImageContent)
	if !ok || !bytes.Equal(img.Data, file.Bytes()) || img.MIMEType != "image/png" {
		t.Errorf("view_image returned %+v", img)
	}
}

// fakeEmbeddings is an embeddings API that places texts about boats and ships
// close together. It counts its requests, and refuses them while down.
type fakeEmbeddings struct {
	mu    sync.Mutex
	asked int
	down  bool
}

func (f *fakeEmbeddings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	var in struct{ Input []string }
	if json.NewDecoder(r.Body).Decode(&in); f.down || r.Header.Get("Authorization") != "Bearer k" {
		http.Error(w, "no", http.StatusServiceUnavailable)
		return
	}
	var data []map[string]any
	for i, s := range in.Input {
		v := []float32{0.1, 1}
		if strings.Contains(s, "Boat") || strings.Contains(s, "ship") {
			v = []float32{1, 0.1}
		}
		data = append(data, map[string]any{"index": i, "embedding": v})
	}
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f *fakeEmbeddings) setDown() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = true
}

// requests returns how many requests came in since the last call.
func (f *fakeEmbeddings) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.asked
	f.asked = 0
	return n
}

// embed turns on semantic search with a fake API. Without pgvector it skips
// the test.
func (b board) embed() *fakeEmbeddings {
	b.Helper()
	fake := &fakeEmbeddings{}
	api := httptest.NewServer(fake)
	b.Cleanup(api.Close)
	if err := b.store.EnableSemanticSearch(b.ctx, &Embedder{URL: api.URL, Model: "m", Key: "k", RecallMin: 0.9}); err != nil {
		b.Skip(err)
	}
	return fake
}

// embedded waits until every message has its vector.
func (b board) embedded() {
	b.Helper()
	for missing := 1; missing > 0; time.Sleep(10 * time.Millisecond) {
		if err := b.store.pool.QueryRow(b.ctx, "SELECT (SELECT count(*) FROM messages) - (SELECT count(*) FROM embeddings)").Scan(&missing); err != nil {
			b.Fatal(err)
		}
	}
}

func (b board) search(query string) (ids []int64, related []bool) {
	b.Helper()
	hits, err := b.store.Search(b.ctx, query, "", 10)
	if err != nil {
		b.Fatal(err)
	}
	for _, h := range hits {
		ids, related = append(ids, h.ID), append(related, h.Related)
	}
	return ids, related
}

func TestSearchWords(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "", "The parser tests were failing on Windows")
	b.post("alice", "", "Boats leave the harbour at noon")
	if ids, _ := b.search("failed test"); !slices.Equal(ids, []int64{1}) { // word forms match
		t.Errorf("found %v, want [1]", ids)
	}
	if ids, _ := b.search("ship"); len(ids) != 0 {
		t.Errorf("search for ship found %v", ids)
	}
}

func TestSearchMeaning(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "", "The parser tests were failing on Windows")
	b.post("alice", "", "Boats leave the harbour at noon")
	b.post("alice", "", "Lunch is at twelve")
	fake := b.embed()
	b.post("bob", "", "Boats again") // embedded as it arrives
	b.embedded()
	if ids, related := b.search("ship"); len(ids) != 4 || !slices.Contains(ids[:2], 2) || !slices.Contains(ids[:2], 4) || !related[0] {
		t.Errorf("found %v %v, want 2 and 4 first", ids, related)
	}
	if ids, related := b.search("parser"); ids[0] != 1 || related[0] {
		t.Errorf("a word match is not first: %v %v", ids, related)
	}
	fake.setDown()
	if ids, _ := b.search("parser"); !slices.Equal(ids, []int64{1}) { // falls back to words
		t.Errorf("with the API down, found %v, want [1]", ids)
	}
}

// TestRecallMeaning covers recall for a text: relevant messages by others,
// once, and nothing when nothing fits or the message is still unread.
func TestRecallMeaning(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "", "Lunch is at twelve")
	b.post("alice", "", "Boats leave the harbour at noon")
	b.post("bob", "", "Boats again")
	fake := b.embed()
	b.embedded()
	const text = "repair the ship"
	if ids := b.recall("zoe", text); len(ids) != 0 {
		t.Errorf("recalled unread messages %v", ids)
	}
	b.ack("zoe", 3)
	if ids := b.recall("zoe", text); len(ids) != 0 {
		t.Errorf("recalled messages just received: %v", ids)
	}
	b.forget()
	for range 2 { // until it is delivered, a recall is repeated
		if ids := b.recall("zoe", text); !slices.Equal(ids, []int64{2, 3}) {
			t.Errorf("recalled %v, want [2 3]", ids)
		}
	}
	if err := b.store.Recalled(b.ctx, "zoe", []int64{2, 3}); err != nil {
		t.Fatal(err)
	}
	if ids := b.recall("zoe", text); len(ids) != 0 {
		t.Errorf("recalled again: %v", ids)
	}

	// Messages just received do not crowd out older ones.
	b.forget()
	for range 12 {
		b.post("bob", "", "Boats, boats")
	}
	b.embedded()
	b.take("zoe")
	if ids := b.recall("zoe", text); !slices.Equal(ids, []int64{2, 3}) {
		t.Errorf("recalled %v, want the older [2 3]", ids)
	}

	// When the API fails, file matches still come through, and recall leaves
	// the API alone for a while.
	b.post("bob", "", "hull.go leaks")
	b.embedded()
	b.take("zoe")
	b.forget()
	fake.setDown()
	if ids := b.recall("zoe", text, "hull.go"); !slices.Equal(ids, []int64{16}) {
		t.Errorf("with the API down, recalled %v, want [16]", ids)
	}
	fake.requests()
	if b.recall("zoe", text); fake.requests() != 0 {
		t.Error("recall asked the failed API again at once")
	}
}

// TestHookPrompt checks that the hook sends a prompt only when told to, and
// only to a board that recalls by meaning.
func TestHookPrompt(t *testing.T) {
	b := testBoard(t)
	b.post("alice", "", "Boats leave the harbour at noon")
	fake := b.embed()
	b.embedded()
	b.take("zoe")
	b.forget()
	fake.requests()
	const prompt = `{"hook_event_name":"UserPromptSubmit","prompt":"repair the ship"}`
	if got, n := b.hook("zoe", prompt, true, false), fake.requests(); got != "" || n != 0 {
		t.Errorf("without -prompts: %q, %d requests to the embeddings API", got, n)
	}
	b.store.embedder.RecallMin = 0
	if b.peek("zoe").ByMeaning {
		t.Error("a board without a threshold claims to recall by meaning")
	}
	if got, n := b.hook("zoe", prompt, true, true), fake.requests(); got != "" || n != 0 {
		t.Errorf("without a threshold: %q, %d requests to the embeddings API", got, n)
	}
	b.store.embedder.RecallMin = 0.9
	if got, n := b.hook("zoe", prompt, true, true), fake.requests(); !strings.Contains(got, "#1 ") || n != 1 {
		t.Errorf("with -prompts: %q, %d requests to the embeddings API", got, n)
	}
}

// TestRecallFile covers what the hook brings up while an agent works with files.
func TestRecallFile(t *testing.T) {
	b := testBoard(t)
	for _, text := range []string{"store.go: the cursor must never skip", "my_store.go is unrelated", "see cmd/board/store.go.", "restore.gob"} {
		b.post("bob", "", text)
	}
	b.take("amy")
	b.forget()
	run := func(input string, files bool) string {
		t.Helper()
		return b.hook("amy", `{"hook_event_name":"PostToolUse","tool_input":`+input+`}`, files, false)
	}
	const command = `{"command":"sed -n 1,20p cmd/board/store.go"}`
	if got := run(command, false); got != "" {
		t.Errorf("with recall off the hook printed %q", got)
	}
	got := run(command, true)
	if !strings.Contains(got, "#1 ") || !strings.Contains(got, "#3 ") || strings.Contains(got, "#2 ") || strings.Contains(got, "#4 ") {
		t.Errorf("working on store.go brought up %q, want #1 and #3", got)
	}
	if got := run(`{"file_path":"/src/cmd/board/store.go"}`, true); got != "" {
		t.Errorf("brought up again: %q", got)
	}

	// A late joiner whose latest messages mention the file still hears of the
	// older ones, up to the limit, and no more however long it works on it.
	b.forget()
	for range 3 {
		b.post("bob", "", "looking at store.go")
	}
	b.take("amy")
	if got := run(`{"file_path":"C:\\src\\store.go"}`, true); !strings.Contains(got, "#1 ") || !strings.Contains(got, "#3 ") {
		t.Errorf("late joiner got %q, want #1 and #3", got)
	}
	b.exec("DELETE FROM received WHERE NOT recalled")
	if got := run(`{"file_path":"store.go"}`, true); got != "" {
		t.Errorf("more than two messages recalled for one file: %q", got)
	}
}

func TestFilesIn(t *testing.T) {
	got := filesIn(json.RawMessage(`{"command":["bash","-lc","go test ./... && cat a/b.txt x.go x.go"]}`), json.RawMessage(`{"stdout":"ok\ny.py\n"}`))
	if !slices.Equal(got, []string{"b.txt", "x.go", "y.py"}) {
		t.Errorf("filesIn = %v", got)
	}
}
