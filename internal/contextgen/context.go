// Package contextgen gera e mantém AGENTS.md, .gograph/ARCHITECTURE.md e
// arquivos de compatibilidade para agentes de código a partir do grafo.
package contextgen

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/devalexandre/gograph/internal/describe"
	"github.com/devalexandre/gograph/internal/indexer"
	"github.com/devalexandre/gograph/internal/store"
)

const (
	BeginMarker = "<!-- gograph:begin (gerado automaticamente; não edite) -->"
	EndMarker   = "<!-- gograph:end -->"
)

// Options configura a geração de contexto.
type Options struct {
	Dir        string
	DBPath     string
	Check      bool
	Model      string // opcional; se vazio ou inacessível, usa resumo determinístico
	OllamaHost string
	Out        io.Writer
}

type Cache struct {
	Files       map[string]cachedItem `json:"files"`
	Packages    map[string]cachedItem `json:"packages"`
	ProjectHash string                `json:"project_hash"`
	ProjectSum  string                `json:"project_summary"`
}

type cachedItem struct {
	Hash    string `json:"hash"`
	Summary string `json:"summary"`
}

type pkgInfo struct {
	ImportPath  string
	RelDir      string
	Name        string
	IsMain      bool
	Files       []string
	Types       []string
	TopFuncs    []funcBrief
	InternalDep []string
	ImportedBy  []string
	Summary     string
}

type funcBrief struct {
	Name    string
	Sig     string
	Desc    string
	Callers int
}

