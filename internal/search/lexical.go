// Package search encontra funções do projeto pelo nome ou pelo que elas fazem.
package search

import (
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"unicode"
)

// Func é uma função do projeto como a busca e as ferramentas a enxergam.
type Func struct {
	ID                  int64
	Name, Package, File string
	Signature, Purpose  string
	Calls               []string // intenção de cada chamada, vinda da descrição
	LineStart, LineEnd  int

	terms, purposeTerms map[string]bool
}

// Purpose tira o propósito do JSON gravado em functions.description. Texto
// que não é JSON volta como está.
func Purpose(desc string) string {
	purpose, _ := parseDescription(desc)
	return purpose
}

func parseDescription(desc string) (purpose string, calls []string) {
	var d struct {
		Purpose string `json:"purpose"`
		Calls   []struct {
			Why string `json:"why"`
		} `json:"calls"`
	}
	if json.Unmarshal([]byte(desc), &d) != nil {
		return desc, nil
	}
	for _, c := range d.Calls {
		if c.Why != "" {
			calls = append(calls, c.Why)
		}
	}
	return d.Purpose, calls
}

var accents = strings.NewReplacer("á", "a", "à", "a", "â", "a", "ã", "a", "é", "e", "ê", "e",
	"í", "i", "ó", "o", "ô", "o", "õ", "o", "ú", "u", "ü", "u", "ç", "c")

var stopWords = map[string]bool{
	"que": true, "para": true, "com": true, "uma": true, "por": true, "dos": true, "das": true, "nos": true,
	"nas": true, "sem": true, "seu": true, "sua": true, "the": true, "and": true, "for": true, "func": true,
	"funcao": true, "qual": true, "projeto": true, "faz": true, "isto": true, "cada": true, "quando": true,
	"function": true, "with": true, "from": true, "this": true, "that": true, "which": true, "what": true, "how": true,
	"where": true, "does": true, "when": true, "who": true, "into": true,
}

// tokenize quebra texto e identificadores em termos minúsculos sem acento.
// Cada identificador em camelCase entra inteiro e em partes.
func tokenize(s string) map[string]bool {
	out := map[string]bool{}
	add := func(w string) {
		w = accents.Replace(strings.ToLower(w))
		if len(w) >= 3 && !stopWords[w] {
			out[w] = true
		}
	}
	for _, word := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		add(word)
		runes := []rune(word)
		start := 0
		for i := 1; i < len(runes); i++ {
			lowerUpper := unicode.IsLower(runes[i-1]) && unicode.IsUpper(runes[i])
			endOfAcronym := unicode.IsUpper(runes[i-1]) && unicode.IsUpper(runes[i]) && i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if lowerUpper || endOfAcronym {
				add(string(runes[start:i]))
				start = i
			}
		}
		add(string(runes[start:]))
	}
	return out
}

// termMatch compara um termo da busca com os de uma função: 1 para igual, 0,6
// para o mesmo radical (valida/validar/validação), 0 se não casar.
func termMatch(term string, terms map[string]bool) float64 {
	if terms[term] {
		return 1
	}
	if len(term) < 5 {
		return 0
	}
	for t := range terms {
		if len(t) < 5 {
			continue
		}
		n := min(len(t), len(term))
		if n > 7 {
			n = n - 3
		} else if n > 5 {
			n = 5
		}
		if t[:n] == term[:n] {
			return 0.6
		}
	}
	return 0
}

// LoadFuncs lê as funções do projeto gravadas no índice.
func LoadFuncs(db *sql.DB) ([]*Func, error) {
	rows, err := db.Query(`
		SELECT id, name, package, file, signature, COALESCE(description, ''), line_start, line_end
		FROM functions WHERE external = 0 ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Func
	for rows.Next() {
		f := &Func{}
		var desc string
		if err := rows.Scan(&f.ID, &f.Name, &f.Package, &f.File, &f.Signature, &desc, &f.LineStart, &f.LineEnd); err != nil {
			return nil, err
		}
		f.Purpose, f.Calls = parseDescription(desc)
		out = append(out, f)
	}
	return out, rows.Err()
}

// Lexical ordena as funções pela relevância para query. Termos raros no
// projeto pesam mais, e acertos no nome pesam mais que na descrição.
func Lexical(funcs []*Func, query string, limit int) []*Func {
	terms := tokenize(query)
	for _, f := range funcs {
		f.terms = tokenize(ShortName(f.Name, f.Package) + " " + f.File)
		f.purposeTerms = tokenize(f.Purpose + " " + f.Signature)
	}
	type scored struct {
		f     *Func
		score float64
	}
	scores := make([]float64, len(funcs))
	for term := range terms {
		hits := make([]float64, len(funcs))
		n := 0
		for i, f := range funcs {
			hits[i] = math.Max(1.5*termMatch(term, f.terms), termMatch(term, f.purposeTerms))
			if hits[i] > 0 {
				n++
			}
		}
		if n == 0 {
			continue
		}
		weight := math.Log(1 + float64(len(funcs))/float64(n))
		for i := range funcs {
			scores[i] += weight * hits[i]
		}
	}
	// Trecho literal do nome ou do arquivo, como "mux.(*Route).Get".
	literal := strings.ToLower(strings.TrimSpace(query))
	var found []scored
	for i, f := range funcs {
		if literal != "" && (strings.Contains(strings.ToLower(f.Name), literal) || strings.Contains(strings.ToLower(f.File), literal)) {
			scores[i] += 20
		}
		if scores[i] > 0 {
			found = append(found, scored{f, scores[i]})
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].score != found[j].score {
			return found[i].score > found[j].score
		}
		return len(found[i].f.Name) < len(found[j].f.Name)
	})
	if len(found) > limit {
		found = found[:limit]
	}
	out := make([]*Func, len(found))
	for i, s := range found {
		out[i] = s.f
	}
	return out
}

// ShortName troca o caminho de import pelo nome do pacote: mux.(*Route).Match.
func ShortName(name, pkg string) string {
	if pkg == "" || !strings.HasPrefix(name, pkg) {
		return name
	}
	return pkg[strings.LastIndex(pkg, "/")+1:] + name[len(pkg):]
}
