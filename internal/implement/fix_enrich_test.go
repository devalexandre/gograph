package implement

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devalexandre/gograph/internal/store"
)

func TestAttemptRank(t *testing.T) {
	if got := attemptRank(Result{Passed: true, Built: true}, ""); got != 3 {
		t.Fatalf("passed rank = %d, want 3", got)
	}
	if got := attemptRank(Result{Built: true}, ""); got != 2 {
		t.Fatalf("built+vet rank = %d, want 2", got)
	}
	if got := attemptRank(Result{Built: true}, "test"); got != 2 {
		t.Fatalf("built+vet (test fail) rank = %d, want 2", got)
	}
	if got := attemptRank(Result{Built: true}, "vet"); got != 1 {
		t.Fatalf("built (vet fail) rank = %d, want 1", got)
	}
	if got := attemptRank(Result{Built: false}, "build"); got != 0 {
		t.Fatalf("not built rank = %d, want 0", got)
	}
}

func TestFixCompilerInfo(t *testing.T) {
	dir := t.TempDir()
	modCtxMu.Lock()
	modCtxCache = nil
	modCtxMu.Unlock()

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/testmod\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package p

type Greeter interface {
	Greet(name string) string
}

type Person struct {
	FirstName string
	Age       int
}

func (p Person) Hello(who string) string { return who }

func HelperFn(a int, b string) (int, error) { return a, nil }

func Target(p Person) int {
	return p.Age
}
`
	fp := filepath.Join(dir, "p.go")
	if err := os.WriteFile(fp, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	task := &Task{
		path: fp,
		Func: store.FuncRow{Name: "Target", File: "p.go"},
	}

	// 1. has no field or method
	info1 := FixCompilerInfo(dir, task, []string{"linha 1: p.FirstNam undefined (type Person has no field or method FirstNam)"})
	if !strings.Contains(info1, "FirstName") || !strings.Contains(info1, "Hello") {
		t.Fatalf("expected FirstName and Hello in info1, got:\n%s", info1)
	}

	// 2. undefined symbol
	info2 := FixCompilerInfo(dir, task, []string{"linha 1: undefined: HelprFn"})
	if !strings.Contains(info2, "HelperFn") {
		t.Fatalf("expected HelperFn suggestion in info2, got:\n%s", info2)
	}

	// 3. wrong number of arguments
	info3 := FixCompilerInfo(dir, task, []string{"linha 1: not enough arguments in call to HelperFn"})
	if !strings.Contains(info3, "func HelperFn(a int, b string) (int, error)") {
		t.Fatalf("expected HelperFn signature in info3, got:\n%s", info3)
	}

	// 4. does not implement / incompatible type
	info4 := FixCompilerInfo(dir, task, []string{"linha 1: cannot use p (variable of type Person) as Greeter value in argument to foo: Person does not implement Greeter"})
	if !strings.Contains(info4, "Greet") || !strings.Contains(info4, "Person") {
		t.Fatalf("expected Greet and Person in info4, got:\n%s", info4)
	}
}
