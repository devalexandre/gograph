"""Mede se um modelo sabe navegar um projeto Go com as ferramentas do gograph.

Uso:
  python3 bench/navegar.py perguntas --corpus DIR --out medicao/navegacao.json
  python3 bench/navegar.py medir --corpus DIR --model M [--limit N]
  python3 bench/navegar.py recorrigir RESULTADO.jsonl...
  python3 bench/navegar.py comparar BASE.jsonl CANDIDATO.jsonl

As perguntas e o gabarito saem do grafo, sem modelo nenhum, sempre iguais para
o mesmo índice. O modelo só vê as ferramentas do `gograph mcp` de verdade.
Os repositórios daqui são os de teste: nunca podem entrar no treino.
"""

import argparse, collections, functools, hashlib, json, os, re, shutil, sqlite3, subprocess, sys, tempfile, time, urllib.request

REPOS = ["gorilla__mux", "charmbracelet__bubbletea", "FiloSottile__mkcert",
         "docker__compose", "qax-os__excelize", "nektos__act"]
# Usados só no veredito final (medicao/navegacao-final.json): também não podem
# entrar no treino, nem servir para ajustar ferramentas ou prompts.
REPOS_FINAL = ["uber-go__zap", "caddyserver__caddy", "valyala__fasthttp", "jesseduffield__lazydocker",
               "micro-editor__micro", "pranshuparmar__witr", "nsqio__nsq"]
MAX_PASSOS = 8        # rodadas de ferramenta antes de exigir a resposta
MAX_SAIDA = 6000      # caracteres de cada saída de ferramenta
SISTEMA = {
    "pt": (
        "Você responde perguntas sobre um projeto Go usando as ferramentas do gograph, que consultam o grafo de "
        "chamadas do projeto. Consulte as ferramentas; não responda de memória. Quando tiver a resposta, pare de "
        "chamar ferramentas e termine com uma linha 'RESPOSTA:' seguida dos nomes completos das funções, um por "
        "linha, exatamente como as ferramentas mostram. Se não houver nenhuma, ou se a função perguntada não "
        "existir no projeto, escreva 'RESPOSTA: nenhuma'."
    ),
    "en": (
        "You answer questions about a Go project using the gograph tools, which query the project's call graph. "
        "Use the tools; do not answer from memory. Once you have the answer, stop calling tools and finish with a "
        "line 'ANSWER:' followed by the full function names, one per line, exactly as the tools show them. If there "
        "are none, or if the function asked about does not exist in the project, write 'ANSWER: none'."
    ),
}
TEXTOS = {
    "pt": {
        "chamadores": "Quais funções chamam diretamente {}?",
        "chamadas": "Quais funções do próprio projeto são chamadas diretamente por {}? Ignore stdlib e dependências.",
        "impacto": "Se eu mudar {}, quais funções são afetadas em até dois níveis (quem a chama e quem chama esses chamadores)?",
        "localizar": "Qual função do projeto faz isto: \"{}\"",
    },
    "en": {
        "chamadores": "Which functions directly call {}?",
        "chamadas": "Which functions of the project itself are directly called by {}? Ignore the standard library and dependencies.",
        "impacto": "If I change {}, which functions are affected within two levels (its callers and the callers of those)?",
        "localizar": "Which project function does this: \"{}\"",
    },
}


def curto(nome, pacote):
    base = pacote.rsplit("/", 1)[-1]
    return base + nome[len(pacote):] if nome.startswith(pacote) else nome


