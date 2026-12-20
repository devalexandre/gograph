// Package corpus monta o conjunto de repositórios Go open source usado para
// gerar o dataset de treino: busca, clone, indexação e registro de origem.
package corpus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devalexandre/gograph/internal/indexer"
	"github.com/devalexandre/gograph/internal/store"
)

// PermissiveLicenses são as licenças aceitas no dataset (identificador SPDX
// e o nome usado na busca do GitHub).
var PermissiveLicenses = map[string]string{
	"MIT":          "mit",
	"Apache-2.0":   "apache-2.0",
	"BSD-3-Clause": "bsd-3-clause",
	"BSD-2-Clause": "bsd-2-clause",
}

// Etapas de um repositório no corpus.
const (
	StatusCandidate = "candidate"
	StatusFetched   = "fetched"
	StatusIndexed   = "indexed"
	StatusDescribed = "described"
	StatusFailed    = "failed"
)

// Repo é uma entrada do manifesto: de onde veio o código e em que etapa está.
type Repo struct {
	Name      string `json:"name"` // dono/repositório no GitHub
	License   string `json:"license"`
	Stars     int    `json:"stars"`
	SizeKB    int    `json:"size_kb"`
	Commit    string `json:"commit,omitempty"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Functions int    `json:"functions,omitempty"`
	Described int    `json:"described,omitempty"`
}

// Slug é o nome do repositório usado em arquivos e pastas.
func (r Repo) Slug() string { return strings.ReplaceAll(r.Name, "/", "__") }

// Corpus é uma pasta com o manifesto, os clones e os índices.
type Corpus struct {
	Dir   string
	Repos []*Repo
}

func (c *Corpus) manifestPath() string { return filepath.Join(c.Dir, "manifest.json") }

// SrcDir é onde o repositório fica clonado.
func (c *Corpus) SrcDir(r *Repo) string { return filepath.Join(c.Dir, "src", r.Slug()) }

// DBPath é o índice SQLite do repositório.
func (c *Corpus) DBPath(r *Repo) string { return filepath.Join(c.Dir, "db", r.Slug()+".db") }

// DatasetPath é o JSONL com entradas e descrições de todos os repositórios.
func (c *Corpus) DatasetPath() string { return filepath.Join(c.Dir, "dataset.jsonl") }

// Open lê o manifesto de dir, ou começa um corpus vazio.
func Open(dir string) (*Corpus, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	c := &Corpus{Dir: dir}
	data, err := os.ReadFile(c.manifestPath())
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &c.Repos); err != nil {
		return nil, fmt.Errorf("%s: %w", c.manifestPath(), err)
	}
	return c, nil
}

// Save grava o manifesto.
func (c *Corpus) Save() error {
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c.Repos, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.manifestPath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.manifestPath())
}

func (c *Corpus) find(name string) *Repo {
	for _, r := range c.Repos {
		if strings.EqualFold(r.Name, name) {
			return r
		}
	}
	return nil
}

// SearchOptions filtra a busca de candidatos no GitHub.
type SearchOptions struct {
	Count     int // quantos repositórios acrescentar
	MinStars  int
	MinSizeKB int
	MaxSizeKB int
}

type ghRepo struct {
	FullName string `json:"full_name"`
	Size     int    `json:"size"`
	Stars    int    `json:"stargazers_count"`
	License  struct {
		SPDX string `json:"spdx_id"`
	} `json:"license"`
}

// Search acrescenta ao manifesto os repositórios Go mais populares com
// licença permissiva, usando a CLI gh (que precisa estar autenticada).
func (c *Corpus) Search(ctx context.Context, opts SearchOptions) (added int, err error) {
	var found []ghRepo
	for spdx, key := range PermissiveLicenses {
		q := fmt.Sprintf("language:go license:%s stars:>=%d archived:false fork:false", key, opts.MinStars)
		for page := 1; page <= 10; page++ {
			out, err := exec.CommandContext(ctx, "gh", "api", "-X", "GET", "search/repositories",
				"-f", "q="+q, "-f", "sort=stars", "-f", "per_page=100", "-f", fmt.Sprint("page=", page),
				"--jq", ".items").Output()
			if err != nil {
				return added, fmt.Errorf("busca no GitHub (%s): %w", spdx, ghError(err))
			}
			var items []ghRepo
			if err := json.Unmarshal(out, &items); err != nil {
				return added, err
			}
			found = append(found, items...)
			if len(items) < 100 || len(found) >= opts.Count*len(PermissiveLicenses)*3 {
				break
			}
			time.Sleep(2 * time.Second) // a busca do GitHub aceita 30 pedidos por minuto
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Stars > found[j].Stars })
	for _, g := range found {
		if added >= opts.Count {
			break
		}
		if _, ok := PermissiveLicenses[g.License.SPDX]; !ok {
			continue
		}
		if g.Size < opts.MinSizeKB || (opts.MaxSizeKB > 0 && g.Size > opts.MaxSizeKB) || c.find(g.FullName) != nil {
			continue
		}
		c.Repos = append(c.Repos, &Repo{
			Name: g.FullName, License: g.License.SPDX, Stars: g.Stars, SizeKB: g.Size, Status: StatusCandidate,
		})
		added++
	}
	return added, c.Save()
}

// Add acrescenta um repositório escolhido à mão, conferindo a licença no
// GitHub. Devolve erro se a licença não for permissiva.
func (c *Corpus) Add(ctx context.Context, name string) error {
	if c.find(name) != nil {
		return nil
	}
	out, err := exec.CommandContext(ctx, "gh", "api", "repos/"+name).Output()
	if err != nil {
		return fmt.Errorf("%s: %w", name, ghError(err))
	}
	var g ghRepo
	if err := json.Unmarshal(out, &g); err != nil {
		return err
	}
	if _, ok := PermissiveLicenses[g.License.SPDX]; !ok {
		return fmt.Errorf("%s: licença %q não é permissiva", name, g.License.SPDX)
	}
	c.Repos = append(c.Repos, &Repo{
		Name: g.FullName, License: g.License.SPDX, Stars: g.Stars, SizeKB: g.Size, Status: StatusCandidate,
	})
	return c.Save()
}

func ghError(err error) error {
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		return fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}

// Fetch clona (só o último commit) os candidatos ainda não baixados.
func (c *Corpus) Fetch(ctx context.Context, progress func(*Repo)) error {
	for _, r := range c.Repos {
		if r.Status != StatusCandidate || ctx.Err() != nil {
			continue
		}
		dst := c.SrcDir(r)
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "git", "clone", "--quiet", "--depth", "1", "--no-tags",
			"https://github.com/"+r.Name+".git", dst)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			r.Status, r.Error = StatusFailed, "clone: "+lastLine(out, err)
		} else if head, err := exec.CommandContext(ctx, "git", "-C", dst, "rev-parse", "HEAD").Output(); err != nil {
			r.Status, r.Error = StatusFailed, "rev-parse: "+err.Error()
		} else if _, err := os.Stat(filepath.Join(dst, "go.mod")); err != nil {
			r.Status, r.Error = StatusFailed, "sem go.mod na raiz"
		} else {
			r.Commit = strings.TrimSpace(string(head))
			r.Status, r.Error = StatusFetched, ""
		}
		if ctx.Err() != nil { // interrompido no meio: tenta de novo na próxima vez
			r.Status, r.Error = StatusCandidate, ""
		}
		if progress != nil {
			progress(r)
		}
		if err := c.Save(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func lastLine(out []byte, err error) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if s := strings.TrimSpace(lines[len(lines)-1]); s != "" {
		return s
	}
	return err.Error()
}

// GoEnv é o ambiente das ferramentas Go sobre os repositórios do corpus.
func (c *Corpus) GoEnv() []string {
	modcache, _ := filepath.Abs(filepath.Join(c.Dir, "modcache"))
	return append(os.Environ(),
		"GOMODCACHE="+modcache,
		"GOFLAGS=-mod=mod -modcacherw",
		"GOTOOLCHAIN=local", // não baixar outras versões do Go
		"CGO_ENABLED=0",     // não rodar o compilador C sobre código de terceiros
		"GOWORK=off",
	)
}

// Index roda o indexador em cada repositório baixado. As dependências vão
// para um cache de módulos dentro do corpus, que pode ser apagado depois.
func (c *Corpus) Index(ctx context.Context, timeout time.Duration, progress func(*Repo)) error {
	env := c.GoEnv()
	for _, r := range c.Repos {
		if r.Status != StatusFetched || ctx.Err() != nil {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, timeout)
		res, err := indexer.Index(indexer.Options{Dir: c.SrcDir(r), Env: env, Context: rctx})
		timedOut := rctx.Err() == context.DeadlineExceeded
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case timedOut:
			r.Status, r.Error = StatusFailed, "index: passou de "+timeout.String()
		case err != nil:
			r.Status, r.Error = StatusFailed, "index: "+firstLine(err.Error())
		default:
			st, err := store.Open(c.DBPath(r))
			if err != nil {
				return err
			}
			stats, err := st.ReplaceGraph(res.Functions, res.Edges, map[string]string{
				"module": res.Module, "last_commit": r.Commit, "root": c.SrcDir(r),
				"source": r.Name, "license": r.License,
			}, res.SkippedPaths()...)
			st.Close()
			if err != nil {
				return err
			}
			r.Functions = stats.Functions
			r.Status, r.Error = StatusIndexed, ""
		}
		if progress != nil {
			progress(r)
		}
		if err := c.Save(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		rest := strings.TrimSpace(s[i+1:])
		if j := strings.IndexByte(rest, '\n'); j >= 0 {
			rest = rest[:j]
		}
		return strings.TrimSpace(s[:i]) + " " + rest
	}
	return s
}
