package search

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devalexandre/gograph/internal/store"
)

// fakeOllama devolve vetores em que "serial" e "número de série" ficam juntos,
// embora não tenham termo em comum.
func fakeOllama(t *testing.T) (*httptest.Server, *int) {
	texts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		json.NewDecoder(r.Body).Decode(&req)
		out := [][]float32{}
		for _, s := range req.Input {
			texts++
			if strings.Contains(s, "registro único") || strings.Contains(s, "identificador") {
				out = append(out, []float32{3, 0})
			} else {
				out = append(out, []float32{0, 2})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	t.Cleanup(srv.Close)
	return srv, &texts
}

func TestSemanticSearch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	funcs := []store.Function{
		{Name: "x/p.alpha", Package: "x/p", Hash: "1", Signature: "func alpha()"},
		{Name: "x/p.beta", Package: "x/p", Hash: "2", Signature: "func beta()"},
		{Name: "x/p.gamma", Package: "x/p", Hash: "3", Signature: "func gamma()"},
	}
	replace := func() {
		t.Helper()
		if _, err := st.ReplaceGraph(funcs, nil, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	replace()
	if _, err := st.DB().Exec(`UPDATE functions SET description = '{"purpose":"Sorteia o identificador."}' WHERE name = 'x/p.beta'`); err != nil {
		t.Fatal(err)
	}
	srv, texts := fakeOllama(t)
	model := &Ollama{Host: srv.URL, Model: "m"}
	first := func(fd *Finder, query string) string {
		t.Helper()
		found, err := fd.Search(ctx, st, query, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 0 {
			return ""
		}
		return found[0].Name
	}

	// Sem vetores, auto usa só texto e vetores avisa o que falta.
	if got := first(&Finder{Host: srv.URL}, "registro único"); got != "" {
		t.Errorf("busca por texto não deveria achar %s", got)
	}
	if _, err := (&Finder{Host: srv.URL, Mode: ModeSemantic}).Search(ctx, st, "x", 1); err == nil {
		t.Error("modo vetores sem vetores deveria dar erro")
	}

	if done, total, err := Embed(ctx, st, model); err != nil || done != 3 || total != 3 {
		t.Fatalf("Embed = %d, %d, %v", done, total, err)
	}
	for _, mode := range []string{ModeAuto, ModeSemantic} {
		if got := first(&Finder{Host: srv.URL, Mode: mode}, "registro único"); got != "x/p.beta" {
			t.Errorf("modo %s: achou %q", mode, got)
		}
	}

	// Reindexar não perde vetores, e só o que mudou é refeito.
	replace()
	*texts = 0
	if _, err := st.DB().Exec(`UPDATE functions SET description = '{"purpose":"Outra coisa."}' WHERE name = 'x/p.alpha'`); err != nil {
		t.Fatal(err)
	}
	if done, _, err := Embed(ctx, st, model); err != nil || done != 1 || *texts != 1 {
		t.Errorf("deveria refazer 1 vetor: done=%d textos=%d err=%v", done, *texts, err)
	}
	if done, _, err := Embed(ctx, st, &Ollama{Host: srv.URL, Model: "outro"}); err != nil || done != 3 {
		t.Errorf("trocar de modelo deveria refazer todos: %d %v", done, err)
	}

	// Com o Ollama fora do ar, auto continua respondendo por texto.
	srv.Close()
	if got := first(&Finder{Host: srv.URL}, "gamma"); got != "x/p.gamma" {
		t.Errorf("sem Ollama: %q", got)
	}
}