// Run executa `gograph context` (ou `--check`).
func Run(opts Options) error {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	root, err := filepath.Abs(opts.Dir)
	if err != nil {
		return err
	}
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(root, ".gograph", "graph.db")
	}

	// Garante que o grafo existe/está atualizado quando não está em --check
	if !opts.Check {
		if res, err := indexer.Index(indexer.Options{Dir: root}); err == nil {
			if st, err := store.Open(opts.DBPath); err == nil {
				meta := map[string]string{"module": res.Module, "root": root}
				_, _ = st.ReplaceGraph(res.Functions, res.Edges, meta, res.SkippedPaths()...)
				st.Close()
			}
		}
	}

	st, err := store.Open(opts.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	modName, goVer, directDeps := parseGoMod(filepath.Join(root, "go.mod"))
	if modName == "" {
		_ = st.DB().QueryRow(`SELECT value FROM meta WHERE key = 'module'`).Scan(&modName)
	}

	cachePath := filepath.Join(root, ".gograph", "context_cache.json")
	cache := loadCache(cachePath)

	pkgs, generatedFiles, err := collectPackages(root, modName, st.DB(), &cache, opts)
	if err != nil {
		return err
	}

	// Resumo do projeto (bottom-up a partir dos resumos de pacotes)
	projHash := hashStrings(func() []string {
		var s []string
		for _, p := range pkgs {
			s = append(s, p.ImportPath+":"+p.Summary)
		}
		return s
	}())
	if cache.ProjectHash != projHash || cache.ProjectSum == "" {
		cache.ProjectHash = projHash
		cache.ProjectSum = summarizeProject(modName, pkgs, opts)
	}

	archContent := renderArchitecture(modName, pkgs)
	agentsBlock := renderAgentsBlock(root, modName, goVer, directDeps, pkgs, generatedFiles, cache.ProjectSum)

	agentsPath := filepath.Join(root, "AGENTS.md")
	archPath := filepath.Join(root, ".gograph", "ARCHITECTURE.md")

	existingAgents, _ := os.ReadFile(agentsPath)
	newAgents := mergeAgentsMD(string(existingAgents), agentsBlock)

	if opts.Check {
		existingArch, _ := os.ReadFile(archPath)
		stale := string(existingAgents) != newAgents || string(existingArch) != archContent
		if stale {
			return fmt.Errorf("AGENTS.md ou .gograph/ARCHITECTURE.md desatualizados; rode `gograph context`")
		}
		fmt.Fprintln(opts.Out, "contexto atualizado (AGENTS.md e .gograph/ARCHITECTURE.md)")
		return nil
	}

	if err := saveCache(cachePath, cache); err != nil {
		return err
	}
	if string(existingAgents) != newAgents {
		if err := os.WriteFile(agentsPath, []byte(newAgents), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(opts.Out, "atualizado: %s\n", agentsPath)
	}
	existingArch, _ := os.ReadFile(archPath)
	if string(existingArch) != archContent {
		if err := os.MkdirAll(filepath.Dir(archPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(archPath, []byte(archContent), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(opts.Out, "atualizado: %s\n", archPath)
	}

	ensureCompatFiles(root, opts.Out)
	reportManualDocs(root, opts.Out)
	return nil
}

// mergeAgentsMD preserva todo o conteúdo manual fora dos marcadores e substitui
// apenas o bloco entre BeginMarker e EndMarker.
func mergeAgentsMD(existing, generatedBlock string) string {
	block := BeginMarker + "\n" + strings.TrimSpace(generatedBlock) + "\n" + EndMarker
	if strings.TrimSpace(existing) == "" {
		return block + "\n\n## Convenções\n\n<!-- Adicione convenções do projeto aqui -->\n\n## Armadilhas\n\n<!-- Adicione armadilhas conhecidas aqui -->\n\n## Como trabalhar neste repo\n\n<!-- Adicione instruções manuais aqui -->\n"
	}
	bIdx := strings.Index(existing, BeginMarker)
	eIdx := strings.Index(existing, EndMarker)
	if bIdx >= 0 && eIdx > bIdx {
		before := existing[:bIdx]
		after := existing[eIdx+len(EndMarker):]
		return before + block + after
	}
	return block + "\n\n" + existing
}

func renderAgentsBlock(root, modName, goVer string, directDeps []string, pkgs []pkgInfo, genFiles []string, projSummary string) string {
	var b strings.Builder
	b.WriteString("# AGENTS.md — Contexto do Projeto\n\n")
	if projSummary != "" {
		b.WriteString(projSummary + "\n\n")
	}
	fmt.Fprintf(&b, "- **Módulo:** `%s`", modName)
	if goVer != "" {
		fmt.Fprintf(&b, " (Go `%s`)", goVer)
	}
	b.WriteString("\n")
	if len(directDeps) > 0 {
		limit := len(directDeps)
		if limit > 10 {
			limit = 10
		}
		fmt.Fprintf(&b, "- **Dependências diretas:** %s", strings.Join(directDeps[:limit], ", "))
		if len(directDeps) > limit {
			fmt.Fprintf(&b, " (+%d)", len(directDeps)-limit)
		}
		b.WriteString("\n")
	}

	cmds := detectCommands(root)
	b.WriteString("\n## Comandos\n")
	for _, c := range cmds {
		b.WriteString("- " + c + "\n")
	}

	var mains []pkgInfo
	for _, p := range pkgs {
		if p.IsMain {
			mains = append(mains, p)
		}
	}
	if len(mains) > 0 {
		b.WriteString("\n## Pontos de entrada (`main`)\n")
		limit := len(mains)
		if limit > 15 {
			limit = 15
		}
		for _, m := range mains[:limit] {
			fmt.Fprintf(&b, "- `%s` (`%s`)\n", m.RelDir, m.ImportPath)
		}
		if len(mains) > limit {
			fmt.Fprintf(&b, "- ... e mais %d pontos de entrada (ver `.gograph/ARCHITECTURE.md`)\n", len(mains)-limit)
		}
	}

	b.WriteString("\n## Mapa de pacotes\n")
	if len(pkgs) <= 30 {
		for _, p := range pkgs {
			oneLine := firstSentence(p.Summary)
			if oneLine == "" {
				oneLine = fmt.Sprintf("%d funções mapeadas.", len(p.TopFuncs))
			}
			fmt.Fprintf(&b, "- `%s`: %s\n", p.RelDir, oneLine)
		}
	} else {
		// Mais de 30 pacotes: agrupa por pasta de primeiro nível
		groups := map[string][]pkgInfo{}
		for _, p := range pkgs {
			top := strings.Split(p.RelDir, "/")[0]
			groups[top] = append(groups[top], p)
		}
		var keys []string
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "- `%s/` (%d pacotes)\n", k, len(groups[k]))
		}
	}

	if len(genFiles) > 0 {
		b.WriteString("\n## Arquivos gerados (não editar)\n")
		limit := len(genFiles)
		if limit > 15 {
			limit = 15
		}
		for _, gf := range genFiles[:limit] {
			fmt.Fprintf(&b, "- `%s`\n", gf)
		}
		if len(genFiles) > limit {
			fmt.Fprintf(&b, "- ... e mais %d arquivos\n", len(genFiles)-limit)
		}
	}

	b.WriteString("\n## Navegação\n")
	b.WriteString("Para detalhes por pacote, leia `.gograph/ARCHITECTURE.md`. Para consultar o grafo de chamadas (quem chama, o que é chamado, descrição de uma função), use as ferramentas MCP do servidor `gograph`.\n")
	return b.String()
}

func renderArchitecture(modName string, pkgs []pkgInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Arquitetura — %s\n\n", modName)
	b.WriteString("Gerado automaticamente a partir do grafo de chamadas (`.gograph/graph.db`).\n")
	for _, p := range pkgs {
		fmt.Fprintf(&b, "\n## `%s` (`%s`)\n\n", p.RelDir, p.ImportPath)
		if p.Summary != "" {
			b.WriteString(p.Summary + "\n\n")
		}
		if len(p.Types) > 0 {
			limit := len(p.Types)
			if limit > 12 {
				limit = 12
			}
			fmt.Fprintf(&b, "- **Tipos principais:** %s\n", strings.Join(p.Types[:limit], ", "))
		}
		if len(p.InternalDep) > 0 {
			fmt.Fprintf(&b, "- **Importa (interno):** %s\n", strings.Join(p.InternalDep, ", "))
		}
		if len(p.ImportedBy) > 0 {
			fmt.Fprintf(&b, "- **Importado por:** %s\n", strings.Join(p.ImportedBy, ", "))
		}
		if len(p.TopFuncs) > 0 {
			b.WriteString("- **Funções exportadas principais (por chamadores):**\n")
			limit := len(p.TopFuncs)
			if limit > 10 {
				limit = 10
			}
			for _, fn := range p.TopFuncs[:limit] {
				line := fmt.Sprintf("  - `%s` (%d chamadores)", fn.Sig, fn.Callers)
				if fn.Desc != "" {
					line += " — " + fn.Desc
				}
				b.WriteString(line + "\n")
			}
		}
	}
	return b.String()
}

func collectPackages(root, modName string, db *sql.DB, cache *Cache, opts Options) ([]pkgInfo, []string, error) {
	// 1. Coletar funções + número de chamadores + descrições do SQLite
	rows, err := db.Query(`
		SELECT f.id, f.name, f.package, f.file, f.signature, f.hash, COALESCE(f.description, ''),
		       (SELECT COUNT(*) FROM edges e WHERE e.callee_id = f.id) AS callers
		FROM functions f
		WHERE f.external = 0 AND f.file <> ''
		ORDER BY f.package, f.file, f.line_start, f.name`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	type fnRow struct {
		name, pkg, file, sig, hash, desc string
		callers                          int
	}
	byPkg := map[string][]fnRow{}
	byFile := map[string][]fnRow{}
	for rows.Next() {
		var id int64
		var r fnRow
		if err := rows.Scan(&id, &r.name, &r.pkg, &r.file, &r.sig, &r.hash, &r.desc, &r.callers); err != nil {
			return nil, nil, err
		}
		byPkg[r.pkg] = append(byPkg[r.pkg], r)
		byFile[r.file] = append(byFile[r.file], r)
	}

	// 2. Mapear arquivos .go no disco para pacotes, tipos, imports internos e código gerado
	var genFiles []string
	pkgDirMap := map[string]*pkgInfo{}
	pkgImports := map[string]map[string]bool{}
	fset := token.NewFileSet()

	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == ".gograph" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".venv") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		relDir := filepath.ToSlash(filepath.Dir(rel))
		impPath := modName
		if relDir != "." {
			impPath = modName + "/" + relDir
		}

		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		if isGeneratedCode(data) {
			genFiles = append(genFiles, rel)
		}

		fileAst, perr := parser.ParseFile(fset, p, data, parser.ParseComments)
		if perr != nil {
			return nil
		}
		pi, ok := pkgDirMap[impPath]
		if !ok {
			pi = &pkgInfo{
				ImportPath: impPath,
				RelDir:     relDir,
				Name:       fileAst.Name.Name,
				IsMain:     fileAst.Name.Name == "main",
			}
			pkgDirMap[impPath] = pi
			pkgImports[impPath] = map[string]bool{}
		}
		pi.Files = append(pi.Files, rel)
		for _, imp := range fileAst.Imports {
			ip := strings.Trim(imp.Path.Value, `"`)
			if ip == modName || strings.HasPrefix(ip, modName+"/") {
				if ip != impPath {
					pkgImports[impPath][ip] = true
				}
			}
		}
		for _, decl := range fileAst.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.IsExported() {
					pi.Types = append(pi.Types, "`"+ts.Name.Name+"`")
				}
			}
		}
		return nil
	})

	sort.Strings(genFiles)

	// Inverte imports internos para ImportedBy
	importedBy := map[string]map[string]bool{}
	for fromPkg, deps := range pkgImports {
		for toPkg := range deps {
			if importedBy[toPkg] == nil {
				importedBy[toPkg] = map[string]bool{}
			}
			importedBy[toPkg][fromPkg] = true
		}
	}

	var pkgPaths []string
	for k := range pkgDirMap {
		pkgPaths = append(pkgPaths, k)
	}
	sort.Strings(pkgPaths)

	var out []pkgInfo
	for _, impPath := range pkgPaths {
		pi := pkgDirMap[impPath]
		sort.Strings(pi.Files)
		sort.Strings(pi.Types)
		for dep := range pkgImports[impPath] {
			if target, ok := pkgDirMap[dep]; ok {
				pi.InternalDep = append(pi.InternalDep, "`"+target.RelDir+"`")
			}
		}
		sort.Strings(pi.InternalDep)
		for imp := range importedBy[impPath] {
			if src, ok := pkgDirMap[imp]; ok {
				pi.ImportedBy = append(pi.ImportedBy, "`"+src.RelDir+"`")
			}
		}
		sort.Strings(pi.ImportedBy)

		// Resumos bottom-up: função -> arquivo (cacheado por hash) -> pacote (cacheado por hash)
		var fileSummaries []string
		var pkgHashParts []string
		for _, f := range pi.Files {
			fns := byFile[f]
			var fHashParts []string
			var fnBullets []string
			for _, fn := range fns {
				fHashParts = append(fHashParts, fn.name+":"+fn.hash)
				purp := describe.Purpose(fn.desc)
				if purp == "" {
					purp = fn.sig
				}
				fnBullets = append(fnBullets, fmt.Sprintf("- %s: %s", fn.name, purp))
			}
			if len(fHashParts) == 0 {
				if b, err := os.ReadFile(filepath.Join(root, f)); err == nil {
					sum := sha256.Sum256(b)
					fHashParts = append(fHashParts, hex.EncodeToString(sum[:]))
				}
			}
			fHash := hashStrings(fHashParts)
			pkgHashParts = append(pkgHashParts, f+":"+fHash)

			cf, ok := cache.Files[f]
			if !ok || cf.Hash != fHash || cf.Summary == "" {
				cf = cachedItem{
					Hash:    fHash,
					Summary: summarizeFile(f, fnBullets, opts),
				}
				cache.Files[f] = cf
			}
			fileSummaries = append(fileSummaries, fmt.Sprintf("%s: %s", filepath.Base(f), cf.Summary))
		}

		pHash := hashStrings(pkgHashParts)
		cp, ok := cache.Packages[impPath]
		if !ok || cp.Hash != pHash || cp.Summary == "" {
			cp = cachedItem{
				Hash:    pHash,
				Summary: summarizePackage(pi.RelDir, fileSummaries, opts),
			}
			cache.Packages[impPath] = cp
		}
		pi.Summary = cp.Summary

		// Top funções exportadas por chamadores
		for _, fn := range byPkg[impPath] {
			if strings.Contains(fn.name, "$") {
				continue
			}
			short := strings.TrimPrefix(fn.name, impPath+".")
			if idx := strings.LastIndexByte(short, '.'); idx >= 0 {
				short = short[idx+1:]
			}
			if len(short) > 0 && short[0] >= 'A' && short[0] <= 'Z' {
				pi.TopFuncs = append(pi.TopFuncs, funcBrief{
					Name:    fn.name,
					Sig:     fn.sig,
					Desc:    describe.Purpose(fn.desc),
					Callers: fn.callers,
				})
			}
		}
		sort.Slice(pi.TopFuncs, func(i, j int) bool {
			if pi.TopFuncs[i].Callers != pi.TopFuncs[j].Callers {
				return pi.TopFuncs[i].Callers > pi.TopFuncs[j].Callers
			}
			return pi.TopFuncs[i].Name < pi.TopFuncs[j].Name
		})
		out = append(out, *pi)
	}
	return out, genFiles, nil
}

