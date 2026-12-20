// Package watcher implementa o observador único (fsnotify) com debounce,
// reindexação incremental com preservação de pacotes com erro e fila de descrições.
package watcher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/devalexandre/gograph/internal/describe"
	"github.com/devalexandre/gograph/internal/indexer"
	"github.com/devalexandre/gograph/internal/store"
)

type Options struct {
	Dir        string
	DBPath     string
	Tests      bool
	CHAOnly    bool
	Debounce   time.Duration
	Model      string // opcional: gera descrições em segundo plano
	OllamaHost string
	OnReindex  func(ev Event) // callback opcional (ex.: gograph context --watch)
}

type NodeSummary struct {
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

type EdgeSummary struct {
	Caller int64  `json:"caller"`
	Callee int64  `json:"callee"`
	Kind   string `json:"kind"`
}

type Event struct {
	Type         string            `json:"type"` // "status", "graph_diff", "desc_ready"
	State        string            `json:"state,omitempty"`
	PendingDescs int               `json:"pendingDescs,omitempty"`
	PkgErrors    map[string]string `json:"pkgErrors,omitempty"`
	AddedFuncs   []NodeSummary     `json:"addedFuncs,omitempty"`
	ChangedFuncs []NodeSummary     `json:"changedFuncs,omitempty"`
	RemovedIDs   []int64           `json:"removedIds,omitempty"`
	AddedEdges   []EdgeSummary     `json:"addedEdges,omitempty"`
	RemovedEdges []EdgeSummary     `json:"removedEdges,omitempty"`
	UpdatedFunc  *NodeSummary      `json:"updatedFunc,omitempty"`
}

type Service struct {
	opts Options

	mu          sync.Mutex
	closed      bool
	subscribers map[chan Event]struct{}
	pkgErrors   map[string]string
	staleHashes map[string]bool
	wg          sync.WaitGroup

	descMu      sync.Mutex
	descQueue   []descJob
	latestHash  map[string]string // funcName -> latest hash
	descWake    chan struct{}
	reindexOnce sync.Mutex
}

type descJob struct {
	name string
	hash string
	sig  string
	file string
	ls   int
	le   int
}

func New(opts Options) *Service {
	if opts.Debounce <= 0 {
		opts.Debounce = 500 * time.Millisecond
	}
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(opts.Dir, ".gograph", "graph.db")
	}
	return &Service{
		opts:        opts,
		subscribers: map[chan Event]struct{}{},
		pkgErrors:   map[string]string{},
		staleHashes: map[string]bool{},
		latestHash:  map[string]string{},
		descWake:    make(chan struct{}, 1),
	}
}

func (s *Service) Subscribe() (chan Event, func()) {
	ch := make(chan Event, 32)
	s.mu.Lock()
	if s.closed {
		close(ch)
		s.mu.Unlock()
		return ch, func() {}
	}
	s.subscribers[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		if _, ok := s.subscribers[ch]; ok {
			delete(s.subscribers, ch)
			close(ch)
		}
		s.mu.Unlock()
	}
}

// Close fecha o broker de eventos e todos os canais SSE inscritos.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for ch := range s.subscribers {
		delete(s.subscribers, ch)
		close(ch)
	}
}

func (s *Service) broadcast(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (s *Service) Status() (pkgErrors map[string]string, pending int) {
	s.mu.Lock()
	pkgErrors = map[string]string{}
	for k, v := range s.pkgErrors {
		pkgErrors[k] = v
	}
	s.mu.Unlock()
	s.descMu.Lock()
	pending = len(s.descQueue)
	s.descMu.Unlock()
	return pkgErrors, pending
}

// Wait aguarda o encerramento das goroutines do observador e da fila de descrições.
func (s *Service) Wait() {
	s.wg.Wait()
}

// Start inicia o observador fsnotify (debounce) e o worker de descrições.
func (s *Service) Start(ctx context.Context) error {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	if err := addWatchDirs(fsw, s.opts.Dir); err != nil {
		fsw.Close()
		return err
	}

	if s.opts.Model != "" {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.descWorker(ctx)
		}()
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer fsw.Close()
		defer s.Close()
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case ev, ok := <-fsw.Events:
				if !ok {
					return
				}
				if ev.Has(fsnotify.Create) {
					if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
						_ = addWatchDirs(fsw, ev.Name)
						continue
					}
				}
				if !isRelevantFile(ev.Name) {
					continue
				}
				if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) == 0 {
					continue
				}
				if timer != nil {
					timer.Stop()
				}
				timer = time.NewTimer(s.opts.Debounce)
				timerC = timer.C
			case <-timerC:
				timerC = nil
				s.Reindex(ctx)
			case <-fsw.Errors:
			}
		}
	}()
	return nil
}

