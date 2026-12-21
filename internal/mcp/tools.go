package mcp

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devalexandre/gograph/internal/search"
	"github.com/devalexandre/gograph/internal/store"
)

const (
	maxSearchResults = 10
	maxListed        = 80 // funções listadas por ferramenta
	maxImpactDepth   = 5
	maxCodeLines     = 300
)

var plainReceiver = strings.NewReplacer("(*", "", "(", "", ")", "")

// findFunc acha a função pelo nome completo ou pelo fim dele (Match,
// Route.Match, mux.(*Route).Match). Quando o nome serve para mais de uma
// função, devolve um erro que lista as candidatas em vez de escolher calada:
// uma escolha errada viraria uma resposta errada sem ninguém perceber.
func findFunc(db *sql.DB, name string) (*search.Func, error) {
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	funcs, err := search.LoadFuncs(db)
	if err != nil {
		return nil, err
	}
	for _, f := range funcs {
		if f.Name == name {
			return f, nil
		}
	}
	want := strings.ToLower(plainReceiver.Replace(name))
	match := func(ok func(full string) bool) []*search.Func {
		var out []*search.Func
		for _, f := range funcs {
			if ok(strings.ToLower(plainReceiver.Replace(f.Name))) {
				out = append(out, f)
			}
		}
		return out
	}
	found := match(func(full string) bool {
		return full == want || strings.HasSuffix(full, "."+want) || strings.HasSuffix(full, "/"+want)
	})
	// Maiúsculas desempatam: ReleaseTerminal e releaseTerminal são funções distintas.
	if len(found) > 1 {
		var exact []*search.Func
		for _, f := range found {
			if strings.HasSuffix(plainReceiver.Replace(f.Name), plainReceiver.Replace(name)) {
				exact = append(exact, f)
			}
		}
		if len(exact) > 0 {
			found = exact
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return nil, fmt.Errorf("%d functions match %s; repeat with the full name of one of them:\n%s", len(found), name, nameList(found))
	}
	if similar := search.Lexical(funcs, name, 5); len(similar) > 0 {
		return nil, fmt.Errorf("function %s does not exist in this project. Similar names, which are other functions:\n%s", name, nameList(similar))
	}
	return nil, fmt.Errorf("function %s does not exist in this project", name)
}

func nameList(funcs []*search.Func) string {
	var b strings.Builder
	for i, f := range funcs {
		if i == maxListed {
			fmt.Fprintf(&b, "(and %d more)\n", len(funcs)-i)
			break
		}
		fmt.Fprintf(&b, "- %s (%s:%d)\n", f.Name, f.File, f.LineStart)
	}
	return strings.TrimRight(b.String(), "\n")
}

type neighbor struct {
	id             int64
	name, file     string
	purpose, kinds string
	line           int
	external       bool
}

// neighbors lista os vizinhos de id: quem o chama (callers) ou quem ele chama.
func neighbors(db *sql.DB, id int64, callers bool) ([]neighbor, error) {
	from, to := "caller_id", "callee_id"
	if callers {
		from, to = to, from
	}
	rows, err := db.Query(`
		SELECT f.ID, f.Name, f.File, f.line_start, COALESCE(f.description, ''), f.external, group_concat(e.kind, ', ')
		FROM edges e JOIN functions f ON f.ID = e.`+to+`
		WHERE e.`+from+` = ?
		GROUP BY f.ID
		ORDER BY f.external, f.Name`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []neighbor
	for rows.Next() {
		var n neighbor
		var desc string
		if err := rows.Scan(&n.id, &n.name, &n.file, &n.line, &desc, &n.external, &n.kinds); err != nil {
			return nil, err
		}
		n.purpose = search.Purpose(desc)
		out = append(out, n)
	}
	return out, rows.Err()
}

func writeNeighbors(b *strings.Builder, list []neighbor) {
	for i, n := range list {
		if i == maxListed {
			fmt.Fprintf(b, "(and %d more)\n", len(list)-i)
			return
		}
		fmt.Fprintf(b, "- %s [%s]", n.name, n.kinds)
		if n.file != "" {
			fmt.Fprintf(b, " (%s:%d)", n.file, n.line)
		}
		if n.purpose != "" {
			fmt.Fprintf(b, ": %s", n.purpose)
		}
		b.WriteByte('\n')
	}
}

func toolSearch(ctx context.Context, st *store.Store, finder *search.Finder, query string) (string, error) {
	if query == "" {
		return "", fmt.Errorf("query is required")
	}
	found, err := finder.Search(ctx, st, query, maxSearchResults)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "No function found for: " + query, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Most relevant functions for %q, best match first:\n", query)
	for _, f := range found {
		fmt.Fprintf(&b, "- %s (%s:%d)\n", f.Name, f.File, f.LineStart)
		if f.Purpose != "" {
			fmt.Fprintf(&b, "  %s\n", f.Purpose)
		} else {
			fmt.Fprintf(&b, "  %s\n", f.Signature)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func toolWhoCalls(db *sql.DB, name string) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	list, err := neighbors(db, f.ID, true)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return fmt.Sprintf("No function in the project calls %s.", f.Name), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d function(s) CALL %s:\n", len(list), f.Name)
	writeNeighbors(&b, list)
	return strings.TrimRight(b.String(), "\n"), nil
}

func toolCallsMadeBy(db *sql.DB, name string) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	list, err := neighbors(db, f.ID, false)
	if err != nil {
		return "", err
	}
	var own, external []neighbor
	for _, n := range list {
		if n.external {
			external = append(external, n)
		} else {
			own = append(own, n)
		}
	}
	var b strings.Builder
	if len(own) == 0 {
		fmt.Fprintf(&b, "%s calls no project function.\n", f.Name)
	} else {
		fmt.Fprintf(&b, "Project functions called BY %s (%d):\n", f.Name, len(own))
		writeNeighbors(&b, own)
	}
	if len(external) > 0 {
		fmt.Fprintf(&b, "From the standard library and dependencies (%d):\n", len(external))
		writeNeighbors(&b, external)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// toolImpact sobe pelos chamadores, nível a nível, a partir da função.
func toolImpact(db *sql.DB, name string, depth int) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	depth = max(1, min(depth, maxImpactDepth))
	seen := map[int64]bool{f.ID: true}
	level := []int64{f.ID}
	var b strings.Builder
	total := 0
	for d := 1; d <= depth && len(level) > 0; d++ {
		var next []neighbor
		for _, id := range level {
			callers, err := neighbors(db, id, true)
			if err != nil {
				return "", err
			}
			for _, c := range callers {
				if !seen[c.id] {
					seen[c.id] = true
					next = append(next, c)
				}
			}
		}
		if len(next) == 0 {
			break
		}
		if d == 1 {
			b.WriteString("Level 1 (call the function directly):\n")
		} else {
			fmt.Fprintf(&b, "Level %d (call something from level %d):\n", d, d-1)
		}
		writeNeighbors(&b, next)
		total += len(next)
		level = level[:0]
		for _, n := range next {
			level = append(level, n.id)
		}
	}
	if total == 0 {
		return fmt.Sprintf("No function in the project calls %s; changing it affects no other function in the graph.", f.Name), nil
	}
	return fmt.Sprintf("Changing %s affects %d function(s) within %d level(s) of callers:\n%s", f.Name, total, depth, strings.TrimRight(b.String(), "\n")), nil
}

func toolGetFunction(db *sql.DB, root, name string, withCode bool) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	if !withCode {
		purpose := f.Purpose
		if purpose == "" {
			purpose = "(no description)"
		}
		return fmt.Sprintf("Function: %s\nLocation: %s:%d-%d\nSignature: %s\nDescription: %s", f.Name, f.File, f.LineStart, f.LineEnd, f.Signature, purpose), nil
	}
	path := f.File
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	if f.LineStart < 1 || f.LineStart > f.LineEnd || f.LineEnd > len(lines) {
		return "", fmt.Errorf("the index is out of date for %s; run gograph index", f.Name)
	}
	code := lines[f.LineStart-1 : f.LineEnd]
	note := ""
	if len(code) > maxCodeLines {
		note = fmt.Sprintf("\n(truncated: %d of %d lines)", maxCodeLines, len(code))
		code = code[:maxCodeLines]
	}
	return fmt.Sprintf("%s (%s:%d-%d)\n%s%s", f.Name, f.File, f.LineStart, f.LineEnd, strings.Join(code, "\n"), note), nil
}