func summarizeFile(relFile string, fnBullets []string, opts Options) string {
	if opts.Model != "" && opts.OllamaHost != "" && len(fnBullets) > 0 {
		prompt := fmt.Sprintf("Arquivo Go `%s`. A partir das funções abaixo, escreva um resumo objetivo em 2 frases em português:\n%s",
			relFile, strings.Join(fnBullets[:minInt(len(fnBullets), 25)], "\n"))
		if ans, err := askLocalModel(opts, prompt); err == nil && ans != "" {
			return ans
		}
	}
	if len(fnBullets) == 0 {
		return fmt.Sprintf("Arquivo `%s` sem funções indexadas.", filepath.Base(relFile))
	}
	return fmt.Sprintf("Define %d funções em `%s`.", len(fnBullets), filepath.Base(relFile))
}

func summarizePackage(relDir string, fileSummaries []string, opts Options) string {
	if opts.Model != "" && opts.OllamaHost != "" && len(fileSummaries) > 0 {
		prompt := fmt.Sprintf("Pacote Go `%s`. A partir dos resumos de arquivos abaixo, escreva um resumo do pacote em 3 a 5 frases em português:\n%s",
			relDir, strings.Join(fileSummaries[:minInt(len(fileSummaries), 20)], "\n"))
		if ans, err := askLocalModel(opts, prompt); err == nil && ans != "" {
			return ans
		}
	}
	return fmt.Sprintf("Pacote `%s` composto por %d arquivos (%s).",
		relDir, len(fileSummaries), strings.Join(fileSummaries[:minInt(len(fileSummaries), 3)], " "))
}