// Reindex executa uma reindexação incremental preservando pacotes com erro de
// compilação e emitindo o diff via SSE.
func (s *Service) Reindex(ctx context.Context) {
	s.reindexOnce.Lock()
	defer s.reindexOnce.Unlock()

	s.broadcast(Event{Type: "status", State: "reindexando…"})

	st, err := store.Open(s.opts.DBPath)
	if err != nil {
		return
	}
	defer st.Close()

	prevSnap := loadSnapshot(st)

	res, err := indexer.Index(indexer.Options{Dir: s.opts.Dir, Tests: s.opts.Tests, CHAOnly: s.opts.CHAOnly})
	if err != nil {
		pkgErrs := map[string]string{"módulo": err.Error()}
		s.mu.Lock()
		s.pkgErrors = pkgErrs
		s.mu.Unlock()
		ev := Event{Type: "graph_diff", State: "erro", PkgErrors: pkgErrs}
		s.broadcast(ev)
		if s.opts.OnReindex != nil {
			s.opts.OnReindex(ev)
		}
		return
	}

	pkgErrs := map[string]string{}
	skippedSet := map[string]bool{}
	for _, sk := range res.Skipped {
		pkgErrs[sk.Path] = sk.Reason
		skippedSet[sk.Path] = true
	}

	// Preserva a última versão válida dos pacotes que falharam ao compilar
	mergedFuncs := append([]store.Function(nil), res.Functions...)
	seenFunc := map[string]bool{}
	for _, f := range mergedFuncs {
		seenFunc[f.Name] = true
	}
	for _, oldF := range prevSnap.funcs {
		if skippedSet[oldF.Package] && !seenFunc[oldF.Name] {
			mergedFuncs = append(mergedFuncs, oldF)
			seenFunc[oldF.Name] = true
		}
	}

	mergedEdges := append([]store.Edge(nil), res.Edges...)
	type ek struct{ a, b, k string }
	seenEdge := map[ek]bool{}
	for _, e := range mergedEdges {
		seenEdge[ek{e.Caller, e.Callee, e.Kind}] = true
	}
	for _, oldE := range prevSnap.edges {
		callerPkg := prevSnap.pkgByName[oldE.Caller]
		if skippedSet[callerPkg] && seenFunc[oldE.Caller] && seenFunc[oldE.Callee] {
			key := ek{oldE.Caller, oldE.Callee, oldE.Kind}
			if !seenEdge[key] {
				mergedEdges = append(mergedEdges, oldE)
				seenEdge[key] = true
			}
		}
	}

	meta := map[string]string{"module": res.Module, "root": s.opts.Dir}
	if _, err := st.ReplaceGraph(mergedFuncs, mergedEdges, meta); err != nil {
		return
	}

	newSnap := loadSnapshot(st)

	// Calcula diff de nós e arestas + marca descrições desatualizadas
	var added, changed []NodeSummary
	var removed []int64
	for name, nf := range newSnap.nodesByName {
		old, existed := prevSnap.nodesByName[name]
		if !existed {
			added = append(added, nf.NodeSummary)
			if !nf.External && nf.Hash != "" && s.opts.Model != "" {
				s.enqueueDesc(descJob{name: nf.Name, hash: nf.Hash, sig: nf.Signature, file: nf.File, ls: nf.LineStart, le: nf.LineEnd})
			}
			continue
		}
		if old.Hash != nf.Hash || old.LineStart != nf.LineStart || old.LineEnd != nf.LineEnd || old.Signature != nf.Signature {
			if old.Hash != nf.Hash && nf.Description != "" {
				nf.Stale = true
				s.mu.Lock()
				s.staleHashes[nf.Name] = true
				s.mu.Unlock()
				if !nf.External && nf.Hash != "" && s.opts.Model != "" {
					s.enqueueDesc(descJob{name: nf.Name, hash: nf.Hash, sig: nf.Signature, file: nf.File, ls: nf.LineStart, le: nf.LineEnd})
				}
			}
			changed = append(changed, nf.NodeSummary)
		}
	}
	for name, old := range prevSnap.nodesByName {
		if _, ok := newSnap.nodesByName[name]; !ok {
			removed = append(removed, old.ID)
		}
	}

	var addedEdges, removedEdges []EdgeSummary
	for k, e := range newSnap.edgesByKey {
		if _, ok := prevSnap.edgesByKey[k]; !ok {
			addedEdges = append(addedEdges, e)
		}
	}
	for k, e := range prevSnap.edgesByKey {
		if _, ok := newSnap.edgesByKey[k]; !ok {
			removedEdges = append(removedEdges, e)
		}
	}

	s.mu.Lock()
	s.pkgErrors = pkgErrs
	s.mu.Unlock()

	s.descMu.Lock()
	pending := len(s.descQueue)
	s.descMu.Unlock()

	ev := Event{
		Type:         "graph_diff",
		State:        "atualizado",
		PendingDescs: pending,
		PkgErrors:    pkgErrs,
		AddedFuncs:   added,
		ChangedFuncs: changed,
		RemovedIDs:   removed,
		AddedEdges:   addedEdges,
		RemovedEdges: removedEdges,
	}
	s.broadcast(ev)
	if s.opts.OnReindex != nil {
		s.opts.OnReindex(ev)
	}
}

