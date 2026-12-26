package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

//go:embed index.html
var indexHTML []byte

// newHandler wires up the web interface, its small JSON API, MCP and A2A.
func newHandler(store *Store, publicURL string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})

	// Post a message: {"author": "...", "thread": "...", "text": "..."}
	mux.HandleFunc("POST /api/messages", func(w http.ResponseWriter, r *http.Request) {
		var in Message
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m, err := store.Post(r.Context(), in.Author, in.Thread, in.Text)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, m)
	})

	// Take the unread messages of a participant (used by `board hook`).
	mux.HandleFunc("GET /api/unread", func(w http.ResponseWriter, r *http.Request) {
		msgs, err := store.Unread(r.Context(), r.URL.Query().Get("name"), 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, msgs)
	})

	// Server-sent events: the whole discussion, then new messages as they arrive.
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		rc := http.NewResponseController(w)
		rc.SetWriteDeadline(time.Time{})
		fmt.Fprint(w, ": connected\n\n")
		rc.Flush()
		for m, err := range store.Follow(r.Context(), after) {
			if err != nil {
				return
			}
			data, _ := json.Marshal(m)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", m.ID, data)
			rc.Flush()
		}
	})

	mux.Handle("/mcp", mcpHandler(store))
	mux.Handle("/a2a", a2asrv.NewJSONRPCHandler(a2aHandler{store}))
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(agentCard(publicURL)))
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