func summarizeProject(modName string, pkgs []pkgInfo, opts Options) string {
	var pkgLines []string
	for _, p := range pkgs {
		pkgLines = append(pkgLines, fmt.Sprintf("- %s: %s", p.RelDir, firstSentence(p.Summary)))
	}
	if opts.Model != "" && opts.OllamaHost != "" && len(pkgLines) > 0 {
		prompt := fmt.Sprintf("Módulo Go `%s`. A partir dos pacotes abaixo, escreva um resumo do projeto em 3 a 5 frases em português:\n%s",
			modName, strings.Join(pkgLines[:minInt(len(pkgLines), 30)], "\n"))
		if ans, err := askLocalModel(opts, prompt); err == nil && ans != "" {
			return ans
		}
	}
	return fmt.Sprintf("Projeto Go `%s` organizado em %d pacotes internos. Use `.gograph/ARCHITECTURE.md` para detalhes de tipos, dependências e funções exportadas de cada pacote.", modName, len(pkgs))
}

func askLocalModel(opts Options, prompt string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":  opts.Model,
		"stream": false,
		"think":  false,
		"messages": []map[string]string{
			{"role": "system", "content": "Responda de forma técnica e concisa em português, sem markdown excessivo."},
			{"role": "user", "content": prompt},
		},
		"options": map[string]any{"temperature": 0, "num_predict": 250},
	})
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(strings.TrimRight(opts.OllamaHost, "/")+"/api/chat", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %s", resp.Status)
	}
	var out struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Message.Content), nil
}

