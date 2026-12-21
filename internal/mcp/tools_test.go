package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devalexandre/gograph/internal/search"
	"github.com/devalexandre/gograph/internal/store"
)

// graph monta: main -> Route.Match -> matchHost -> normalize, e Router.Match.
func graph(t *testing.T) (*store.Store, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "p.go"), []byte("package p\n\nfunc normalize() {\n\tprintln(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	const p = "example.com/x/p."
	fn := func(name string, start, end int) store.Function {
		return store.Function{Name: p + name, Package: "example.com/x/p", File: "p.go", LineStart: start, LineEnd: end, Hash: name}
	}
	_, err = st.ReplaceGraph([]store.Function{
		fn("main", 10, 12), fn("(*Route).Match", 20, 22), fn("(*Router).Match", 30, 32),
		fn("matchHost", 40, 42), fn("normalize", 3, 5), fn("Release", 50, 51), fn("release", 60, 61),
		{Name: "strings.ToLower", Package: "strings", External: true},
	}, []store.Edge{
		{Caller: p + "main", Callee: p + "(*Route).Match", Kind: store.KindStatic},
		{Caller: p + "(*Route).Match", Callee: p + "matchHost", Kind: store.KindStatic},
		{Caller: p + "matchHost", Callee: p + "normalize", Kind: store.KindStatic},
		{Caller: p + "matchHost", Callee: p + "normalize", Kind: store.KindDefer},
		{Caller: p + "matchHost", Callee: "strings.ToLower", Kind: store.KindStatic},
	}, map[string]string{"module": "example.com/x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`UPDATE functions SET description = ? WHERE name = ?`,
		`{"purpose":"Padroniza o endereço recebido antes da comparação."}`, p+"normalize"); err != nil {
		t.Fatal(err)
	}
	return st, root
}

func TestTools(t *testing.T) {
	st, root := graph(t)
	for _, tc := range []struct {
		tool      string
		args      map[string]any
		want, not []string
	}{
		{"who_calls", map[string]any{"name": "matchHost"}, []string{"1 function(s) CALL", "(*Route).Match"}, []string{"normalize", "main"}},
		{"who_calls", map[string]any{"name": "main"}, []string{"No function in the project calls"}, nil},
		{"calls_made_by", map[string]any{"name": "matchHost"}, []string{"p.normalize [", "Padroniza", "strings.ToLower"}, []string{"Route"}},
		{"impact", map[string]any{"name": "normalize"}, []string{"affects 2 function(s)", "matchHost", "Level 2", "(*Route).Match"}, []string{"p.main"}},
		{"impact", map[string]any{"name": "normalize", "depth": "3"}, []string{"affects 3 function(s)", "p.main"}, nil},
		{"get_function", map[string]any{"name": "p.Route.Match"}, []string{"p.(*Route).Match"}, nil},
		{"get_function", map[string]any{"name": "release"}, []string{"p.go:60-61"}, nil},
		{"get_code", map[string]any{"name": "normalize"}, []string{"println(1)"}, []string{"package p"}},
		// A busca acha pela descrição, com outra flexão e sem acento.
		{"search_functions", map[string]any{"query": "padronizar endereco"}, []string{"p.normalize"}, []string{"matchHost"}},
	} {
		got, err := callTool(context.Background(), st, root, &search.Finder{}, tc.tool, tc.args)
		if err != nil {
			t.Errorf("%s %v: %v", tc.tool, tc.args, err)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s %v: falta %q em:\n%s", tc.tool, tc.args, w, got)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(got, n) {
				t.Errorf("%s %v: não deveria ter %q em:\n%s", tc.tool, tc.args, n, got)
			}
		}
	}
}

func TestNameErrors(t *testing.T) {
	st, root := graph(t)
	_, err := callTool(context.Background(), st, root, &search.Finder{}, "who_calls", map[string]any{"name": "Match"})
	if err == nil || !strings.Contains(err.Error(), "(*Route).Match") || !strings.Contains(err.Error(), "(*Router).Match") {
		t.Errorf("nome ambíguo deveria listar as candidatas: %v", err)
	}
	_, err = callTool(context.Background(), st, root, &search.Finder{}, "who_calls", map[string]any{"name": "p.normalizeAll"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("função inexistente não pode virar outra: %v", err)
	}
}
