// Package mcp implementa um servidor Model Context Protocol (MCP) via stdio
// expondo consultas ao grafo de funções (.gograph/graph.db) e resumos gerados.
package mcp

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/devalexandre/gograph/internal/store"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Serve executa o loop JSON-RPC 2.0 em stdio (stdin/stdout) usando st e root.
func Serve(st *store.Store, root string, in io.Reader, out io.Writer) error {
	return ServeContext(context.Background(), st, root, in, out)
}

// ServeContext executa o loop JSON-RPC 2.0 e encerra imediatamente quando ctx é cancelado.
func ServeContext(ctx context.Context, st *store.Store, root string, in io.Reader, out io.Writer) error {
	lines := make(chan string)
	errCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
		errCh <- sc.Err()
		close(lines)
	}()

	enc := json.NewEncoder(out)
	for {
		select {
		case <-ctx.Done():
			return nil
		case raw, ok := <-lines:
			if !ok {
				select {
				case err := <-errCh:
					return err
				default:
					return nil
				}
			}
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			var req rpcRequest
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				_ = enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					Error:   &rpcError{Code: -32700, Message: "JSON inválido"},
				})
				continue
			}
			if len(req.ID) == 0 || string(req.ID) == "null" {
				continue
			}
			resp := handleRequest(st, root, req)
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
}

func handleRequest(st *store.Store, root string, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "gograph",
					"version": "1.0.0",
				},
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": toolsList(),
			},
		}
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: err.Error()}}
		}
		text, err := callTool(st, root, params.Name, params.Arguments)
		if err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": "erro: " + err.Error()}},
					"isError": true,
				},
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
			},
		}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "método não suportado: " + req.Method},
		}
	}
}