def perguntas_do_repo(corpus, repo, lang="pt"):
    textos = TEXTOS[lang]
    db = sqlite3.connect(f"file:{os.path.join(corpus, 'db', repo + '.db')}?mode=ro", uri=True)
    funcs = {i: dict(nome=n, pkg=p, file=f, desc=d, ext=e) for i, n, p, f, d, e in db.execute(
        "SELECT id, name, package, file, COALESCE(description,''), external FROM functions")}
    sai, entra = collections.defaultdict(set), collections.defaultdict(set)
    for a, b in db.execute("SELECT caller_id, callee_id FROM edges"):
        if a != b:
            sai[a].add(b)
            entra[b].add(a)
    simples = collections.Counter(re.split(r"[./)]", f["nome"])[-1] for f in funcs.values())

    def serve(f):
        # Só funções com nome curto único no projeto: senão a pergunta é ambígua.
        ult = re.split(r"[./)]", f["nome"])[-1]
        return not f["ext"] and "$" not in f["nome"] and "#" not in f["nome"] and len(ult) > 3 \
            and simples[ult] == 1 and not f["file"].endswith("_test.go")

    alvos = sorted((i for i, f in funcs.items() if serve(f)),
                   key=lambda i: hashlib.sha256((repo + funcs[i]["nome"]).encode()).hexdigest())
    usados = set()

    def escolher(cond, n):
        out = [i for i in alvos if i not in usados and cond(i)][:n]
        usados.update(out)
        return out

    nomes = lambda ids: sorted(funcs[i]["nome"] for i in ids)
    qs = []

    def add(tipo, texto, gabarito):
        qs.append(dict(id=f"{repo}-{tipo}-{len(qs)}", repo=repo, tipo=tipo, lang=lang, pergunta=texto, gabarito=gabarito))

    for i in escolher(lambda i: 1 <= len(entra[i]) <= 6, 2):
        add("chamadores", textos["chamadores"].format(curto(funcs[i]["nome"], funcs[i]["pkg"])), nomes(entra[i]))
    for i in escolher(lambda i: 1 <= len([c for c in sai[i] if not funcs[c]["ext"]]) <= 6, 2):
        add("chamadas", textos["chamadas"].format(curto(funcs[i]["nome"], funcs[i]["pkg"])),
            nomes(c for c in sai[i] if not funcs[c]["ext"]))

    def impacto(i):
        um = set(entra[i])
        return (um | {c for u in um for c in entra[u]}) - {i}

    for i in escolher(lambda i: entra[i] and len(impacto(i)) > len(entra[i]) and len(impacto(i)) <= 8, 2):
        add("impacto", textos["impacto"].format(curto(funcs[i]["nome"], funcs[i]["pkg"])), nomes(impacto(i)))

    def proposito(i):
        try:
            return json.loads(funcs[i]["desc"]).get("purpose", "")
        except ValueError:
            return ""

    for i in escolher(lambda i: len(proposito(i)) > 40, 2):
        add("localizar", textos["localizar"].format(proposito(i)), nomes([i]))
    falso = {"gorilla__mux": "mux.RevalidateTenantQuota", "docker__compose": "compose.RevalidateTenantQuota"}.get(repo)
    if falso:
        add("inexistente", textos["chamadores"].format(falso), [])
    return qs


class MCP:
    """Cliente mínimo do `gograph mcp` por stdio, sobre uma cópia do índice."""

    def __init__(self, binario, corpus, repo, extras=()):
        self.tmp = tempfile.mkdtemp(prefix="gograph-nav-")
        db = os.path.join(self.tmp, "g.db")
        origem = sqlite3.connect(f"file:{os.path.join(corpus, 'db', repo + '.db')}?mode=ro", uri=True)
        destino = sqlite3.connect(db)
        origem.backup(destino)
        destino.close()
        self.p = subprocess.Popen([binario, "mcp", "-watch=false", "-dir", self.tmp, "-db", db, *extras],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, encoding="utf-8")
        self.n = 0
        self.chamar_rpc("initialize", {})
        self.tools = self.chamar_rpc("tools/list", {})["result"]["tools"]

    def chamar_rpc(self, metodo, params):
        self.n += 1
        self.p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": self.n, "method": metodo, "params": params}) + "\n")
        self.p.stdin.flush()
        linha = self.p.stdout.readline()
        if not linha:
            raise RuntimeError("gograph mcp encerrou")
        return json.loads(linha)

    def usar(self, nome, args):
        r = self.chamar_rpc("tools/call", {"name": nome, "arguments": args})
        if "error" in r:
            return "erro: " + r["error"]["message"], True
        texto = r["result"]["content"][0]["text"]
        if len(texto) > MAX_SAIDA:
            texto = texto[:MAX_SAIDA] + "\n(saída cortada)"
        return texto, bool(r["result"].get("isError"))

    def fechar(self):
        self.p.stdin.close()
        try:
            self.p.wait(5)
        except subprocess.TimeoutExpired:
            self.p.kill()
        shutil.rmtree(self.tmp, ignore_errors=True)


