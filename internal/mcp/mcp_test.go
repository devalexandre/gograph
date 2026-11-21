package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/devalexandre/gograph/internal/store"
)

func TestMCPTools(t *testing.T) {
	dbPath := t.TempDir() + "/graph.db"
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_, err = st.ReplaceGraph([]store.Function{
		{Name: "example.com/p.Caller", Package: "example.com/p", File: "p.go", LineStart: 1, LineEnd: 5, Signature: "func Caller()"},
		{Name: "example.com/p.Callee", Package: "example.com/p", File: "p.go", LineStart: 7, LineEnd: 10, Signature: "func Callee()"},
	}, []store.Edge{
		{Caller: "example.com/p.Caller", Callee: "example.com/p.Callee", Kind: store.KindStatic},
	}, map[string]string{"module": "example.com/p"})
	if err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_functions","arguments":{"query":"Callee"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"callers","arguments":{"name":"Callee"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"callees","arguments":{"name":"Caller"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := Serve(st, t.TempDir(), strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("esperadas 5 respostas, obteve %d: %s", len(lines), out.String())
	}
	var resp map[string]any
	_ = json.Unmarshal([]byte(lines[3]), &resp)
	txt := lines[3]
	if !strings.Contains(txt, "Caller") {
		t.Fatalf("callers deveria conter Caller: %s", txt)
	}
	if !strings.Contains(lines[4], "Callee") {
		t.Fatalf("callees deveria conter Callee: %s", lines[4])
	}
}
