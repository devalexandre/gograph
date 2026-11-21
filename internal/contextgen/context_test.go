package contextgen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSampleRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pkg", "a", "a.go"), []byte(`package a

type Item struct {
	Name string
}

func Greet(s string) string {
	return "hello " + s
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pkg", "b", "b.go"), []byte(`package b

import "example.com/demo/pkg/a"

func Run() string {
	return a.Greet("world")
}
`), 0o644)
}

func TestPreserveManualSectionsAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	writeSampleRepo(t, dir)

	var out bytes.Buffer
	if err := Run(Options{Dir: dir, Out: &out}); err != nil {
		t.Fatalf("primeiro Run falhou: %v", err)
	}

	agentsPath := filepath.Join(dir, "AGENTS.md")
	orig, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatal(err)
	}
	// Adiciona texto manual ANTES e DEPOIS do bloco gerado
	edited := "<!-- nota manual topo -->\n" + string(orig) + "\nRegra manual extra.\n"
	if err := os.WriteFile(agentsPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	// Roda de novo: deve preservar as edições manuais
	out.Reset()
	if err := Run(Options{Dir: dir, Out: &out}); err != nil {
		t.Fatalf("segundo Run falhou: %v", err)
	}
	after, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(after), "<!-- nota manual topo -->\n") {
		t.Fatalf("edição manual antes do bloco foi perdida")
	}
	if !strings.Contains(string(after), "Regra manual extra.") {
		t.Fatalf("edição manual depois do bloco foi perdida")
	}

	// Idempotência e --check
	archPath := filepath.Join(dir, ".gograph", "ARCHITECTURE.md")
	arch1, _ := os.ReadFile(archPath)
	if err := Run(Options{Dir: dir, Check: true, Out: &out}); err != nil {
		t.Fatalf("--check deveria passar: %v", err)
	}
	if err := Run(Options{Dir: dir, Out: &out}); err != nil {
		t.Fatalf("terceiro Run falhou: %v", err)
	}
	after2, _ := os.ReadFile(agentsPath)
	arch2, _ := os.ReadFile(archPath)
	if string(after) != string(after2) || string(arch1) != string(arch2) {
		t.Fatalf("execução não foi idempotente")
	}
}

func TestIncrementalCacheOnBodyChange(t *testing.T) {
	dir := t.TempDir()
	writeSampleRepo(t, dir)

	if err := Run(Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(dir, ".gograph", "context_cache.json")
	c1 := loadCache(cachePath)
	hashB1 := c1.Files["pkg/b/b.go"].Hash
	hashA1 := c1.Files["pkg/a/a.go"].Hash
	pkgB1 := c1.Packages["example.com/demo/pkg/b"].Hash
	pkgA1 := c1.Packages["example.com/demo/pkg/a"].Hash
	proj1 := c1.ProjectHash

	// Altera o corpo de uma função apenas em pkg/a/a.go
	_ = os.WriteFile(filepath.Join(dir, "pkg", "a", "a.go"), []byte(`package a

type Item struct {
	Name string
}

func Greet(s string) string {
	return "hi, " + s + "!"
}
`), 0o644)

	if err := Run(Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	c2 := loadCache(cachePath)
	if c2.Files["pkg/a/a.go"].Hash == hashA1 {
		t.Fatalf("hash de pkg/a/a.go deveria ter mudado")
	}
	if c2.Packages["example.com/demo/pkg/a"].Hash == pkgA1 {
		t.Fatalf("hash do pacote a deveria ter mudado")
	}
	if c2.Files["pkg/b/b.go"].Hash != hashB1 || c2.Packages["example.com/demo/pkg/b"].Hash != pkgB1 {
		t.Fatalf("pkg/b não alterado teve hash invalidado indevidamente")
	}
	_ = proj1
}