func ensureCompatFiles(root string, out io.Writer) {
	claudePath := filepath.Join(root, "CLAUDE.md")
	if _, err := os.Stat(claudePath); os.IsNotExist(err) {
		_ = os.WriteFile(claudePath, []byte("@AGENTS.md\n"), 0o644)
		fmt.Fprintf(out, "criado: %s\n", claudePath)
	} else {
		if b, err := os.ReadFile(claudePath); err == nil && !strings.Contains(string(b), "@AGENTS.md") {
			fmt.Fprintf(out, "sugestão: CLAUDE.md já existe; adicione `@AGENTS.md` nele para importar o contexto.\n")
		}
	}

	geminiPath := filepath.Join(root, ".gemini", "settings.json")
	if _, err := os.Stat(geminiPath); os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(geminiPath), 0o755)
		cfg := "{\n  \"context\": {\n    \"fileName\": [\"AGENTS.md\", \"GEMINI.md\"]\n  }\n}\n"
		_ = os.WriteFile(geminiPath, []byte(cfg), 0o644)
		fmt.Fprintf(out, "criado: %s\n", geminiPath)
	} else {
		if b, err := os.ReadFile(geminiPath); err == nil && !strings.Contains(string(b), "AGENTS.md") {
			fmt.Fprintf(out, "sugestão: .gemini/settings.json já existe; inclua \"AGENTS.md\" em context.fileName.\n")
		}
	}
}

