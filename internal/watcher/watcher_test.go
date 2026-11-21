package watcher

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func initTestModule(t *testing.T, dir string) {
	t.Helper()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/wtest\n\ngo 1.24.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

func helper() string {
	return "v1"
}

func target() string {
	return "static"
}

func main() {
	_ = target()
}
`), 0o644)
}

func TestWatcherIncrementalDiffSyntaxErrorAndDebounce(t *testing.T) {
	dir := t.TempDir()
	initTestModule(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var reindexCount atomic.Int32
	svc := New(Options{
		Dir:      dir,
		Debounce: 250 * time.Millisecond,
		OnReindex: func(_ Event) {
			reindexCount.Add(1)
		},
	})
	svc.Reindex(ctx)
	reindexCount.Store(0)

	ch, unsub := svc.Subscribe()
	defer unsub()

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("svc.Start falhou: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	waitDiff := func(t *testing.T) Event {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case ev := <-ch:
				if ev.Type == "graph_diff" {
					return ev
				}
			case <-deadline:
				t.Fatal("timeout esperando evento graph_diff")
			}
		}
	}

	// 1) Editar o corpo de target() -> apenas target alterada
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

func helper() string {
	return "v1"
}

func target() string {
	return "v2"
}

func main() {
	_ = target()
}
`), 0o644)

	ev1 := waitDiff(t)
	if len(ev1.ChangedFuncs) != 1 || ev1.ChangedFuncs[0].Name != "example.com/wtest.target" {
		t.Fatalf("esperada apenas target alterada, veio: %+v", ev1.ChangedFuncs)
	}

	// 2) Adicionar chamada nova target() -> helper() -> aresta aparece
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

func helper() string {
	return "v1"
}

func target() string {
	return helper()
}

func main() {
	_ = target()
}
`), 0o644)

	ev2 := waitDiff(t)
	if len(ev2.AddedEdges) == 0 {
		t.Fatalf("esperada aresta adicionada para helper(), veio: %+v", ev2.AddedEdges)
	}

	// 3) Salvar arquivo com erro de sintaxe -> grafo preservado e PkgErrors preenchido
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

func target( {
`), 0o644)

	ev3 := waitDiff(t)
	if len(ev3.PkgErrors) == 0 {
		t.Fatalf("esperado erro de compilação em PkgErrors")
	}
	if len(ev3.RemovedIDs) != 0 {
		t.Fatalf("não deveria remover nós em erro temporário de sintaxe: removed=%v", ev3.RemovedIDs)
	}

	// 4) 10 salvamentos seguidos em menos de 250ms -> uma única reindexação
	before := reindexCount.Load()
	for i := 0; i < 10; i++ {
		_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte(fmt.Sprintf(`package main

func helper() string {
	return "v1"
}

func target() string {
	return helper() + "%d"
}

func main() {
	_ = target()
}
`, i)), 0o644)
		time.Sleep(10 * time.Millisecond)
	}
	_ = waitDiff(t)
	time.Sleep(350 * time.Millisecond)
	after := reindexCount.Load()
	if after-before != 1 {
		t.Fatalf("esperada 1 reindexação após 10 salvamentos rápidos, ocorreram %d", after-before)
	}
}

func TestShutdownCancelsInFlightDescription(t *testing.T) {
	dir := t.TempDir()
	initTestModule(t, dir)

	inFlight := make(chan struct{}, 1)
	fakeModel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case inFlight <- struct{}{}:
		default:
		}
		select {
		case <-time.After(30 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer func() {
		fakeModel.CloseClientConnections()
		fakeModel.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := New(Options{
		Dir:        dir,
		Model:      "fake-30s",
		OllamaHost: fakeModel.URL,
	})
	if err := svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	svc.Reindex(ctx)

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("modelo falso não recebeu requisição de descrição")
	}

	t0 := time.Now()
	cancel()
	svc.Close()
	svc.Wait()
	if time.Since(t0) >= 2*time.Second {
		t.Fatalf("cancelamento da chamada ao modelo demorou demais: %v", time.Since(t0))
	}
}
