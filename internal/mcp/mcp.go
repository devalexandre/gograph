// Package mcp implementa um servidor Model Context Protocol (MCP) via stdio
// expondo consultas ao grafo de funções (.gograph/graph.db) e resumos gerados.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/devalexandre/gograph/internal/search"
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
	return ServeContext(context.Background(), st, root, &search.Finder{}, in, out)
}

// ServeContext executa o loop JSON-RPC 2.0 e encerra imediatamente quando ctx é cancelado.
// finder resolve search_functions.
func ServeContext(ctx context.Context, st *store.Store, root string, finder *search.Finder, in io.Reader, out io.Writer) error {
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
			resp := handleRequest(ctx, st, root, finder, req)
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
}

func handleRequest(ctx context.Context, st *store.Store, root string, finder *search.Finder, req rpcRequest) rpcResponse {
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
		text, err := callTool(ctx, st, root, finder, params.Name, params.Arguments)
		if err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{{"type": "text", "text": "error: " + err.Error()}},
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

const nameHelp = "Function name, full or just the end of it, as package.Function or package.(*Type).Method, the way it appears in the question or in other tools"

func toolsList() []toolDef {
	strProp := func(desc string) map[string]any {
		return map[string]any{"type": "string", "description": desc}
	}
	nameSchema := func() map[string]any {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": strProp(nameHelp)},
			"required":   []string{"name"},
		}
	}
	return []toolDef{
		{
			Name:        "search_functions",
			Description: "Finds project functions by what they do or by part of the name. Use it when you do not know the function name yet. Accepts a full sentence. Returns the most relevant ones, each with its description.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": strProp("What the function does, or part of its name, package or file")},
				"required":   []string{"query"},
			},
		},
		{
			Name:        "who_calls",
			Description: "Who calls function X? Lists the functions that directly CALL X (who uses X, its callers, incoming direction).",
			InputSchema: nameSchema(),
		},
		{
			Name:        "calls_made_by",
			Description: "What does function X call? Lists the functions called INSIDE the body of X (what X depends on, outgoing direction).",
			InputSchema: nameSchema(),
		},
		{
			Name:        "impact",
			Description: "What is affected if function X changes? Lists who calls X, who calls those callers and so on, level by level, in a single call.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":  strProp(nameHelp),
					"depth": map[string]any{"type": "integer", "description": "How many levels of callers to climb, from 1 to 5 (default 2)"},
				},
				"required": []string{"name"},
			},
		},
		{
			Name:        "get_function",
			Description: "Shows the signature, description and file:line of a function, without its code.",
			InputSchema: nameSchema(),
		},
		{
			Name:        "get_code",
			Description: "Shows the source code of a function. Use it only when the description is not enough.",
			InputSchema: nameSchema(),
		},
		{
			Name:        "package_summary",
			Description: "Returns a package summary from .gograph/ARCHITECTURE.md and the functions in the graph.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"path": strProp("Package path or name")},
				"required":   []string{"path"},
			},
		},
		{
			Name:        "project_summary",
			Description: "Returns the project summary from AGENTS.md.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
	}
}

func callTool(ctx context.Context, st *store.Store, root string, finder *search.Finder, name string, args map[string]any) (string, error) {
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	db := st.DB()
	switch name {
	case "search_functions":
		return toolSearch(ctx, st, finder, strArg("query"))
	case "who_calls", "callers": // callers e callees: nomes antigos, ainda aceitos
		return toolWhoCalls(db, strArg("name"))
	case "calls_made_by", "callees":
		return toolCallsMadeBy(db, strArg("name"))
	case "impact":
		depth := 2
		switch v := args["depth"].(type) {
		case float64:
			depth = int(v)
		case string: // modelos pequenos às vezes mandam o número entre aspas
			if n, err := strconv.Atoi(v); err == nil {
				depth = n
			}
		}
		return toolImpact(db, strArg("name"), depth)
	case "get_function":
		return toolGetFunction(db, root, strArg("name"), false)
	case "get_code":
		return toolGetFunction(db, root, strArg("name"), true)

	case "package_summary":
		p := strArg("path")
		if p == "" {
			return "", fmt.Errorf("path is required")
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
			return "Package not found: " + p, nil
		}
		return strings.Join(out, "\n"), nil

	case "project_summary":
		if data, err := os.ReadFile(filepath.Join(root, "AGENTS.md")); err == nil {
			return string(data), nil
		}
		var mod string
		_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'module'`).Scan(&mod)
		return fmt.Sprintf("Module: %s (AGENTS.md not generated yet; run `gograph context`).", mod), nil

	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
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