func toolsList() []toolDef {
	strProp := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	return []toolDef{
		{
			Name:        "search_functions",
			Description: "Busca funções indexadas no grafo por nome, pacote ou arquivo.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": strProp("Termo de busca (nome, pacote ou arquivo)")},
				"required":   []string{"query"},
			},
		},
		{
			Name:        "get_function",
			Description: "Retorna assinatura, descrição e arquivo:linha de uma função.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": strProp("Nome completo ou parcial da função")},
				"required":   []string{"name"},
			},
		},
		{
			Name:        "callers",
			Description: "Lista quem chama a função informada no grafo de chamadas.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": strProp("Nome completo ou parcial da função")},
				"required":   []string{"name"},
			},
		},
		{
			Name:        "callees",
			Description: "Lista as funções chamadas pela função informada.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": strProp("Nome completo ou parcial da função")},
				"required":   []string{"name"},
			},
		},
		{
			Name:        "package_summary",
			Description: "Retorna o resumo do pacote a partir de .gograph/ARCHITECTURE.md e funções do grafo.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"path": strProp("Caminho ou nome do pacote")},
				"required":   []string{"path"},
			},
		},
		{
			Name:        "project_summary",
			Description: "Retorna o resumo do projeto a partir de AGENTS.md / cache de contexto.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

func callTool(st *store.Store, root, name string, args map[string]any) (string, error) {
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	db := st.DB()
	switch name {
	case "search_functions":
		q := strArg("query")
		if q == "" {
			return "", fmt.Errorf("query obrigatória")
		}
		like := "%" + q + "%"
		rows, err := db.Query(`
			SELECT name, package, file, line_start, signature
			FROM functions
			WHERE external = 0 AND (name LIKE ? OR package LIKE ? OR file LIKE ?)
			ORDER BY package, file, line_start
			LIMIT 40`, like, like, like)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var fn, pkg, file, sig string
			var ls int
			if err := rows.Scan(&fn, &pkg, &file, &ls, &sig); err != nil {
				return "", err
			}
			out = append(out, fmt.Sprintf("- %s (%s:%d)\n  %s", fn, file, ls, sig))
		}
		if len(out) == 0 {
			return "Nenhuma função encontrada para: " + q, nil
		}
		return strings.Join(out, "\n"), nil

	case "get_function":
		fnName := strArg("name")
		id, fullName, sig, desc, file, ls, le, err := resolveFunc(db, fnName)
		if err != nil {
			return "", err
		}
		_ = id
		if desc == "" {
			desc = "(sem descrição)"
		}
		return fmt.Sprintf("Função: %s\nLocal: %s:%d-%d\nAssinatura: %s\nDescrição: %s", fullName, file, ls, le, sig, desc), nil

	case "callers":
		fnName := strArg("name")
		id, fullName, _, _, _, _, _, err := resolveFunc(db, fnName)
		if err != nil {
			return "", err
		}
		rows, err := db.Query(`
			SELECT f.name, f.file, f.line_start, e.kind
			FROM edges e JOIN functions f ON f.id = e.caller_id
			WHERE e.callee_id = ?
			ORDER BY f.name`, id)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n, f, k string
			var ls int
			if err := rows.Scan(&n, &f, &ls, &k); err != nil {
				return "", err
			}
			out = append(out, fmt.Sprintf("- [%s] %s (%s:%d)", k, n, f, ls))
		}
		if len(out) == 0 {
			return fmt.Sprintf("Nenhum chamador encontrado para %s.", fullName), nil
		}
		return fmt.Sprintf("Chamadores de %s:\n%s", fullName, strings.Join(out, "\n")), nil

	case "callees":
		fnName := strArg("name")
		id, fullName, _, _, _, _, _, err := resolveFunc(db, fnName)
		if err != nil {
			return "", err
		}
		rows, err := db.Query(`
			SELECT f.name, f.file, f.line_start, e.kind
			FROM edges e JOIN functions f ON f.id = e.callee_id
			WHERE e.caller_id = ?
			ORDER BY f.external, f.name`, id)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n, f, k string
			var ls int
			if err := rows.Scan(&n, &f, &ls, &k); err != nil {
				return "", err
			}
			loc := f
			if ls > 0 {
				loc = fmt.Sprintf("%s:%d", f, ls)
			} else if loc == "" {
				loc = "externo"
			}
			out = append(out, fmt.Sprintf("- [%s] %s (%s)", k, n, loc))
		}
		if len(out) == 0 {
			return fmt.Sprintf("%s não chama outras funções registradas.", fullName), nil
		}
		return fmt.Sprintf("Chamadas feitas por %s:\n%s", fullName, strings.Join(out, "\n")), nil

	case "package_summary":
		p := strArg("path")
		if p == "" {
			return "", fmt.Errorf("path obrigatório")
		}
		if sec := readArchPackageSection(root, p); sec != "" {
			return sec, nil
		}
		rows, err := db.Query(`SELECT name, signature FROM functions WHERE external = 0 AND package LIKE ? ORDER BY file, line_start LIMIT 30`, "%"+p+"%")
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n, s string
			_ = rows.Scan(&n, &s)
			out = append(out, "- "+n+": "+s)
		}
		if len(out) == 0 {
			return "Pacote não encontrado: " + p, nil
		}
		return strings.Join(out, "\n"), nil

	case "project_summary":
		if data, err := os.ReadFile(filepath.Join(root, "AGENTS.md")); err == nil {
			return string(data), nil
		}
		var mod string
		_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'module'`).Scan(&mod)
		return fmt.Sprintf("Módulo: %s (AGENTS.md ainda não gerado; rode `gograph context`).", mod), nil

	default:
		return "", fmt.Errorf("ferramenta desconhecida: %s", name)
	}
}

func resolveFunc(db *sql.DB, name string) (id int64, fullName, sig, desc, file string, ls, le int, err error) {
	if name == "" {
		err = fmt.Errorf("name obrigatório")
		return
	}
	err = db.QueryRow(`
		SELECT id, name, signature, COALESCE(description, ''), file, line_start, line_end
		FROM functions
		WHERE name = ?
		LIMIT 1`, name).Scan(&id, &fullName, &sig, &desc, &file, &ls, &le)
	if err == nil {
		return
	}
	err = db.QueryRow(`
		SELECT id, name, signature, COALESCE(description, ''), file, line_start, line_end
		FROM functions
		WHERE name LIKE ?
		ORDER BY external, length(name)
		LIMIT 1`, "%"+name+"%").Scan(&id, &fullName, &sig, &desc, &file, &ls, &le)
	if err != nil {
		err = fmt.Errorf("função não encontrada: %s", name)
	}
	return
}

func readArchPackageSection(root, pkg string) string {
	data, err := os.ReadFile(filepath.Join(root, ".gograph", "ARCHITECTURE.md"))
	if err != nil {
		return ""
	}
	sections := strings.Split(string(data), "\n## ")
	for _, s := range sections[1:] {
		firstLine := strings.SplitN(s, "\n", 2)[0]
		if strings.Contains(firstLine, pkg) {
			return "## " + strings.TrimSpace(s)
		}
	}
	return ""
}