func reportManualDocs(root string, out io.Writer) {
	candidates := []string{"README.md", "CLAUDE.md", "GEMINI.md", ".cursorrules", ".github/copilot-instructions.md"}
	var found []string
	for _, c := range candidates {
		p := filepath.Join(root, c)
		if info, err := os.Stat(p); err == nil && info.Size() > 0 {
			if c == "CLAUDE.md" {
				if b, _ := os.ReadFile(p); strings.TrimSpace(string(b)) == "@AGENTS.md" {
					continue
				}
			}
			found = append(found, c)
		}
	}
	if len(found) > 0 {
		fmt.Fprintf(out, "documentos manuais encontrados (%s): preserve-os e mova convenções/armadilhas relevantes para as seções manuais do AGENTS.md.\n", strings.Join(found, ", "))
	}
}

// IntegrationSnippets devolve os exemplos prontos de configuração MCP e hook pre-commit.
func IntegrationSnippets() string {
	return `=== Exemplos de configuração (cole no projeto, sem alterar globais) ===

1) .mcp.json (Claude Code):
{
  "mcpServers": {
    "gograph": {
      "command": "gograph",
      "args": ["mcp", "--dir", "."]
    }
  }
}

2) .gemini/settings.json (Gemini CLI — adicionar mcpServers):
{
  "context": {
    "fileName": ["AGENTS.md", "GEMINI.md"]
  },
  "mcpServers": {
    "gograph": {
      "command": "gograph",
      "args": ["mcp", "--dir", "."]
    }
  }
}

3) config.toml (Codex):
[mcp_servers.gograph]
command = "gograph"
args = ["mcp", "--dir", "."]

4) Hook .git/hooks/pre-commit (opcional):
#!/usr/bin/env bash
set -e
gograph context --dir .
git add AGENTS.md .gograph/ARCHITECTURE.md
`
}

var goVerRE = regexp.MustCompile(`(?m)^go\s+(\S+)`)

func parseGoMod(path string) (modName, goVer string, directDeps []string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", nil
	}
	txt := string(data)
	for _, line := range strings.Split(txt, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "module ") {
			modName = strings.TrimSpace(strings.TrimPrefix(l, "module "))
		}
		if strings.Contains(l, " v") && !strings.Contains(l, "// indirect") && !strings.HasPrefix(l, "module ") && !strings.HasPrefix(l, "//") {
			fields := strings.Fields(l)
			if len(fields) >= 2 && fields[0] != "require" {
				directDeps = append(directDeps, "`"+fields[0]+"`")
			} else if len(fields) >= 3 && fields[0] == "require" {
				directDeps = append(directDeps, "`"+fields[1]+"`")
			}
		}
	}
	if m := goVerRE.FindStringSubmatch(txt); m != nil {
		goVer = m[1]
	}
	return modName, goVer, directDeps
}

func detectCommands(root string) []string {
	var cmds []string
	if _, err := os.Stat(filepath.Join(root, "Makefile")); err == nil {
		cmds = append(cmds, "Makefile detectado (`make` / verifique alvos no Makefile)")
	}
	if _, err := os.Stat(filepath.Join(root, "Taskfile.yml")); err == nil {
		cmds = append(cmds, "Taskfile.yml detectado (`task`)")
	}
	if _, err := os.Stat(filepath.Join(root, ".golangci.yml")); err == nil {
		cmds = append(cmds, "Lint: `golangci-lint run`")
	}
	if entries, err := os.ReadDir(filepath.Join(root, "scripts")); err == nil && len(entries) > 0 {
		cmds = append(cmds, fmt.Sprintf("Scripts em `scripts/` (%d arquivos)", len(entries)))
	}
	if len(cmds) == 0 {
		cmds = append(cmds, "Build: `go build ./...`", "Test: `go test ./...`", "Vet: `go vet ./...`")
	} else {
		cmds = append(cmds, "Go padrão: `go build ./...`, `go test ./...`, `go vet ./...`")
	}
	return cmds
}

func isGeneratedCode(data []byte) bool {
	head := string(data)
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT")
}

func loadCache(path string) Cache {
	c := Cache{Files: map[string]cachedItem{}, Packages: map[string]cachedItem{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	_ = json.Unmarshal(data, &c)
	if c.Files == nil {
		c.Files = map[string]cachedItem{}
	}
	if c.Packages == nil {
		c.Packages = map[string]cachedItem{}
	}
	return c
}

func saveCache(path string, c Cache) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func hashStrings(parts []string) string {
	sort.Strings(parts)
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, ". "); idx >= 0 {
		return s[:idx+1]
	}
	return s
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
