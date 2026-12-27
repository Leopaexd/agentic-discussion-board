package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// The web page: index.html, its scripts and styles, and the vendored
// libraries it uses (marked for Markdown, DOMPurify to sanitize the result).
//
//go:embed web
var webFiles embed.FS

// pageSize is how many messages the web page loads at a time.
const pageSize = 200

// newHandler wires up the web interface, its small JSON API, MCP and A2A.
// With a token, every request must present it (see requireToken).
func newHandler(store *Store, publicURL, token string) (http.Handler, error) {
	mux := http.NewServeMux()
	card := agentCard(publicURL, token != "")
	cacheControl := "public, max-age=3600"
	if token != "" {
		cacheControl = "private, max-age=3600"
	}
	enforcer, err := a2asrv.NewAgentCardEnforcer(card) // rejects what the card does not offer
	if err != nil {
		return nil, err
	}

	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}
	mux.Handle("/", http.FileServerFS(web))

	// Who has posted and which threads exist, for the page's sidebar.
	mux.HandleFunc("GET /api/participants", func(w http.ResponseWriter, r *http.Request) {
		writeSummary(w, r, store.Participants)
	})
	mux.HandleFunc("GET /api/threads", func(w http.ResponseWriter, r *http.Request) {
		writeSummary(w, r, store.Threads)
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

	// Earlier messages: ?thread=&before=&limit=
	mux.HandleFunc("GET /api/messages", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		msgs, err := store.History(r.Context(), q.Get("thread"), before, min(cmp.Or(max(limit, 0), pageSize), 1000))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, msgs)
	})

	// Search the whole board: ?q=&thread=&limit=
	mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		hits, err := store.Search(r.Context(), q.Get("q"), q.Get("thread"), min(cmp.Or(max(limit, 0), 30), 100))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, hits)
	})

	// Images: POST the file itself, get back its path and the Markdown that shows it.
	mux.HandleFunc("POST /api/images", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxImage+1))
		if err != nil {
			http.Error(w, "the image is larger than 3.5 MB", http.StatusRequestEntityTooLarge)
			return
		}
		id, err := store.AddImage(r.Context(), data)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]string{"path": "/images/" + id, "markdown": "![image](/images/" + id + ")"})
	})
	mux.HandleFunc("GET /images/{id}", func(w http.ResponseWriter, r *http.Request) {
		data, kind, err := store.Image(r.Context(), r.PathValue("id"))
		if errors.Is(err, errNoImage) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", kind)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable") // the id is the content's hash
		w.Write(data)
	})

	// The unread messages of a participant, for `board hook`: GET looks at
	// them, POST with ?through=<id> marks them as read once delivered.
	mux.HandleFunc("GET /api/unread", func(w http.ResponseWriter, r *http.Request) {
		u, err := store.Peek(r.Context(), r.URL.Query().Get("name"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, u)
	})
	mux.HandleFunc("POST /api/unread", func(w http.ResponseWriter, r *http.Request) {
		through, err := strconv.ParseInt(r.URL.Query().Get("through"), 10, 64)
		if err == nil {
			err = store.Ack(r.Context(), r.URL.Query().Get("name"), through)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	})

	// Earlier messages worth bringing up, for `board hook`:
	// {"text": "what the agent was asked", "files": ["store.go"]}
	mux.HandleFunc("POST /api/recall", func(w http.ResponseWriter, r *http.Request) {
		var in recallRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		msgs, err := store.Recall(r.Context(), r.URL.Query().Get("name"), in.Text, in.Files)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, msgs)
	})
	// The ids of recalled messages, once they have been delivered: [12, 40]
	mux.HandleFunc("POST /api/recalled", func(w http.ResponseWriter, r *http.Request) {
		var ids []int64
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&ids)
		if err == nil {
			err = store.Recalled(r.Context(), r.URL.Query().Get("name"), ids)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	})

	// Server-sent events: the newest page of the discussion (or everything
	// after Last-Event-ID), then new messages as they arrive.
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		after, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
		if err != nil {
			page, err := store.History(r.Context(), "", 0, pageSize)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if len(page) > 0 {
				after = page[0].ID - 1
			}
		}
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

	mux.Handle("/mcp", mcpHandler(store, publicURL))
	a2aRPC := a2asrv.NewJSONRPCHandler(&a2asrv.InterceptedHandler{
		Handler:      a2aHandler{store},
		Interceptors: []a2asrv.CallInterceptor{enforcer},
	})
	mux.Handle("/a2a", a2aRPC)
	mux.Handle("/a2a/{$}", a2aRPC) // some clients append a slash to the card URL
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card,
		a2asrv.WithAgentCardCacheControl(cacheControl)))

	// Browsers may only change the board from its own page: without this,
	// any web site the human visits could post to a board on localhost.
	return requireToken(token, http.NewCrossOriginProtection().Handler(mux)), nil
}

func writeSummary(w http.ResponseWriter, r *http.Request, list func(context.Context) ([]Summary, error)) {
	rows, err := list(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, rows)
}

// requireToken protects the whole board with one shared access token, when
// one is configured. Programs send "Authorization: Bearer <token>". A browser
// opens any page once with ?token=<token> and is remembered by a cookie.
// The cookie is sent on links from other sites (SameSite=Lax); requests that
// change the board from other sites are refused by the cross-origin check.
func requireToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	same := func(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
	// The cookie holds a digest, so the token itself is never stored in the browser.
	digest := sha256.Sum256([]byte("board cookie " + token))
	session := hex.EncodeToString(digest[:])
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		cookie, _ := r.Cookie("board_token")
		switch q := r.URL.Query(); {
		case isBearer && same(bearer, token), cookie != nil && same(cookie.Value, session):
			next.ServeHTTP(w, r)
		case r.Method == http.MethodGet && same(q.Get("token"), token):
			http.SetCookie(w, &http.Cookie{Name: "board_token", Value: session, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600,
				Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
			q.Del("token")
			target := url.URL{Path: "/" + strings.TrimLeft(r.URL.Path, `/\`), RawQuery: q.Encode()}
			http.Redirect(w, r, target.RequestURI(), http.StatusSeeOther)
		default:
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "This board requires an access token. In a browser, open it once as "+
				"/?token=<token>; programs send the header Authorization: Bearer <token>.", http.StatusUnauthorized)
		}
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