func (s *Service) enqueueDesc(job descJob) {
	s.descMu.Lock()
	s.latestHash[job.name] = job.hash
	// Descarta pedido antigo da mesma função
	filtered := s.descQueue[:0]
	for _, j := range s.descQueue {
		if j.name != job.name {
			filtered = append(filtered, j)
		}
	}
	s.descQueue = append(filtered, job)
	s.descMu.Unlock()
	select {
	case s.descWake <- struct{}{}:
	default:
	}
}

func (s *Service) descWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.descWake:
			for {
				s.descMu.Lock()
				if len(s.descQueue) == 0 {
					s.descMu.Unlock()
					break
				}
				job := s.descQueue[0]
				s.descQueue = s.descQueue[1:]
				latest := s.latestHash[job.name]
				pending := len(s.descQueue)
				s.descMu.Unlock()

				if job.hash != latest {
					continue // versão obsoleta descartada
				}
				desc, err := s.generateOneDesc(ctx, job)
				if err != nil || desc == "" {
					continue
				}
				// Confirma que não mudou durante a chamada ao modelo
				s.descMu.Lock()
				stillLatest := s.latestHash[job.name] == job.hash
				pending = len(s.descQueue)
				s.descMu.Unlock()
				if !stillLatest {
					continue
				}

				if st, err := store.Open(s.opts.DBPath); err == nil {
					_, _ = st.DB().Exec(`UPDATE functions SET description = ?, desc_hash = ? WHERE name = ? AND hash = ?`, desc, job.hash, job.name, job.hash)
					var id int64
					var pkg string
					_ = st.DB().QueryRow(`SELECT id, package FROM functions WHERE name = ?`, job.name).Scan(&id, &pkg)
					st.Close()

					s.mu.Lock()
					delete(s.staleHashes, job.name)
					s.mu.Unlock()

					s.broadcast(Event{
						Type:         "desc_ready",
						PendingDescs: pending,
						UpdatedFunc: &NodeSummary{
							ID:          id,
							Name:        job.name,
							Package:     pkg,
							File:        job.file,
							LineStart:   job.ls,
							LineEnd:     job.le,
							Signature:   job.sig,
							Description: desc,
							Stale:       false,
						},
					})
				}
			}
		}
	}
}

