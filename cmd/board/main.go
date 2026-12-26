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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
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

// hook implements a Claude Code / Codex command hook. It fetches the unread
// messages of the participant from the board and hands them to the agent. It
// never fails, so an unreachable board cannot disturb the agent's work.
func hook(args []string) {
	fs := flag.NewFlagSet("hook", flag.ExitOnError)
	name := fs.String("name", os.Getenv("BOARD_NAME"), "participant name (BOARD_NAME)")
	base := fs.String("url", cmp.Or(os.Getenv("BOARD_URL"), "http://127.0.0.1:8080"), "base URL of the board (BOARD_URL)")
	fs.Parse(args)

	var in struct {
		Event string `json:"hook_event_name"`
	}
	json.NewDecoder(os.Stdin).Decode(&in)

	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(*base + "/api/unread?name=" + url.QueryEscape(*name))
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var msgs []Message
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&msgs) != nil || len(msgs) == 0 {
		return
	}

	text := unreadText(msgs)
	var out any
	if in.Event == "Stop" {
		// Keep the agent going so it can react to what was said.
		out = map[string]any{"decision": "block", "reason": text}
	} else {
		out = map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":     in.Event,
			"additionalContext": text,
		}}
	}
	json.NewEncoder(os.Stdout).Encode(out)
}
