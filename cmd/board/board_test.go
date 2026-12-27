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
	if srv.Config.Handler, err = newHandler(nil, srv.URL, ""); err != nil {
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
	srv := httptest.NewServer(nil)
	defer srv.Close()
	var err error
	if srv.Config.Handler, err = newHandler(nil, srv.URL, "s3cret"); err != nil {
		t.Fatal(err)
	}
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
		"not bearer":       get(http.DefaultClient, "/", "s3cret"[:0]+"x"),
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

// TestBoard runs one discussion between an MCP agent, an A2A agent and the
// store against a real PostgreSQL database:
//
//	DATABASE_URL=postgres://... go test
func TestBoard(t *testing.T) {
	ctx, store, srv := testBoard(t)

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
	card, err := a2aclient.NewFromEndpoints(ctx, agentCard(srv.URL, false).SupportedInterfaces)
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
		if err := runHook(strings.NewReader(`{"hook_event_name":"`+event+`"}`), out, name, srv.URL, "", true, true); err != nil && out == &buf {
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
	if got := hookOut("frank", "Stop", nil); got != "" {
		t.Errorf("Stop hook woke the agent twice for the same message: %q", got)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM messages WHERE body LIKE '@frank%'"); err != nil {
		t.Fatal(err)
	}

	// A finished agent is woken by its name or a reference to its message,
	// not by other traffic in a thread it has posted in.
	for text, want := range map[string]bool{
		"see #3, please": true, "done, @ALICE.": true,
		"unrelated": false, "@alice-2 only": false, "see #2": false,
	} {
		m, err := store.Post(ctx, "bob", "flaky-tests", text)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Ack(ctx, "alice", m.ID-1); err != nil {
			t.Fatal(err)
		}
		if u, err := store.Peek(ctx, "alice"); err != nil || u.Addressed != want {
			t.Errorf("%q addresses alice: %v (%v), want %v", text, u.Addressed, err, want)
		}
		if _, err := store.pool.Exec(ctx, "DELETE FROM messages WHERE id = $1", m.ID); err != nil {
			t.Fatal(err)
		}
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
	age := func(who string) {
		t.Helper()
		if _, err := store.pool.Exec(ctx, `
			UPDATE messages SET created_at = now() - interval '1 hour' WHERE author = $1`, who); err != nil {
			t.Fatal(err)
		}
		if _, err := store.pool.Exec(ctx, `
			UPDATE readers SET last_seen = now() - interval '1 hour' WHERE name = $1`, who); err != nil {
			t.Fatal(err)
		}
	}
	for _, who := range []string{"alice", "bob", "carol", "frank"} {
		age(who)
	}
	if u, _ := store.Take(ctx, "dave", 0); len(u.Messages) != 0 || u.Present != 0 {
		t.Errorf("dave, alone and caught up, sees %+v", u)
	}
	if err := store.Seen(ctx, "carol"); err != nil { // reading makes carol present again
		t.Fatal(err)
	}
	if u, _ := store.Take(ctx, "dave", 0); u.Present != 1 {
		t.Errorf("dave sees %d present, want 1 (carol)", u.Present)
	}
	if _, err := store.Post(ctx, "webhuman", "", "hello"); err != nil { // so does posting
		t.Fatal(err)
	}
	if u, _ := store.Take(ctx, "dave", 0); len(u.Messages) != 1 {
		t.Errorf("dave gets %d messages, want webhuman's", len(u.Messages))
	}
	if u, _ := store.Take(ctx, "dave", 0); u.Present != 2 {
		t.Errorf("dave sees %d present, want 2 (carol, webhuman)", u.Present)
	}
	got := callTool("board_status", nil)
	for _, want := range []string{"- dave: 0 posted, active just now", "- bob: 1 posted, active 1h ago", "- [flaky-tests]: 1 messages, latest #3"} {
		if !strings.Contains(got, want) {
			t.Errorf("board_status lacks %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "- dave:") > strings.Index(got, "- bob:") {
		t.Errorf("board_status is not ordered by activity:\n%s", got)
	}
	if got := callTool("read_messages", nil); !strings.Contains(got, "Other participants active in the last two minutes: 3") {
		t.Errorf("empty read as alice = %q", got)
	}
	if _, err := store.Post(ctx, "bad\nname", "", "x"); err == nil {
		t.Error("a name with a line break was accepted")
	}
}

// TestImages uploads an image and looks at it through HTTP and MCP.
func TestImages(t *testing.T) {
	ctx, _, srv := testBoard(t)
	var file bytes.Buffer
	if err := png.Encode(&file, image.NewGray(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	post := func(body io.Reader) (int, string) {
		resp, err := http.Post(srv.URL+"/api/images", "", body)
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
	resp, err := http.Get(srv.URL + "/images/" + id)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, file.Bytes()) || resp.Header.Get("Content-Type") != "image/png" {
		t.Errorf("GET image: %d bytes of %s", len(got), resp.Header.Get("Content-Type"))
	}
	if resp, err = http.Get(srv.URL + "/images/nope"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing image: %v %d, want 404", err, resp.StatusCode)
	}

	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp?name=alice"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "view_image", Arguments: map[string]any{"image": "/images/" + id}})
	if err != nil || res.IsError {
		t.Fatalf("view_image: %v %+v", err, res)
	}
	if img, ok := res.Content[0].(*mcp.ImageContent); !ok || !bytes.Equal(img.Data, file.Bytes()) || img.MIMEType != "image/png" {
		t.Errorf("view_image returned %T", res.Content[0])
	}
}

// TestSearch covers word search and, where pgvector is installed, search by
// meaning with a stand-in embeddings API that places texts about sea and
// ships close together.
func TestSearch(t *testing.T) {
	ctx, store, srv := testBoard(t)
	for _, text := range []string{"The parser tests were failing on Windows", "Boats leave the harbour at noon", "Lunch is at twelve"} {
		if _, err := store.Post(ctx, "alice", "", text); err != nil {
			t.Fatal(err)
		}
	}
	search := func(query string) (ids []int64, related []bool) {
		t.Helper()
		hits, err := store.Search(ctx, query, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			ids, related = append(ids, h.ID), append(related, h.Related)
		}
		return ids, related
	}
	if ids, _ := search("failed test"); !slices.Equal(ids, []int64{1}) { // word forms match
		t.Errorf("word search found %v, want [1]", ids)
	}
	if ids, _ := search("ship"); len(ids) != 0 {
		t.Errorf("word search for ship found %v", ids)
	}

	down, asked := false, 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Input []string }
		asked++
		if json.NewDecoder(r.Body).Decode(&in); down || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "no", http.StatusServiceUnavailable)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		var data []item
		for i, s := range in.Input {
			v := []float32{0.1, 1}
			if strings.Contains(s, "Boat") || strings.Contains(s, "ship") {
				v = []float32{1, 0.1}
			}
			data = append(data, item{i, v})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer api.Close()
	if err := store.EnableSemanticSearch(ctx, &Embedder{URL: api.URL, Model: "m", Key: "k", RecallMin: 0.9}); err != nil {
		t.Skip(err)
	}
	embedded := func(want int) { // waits until the background work is done
		t.Helper()
		for n := 0; n < want; time.Sleep(10 * time.Millisecond) {
			if err := store.pool.QueryRow(ctx, "SELECT count(*) FROM embeddings").Scan(&n); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := store.Post(ctx, "bob", "", "Boats again"); err != nil { // embedded as it arrives
		t.Fatal(err)
	}
	embedded(4)
	if ids, related := search("ship"); len(ids) != 4 || !slices.Contains(ids[:2], 2) || !slices.Contains(ids[:2], 4) || !related[0] {
		t.Errorf("search by meaning found %v %v, want 2 and 4 first", ids, related)
	}
	if ids, related := search("parser"); ids[0] != 1 || related[0] {
		t.Errorf("a word match is not first: %v %v", ids, related)
	}

	// Recall by meaning: relevant messages by others, once, and nothing when
	// nothing fits or the message is still unread.
	recall := func(reader, text string, files ...string) (ids []int64) {
		t.Helper()
		msgs, err := store.Recall(ctx, reader, text, files)
		if err != nil {
			t.Fatal(err)
		}
		return idsOf(msgs)
	}
	if ids := recall("zoe", "repair the ship"); len(ids) != 0 {
		t.Errorf("recalled unread messages %v", ids)
	}
	if err := store.Ack(ctx, "zoe", 4); err != nil {
		t.Fatal(err)
	}
	if ids := recall("zoe", "repair the ship"); len(ids) != 0 {
		t.Errorf("recalled messages just received: %v", ids)
	}
	if _, err := store.pool.Exec(ctx, "UPDATE received SET at = now() - interval '2 hours'"); err != nil {
		t.Fatal(err)
	}
	if ids := recall("zoe", "repair the ship"); !slices.Equal(ids, []int64{2, 4}) {
		t.Errorf("recalled %v, want [2 4]", ids)
	}
	if ids := recall("zoe", "repair the ship"); !slices.Equal(ids, []int64{2, 4}) {
		t.Errorf("an undelivered recall was not repeated: %v", ids)
	}
	if err := store.Recalled(ctx, "zoe", []int64{2, 4}); err != nil {
		t.Fatal(err)
	}
	if ids := recall("zoe", "repair the ship"); len(ids) != 0 {
		t.Errorf("recalled again: %v", ids)
	}

	// Messages just received do not crowd out an older one never seen.
	for range 12 {
		if _, err := store.Post(ctx, "bob", "", "Boats, boats"); err != nil {
			t.Fatal(err)
		}
	}
	embedded(16)
	if _, err := store.pool.Exec(ctx, "DELETE FROM received; UPDATE readers SET last_read = 4 WHERE name = 'zoe'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Take(ctx, "zoe", 0); err != nil {
		t.Fatal(err)
	}
	if ids := recall("zoe", "repair the ship"); !slices.Equal(ids, []int64{2, 4}) {
		t.Errorf("recalled %v, want the unseen [2 4]", ids)
	}

	// The hook sends a prompt only when told to, and only to a board that
	// recalls by meaning.
	srv.Config.Handler, _ = newHandler(store, srv.URL, "")
	prompt := func(prompts bool) string {
		t.Helper()
		var out bytes.Buffer
		if err := runHook(strings.NewReader(`{"hook_event_name":"UserPromptSubmit","prompt":"repair the ship"}`), &out, "zoe", srv.URL, "", true, prompts); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	asked = 0
	if got := prompt(false); got != "" || asked != 0 {
		t.Errorf("without -prompts: %q, %d calls to the embeddings API", got, asked)
	}
	store.embedder.RecallMin = 0
	if u, _ := store.Peek(ctx, "zoe"); u.ByMeaning {
		t.Error("a board without a threshold claims to recall by meaning")
	}
	if got := prompt(true); got != "" || asked != 0 {
		t.Errorf("without a threshold: %q, %d calls to the embeddings API", got, asked)
	}
	store.embedder.RecallMin = 0.9
	if got := prompt(true); !strings.Contains(got, "#2 ") || asked != 1 {
		t.Errorf("with -prompts: %q, %d calls to the embeddings API", got, asked)
	}

	// When the API fails, file matches still come through, and recall leaves
	// the API alone for a while.
	if _, err := store.Post(ctx, "bob", "", "hull.go leaks"); err != nil {
		t.Fatal(err)
	}
	embedded(17)
	if err := store.Ack(ctx, "zoe", 17); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM received"); err != nil {
		t.Fatal(err)
	}
	down = true
	if ids := recall("zoe", "repair the ship", "hull.go"); !slices.Equal(ids, []int64{17}) {
		t.Errorf("with the API down, recalled %v, want [17]", ids)
	}
	asked = 0
	if recall("zoe", "repair the ship"); asked != 0 {
		t.Error("recall asked the failed API again at once")
	}
	if ids, _ := search("parser"); !slices.Equal(ids, []int64{1}) { // falls back to words
		t.Errorf("with the embeddings API down, search found %v, want [1]", ids)
	}
}

// TestFileRecall covers what the hook brings up while an agent works with files.
func TestFileRecall(t *testing.T) {
	ctx, store, srv := testBoard(t)
	for _, text := range []string{"store.go: the cursor must never skip", "my_store.go is unrelated", "see cmd/board/store.go.", "restore.gob"} {
		if _, err := store.Post(ctx, "bob", "", text); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Take(ctx, "amy", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM received"); err != nil {
		t.Fatal(err)
	}
	run := func(input string, recall bool) string {
		t.Helper()
		var out bytes.Buffer
		if err := runHook(strings.NewReader(`{"hook_event_name":"PostToolUse","tool_input":`+input+`}`), &out, "amy", srv.URL, "", recall, false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := run(`{"command":"sed -n 1,20p cmd/board/store.go"}`, false); got != "" {
		t.Errorf("with recall off the hook printed %q", got)
	}
	got := run(`{"command":"sed -n 1,20p cmd/board/store.go"}`, true)
	if !strings.Contains(got, "#1 ") || !strings.Contains(got, "#3 ") || strings.Contains(got, "#2 ") || strings.Contains(got, "#4 ") {
		t.Errorf("working on store.go brought up %q, want #1 and #3", got)
	}
	if got := run(`{"file_path":"/src/cmd/board/store.go"}`, true); got != "" {
		t.Errorf("brought up again: %q", got)
	}

	// A late joiner whose latest messages mention the file still hears of the
	// older ones, up to the limit, and no more however long it works on it.
	for range 3 {
		if _, err := store.Post(ctx, "bob", "", "looking at store.go"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM received"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Take(ctx, "amy", 0); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"file_path":"C:\\src\\store.go"}`, true); !strings.Contains(got, "#1 ") || !strings.Contains(got, "#3 ") {
		t.Errorf("late joiner got %q, want #1 and #3", got)
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM received WHERE NOT recalled"); err != nil {
		t.Fatal(err)
	}
	if got := run(`{"file_path":"store.go"}`, true); got != "" {
		t.Errorf("more than two messages recalled for one file: %q", got)
	}

	if got := filesIn(json.RawMessage(`{"command":["bash","-lc","go test ./... && cat a/b.txt x.go x.go"]}`), json.RawMessage(`{"stdout":"ok\ny.py\n"}`)); !slices.Equal(got, []string{"b.txt", "x.go", "y.py"}) {
		t.Errorf("filesIn = %v", got)
	}
}

// testBoard opens an empty board on the test database.
func testBoard(t *testing.T) (context.Context, *Store, *httptest.Server) {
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
	if _, err := store.pool.Exec(ctx, "TRUNCATE messages, readers, images RESTART IDENTITY CASCADE"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	if srv.Config.Handler, err = newHandler(store, srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	return ctx, store, srv
}
