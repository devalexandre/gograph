package server

import (
	"strings"
	"testing"
)

func TestHighlightGoDraculaAndLineNumbers(t *testing.T) {
	code := "func runDescribe(args []string) error {\n\treturn nil\n}"
	htmlOut, err := HighlightGo(code, 205, true)
	if err != nil {
		t.Fatalf("HighlightGo falhou: %v", err)
	}
	for _, want := range []string{`class="chroma"`, `class="lntable"`, `class="lnt"`, "205", "206", "207"} {
		if !strings.Contains(htmlOut, want) {
			t.Fatalf("HTML destacado não contém %q:\n%s", want, htmlOut)
		}
	}
	css := DraculaCSS()
	for _, want := range []string{"#282A36", "#F8F8F2", "#44475A", "#6272A4", "user-select: none"} {
		if !strings.Contains(css, want) {
			t.Fatalf("DraculaCSS não contém %q", want)
		}
	}
}
