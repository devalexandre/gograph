package search

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/devalexandre/gograph/internal/store"
)

// DefaultModel é o modelo de embeddings usado quando nenhum é escolhido.
const DefaultModel = "qwen3-embedding:0.6b"

// metaModel guarda na tabela meta com que modelo os vetores foram gerados: a
// pergunta precisa passar pelo mesmo.
const metaModel = "embedding_model"

// Modos de busca.
const (
	ModeAuto     = "auto"    // vetores, mais o nome quando citado; só texto se não houver vetores
	ModeText     = "texto"   // só termos
	ModeSemantic = "vetores" // só vetores
)

// Ollama gera embeddings pela API do Ollama.
type Ollama struct {
	Host, Model string
}

// prefix devolve o texto que cada família de modelo espera antes da pergunta
// ou do documento. Sem ele a qualidade cai bastante.
func prefix(model string, query bool) string {
	switch {
	case strings.HasPrefix(model, "nomic-embed-text"):
		if query {
			return "search_query: "
		}
		return "search_document: "
	case strings.HasPrefix(model, "qwen3-embedding"):
		if query {
			return "Instruct: Given a question about a Go project, retrieve the function that does what is described\nQuery: "
		}
	case strings.HasPrefix(model, "embeddinggemma"):
		if query {
			return "task: search result | query: "
		}
		return "title: none | text: "
	}
	return ""
}

// Embed devolve um vetor de norma 1 para cada texto.
func (o *Ollama) Embed(ctx context.Context, texts []string, query bool) ([][]float32, error) {
	input := make([]string, len(texts))
	for i, t := range texts {
		input[i] = prefix(o.Model, query) + t
	}
	body, err := json.Marshal(map[string]any{"model": o.Model, "input": input, "truncate": true})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.Host, "/")+"/api/embed", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if len(out.Embeddings) != len(texts) {
		return nil, fmt.Errorf("ollama: %d vetores para %d textos", len(out.Embeddings), len(texts))
	}
	for _, v := range out.Embeddings {
		normalize(v)
	}
	return out.Embeddings, nil
}

func normalize(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return
	}
	n := float32(math.Sqrt(sum))
	for i := range v {
		v[i] /= n
	}
}

// document é o texto que representa a função na busca semântica: nome,
// propósito e as intenções das chamadas, ou a assinatura se não há descrição.
func document(f *Func) string {
	var b strings.Builder
	b.WriteString(ShortName(f.Name, f.Package))
	b.WriteString("\n")
	if f.Purpose == "" {
		b.WriteString(f.Signature)
		return b.String()
	}
	b.WriteString(f.Purpose)
	if len(f.Calls) > 0 {
		b.WriteString("\n" + strings.Join(f.Calls, "; "))
	}
	return b.String()
}

const embedBatch = 32

// Embed gera os vetores que faltam ou que ficaram velhos. Devolve quantos
// gerou e quantas funções há no total. Pode ser interrompido e retomado.
func Embed(ctx context.Context, st *store.Store, model *Ollama) (done, total int, err error) {
	funcs, err := LoadFuncs(st.DB())
	if err != nil {
		return 0, 0, err
	}
	current := map[int64]string{}
	rows, err := st.DB().QueryContext(ctx, `SELECT function_id, text_hash FROM embeddings`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return 0, 0, err
		}
		current[id] = hash
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	type job struct {
		id         int64
		text, hash string
	}
	var jobs []job
	for _, f := range funcs {
		text := document(f)
		sum := sha256.Sum256([]byte(model.Model + "\x00" + text))
		hash := hex.EncodeToString(sum[:])
		if current[f.ID] != hash {
			jobs = append(jobs, job{f.ID, text, hash})
		}
	}
	// Vetores de modelos diferentes não se comparam: ao trocar de modelo os
	// antigos saem antes, para uma interrupção não deixar os dois misturados.
	saved, err := st.Meta(metaModel)
	if err != nil {
		return 0, 0, err
	}
	if saved != model.Model {
		if _, err := st.DB().ExecContext(ctx, `DELETE FROM embeddings`); err != nil {
			return 0, 0, err
		}
		if err := st.SetMeta(metaModel, model.Model); err != nil {
			return 0, 0, err
		}
	}
	for len(jobs) > 0 {
		batch := jobs[:min(embedBatch, len(jobs))]
		jobs = jobs[len(batch):]
		texts := make([]string, len(batch))
		for i, j := range batch {
			texts[i] = j.text
		}
		vectors, err := model.Embed(ctx, texts, false)
		if err != nil {
			return done, len(funcs), err
		}
		tx, err := st.DB().BeginTx(ctx, nil)
		if err != nil {
			return done, len(funcs), err
		}
		for i, j := range batch {
			if _, err := tx.Exec(`INSERT INTO embeddings (function_id, text_hash, vector) VALUES (?, ?, ?)
				ON CONFLICT(function_id) DO UPDATE SET text_hash = excluded.text_hash, vector = excluded.vector`,
				j.id, j.hash, encodeVector(vectors[i])); err != nil {
				tx.Rollback()
				return done, len(funcs), err
			}
		}
		if err := tx.Commit(); err != nil {
			return done, len(funcs), err
		}
		done += len(batch)
	}
	return done, len(funcs), nil
}

