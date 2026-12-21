package describe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devalexandre/gograph/internal/store"
)

type langBackend struct{ systems, users []string }

func (b *langBackend) Name() string { return "fake" }
func (b *langBackend) Generate(_ context.Context, system, user string) (string, error) {
	b.systems, b.users = append(b.systems, system), append(b.users, user)
	return `{"purpose":"x","calls":[],"effects":[],"errors":["No error is returned"],"concurrency":""}`, nil
}

// Trocar de idioma só refaz descrições prontas quando pedido, e só uma vez.
func TestLanguageRefresh(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.go"), []byte("package p\n\nfunc f() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(root, "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ReplaceGraph([]store.Function{{Name: "p.f", Package: "p", File: "f.go", LineStart: 3, LineEnd: 3, Hash: "h"}}, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	be := &langBackend{}
	run := func(lang string, refresh bool, want int) {
		t.Helper()
		rep, err := Run(context.Background(), st, Options{Root: root, Backend: be, Lang: lang, Refresh: refresh})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Described != want {
			t.Errorf("lang=%s refresh=%v: %d descritas, esperava %d (%v)", lang, refresh, rep.Described, want, rep.Failures)
		}
	}
	run("", false, 1)
	run(LangEN, false, 0)
	run(LangEN, true, 1)
	run(LangEN, true, 0)
	run(LangPT, true, 1)
	if be.systems[0] != SystemPrompt || !strings.HasPrefix(be.users[0], "Função: ") {
		t.Error("português tem de manter o prompt do dataset")
	}
	if be.systems[1] != systemPromptEN || !strings.HasPrefix(be.users[1], "Function: ") || strings.Contains(be.users[1], "Código") {
		t.Errorf("entrada em inglês com português:\n%s", be.users[1])
	}
}