@functools.cache
def pensa(host, modelo):
    """Se o modelo tem modo de pensamento. Vem do Ollama, não do nome: um modelo
    treinado a partir do qwen3.5 pode se chamar como quiser."""
    req = urllib.request.Request(host + "/api/show", json.dumps({"model": modelo}).encode(), {"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=60) as r:
        return "thinking" in json.load(r).get("capabilities", [])


def conversar(host, modelo, msgs, tools):
    corpo = {"model": modelo, "messages": msgs, "stream": False, "tools": tools,
             "options": {"temperature": 0, "seed": 42, "num_ctx": 12288, "num_predict": 1200}}
    # Todos os modelos respondem sem pensar, como no treino.
    if pensa(host, modelo):
        corpo["think"] = False
    req = urllib.request.Request(host + "/api/chat", json.dumps(corpo).encode(), {"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=900) as r:
        return json.load(r)


def normalizar(nome):
    # Aceita pkg.(*T).M, pkg.T.M e o caminho completo: o que importa é a função.
    nome = re.sub(r"^[\s\-*`\d.)]*(\[\w+\]\s*)?", "", nome).strip().strip("`")
    # O que vem depois do nome só pode ser anotação copiada da ferramenta:
    # [static], (arquivo:linha), ": descrição". Texto corrido não é nome.
    nome = re.sub(r"`?:?\s+[\[(:–-].*$|:\s.*$", "", nome).strip("`,;:. ")
    return re.sub(r"\(\*?(\w+)\)", r"\1", nome).rsplit("/", 1)[-1]


def extrair(texto):
    """Nomes depois da última linha RESPOSTA: ou ANSWER:, ou None se o formato não veio."""
    partes = re.split(r"(?:RESPOSTA|ANSWER)\**\s*:\**", texto, flags=re.I)
    if len(partes) < 2:
        return None
    nomes = set()
    for pedaco in re.split(r"[\n]|,\s+", partes[-1]):
        n = normalizar(pedaco)
        if n and n.lower() not in ("nenhuma", "nenhum", "none") and "." in n and " " not in n:
            nomes.add(n)
    return nomes


def corrigir(texto, gabarito):
    """Compara o texto final do modelo com o gabarito."""
    dados = extrair(texto)
    ouro = {normalizar(n) for n in gabarito}
    achou = dados or set()
    certos = len(achou & ouro)
    prec = certos / len(achou) if achou else float(not ouro)
    rec = certos / len(ouro) if ouro else float(not achou)
    return dict(gabarito=sorted(ouro), resposta=sorted(achou), formato=dados is not None,
                certo=dados is not None and achou == ouro,
                f1=0.0 if dados is None or prec + rec == 0 else 2 * prec * rec / (prec + rec))


def responder(mcp, tools, host, modelo, q):
    validas = {t["name"] for t in mcp.tools}
    msgs = [{"role": "system", "content": SISTEMA[q.get("lang", "pt")]}, {"role": "user", "content": q["pergunta"]}]
    passos, invalidas, texto = [], 0, ""
    for rodada in range(MAX_PASSOS + 1):
        # Na última rodada as ferramentas somem: o modelo tem de responder.
        r = conversar(host, modelo, msgs, tools if rodada < MAX_PASSOS else [])
        m = r["message"]
        msgs.append(m)
        chamadas = m.get("tool_calls") or []
        if not chamadas:
            texto = m.get("content", "")
            break
        for c in chamadas:
            nome, args = c["function"]["name"], c["function"].get("arguments") or {}
            saida, erro = mcp.usar(nome, args) if nome in validas and isinstance(args, dict) \
                else (f"erro: ferramenta desconhecida: {nome}", True)
            invalidas += nome not in validas
            passos.append(dict(ferramenta=nome, args=args, erro=erro))
            msgs.append({"role": "tool", "tool_name": nome, "content": saida})
    return dict(id=q["id"], tipo=q["tipo"], pergunta=q["pergunta"], **corrigir(texto, q["gabarito"]),
                chamadas=len(passos), invalidas=invalidas, passos=passos, texto=texto)


def resumo(rs):
    tipos = collections.defaultdict(list)
    for r in rs:
        tipos[r["tipo"]].append(r)
    linha = lambda n, x: print(f"{n:12} {sum(r['certo'] for r in x):3}/{len(x):<3} certas  F1 {sum(r['f1'] for r in x)/len(x):.2f}  "
                               f"{sum(r['chamadas'] for r in x)/len(x):.1f} chamadas  {sum(r['formato'] for r in x)} no formato")
    for t in sorted(tipos):
        linha(t, tipos[t])
    linha("TOTAL", rs)


def ler(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(l) for l in f if l.strip()]


def medir(a):
    qs = json.load(open(a.perguntas, encoding="utf-8"))
    if a.limit:
        qs = qs[:: max(1, len(qs) // a.limit)][: a.limit]
    out = a.out or f"bench/nav-{re.sub(r'[^\w.-]', '_', a.model)}.jsonl"
    feitos = {r["id"]: r for r in ler(out)} if os.path.exists(out) else {}
    for repo in dict.fromkeys(q["repo"] for q in qs):
        faltam = [q for q in qs if q["repo"] == repo and q["id"] not in feitos]
        if not faltam:
            continue
        mcp = MCP(a.bin, a.corpus, repo, a.mcp_args.split())
        tools = [{"type": "function", "function": {"name": t["name"], "description": t["description"],
                                                    "parameters": t["inputSchema"]}} for t in mcp.tools]
        try:
            for q in faltam:
                ini = time.time()
                r = responder(mcp, tools, a.host, a.model, q)
                r.update(modelo=a.model, segundos=round(time.time() - ini, 1))
                feitos[r["id"]] = r
                with open(out, "a", encoding="utf-8") as f:
                    f.write(json.dumps(r, ensure_ascii=False) + "\n")
                print(f"{'certo ' if r['certo'] else 'ERRADO'} {r['segundos']:6}s {r['chamadas']} chamadas  {r['id']}", flush=True)
        finally:
            mcp.fechar()
    print(f"\n{a.model} -> {out}")
    resumo([feitos[q["id"]] for q in qs if q["id"] in feitos])


def recorrigir(a):
    """Refaz a correção a partir dos textos gravados, sem chamar o modelo."""
    for path in a.arquivos:
        rs = ler(path)
        antes = sum(r["certo"] for r in rs)
        for r in rs:
            r.update(corrigir(r["texto"], r["gabarito"]))
        with open(path, "w", encoding="utf-8") as f:
            f.writelines(json.dumps(r, ensure_ascii=False) + "\n" for r in rs)
        print(f"{os.path.basename(path)}: {antes} -> {sum(r['certo'] for r in rs)} certas de {len(rs)}")
    return 0


def comparar(a):
    base, cand = ({r["id"]: r for r in ler(p)} for p in (a.base, a.candidato))
    if set(base) != set(cand):
        print("REPROVADO: os dois não responderam às mesmas perguntas")
        return 1
    print("== base"); resumo(list(base.values()))
    print("== candidato"); resumo(list(cand.values()))
    ganhou = sum(cand[i]["certo"] and not base[i]["certo"] for i in base)
    perdeu = sum(base[i]["certo"] and not cand[i]["certo"] for i in base)
    # Teste do sinal nas perguntas em que divergem: chance de ser só sorte.
    from math import comb
    n = ganhou + perdeu
    p = sum(comb(n, k) for k in range(ganhou, n + 1)) / 2 ** n if n else 1.0
    ok = ganhou > perdeu and p < 0.05
    print(f"\ncandidato acerta {ganhou} que o base erra e erra {perdeu} que o base acerta (p={p:.3f})")
    print("APROVADO: melhor que o base" if ok else "REPROVADO: sem melhora comprovada; fique com o base")
    return 0 if ok else 1


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("perguntas"); p.add_argument("--corpus", default="corpus"); p.add_argument("--out", default="medicao/navegacao.json")
    p = sub.add_parser("medir")
    p.add_argument("--corpus", default="corpus"); p.add_argument("--perguntas", default="medicao/navegacao.json")
    p.add_argument("--model", required=True); p.add_argument("--host", default="http://localhost:11434")
    p.add_argument("--bin", default="./bin/gograph"); p.add_argument("--out"); p.add_argument("--limit", type=int, default=0)
    p.add_argument("--mcp-args", default="", help="opções a mais do gograph mcp, como --mcp-args='-search texto'")
    p = sub.add_parser("recorrigir"); p.add_argument("arquivos", nargs="+")
    p = sub.add_parser("comparar"); p.add_argument("base"); p.add_argument("candidato")
    a = ap.parse_args()
    if a.cmd == "perguntas":
        qs = [q for r in REPOS for q in perguntas_do_repo(a.corpus, r)]
        os.makedirs(os.path.dirname(a.out) or ".", exist_ok=True)
        with open(a.out, "w", encoding="utf-8") as f:
            json.dump(qs, f, ensure_ascii=False, indent=1)
        print(len(qs), "perguntas:", dict(collections.Counter(q["tipo"] for q in qs)))
        return 0
    return {"medir": medir, "recorrigir": recorrigir, "comparar": comparar}[a.cmd](a)


if __name__ == "__main__":
    sys.exit(main())