func encodeVector(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

// dot é o cosseno entre v e o vetor gravado em b (os dois têm norma 1). ok é
// falso se os tamanhos não batem.
func dot(v []float32, b []byte) (score float32, ok bool) {
	if len(b) != 4*len(v) {
		return 0, false
	}
	for i, x := range v {
		score += x * math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return score, true
}

// Finder procura funções no índice. O valor zero busca só por texto quando o
// índice não tem vetores.
type Finder struct {
	Host string // endereço do Ollama, para o vetor da pergunta
	Mode string // ModeAuto (padrão), ModeText ou ModeSemantic
}

const (
	queryTimeout = 20 * time.Second
	fusionDepth  = 50 // resultados de cada busca que entram na combinação
	fusionK      = 20 // suaviza a diferença entre as primeiras posições
)

// Search devolve as limit funções mais relevantes para query.
func (fd *Finder) Search(ctx context.Context, st *store.Store, query string, limit int) ([]*Func, error) {
	switch fd.Mode {
	case "", ModeAuto, ModeText, ModeSemantic:
	default:
		return nil, fmt.Errorf("modo de busca desconhecido: %s", fd.Mode)
	}
	funcs, err := LoadFuncs(st.DB())
	if err != nil {
		return nil, err
	}
	if fd.Mode == ModeText {
		return Lexical(funcs, query, limit), nil
	}
	semantic, err := fd.semantic(ctx, st, funcs, query)
	if fd.Mode == ModeSemantic {
		if err == nil && semantic == nil {
			err = fmt.Errorf("o índice não tem vetores; rode gograph embed")
		}
		if err != nil {
			return nil, err
		}
		return semantic[:min(limit, len(semantic))], nil
	}
	if err != nil {
		// Sem Ollama a busca por texto continua servindo.
		log.Printf("busca semântica indisponível, usando só texto: %v", err)
	}
	lexical := Lexical(funcs, query, fusionDepth)
	if len(semantic) == 0 {
		return lexical[:min(limit, len(lexical))], nil
	}
	// Os vetores decidem a ordem: misturar a busca por texto em pé de igualdade
	// piora o resultado (ver bench/busca.py). O texto entra em dois casos que
	// os vetores não cobrem: funções ainda sem vetor e perguntas que citam o nome.
	hasVector := make(map[*Func]bool, len(semantic))
	for _, f := range semantic {
		hasVector[f] = true
	}
	var pending []*Func
	for _, f := range lexical {
		if !hasVector[f] {
			pending = append(pending, f)
		}
	}
	ranked := fuse(semantic[:min(fusionDepth, len(semantic))], pending)
	var out []*Func
	added := map[*Func]bool{}
	for _, f := range append(named(lexical, query), ranked...) {
		if !added[f] && len(out) < limit {
			added[f] = true
			out = append(out, f)
		}
	}
	return out, nil
}

// named separa as funções cujo nome contém um identificador citado em query:
// uma palavra com ponto, sublinhado ou maiúscula no meio, ou a pergunta
// inteira quando ela é uma palavra só.
func named(funcs []*Func, query string) []*Func {
	words := strings.Fields(query)
	var ids []string
	for _, w := range words {
		w = strings.Trim(w, "`\"'?!,;:.")
		inner := strings.IndexFunc(w, unicode.IsLower)
		camel := inner >= 0 && strings.IndexFunc(w[inner:], unicode.IsUpper) >= 0
		if len(w) >= 3 && (len(words) == 1 || camel || strings.ContainsAny(w, "._")) {
			ids = append(ids, strings.ToLower(w))
		}
	}
	var out []*Func
	for _, f := range funcs {
		name := strings.ToLower(f.Name)
		for _, id := range ids {
			if strings.Contains(name, id) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// semantic ordena as funções pela proximidade com a pergunta. Devolve nil se
// o índice não tem vetores.
func (fd *Finder) semantic(ctx context.Context, st *store.Store, funcs []*Func, query string) ([]*Func, error) {
	model, err := st.Meta(metaModel)
	if err != nil || model == "" {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	vectors, err := (&Ollama{Host: fd.Host, Model: model}).Embed(ctx, []string{query}, true)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Func, len(funcs))
	for _, f := range funcs {
		byID[f.ID] = f
	}
	rows, err := st.DB().QueryContext(ctx, `SELECT function_id, vector FROM embeddings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scores := map[*Func]float32{}
	var out []*Func
	for rows.Next() {
		var id int64
		var vector []byte
		if err := rows.Scan(&id, &vector); err != nil {
			return nil, err
		}
		f := byID[id]
		score, ok := dot(vectors[0], vector)
		if f == nil || !ok {
			continue
		}
		scores[f] = score
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if scores[out[i]] != scores[out[j]] {
			return scores[out[i]] > scores[out[j]]
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// fuse junta as listas pela posição em cada uma (reciprocal rank fusion): as
// pontuações das duas buscas não estão na mesma escala.
func fuse(lists ...[]*Func) []*Func {
	scores := map[*Func]float64{}
	var out []*Func
	for _, list := range lists {
		for pos, f := range list {
			if _, ok := scores[f]; !ok {
				out = append(out, f)
			}
			scores[f] += 1 / float64(fusionK+pos+1)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return scores[out[i]] > scores[out[j]] })
	return out
}
