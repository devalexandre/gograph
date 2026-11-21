package server

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"sync"

	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

var (
	draculaCSSOnce sync.Once
	draculaCSSBody string
)

// DraculaCSS gera (uma única vez) o CSS do Chroma para o tema Dracula com
// ajustes de fonte monoespaçada, números de linha não selecionáveis e cores oficiais.
func DraculaCSS() string {
	draculaCSSOnce.Do(func() {
		style := styles.Get("dracula")
		if style == nil {
			style = styles.Fallback
		}
		fmttr := chromahtml.New(chromahtml.WithClasses(true))
		var buf bytes.Buffer
		_ = fmttr.WriteCSS(&buf, style)
		extra := `
.chroma { background-color: #282A36 !important; color: #F8F8F2 !important; font-family: "JetBrains Mono", "Fira Code", ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; line-height: 1.5; margin: 0; }
.chroma table.lntable { border-spacing: 0; padding: 0; margin: 0; border: 0; width: 100%; }
.chroma .lntd:first-child { user-select: none; -webkit-user-select: none; -moz-user-select: none; width: 1%; padding-right: 14px; color: #6272A4; text-align: right; vertical-align: top; border-right: 1px solid #44475A; }
.chroma .lntd:last-child { padding-left: 14px; vertical-align: top; }
.chroma .lnt, .chroma .ln { user-select: none; -webkit-user-select: none; color: #6272A4; }
.chroma .c, .chroma .c1, .chroma .cm { color: #6272A4 !important; }
.chroma .line { display: block; padding: 0 6px; border-radius: 3px; }
.chroma .line:hover { background-color: #44475A; }
.chroma .line.gg-hl-line { background-color: #44475A !important; }
.chroma .gg-call-link { text-decoration: underline dotted #8BE9FD; cursor: pointer; }
`
		draculaCSSBody = buf.String() + extra
	})
	return draculaCSSBody
}

// HighlightGo destaca código Go usando Chroma v2 com classes CSS (tema Dracula).
func HighlightGo(code string, baseLine int, withLines bool) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", nil
	}
	lexer := lexers.Get("go")
	if lexer == nil {
		lexer = lexers.Fallback
	}
	style := styles.Get("dracula")
	if style == nil {
		style = styles.Fallback
	}
	opts := []chromahtml.Option{
		chromahtml.WithClasses(true),
		chromahtml.PreventSurroundingPre(false),
	}
	if withLines {
		if baseLine < 1 {
			baseLine = 1
		}
		opts = append(opts,
			chromahtml.WithLineNumbers(true),
			chromahtml.BaseLineNumber(baseLine),
			chromahtml.LineNumbersInTable(true),
		)
	}
	fmttr := chromahtml.New(opts...)
	it, err := lexer.Tokenise(nil, code)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := fmttr.Format(&buf, style, it); err != nil {
		return "", err
	}
	return buf.String(), nil
}

type CallSite struct {
	Line       int    `json:"line"`
	ColStart   int    `json:"colStart"`
	ColEnd     int    `json:"colEnd"`
	TargetID   int64  `json:"targetId"`
	TargetName string `json:"targetName"`
	Ident      string `json:"ident"`
}

func extractCallSites(absFile string, lineStart, lineEnd int, calls []Ref) []CallSite {
	if absFile == "" || len(calls) == 0 {
		return nil
	}
	byShort := map[string]Ref{}
	for _, c := range calls {
		short := c.Name
		if idx := strings.LastIndexByte(short, '.'); idx >= 0 {
			short = short[idx+1:]
		}
		if idx := strings.LastIndexByte(short, ')'); idx >= 0 {
			short = strings.TrimPrefix(short[idx+1:], ".")
		}
		if short != "" {
			byShort[short] = c
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, absFile, nil, 0)
	if err != nil {
		return nil
	}
	var sites []CallSite
	ast.Inspect(file, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pos := fset.Position(ce.Pos())
		if pos.Line < lineStart || pos.Line > lineEnd {
			return true
		}
		var ident string
		var idPos token.Pos
		switch fn := ce.Fun.(type) {
		case *ast.Ident:
			ident = fn.Name
			idPos = fn.Pos()
		case *ast.SelectorExpr:
			ident = fn.Sel.Name
			idPos = fn.Sel.Pos()
		}
		if ident == "" {
			return true
		}
		if target, ok := byShort[ident]; ok {
			p := fset.Position(idPos)
			sites = append(sites, CallSite{
				Line:       p.Line,
				ColStart:   p.Column,
				ColEnd:     p.Column + len(ident),
				TargetID:   target.ID,
				TargetName: target.Name,
				Ident:      ident,
			})
		}
		return true
	})
	return sites
}
