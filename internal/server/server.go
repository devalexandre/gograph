// Package server expõe uma interface web (React + Tailwind) para navegar no
// grafo de chamadas e visualizar o código-fonte das funções indexadas.
package server

import (
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/devalexandre/gograph/internal/store"
	"github.com/devalexandre/gograph/internal/watcher"
)

//go:embed ui/index.html
var uiFS embed.FS

type Node struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Package     string `json:"package"`
	File        string `json:"file"`
	LineStart   int    `json:"lineStart"`
	LineEnd     int    `json:"lineEnd"`
	Signature   string `json:"signature"`
	External    bool   `json:"external"`
	Description string `json:"description,omitempty"`
	Stale       bool   `json:"stale,omitempty"`
}

type Edge struct {
	Caller int64  `json:"caller"`
	Callee int64  `json:"callee"`
	Kind   string `json:"kind"`
}

type GraphPayload struct {
	Module       string            `json:"module"`
	Root         string            `json:"root"`
	Nodes        []Node            `json:"nodes"`
	Edges        []Edge            `json:"edges"`
	PkgErrors    map[string]string `json:"pkgErrors,omitempty"`
	PendingDescs int               `json:"pendingDescs,omitempty"`
}

type Ref struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Package string `json:"package"`
	Kind    string `json:"kind"`
}

type SourcePayload struct {
	Node
	Code      string     `json:"code"`
	CodeHTML  string     `json:"codeHtml"`
	SigHTML   string     `json:"sigHtml"`
	CallSites []CallSite `json:"callSites,omitempty"`
	Calls     []Ref      `json:"calls"`
	CalledBy  []Ref      `json:"calledBy"`
}

// Handler devolve o http.Handler da interface web, APIs, CSS Dracula e SSE /events.
func Handler(st *store.Store, root string, watchSvc ...*watcher.Service) (http.Handler, error) {
	var wsvc *watcher.Service
	if len(watchSvc) > 0 {
		wsvc = watchSvc[0]
	}

	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/static/chroma-dracula.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte(DraculaCSS()))
	})
	mux.HandleFunc("/api/graph", func(w http.ResponseWriter, r *http.Request) {
		payload, err := loadGraph(st, root)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if wsvc != nil {
			payload.PkgErrors, payload.PendingDescs = wsvc.Status()
		}
		writeJSON(w, payload)
	})
	mux.HandleFunc("/api/source", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "id inválido", http.StatusBadRequest)
			return
		}
		payload, err := loadSource(st, root, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, payload)
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "SSE não suportado", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		initEv := watcher.Event{Type: "status", State: "atualizado"}
		if wsvc != nil {
			initEv.PkgErrors, initEv.PendingDescs = wsvc.Status()
		}
		b, _ := json.Marshal(initEv)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()

		if wsvc == nil {
			<-r.Context().Done()
			return
		}
		ch, unsub := wsvc.Subscribe()
		defer unsub()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				data, _ := json.Marshal(ev)
				fmt.Fprintf(w, "data: %s\n\n", data)
				flusher.Flush()
			}
		}
	})
	return mux, nil
}

func loadGraph(st *store.Store, root string) (*GraphPayload, error) {
	db := st.DB()
	var mod, savedRoot string
	_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'module'`).Scan(&mod)
	_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'root'`).Scan(&savedRoot)
	if root == "" {
		root = savedRoot
	}

	rows, err := db.Query(`
		SELECT id, name, package, file, line_start, line_end, signature, external,
		       COALESCE(description, ''), hash, COALESCE(desc_hash, '')
		FROM functions
		ORDER BY external, package, file, line_start, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []Node
	for rows.Next() {
		var n Node
		var ext int
		var hash, descHash string
		if err := rows.Scan(&n.ID, &n.Name, &n.Package, &n.File, &n.LineStart, &n.LineEnd, &n.Signature, &ext, &n.Description, &hash, &descHash); err != nil {
			return nil, err
		}
		n.External = ext != 0
		if n.Description != "" && descHash != "" && hash != "" && hash != descHash {
			n.Stale = true
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	erows, err := db.Query(`SELECT caller_id, callee_id, kind FROM edges`)
	if err != nil {
		return nil, err
	}
	defer erows.Close()

	var edges []Edge
	for erows.Next() {
		var e Edge
		if err := erows.Scan(&e.Caller, &e.Callee, &e.Kind); err != nil {
			return nil, err
		}
		edges = append(edges, e)
	}
	if err := erows.Err(); err != nil {
		return nil, err
	}

	return &GraphPayload{Module: mod, Root: root, Nodes: nodes, Edges: edges}, nil
}

func loadSource(st *store.Store, root string, id int64) (*SourcePayload, error) {
	db := st.DB()
	if root == "" {
		_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'root'`).Scan(&root)
	}
	var out SourcePayload
	var ext int
	var hash, descHash string
	err := db.QueryRow(`
		SELECT id, name, package, file, line_start, line_end, signature, external,
		       COALESCE(description, ''), hash, COALESCE(desc_hash, '')
		FROM functions WHERE id = ?`, id).Scan(
		&out.ID, &out.Name, &out.Package, &out.File, &out.LineStart, &out.LineEnd, &out.Signature, &ext, &out.Description, &hash, &descHash,
	)
	if err != nil {
		return nil, err
	}
	out.External = ext != 0
	if out.Description != "" && descHash != "" && hash != "" && hash != descHash {
		out.Stale = true
	}
	if out.Signature != "" {
		out.SigHTML, _ = HighlightGo(out.Signature, 1, false)
	}

	out.Calls, _ = queryRefs(db, `
		SELECT f.id, f.name, f.package, e.kind
		FROM edges e JOIN functions f ON f.id = e.callee_id
		WHERE e.caller_id = ?
		ORDER BY f.external, f.name`, id)
	out.CalledBy, _ = queryRefs(db, `
		SELECT f.id, f.name, f.package, e.kind
		FROM edges e JOIN functions f ON f.id = e.caller_id
		WHERE e.callee_id = ?
		ORDER BY f.name`, id)

	if !out.External && out.File != "" && out.LineStart > 0 && root != "" {
		absFile := filepath.Join(root, out.File)
		if data, err := os.ReadFile(absFile); err == nil {
			lines := strings.Split(string(data), "\n")
			from := out.LineStart - 1
			to := out.LineEnd
			if from < 0 {
				from = 0
			}
			if to > len(lines) {
				to = len(lines)
			}
			if from < to {
				out.Code = strings.Join(lines[from:to], "\n")
				out.CodeHTML, _ = HighlightGo(out.Code, out.LineStart, true)
				out.CallSites = extractCallSites(absFile, out.LineStart, out.LineEnd, out.Calls)
			}
		}
	}
	return &out, nil
}

func queryRefs(db *sql.DB, q string, id int64) ([]Ref, error) {
	rows, err := db.Query(q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ref
	for rows.Next() {
		var r Ref
		if err := rows.Scan(&r.ID, &r.Name, &r.Package, &r.Kind); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
