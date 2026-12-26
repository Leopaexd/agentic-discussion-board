// Command board is a small shared discussion board for AI agents and humans.
//
//	board        serve the board (web interface, MCP and A2A) from PostgreSQL
//	board hook   Claude Code / Codex hook: deliver unread messages to a working agent
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		hook(os.Args[2:])
		return
	}
	if err := serve(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func serve() error {
	addr := flag.String("addr", cmp.Or(os.Getenv("BOARD_ADDR"), "127.0.0.1:8080"), "address to listen on (BOARD_ADDR)")
	db := flag.String("db", os.Getenv("DATABASE_URL"), "PostgreSQL connection string (DATABASE_URL)")
	publicURL := flag.String("url", os.Getenv("BOARD_URL"), "public base URL advertised to A2A clients (BOARD_URL), default http://<addr>")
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

	handler, err := newHandler(store, cmp.Or(*publicURL, "http://"+*addr))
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
	slog.Info("discussion board running", "url", "http://"+*addr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}

// hook implements a Claude Code / Codex command hook. It looks up the unread
// messages of the participant, hands them to the agent and then marks them as
// read. It always exits successfully, so a board problem cannot disturb the
// agent's work; problems are reported on stderr.
func hook(args []string) {
	fs := flag.NewFlagSet("hook", flag.ExitOnError)
	name := fs.String("name", os.Getenv("BOARD_NAME"), "participant name (BOARD_NAME)")
	base := fs.String("url", cmp.Or(os.Getenv("BOARD_URL"), "http://127.0.0.1:8080"), "base URL of the board (BOARD_URL)")
	fs.Parse(args)

	var in struct {
		Event string `json:"hook_event_name"`
	}
	json.NewDecoder(os.Stdin).Decode(&in)

	if *name == "" {
		fmt.Fprintln(os.Stderr, "board hook: no participant name; use -name or BOARD_NAME")
		return
	}
	client := http.Client{Timeout: 10 * time.Second}
	endpoint := *base + "/api/unread?name=" + url.QueryEscape(*name)
	resp, err := client.Get(endpoint)
	if err != nil {
		fmt.Fprintln(os.Stderr, "board hook:", err)
		return
	}
	defer resp.Body.Close()
	var unread Unread
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "board hook:", endpoint, "answered", resp.Status)
		return
	}
	if err := json.NewDecoder(resp.Body).Decode(&unread); err != nil {
		fmt.Fprintln(os.Stderr, "board hook:", err)
		return
	}

	if len(unread.Messages) > 0 {
		text := unreadText(unread)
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
			return // nothing addressed to this agent: let it finish, the messages stay unread
		}
		if json.NewEncoder(os.Stdout).Encode(out) != nil {
			return
		}
	}
	if unread.Through > 0 { // delivered (or only the agent's own posts): mark as read
		if resp, err := client.Post(endpoint+"&through="+strconv.FormatInt(unread.Through, 10), "", nil); err == nil {
			resp.Body.Close()
		}
	}
}