func (s *Service) generateOneDesc(ctx context.Context, job descJob) (string, error) {
	data, err := os.ReadFile(filepath.Join(s.opts.Dir, job.file))
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	from := max(0, job.ls-1)
	to := min(len(lines), job.le)
	code := strings.Join(lines[from:to], "\n")

	host := s.opts.OllamaHost
	if host == "" {
		host = "http://localhost:11434"
	}
	body, _ := json.Marshal(map[string]any{
		"model":  s.opts.Model,
		"stream": false,
		"think":  false,
		"messages": []map[string]string{
			{"role": "system", "content": describe.SystemPromptFor(describe.LangEN)},
			{"role": "user", "content": "Go function:\n```go\n" + code + "\n```"},
		},
		"options": map[string]any{"temperature": 0, "num_predict": 300},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(host, "/")+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 45 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %s", resp.Status)
	}
	var out struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Message.Content), nil
}

type nodeWithHash struct {
	NodeSummary
	Hash string
}

type snapshot struct {
	funcs       []store.Function
	edges       []store.Edge
	pkgByName   map[string]string
	nodesByName map[string]nodeWithHash
	edgesByKey  map[string]EdgeSummary
}

func loadSnapshot(st *store.Store) snapshot {
	sn := snapshot{
		pkgByName:   map[string]string{},
		nodesByName: map[string]nodeWithHash{},
		edgesByKey:  map[string]EdgeSummary{},
	}
	rows, err := st.DB().Query(`SELECT id, name, package, file, line_start, line_end, signature, hash, external, COALESCE(description, '') FROM functions`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var n nodeWithHash
			var ext int
			if err := rows.Scan(&n.ID, &n.Name, &n.Package, &n.File, &n.LineStart, &n.LineEnd, &n.Signature, &n.Hash, &ext, &n.Description); err != nil {
				continue
			}
			n.External = ext != 0
			sn.funcs = append(sn.funcs, store.Function{
				Name: n.Name, Package: n.Package, File: n.File, LineStart: n.LineStart, LineEnd: n.LineEnd,
				Signature: n.Signature, Hash: n.Hash, External: n.External,
			})
			sn.pkgByName[n.Name] = n.Package
			sn.nodesByName[n.Name] = n
		}
	}
	erows, err := st.DB().Query(`
		SELECT e.caller_id, e.callee_id, e.kind, f1.name, f2.name
		FROM edges e
		JOIN functions f1 ON f1.id = e.caller_id
		JOIN functions f2 ON f2.id = e.callee_id`)
	if err == nil {
		defer erows.Close()
		for erows.Next() {
			var cid, eid int64
			var kind, c1, c2 string
			if err := erows.Scan(&cid, &eid, &kind, &c1, &c2); err != nil {
				continue
			}
			sn.edges = append(sn.edges, store.Edge{Caller: c1, Callee: c2, Kind: kind})
			sn.edgesByKey[fmt.Sprintf("%s->%s:%s", c1, c2, kind)] = EdgeSummary{Caller: cid, Callee: eid, Kind: kind}
		}
	}
	return sn
}

func addWatchDirs(fsw *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == ".git" || name == ".gograph" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".venv") {
			return filepath.SkipDir
		}
		return fsw.Add(p)
	})
}

func isRelevantFile(path string) bool {
	base := filepath.Base(path)
	if base != "go.mod" && base != "go.sum" && !strings.HasSuffix(base, ".go") {
		return false
	}
	if strings.HasSuffix(base, ".go") {
		if data, err := os.ReadFile(path); err == nil {
			head := string(data[:min(len(data), 512)])
			if strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT") {
				return false
			}
		}
	}
	return true
}
