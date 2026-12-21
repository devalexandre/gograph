package server

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devalexandre/gograph/internal/store"
	"github.com/devalexandre/gograph/internal/watcher"
)

func TestHighlightGoDraculaAndLineNumbers(t *testing.T) {
	code := "func runDescribe(args []string) error {\n\treturn nil\n}"
	htmlOut, err := HighlightGo(code, 205, true)
	if err != nil {
		t.Fatalf("HighlightGo falhou: %v", err)
	}
	for _, want := range []string{`class="chroma"`, `class="lntable"`, `class="lnt"`, "205", "206", "207"} {
		if !strings.Contains(htmlOut, want) {
			t.Fatalf("HTML destacado não contém %q:\n%s", want, htmlOut)
		}
	}
	css := DraculaCSS()
	for _, want := range []string{"#282A36", "#F8F8F2", "#44475A", "#6272A4", "user-select: none"} {
		if !strings.Contains(css, want) {
			t.Fatalf("DraculaCSS não contém %q", want)
		}
	}
}

func TestServerGracefulShutdownWithSSE(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/s\n\ngo 1.24.0\n"), 0o644)
	dbPath := filepath.Join(dir, ".gograph", "graph.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wsvc := watcher.New(watcher.Options{Dir: dir, DBPath: dbPath})
	if err := wsvc.Start(rootCtx); err != nil {
		t.Fatal(err)
	}

	h, err := Handler(st, dir, wsvc)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:     h,
		BaseContext: func(_ net.Listener) context.Context { return rootCtx },
	}
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(ln)
	}()

	// Abre conexão SSE persistente em /events
	resp, err := http.Get("http://" + ln.Addr().String() + "/events")
	if err != nil {
		t.Fatalf("GET /events falhou: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatalf("esperado evento inicial do SSE")
	}

	// Simula SIGINT: cancela contexto raiz, fecha broker, Shutdown(5s)
	t0 := time.Now()
	cancel()
	wsvc.Close()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown falhou: %v", err)
	}
	if time.Since(t0) >= 6*time.Second {
		t.Fatalf("Shutdown demorou >= 6s (%v)", time.Since(t0))
	}
}
