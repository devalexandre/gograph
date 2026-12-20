package mcp

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
func findFunc(db *sql.DB, name string) (*funcInfo, error) {
	if name == "" {
		return nil, fmt.Errorf("name obrigatório")
	}
	funcs, err := loadFuncs(db)
	if err != nil {
		return nil, err
	}
	for _, f := range funcs {
		if f.name == name {
			return f, nil
		}
	}
	want := strings.ToLower(plainReceiver.Replace(name))
	match := func(ok func(full string) bool) []*funcInfo {
		var out []*funcInfo
		for _, f := range funcs {
			if ok(strings.ToLower(plainReceiver.Replace(f.name))) {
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
		var exact []*funcInfo
		for _, f := range found {
			if strings.HasSuffix(plainReceiver.Replace(f.name), plainReceiver.Replace(name)) {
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
		return nil, fmt.Errorf("há %d funções com o nome %s; repita com o nome completo de uma delas:\n%s", len(found), name, nameList(found))
	}
	if similar := searchFuncs(funcs, name, 5); len(similar) > 0 {
		return nil, fmt.Errorf("não existe função %s neste projeto. Nomes parecidos, que são outras funções:\n%s", name, nameList(similar))
	}
	return nil, fmt.Errorf("não existe função %s neste projeto", name)
}

func nameList(funcs []*funcInfo) string {
	var b strings.Builder
	for i, f := range funcs {
		if i == maxListed {
			fmt.Fprintf(&b, "(e mais %d)\n", len(funcs)-i)
			break
		}
		fmt.Fprintf(&b, "- %s (%s:%d)\n", f.name, f.file, f.lineStart)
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
		SELECT f.id, f.name, f.file, f.line_start, COALESCE(f.description, ''), f.external, group_concat(e.kind, ', ')
		FROM edges e JOIN functions f ON f.id = e.`+to+`
		WHERE e.`+from+` = ?
		GROUP BY f.id
		ORDER BY f.external, f.name`, id)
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
		n.purpose = purposeOf(desc)
		out = append(out, n)
	}
	return out, rows.Err()
}

func writeNeighbors(b *strings.Builder, list []neighbor) {
	for i, n := range list {
		if i == maxListed {
			fmt.Fprintf(b, "(e mais %d)\n", len(list)-i)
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

func toolSearch(db *sql.DB, query string) (string, error) {
	if query == "" {
		return "", fmt.Errorf("query obrigatória")
	}
	funcs, err := loadFuncs(db)
	if err != nil {
		return "", err
	}
	found := searchFuncs(funcs, query, maxSearchResults)
	if len(found) == 0 {
		return "Nenhuma função encontrada para: " + query, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Funções mais relevantes para %q, da mais para a menos parecida:\n", query)
	for _, f := range found {
		fmt.Fprintf(&b, "- %s (%s:%d)\n", f.name, f.file, f.lineStart)
		if f.purpose != "" {
			fmt.Fprintf(&b, "  %s\n", f.purpose)
		} else {
			fmt.Fprintf(&b, "  %s\n", f.signature)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func toolWhoCalls(db *sql.DB, name string) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	list, err := neighbors(db, f.id, true)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return fmt.Sprintf("Nenhuma função do projeto chama %s.", f.name), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d funções CHAMAM %s:\n", len(list), f.name)
	writeNeighbors(&b, list)
	return strings.TrimRight(b.String(), "\n"), nil
}

func toolCallsMadeBy(db *sql.DB, name string) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	list, err := neighbors(db, f.id, false)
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
		fmt.Fprintf(&b, "%s não chama nenhuma função do projeto.\n", f.name)
	} else {
		fmt.Fprintf(&b, "Funções do projeto chamadas POR %s (%d):\n", f.name, len(own))
		writeNeighbors(&b, own)
	}
	if len(external) > 0 {
		fmt.Fprintf(&b, "Da stdlib e de dependências (%d):\n", len(external))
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
	seen := map[int64]bool{f.id: true}
	level := []int64{f.id}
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
			b.WriteString("Nível 1 (chamam a função diretamente):\n")
		} else {
			fmt.Fprintf(&b, "Nível %d (chamam alguma do nível %d):\n", d, d-1)
		}
		writeNeighbors(&b, next)
		total += len(next)
		level = level[:0]
		for _, n := range next {
			level = append(level, n.id)
		}
	}
	if total == 0 {
		return fmt.Sprintf("Nenhuma função do projeto chama %s; mudar o comportamento dela não afeta outras funções pelo grafo.", f.name), nil
	}
	return fmt.Sprintf("Mudar %s afeta %d funções em até %d níveis de chamadores:\n%s", f.name, total, depth, strings.TrimRight(b.String(), "\n")), nil
}

func toolGetFunction(db *sql.DB, root, name string, withCode bool) (string, error) {
	f, err := findFunc(db, name)
	if err != nil {
		return "", err
	}
	if !withCode {
		purpose := f.purpose
		if purpose == "" {
			purpose = "(sem descrição)"
		}
		return fmt.Sprintf("Função: %s\nLocal: %s:%d-%d\nAssinatura: %s\nDescrição: %s", f.name, f.file, f.lineStart, f.lineEnd, f.signature, purpose), nil
	}
	path := f.file
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	if f.lineStart < 1 || f.lineStart > f.lineEnd || f.lineEnd > len(lines) {
		return "", fmt.Errorf("o índice está desatualizado para %s; rode gograph index", f.name)
	}
	code := lines[f.lineStart-1 : f.lineEnd]
	note := ""
	if len(code) > maxCodeLines {
		note = fmt.Sprintf("\n(cortada: %d de %d linhas)", maxCodeLines, len(code))
		code = code[:maxCodeLines]
	}
	return fmt.Sprintf("%s (%s:%d-%d)\n%s%s", f.name, f.file, f.lineStart, f.lineEnd, strings.Join(code, "\n"), note), nil
}
