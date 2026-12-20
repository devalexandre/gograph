package implement

import (
	"fmt"
	"go/types"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const maxCompilerInfoChars = 2000

// FixPromptEnriched monta o prompt de correção enriquecido (fix2): além do
// pedido, tentativa e erros, anexa o bloco "Informações do compilador:" com
// fatos determinísticos de go/types (limitado a 2000 caracteres).
func FixPromptEnriched(root string, task *Task, code string, errs []string) string {
	base := FixPrompt(task.Prompt, code, errs)
	info := FixCompilerInfo(root, task, errs)
	if info == "" {
		return base
	}
	return base + "\nInformações do compilador:\n" + info
}

var (
	reNoFieldOrMethod = regexp.MustCompile(`(?:type\s+([^\s)]+(?:\s*\[[^\]]+\])?)|([^\s:]+))\s+has no field or method\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reUndefined       = regexp.MustCompile(`undefined:\s*([A-Za-z_][A-Za-z0-9_]*)`)
	reInCallTo        = regexp.MustCompile(`in call to\s+([^\s,()]+(?:\([^)]*\))?(?:\.[A-Za-z_][A-Za-z0-9_]*)?)`)
	reCannotUseAs     = regexp.MustCompile(`cannot use .*?\((?:value of )?type\s+([^)]+)\)\s+as\s+(.+?)(?:\s+value|\s+in\s+|\s*$)`)
	reDoesNotImpl     = regexp.MustCompile(`([^\s]+)\s+does not implement\s+([^\s(]+)`)
	reMismatchedTypes = regexp.MustCompile(`mismatched types\s+([^\s]+)\s+and\s+([^\s]+)`)
	reCannotConvert   = regexp.MustCompile(`cannot convert .*?\((?:value of )?type\s+([^)]+)\)\s+to type\s+([^\s)]+)`)
	reCannotAssign    = regexp.MustCompile(`cannot assign\s+([^\s]+)\s+to\s+([^\s(]+)`)
)

// FixCompilerInfo extrai informações determinísticas de go/types para os erros
// de compilação de uma tarefa, limitado a 2000 caracteres.
func FixCompilerInfo(root string, task *Task, errs []string) string {
	if root == "" || task == nil || len(errs) == 0 {
		return ""
	}
	mc := loadModCtx(root)
	if mc == nil || len(mc.pkgs) == 0 {
		return ""
	}
	curPkg := findTaskPackage(mc, task)

	var sections []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		sections = append(sections, s)
	}

	for _, e := range errs {
		msg := stripErrPrefix(e)
		switch {
		case strings.Contains(msg, "has no field or method"):
			if m := reNoFieldOrMethod.FindStringSubmatch(msg); m != nil {
				typeName := strings.TrimSpace(m[1])
				if typeName == "" {
					typeName = strings.TrimSpace(m[2])
				}
				member := m[3]
				add(describeNoFieldOrMethod(mc, curPkg, typeName, member))
			}

		case strings.Contains(msg, "undefined:"):
			if m := reUndefined.FindStringSubmatch(msg); m != nil {
				sym := m[1]
				if stdlib[sym] == "" && !knownPkgNames[sym] {
					add(describeUndefined(mc, curPkg, sym))
				}
			}

		case strings.Contains(msg, "too many arguments") ||
			strings.Contains(msg, "not enough arguments") ||
			strings.Contains(msg, "wrong number of") ||
			strings.Contains(msg, "too many return values") ||
			strings.Contains(msg, "not enough return values") ||
			strings.Contains(msg, "assignment mismatch:"):
			if m := reInCallTo.FindStringSubmatch(msg); m != nil {
				add(describeCallSignature(mc, curPkg, m[1]))
			}
			if strings.Contains(msg, "return") {
				add(describeTargetFuncSignature(curPkg, task))
			}

		case strings.Contains(msg, "cannot use ") ||
			strings.Contains(msg, "does not implement") ||
			strings.Contains(msg, "mismatched types") ||
			strings.Contains(msg, "cannot convert ") ||
			strings.Contains(msg, "cannot assign "):
			typeA, typeB := extractIncompatibleTypes(msg)
			if typeA != "" && typeB != "" {
				add(describeIncompatibleTypes(mc, curPkg, typeA, typeB))
			}
		}
	}

	if len(sections) == 0 {
		return ""
	}
	out := strings.Join(sections, "\n\n")
	return truncateChars(out, maxCompilerInfoChars)
}

func stripErrPrefix(e string) string {
	msg := e
	if idx := strings.Index(msg, ": "); idx >= 0 && (strings.HasPrefix(msg, "linha ") || strings.HasPrefix(msg, "em ") || strings.HasPrefix(msg, "fora da função: ")) {
		msg = msg[idx+2:]
	}
	return msg
}

func findTaskPackage(mc *modCtx, task *Task) *packages.Package {
	if task.path != "" {
		if abs, err := filepath.Abs(task.path); err == nil {
			if pf, ok := mc.byFile[abs]; ok && pf.pkg != nil {
				return pf.pkg
			}
		}
	}
	return nil
}

func describeNoFieldOrMethod(mc *modCtx, curPkg *packages.Package, typeName, missing string) string {
	typ := resolveTypeByName(mc, curPkg, typeName)
	if typ == nil {
		return ""
	}
	type memberInfo struct {
		name string
		desc string
		dist int
	}
	var members []memberInfo
	seen := map[string]bool{}

	// Campos do struct (incluindo campos embutidos no primeiro nível).
	collectFields := func(t types.Type) {
		st := derefStruct(t)
		if st == nil {
			return
		}
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			if seen[f.Name()] {
				continue
			}
			seen[f.Name()] = true
			tstr := types.TypeString(f.Type(), shortQualifier(curPkg))
			members = append(members, memberInfo{
				name: f.Name(),
				desc: fmt.Sprintf("%s %s", f.Name(), tstr),
				dist: levenshteinFold(f.Name(), missing),
			})
		}
	}
	collectFields(typ)

	// Métodos (valor e ponteiro).
	for _, ms := range []*types.MethodSet{types.NewMethodSet(typ), types.NewMethodSet(types.NewPointer(typ))} {
		for i := 0; i < ms.Len(); i++ {
			fn := ms.At(i).Obj().(*types.Func)
			if seen[fn.Name()] {
				continue
			}
			seen[fn.Name()] = true
			sig := types.TypeString(fn.Type(), shortQualifier(curPkg))
			members = append(members, memberInfo{
				name: fn.Name(),
				desc: fmt.Sprintf("%s%s", fn.Name(), strings.TrimPrefix(sig, "func")),
				dist: levenshteinFold(fn.Name(), missing),
			})
		}
	}
	if len(members) == 0 {
		return ""
	}

	// Top 3 sugestões mais próximas por distância de edição (case-insensitive).
	byDist := make([]memberInfo, len(members))
	copy(byDist, members)
	sort.Slice(byDist, func(i, j int) bool {
		if byDist[i].dist != byDist[j].dist {
			return byDist[i].dist < byDist[j].dist
		}
		return byDist[i].name < byDist[j].name
	})

	var b strings.Builder
	fmt.Fprintf(&b, "Tipo %s (buscado: %s):\n", typeName, missing)
	b.WriteString("  Sugestões próximas:\n")
	for i := 0; i < len(byDist) && i < 3; i++ {
		fmt.Fprintf(&b, "    - %s\n", byDist[i].desc)
	}
	b.WriteString("  Campos e métodos disponíveis:\n")
	for i, m := range members {
		if i >= 25 {
			fmt.Fprintf(&b, "    ... (+%d)\n", len(members)-i)
			break
		}
		fmt.Fprintf(&b, "    - %s\n", m.desc)
	}
	return b.String()
}

func describeUndefined(mc *modCtx, curPkg *packages.Package, sym string) string {
	type cand struct {
		name string
		desc string
		dist int
		same bool
	}
	var cands []cand
	seen := map[string]bool{}

	scanPkg := func(p *packages.Package, samePkg bool) {
		if p == nil || p.Types == nil || p.Types.Scope() == nil {
			return
		}
		sc := p.Types.Scope()
		for _, name := range sc.Names() {
			obj := sc.Lookup(name)
			if !samePkg && !obj.Exported() {
				continue
			}
			key := p.PkgPath + "." + name
			if seen[key] {
				continue
			}
			seen[key] = true
			desc := formatObjectDecl(p, curPkg, obj)
			if desc == "" {
				continue
			}
			cands = append(cands, cand{
				name: name,
				desc: desc,
				dist: levenshteinFold(name, sym),
				same: samePkg,
			})
		}
	}

	if curPkg != nil {
		scanPkg(curPkg, true)
	}
	for _, p := range mc.pkgs {
		if p != curPkg {
			scanPkg(p, false)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		if cands[i].same != cands[j].same {
			return cands[i].same
		}
		return cands[i].name < cands[j].name
	})

	var b strings.Builder
	fmt.Fprintf(&b, "Declarações parecidas com %q no projeto:\n", sym)
	for i := 0; i < len(cands) && i < 3; i++ {
		fmt.Fprintf(&b, "  - %s\n", cands[i].desc)
	}
	return b.String()
}

func describeCallSignature(mc *modCtx, curPkg *packages.Package, callee string) string {
	callee = strings.TrimSpace(callee)
	if callee == "" {
		return ""
	}
	// Caso 1: nome simples no pacote atual.
	if !strings.Contains(callee, ".") {
		if curPkg != nil && curPkg.Types != nil {
			if obj := curPkg.Types.Scope().Lookup(callee); obj != nil {
				return fmt.Sprintf("Assinatura de %s: %s", callee, formatObjectDecl(curPkg, curPkg, obj))
			}
		}
		return ""
	}
	// Caso 2: pkg.Func ou expr.Method.
	parts := strings.Split(callee, ".")
	last := parts[len(parts)-1]
	prefix := strings.Join(parts[:len(parts)-1], ".")

	// Tenta resolver como pacote importado.
	if curPkg != nil {
		for impPath, impPkg := range curPkg.Imports {
			if impPkg.Name == prefix || filepath.Base(impPath) == prefix {
				if impPkg.Types != nil && impPkg.Types.Scope() != nil {
					if obj := impPkg.Types.Scope().Lookup(last); obj != nil {
						return fmt.Sprintf("Assinatura de %s: %s", callee, formatObjectDecl(impPkg, curPkg, obj))
					}
				}
			}
		}
	}

	// Tenta encontrar método com esse nome nos tipos do pacote atual ou do módulo.
	var matches []string
	seen := map[string]bool{}
	scanMethods := func(p *packages.Package) {
		if p == nil || p.Types == nil || p.Types.Scope() == nil {
			return
		}
		sc := p.Types.Scope()
		for _, name := range sc.Names() {
			tn, ok := sc.Lookup(name).(*types.TypeName)
			if !ok {
				continue
			}
			for _, ms := range []*types.MethodSet{types.NewMethodSet(tn.Type()), types.NewMethodSet(types.NewPointer(tn.Type()))} {
				for i := 0; i < ms.Len(); i++ {
					fn := ms.At(i).Obj().(*types.Func)
					if fn.Name() == last {
						sig := fmt.Sprintf("func (%s) %s%s", tn.Name(), fn.Name(), strings.TrimPrefix(types.TypeString(fn.Type(), shortQualifier(curPkg)), "func"))
						if !seen[sig] {
							seen[sig] = true
							matches = append(matches, sig)
						}
					}
				}
			}
		}
	}
	scanMethods(curPkg)
	if len(matches) == 0 {
		for _, p := range mc.pkgs {
			scanMethods(p)
			if len(matches) >= 3 {
				break
			}
		}
	}
	if len(matches) == 0 {
		return ""
	}
	if len(matches) > 3 {
		matches = matches[:3]
	}
	return fmt.Sprintf("Assinatura(s) para %s:\n  - %s", callee, strings.Join(matches, "\n  - "))
}

func describeTargetFuncSignature(curPkg *packages.Package, task *Task) string {
	if curPkg == nil || curPkg.Types == nil || curPkg.Types.Scope() == nil {
		return ""
	}
	name := task.Func.Name
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		name = name[dot+1:]
	}
	if obj := curPkg.Types.Scope().Lookup(name); obj != nil {
		return fmt.Sprintf("Assinatura esperada da função %s: %s", task.Func.Name, formatObjectDecl(curPkg, curPkg, obj))
	}
	return ""
}

func extractIncompatibleTypes(msg string) (string, string) {
	for _, re := range []*regexp.Regexp{reCannotUseAs, reDoesNotImpl, reMismatchedTypes, reCannotConvert, reCannotAssign} {
		if m := re.FindStringSubmatch(msg); m != nil {
			return strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
		}
	}
	return "", ""
}

func describeIncompatibleTypes(mc *modCtx, curPkg *packages.Package, typeA, typeB string) string {
	tA := resolveTypeByName(mc, curPkg, typeA)
	tB := resolveTypeByName(mc, curPkg, typeB)

	var b strings.Builder
	fmt.Fprintf(&b, "Tipos incompatíveis: %s vs %s\n", typeA, typeB)
	if defA := formatTypeDef(mc, curPkg, typeA, tA); defA != "" {
		b.WriteString("  " + defA + "\n")
	}
	if defB := formatTypeDef(mc, curPkg, typeB, tB); defB != "" {
		b.WriteString("  " + defB + "\n")
	}
	if tA != nil && tB != nil {
		if iface, ok := tB.Underlying().(*types.Interface); ok {
			if m, wrongType := types.MissingMethod(tA, iface, true); m != nil {
				reason := "faltando"
				if wrongType {
					reason = "assinatura incompatível"
				}
				fmt.Fprintf(&b, "  Método %s para interface %s: %s%s\n",
					reason, typeB, m.Name(), strings.TrimPrefix(types.TypeString(m.Type(), shortQualifier(curPkg)), "func"))
			}
		}
	}
	if b.Len() <= len(fmt.Sprintf("Tipos incompatíveis: %s vs %s\n", typeA, typeB)) {
		return ""
	}
	return b.String()
}

func formatTypeDef(mc *modCtx, curPkg *packages.Package, name string, t types.Type) string {
	clean := strings.TrimLeft(name, "*")
	pkgPath := ""
	short := clean
	if idx := strings.LastIndex(clean, "."); idx >= 0 {
		short = clean[idx+1:]
		pkgPart := clean[:idx]
		if p := findPkgByNameOrPath(mc, curPkg, pkgPart); p != nil {
			pkgPath = p.PkgPath
		}
	} else if curPkg != nil {
		pkgPath = curPkg.PkgPath
	}
	if pkgPath != "" {
		if de, ok := mc.typeMap[pkgPath][short]; ok && de.text != "" {
			return strings.ReplaceAll(truncateChars(de.text, 500), "\n", "\n  ")
		}
	}
	if t == nil {
		return ""
	}
	return fmt.Sprintf("type %s %s", name, types.TypeString(t.Underlying(), shortQualifier(curPkg)))
}

func resolveTypeByName(mc *modCtx, curPkg *packages.Package, raw string) types.Type {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "*") {
		if inner := resolveTypeByName(mc, curPkg, raw[1:]); inner != nil {
			return types.NewPointer(inner)
		}
		return nil
	}
	if strings.HasPrefix(raw, "[]") {
		if elem := resolveTypeByName(mc, curPkg, raw[2:]); elem != nil {
			return types.NewSlice(elem)
		}
		return nil
	}
	// Strip generic type arguments for lookup (e.g. Foo[int] -> Foo).
	if br := strings.IndexByte(raw, '['); br >= 0 {
		raw = raw[:br]
	}
	if obj := types.Universe.Lookup(raw); obj != nil {
		return obj.Type()
	}
	if !strings.Contains(raw, ".") {
		if curPkg != nil && curPkg.Types != nil && curPkg.Types.Scope() != nil {
			if obj := curPkg.Types.Scope().Lookup(raw); obj != nil {
				return obj.Type()
			}
		}
		for _, p := range mc.pkgs {
			if p.Types != nil && p.Types.Scope() != nil {
				if obj := p.Types.Scope().Lookup(raw); obj != nil {
					if _, isType := obj.(*types.TypeName); isType {
						return obj.Type()
					}
				}
			}
		}
		return nil
	}
	dot := strings.LastIndex(raw, ".")
	pkgPart, sym := raw[:dot], raw[dot+1:]
	if p := findPkgByNameOrPath(mc, curPkg, pkgPart); p != nil && p.Types != nil && p.Types.Scope() != nil {
		if obj := p.Types.Scope().Lookup(sym); obj != nil {
			return obj.Type()
		}
	}
	return nil
}

func findPkgByNameOrPath(mc *modCtx, curPkg *packages.Package, pkgPart string) *packages.Package {
	if p, ok := mc.pkgsByPath[pkgPart]; ok {
		return p
	}
	if curPkg != nil {
		if p, ok := curPkg.Imports[pkgPart]; ok {
			return p
		}
		for impPath, p := range curPkg.Imports {
			if p.Name == pkgPart || filepath.Base(impPath) == pkgPart {
				return p
			}
		}
	}
	for _, p := range mc.pkgs {
		if p.Name == pkgPart || filepath.Base(p.PkgPath) == pkgPart {
			return p
		}
	}
	return nil
}

func derefStruct(t types.Type) *types.Struct {
	for {
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
			continue
		}
		break
	}
	st, _ := t.Underlying().(*types.Struct)
	return st
}

func formatObjectDecl(owner, curPkg *packages.Package, obj types.Object) string {
	prefix := ""
	if owner != nil && curPkg != nil && owner.PkgPath != curPkg.PkgPath {
		prefix = owner.Name + "."
	}
	qual := shortQualifier(curPkg)
	switch o := obj.(type) {
	case *types.Func:
		return fmt.Sprintf("func %s%s%s", prefix, o.Name(), strings.TrimPrefix(types.TypeString(o.Type(), qual), "func"))
	case *types.TypeName:
		return fmt.Sprintf("type %s%s %s", prefix, o.Name(), types.TypeString(o.Type().Underlying(), qual))
	case *types.Var:
		return fmt.Sprintf("var %s%s %s", prefix, o.Name(), types.TypeString(o.Type(), qual))
	case *types.Const:
		return fmt.Sprintf("const %s%s %s", prefix, o.Name(), types.TypeString(o.Type(), qual))
	default:
		return ""
	}
}

func shortQualifier(curPkg *packages.Package) types.Qualifier {
	return func(p *types.Package) string {
		if p == nil || (curPkg != nil && p.Path() == curPkg.PkgPath) {
			return ""
		}
		return p.Name()
	}
}

func levenshteinFold(a, b string) int {
	ra := []rune(strings.ToLower(a))
	rb := []rune(strings.ToLower(b))
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, ca := range ra {
		curr[0] = i + 1
		for j, cb := range rb {
			cost := 1
			if ca == cb {
				cost = 0
			}
			del := prev[j+1] + 1
			ins := curr[j] + 1
			sub := prev[j] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j+1] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func truncateChars(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	cut := s[:maxChars]
	if nl := strings.LastIndexByte(cut, '\n'); nl > maxChars/2 {
		cut = cut[:nl]
	}
	return cut
}
