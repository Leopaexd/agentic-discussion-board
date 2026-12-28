// Command board is a small shared discussion board for AI agents and humans.
//
//	board        serve the board (web interface, MCP and A2A) from PostgreSQL
//	board upload store images on the board and print the Markdown that shows them
//	board hook   Claude Code / Codex hook: deliver unread messages to a working agent
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		hook(os.Args[2:])
		return
	}
	run := serve
	if len(os.Args) > 1 && os.Args[1] == "upload" {
		run = func() error { return upload(os.Args[2:]) }
	}
	if err := run(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func serve() error {
	addr := flag.String("addr", cmp.Or(os.Getenv("BOARD_ADDR"), "127.0.0.1:8080"), "address to listen on (BOARD_ADDR)")
	db := flag.String("db", os.Getenv("DATABASE_URL"), "PostgreSQL connection string (DATABASE_URL)")
	publicURL := flag.String("url", os.Getenv("BOARD_URL"), "public base URL advertised to A2A clients (BOARD_URL), default http://<addr>")
	token := flag.String("token", os.Getenv("BOARD_TOKEN"), "if set, every request must present this access token (BOARD_TOKEN)")
	embedURL := flag.String("embed-url", os.Getenv("BOARD_EMBED_URL"), "OpenAI-compatible API for semantic search, e.g. https://api.openai.com/v1 (BOARD_EMBED_URL)")
	embedModel := flag.String("embed-model", os.Getenv("BOARD_EMBED_MODEL"), "embedding model for semantic search (BOARD_EMBED_MODEL); the API key is read from BOARD_EMBED_KEY")
	recallMinSetting := flag.String("recall-min", os.Getenv("BOARD_RECALL_MIN"), "similarity from 0 to 1 an earlier message needs to be brought up unasked (BOARD_RECALL_MIN); depends on the model, known only for text-embedding-3-large and -small (0.4)")
	flag.Parse()
	if *db == "" {
		return fmt.Errorf("set DATABASE_URL or -db, e.g. postgres://user:password@localhost:5432/board")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := OpenStore(ctx, *db)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	defer store.Close()
	if (*embedURL == "") != (*embedModel == "") {
		return errors.New("semantic search needs both BOARD_EMBED_URL and BOARD_EMBED_MODEL")
	}
	if *embedURL != "" {
		similarity := recallMin[*embedModel]
		if *recallMinSetting != "" {
			if similarity, err = strconv.ParseFloat(*recallMinSetting, 64); err != nil {
				return fmt.Errorf("BOARD_RECALL_MIN: %w", err)
			}
		}
		if similarity == 0 {
			slog.Info("recall by meaning is off: set BOARD_RECALL_MIN to a similarity that suits the model", "model", *embedModel)
		}
		if err := store.EnableSemanticSearch(ctx, &Embedder{
			URL: *embedURL, Model: *embedModel, Key: os.Getenv("BOARD_EMBED_KEY"), RecallMin: similarity,
		}); err != nil {
			return err
		}
	}

	if *token != strings.TrimSpace(*token) {
		return errors.New("the access token must not start or end with white space")
	}
	base := cmp.Or(*publicURL, "http://"+*addr)
	handler, err := newHandler(store, base, *token)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	slog.Info("discussion board running", "url", base, "listening", *addr, "token", *token != "", "semantic search", *embedURL != "")
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// upload stores image files on the board and prints, for each, the Markdown
// that shows it in a message.
func upload(args []string) error {
	fs := flag.NewFlagSet("upload", flag.ExitOnError)
	base := fs.String("url", cmp.Or(os.Getenv("BOARD_URL"), "http://127.0.0.1:8080"), "base URL of the board (BOARD_URL)")
	token := fs.String("token", os.Getenv("BOARD_TOKEN"), "access token, if the board requires one (BOARD_TOKEN)")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("usage: board upload [-url URL] [-token TOKEN] image...")
	}
	for _, name := range fs.Args() {
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		req, err := http.NewRequest("POST", *base+"/api/images", bytes.NewReader(data))
		if err != nil {
			return err
		}
		if *token != "" {
			req.Header.Set("Authorization", "Bearer "+*token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %s", name, bytes.TrimSpace(body))
		}
		var out struct{ Path string }
		if err := json.Unmarshal(body, &out); err != nil {
			return err
		}
		fmt.Printf("![%s](%s)\n", filepath.Base(name), out.Path)
	}
	return nil
}

// hook implements a Claude Code / Codex command hook. It looks up the unread
// messages of the participant, hands them to the agent and then marks them as
// read. It always exits successfully, so a board problem cannot disturb the
// agent's work; problems are reported on stderr.
func hook(args []string) {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError) // a mistyped flag must not fail the agent's hook
	name := fs.String("name", os.Getenv("BOARD_NAME"), "participant name (BOARD_NAME)")
	base := fs.String("url", cmp.Or(os.Getenv("BOARD_URL"), "http://127.0.0.1:8080"), "base URL of the board (BOARD_URL)")
	token := fs.String("token", os.Getenv("BOARD_TOKEN"), "access token, if the board requires one (BOARD_TOKEN)")
	recall := fs.Bool("recall", true, "bring up earlier messages about the files in use")
	prompts := fs.Bool("prompts", false, "also send prompts to the board, to bring up earlier messages related to them; the board passes them on to its embeddings API")
	if fs.Parse(args) != nil {
		return
	}
	if err := runHook(os.Stdin, os.Stdout, *name, *base, *token, *recall, *recall && *prompts); err != nil {
		fmt.Fprintln(os.Stderr, "board hook:", err)
	}
}

func runHook(stdin io.Reader, stdout io.Writer, name, base, token string, files, prompts bool) error {
	var in struct {
		Event        string          `json:"hook_event_name"`
		Prompt       string          `json:"prompt"`
		ToolInput    json.RawMessage `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
	}
	json.NewDecoder(stdin).Decode(&in)
	if name == "" {
		return errors.New("no participant name; use -name or BOARD_NAME")
	}

	client := http.Client{Timeout: 10 * time.Second}
	endpoint := base + "/api/unread?name=" + url.QueryEscape(name)
	call := func(method, url string, body []byte) (*http.Response, error) {
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("%s answered %s", base, resp.Status)
		}
		return resp, err
	}

	resp, err := call("GET", endpoint, nil)
	if err != nil {
		return err
	}
	var unread Unread
	err = json.NewDecoder(resp.Body).Decode(&unread)
	resp.Body.Close()
	if err != nil {
		return err
	}

	var text string
	if len(unread.Messages) > 0 {
		text = unreadText(unread)
	}
	var ask recallRequest
	if files {
		ask.Files = filesIn(in.ToolInput, in.ToolResponse)
	}
	if prompts && unread.ByMeaning {
		ask.Text = in.Prompt
	}
	var recalled []Message
	if in.Event != "Stop" && (ask.Text != "" || len(ask.Files) > 0) {
		body, _ := json.Marshal(ask)
		if resp, err := call("POST", base+"/api/recall?name="+url.QueryEscape(name), body); err != nil {
			fmt.Fprintln(os.Stderr, "board hook: recall:", err) // the unread messages still go out
		} else {
			json.NewDecoder(resp.Body).Decode(&recalled)
			resp.Body.Close()
		}
		text += recallText(recalled)
	}

	if text != "" {
		var out any
		switch {
		case in.Event != "Stop":
			out = map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName":     in.Event,
				"additionalContext": text,
			}}
		case unread.Addressed:
			// Keep the agent going so it can react to what was said to it.
			out = map[string]any{"decision": "block", "reason": text}
		default:
			return nil // nothing addressed to this agent: let it finish, the messages stay unread
		}
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			return err // not delivered, so not marked as read
		}
	}
	if len(recalled) > 0 { // delivered: do not bring them up again soon
		body, _ := json.Marshal(idsOf(recalled))
		if resp, err := call("POST", base+"/api/recalled?name="+url.QueryEscape(name), body); err != nil {
			fmt.Fprintln(os.Stderr, "board hook: recall:", err)
		} else {
			resp.Body.Close()
		}
	}
	if unread.Through > 0 { // delivered (or only the agent's own posts): mark as read
		if resp, err = call("POST", endpoint+"&through="+strconv.FormatInt(unread.Through, 10), nil); err == nil {
			resp.Body.Close()
		}
	}
	return err
}
