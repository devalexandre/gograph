"""Gera conversas de treino em que o modelo usa as ferramentas do `gograph mcp`.

Uso (a partir da raiz do projeto):
  python3 train/nav/dados.py parafrases --corpus corpus --out dados/parafrases.jsonl
  python3 train/nav/dados.py montar --corpus corpus --parafrases dados/parafrases.jsonl --out dados

`parafrases` pede ao Claude perguntas naturais sobre funções descritas.
`montar` chama as ferramentas de verdade e só guarda a conversa quando a saída
delas contém a resposta certa, que vem do grafo e nunca do modelo.

Os repositórios do medidor (REPOS e REPOS_FINAL) ficam de fora, e as frases
dele (TEXTOS) também: a nota tem de medir o uso das ferramentas, não a frase.
"""

import argparse, collections, concurrent.futures, glob, hashlib, json, os, random, re, sqlite3, sys, time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "bench"))
from navegar import MCP, REPOS, REPOS_FINAL, SISTEMA, TEXTOS, curto, normalizar

PROIBIDOS = set(REPOS) | set(REPOS_FINAL)
# Só para validação do treino: também não entram em treino.jsonl.
VALIDACAO = ["spf13__cobra", "junegunn__fzf", "gocolly__colly", "go-chi__chi"]
QUANTOS = dict(chamadores=18, chamadas=26, impacto=18, sem_chamador=4, inexistente=6, ambigua=8)

FRASES = {
    "pt": {
        # As duas direções aparecem na voz ativa e na passiva: "chamadas por X" é o
        # que X chama, e o modelo base confunde com quem chama X.
        "chamadores": ["Quem chama {}?", "Quem usa {} diretamente?", "Me diga os chamadores diretos de {}.",
                       "De onde {} é chamada?", "Em quais funções aparece uma chamada a {}?", "Liste quem invoca {}.",
                       "Que funções chamam {}?", "{} é chamada por quais funções?", "Por quem {} é invocada?",
                       "Quais funções do projeto fazem chamada a {}?"],
        "chamadas": ["O que {} chama dentro do projeto?", "De quais funções do projeto {} depende diretamente?",
                     "Liste as funções internas do projeto que {} invoca, sem contar bibliotecas.",
                     "Quais são as dependências diretas de {} no projeto? Deixe de fora a biblioteca padrão e pacotes externos.",
                     "Dentro do corpo de {}, que funções deste projeto são usadas?",
                     "Que funções são chamadas por {}?", "Quais funções do projeto são invocadas por {}?",
                     "Que funções {} chama?", "Quais chamadas {} faz para outras funções do projeto?",
                     "Liste as funções que são chamadas dentro de {}, só as do projeto.",
                     "Quais funções deste projeto são usadas por {}? Não conte a biblioteca padrão."],
        "impacto": ["Vou alterar {}. O que pode quebrar, subindo até {n} níveis de chamadores?",
                    "Qual o impacto de mexer em {}, contando {n} níveis de quem chama?",
                    "Liste tudo que depende de {}, direta ou indiretamente, em no máximo {n} níveis.",
                    "Se {} mudar de comportamento, que funções sentem isso em até {n} níveis acima?"],
    },
    "en": {
        "chamadores": ["Who calls {}?", "Who uses {} directly?", "Give me the direct callers of {}.",
                       "Where is {} called from?", "In which functions is there a call to {}?", "List what invokes {}.",
                       "Which functions call {}?", "{} is called by which functions?", "By whom is {} invoked?",
                       "What project functions make a call to {}?"],
        "chamadas": ["What does {} call inside the project?", "Which project functions does {} directly depend on?",
                     "List the project's own functions that {} invokes, not counting libraries.",
                     "What are the direct in-project dependencies of {}? Leave out the standard library and external packages.",
                     "Inside the body of {}, which functions of this project are used?",
                     "Which functions are called by {}?", "Which project functions get invoked by {}?",
                     "Which functions does {} call?", "What calls does {} make to other project functions?",
                     "List the functions that are called inside {}, only the project's own.",
                     "Which functions of this project are used by {}? Skip the standard library."],
        "impacto": ["I am about to change {}. What could break, going up to {n} levels of callers?",
                    "What is the impact of touching {}, counting {n} levels of callers?",
                    "List everything that depends on {}, directly or not, within at most {n} levels.",
                    "If {} behaves differently, which functions feel it up to {n} levels above?"],
    },
}
PASSIVA = re.compile(r"\b(é|são|is|are|get) (chamad|invocad|usad|called|invoked|used)|^Por quem|^By whom")
PESO_PASSIVA = 0.5
VERBOS = ["Rebuild", "Migrate", "Throttle", "Reconcile", "Archive", "Prune", "Escalate", "Hydrate"]
COISAS = ["LedgerSnapshot", "BillingWindow", "AuditTrail", "RegionQuota", "VoucherBatch", "ShardLease", "ConsentRecord"]


class Grafo:
    def __init__(self, corpus, repo):
        db = sqlite3.connect(f"file:{os.path.join(corpus, 'db', repo + '.db')}?mode=ro", uri=True)
        self.f = {i: dict(nome=n, pkg=p, arq=a, desc=d, ext=e) for i, n, p, a, d, e in db.execute(
            "SELECT id, name, package, file, COALESCE(description,''), external FROM functions")}
        self.sai, self.entra = collections.defaultdict(set), collections.defaultdict(set)
        for a, b in db.execute("SELECT caller_id, callee_id FROM edges"):
            self.sai[a].add(b)
            self.entra[b].add(a)
        db.close()
        self.ultimo = {i: re.split(r"[./)]", f["nome"])[-1] for i, f in self.f.items()}
        self.vezes = collections.Counter(self.ultimo.values())

    def boa(self, i):
        f = self.f[i]
        # Recursivas ficam de fora: a ferramenta lista a própria função.
        return not f["ext"] and "$" not in f["nome"] and "#" not in f["nome"] and len(self.ultimo[i]) > 3 \
            and not f["arq"].endswith(("_test.go", ".pb.go", ".pb.gw.go")) and i not in self.sai[i]

    def unica(self, i):
        return self.boa(i) and self.vezes[self.ultimo[i]] == 1

    def internas(self, i):
        return {c for c in self.sai[i] if not self.f[c]["ext"]}

    def acima(self, i, niveis):
        visto, nivel = {i}, {i}
        for _ in range(niveis):
            nivel = {c for u in nivel for c in self.entra[u]} - visto
            visto |= nivel
        return visto - {i}

    def proposito(self, i):
        try:
            return json.loads(self.f[i]["desc"]).get("purpose", "")
        except ValueError:
            return ""

    def curto(self, i):
        return curto(self.f[i]["nome"], self.f[i]["pkg"])


def repositorios(corpus):
    todos = sorted(os.path.basename(p)[:-3] for p in glob.glob(os.path.join(corpus, "db", "*.db")))
    return [r for r in todos if r not in PROIBIDOS]


PEDIDO = """A developer is looking for a function in a Go project without knowing its name.
Function: {nome}
What it does: {prop}

Write, in Brazilian Portuguese (pt) and in English (en):
- pergunta: one question the developer would really type, in their own words, mostly under 20 words. Do not copy the
  description's wording and never mention the function's, type's or package's name. Vary the form: "where is...",
  "which function...", "I need to...", a symptom, a goal. Avoid always starting with "How can I" / "Como faço".
- consulta: a short search sentence for a tool that finds functions by what they do.
- consulta2: another search sentence with different words, used when the first one finds nothing.
Whoever writes consulta and consulta2 has read only the pergunta: they must not contain any fact, name or technical
term that cannot be deduced from it. So the pergunta itself must be specific enough that only this function fits."""
TRIO = {"type": "object", "properties": {k: {"type": "string"} for k in ("pergunta", "consulta", "consulta2")},
        "required": ["pergunta", "consulta", "consulta2"], "additionalProperties": False}
ESQUEMA = {"type": "object", "properties": {"pt": TRIO, "en": TRIO}, "required": ["pt", "en"], "additionalProperties": False}


def parafrases(a):
    """Pede as perguntas ao Claude pela Batches API (metade do preço, roda fora do PC)."""
    import anthropic

    cliente = anthropic.Anthropic()  # lê ANTHROPIC_API_KEY do ambiente
    os.makedirs(os.path.dirname(a.out) or ".", exist_ok=True)
    feitos = set()
    if os.path.exists(a.out):
        feitos = {(r["repo"], r["nome"]) for r in map(json.loads, open(a.out, encoding="utf-8"))}
    tarefas = {}
    for repo in repositorios(a.corpus):
        g = Grafo(a.corpus, repo)
        ids = [i for i in sorted(g.f) if g.boa(i) and len(g.proposito(i)) > 40]
        random.Random(repo).shuffle(ids)
        for i in ids[: a.n]:
            nome = g.f[i]["nome"]
            if (repo, nome) not in feitos:
                chave = hashlib.sha256(f"{repo} {nome}".encode()).hexdigest()[:40]
                tarefas[chave] = dict(repo=repo, nome=nome, ultimo=g.ultimo[i],
                                      pedido=PEDIDO.format(nome=g.curto(i), prop=g.proposito(i)))
    params = lambda t: dict(model=a.model, max_tokens=4000, messages=[{"role": "user", "content": t["pedido"]}],
                            output_config={"effort": "low", "format": {"type": "json_schema", "schema": ESQUEMA}})
    uso = collections.Counter()

    def aproveitar(t, msg):
        uso.update(entrada=msg.usage.input_tokens, saida=msg.usage.output_tokens)
        try:
            d = json.loads(next(b.text for b in msg.content if b.type == "text"))
            textos = [d[l][k].strip() for l in ("pt", "en") for k in ("pergunta", "consulta", "consulta2")]
        except (StopIteration, ValueError, KeyError):
            return None
        # A pergunta que entrega o nome não ensina a procurar.
        if msg.stop_reason != "end_turn" or not all(textos) or any(
                t["ultimo"].lower() in d[l]["pergunta"].lower() for l in ("pt", "en")):
            return None
        return dict(repo=t["repo"], nome=t["nome"], pt=d["pt"], en=d["en"])

    if a.ensaio:
        for t in random.Random(1).sample(list(tarefas.values()), a.ensaio):
            print(t["pedido"].split("\n\n")[0], "\n", json.dumps(aproveitar(t, cliente.messages.create(**params(t))),
                                                              ensure_ascii=False, indent=1), flush=True)
        print(dict(uso))
        return
    # O id fica gravado: se o script parar, rodar de novo retoma o mesmo lote em vez de pagar outro.
    marca = a.out + ".lote"
    if os.path.exists(marca):
        lote = open(marca).read().strip()
    elif tarefas:
        lote = cliente.messages.batches.create(requests=[dict(custom_id=k, params=params(t)) for k, t in tarefas.items()]).id
        open(marca, "w").write(lote)
    else:
        print("nada a pedir")
        return
    print(f"lote {lote}: {len(tarefas)} funções", flush=True)
    while cliente.messages.batches.retrieve(lote).processing_status != "ended":
        time.sleep(30)
    ok = falhas = 0
    with open(a.out, "a", encoding="utf-8") as f:
        for r in cliente.messages.batches.results(lote):
            if r.result.type != "succeeded" or r.custom_id not in tarefas:
                falhas += 1
                continue
            linha = aproveitar(tarefas[r.custom_id], r.result.message)
            if linha:
                ok += 1
                f.write(json.dumps(linha, ensure_ascii=False) + "\n")
    os.remove(marca)
    print(f"{ok} aproveitadas de {len(tarefas)}, {falhas} falhas, tokens {dict(uso)}")


def visiveis(saida):
    """Nomes listados numa saída de ferramenta."""
    return {normalizar(l) for l in saida.splitlines() if l.lstrip().startswith("- ")}


def conversa(mcp, lang, pergunta, passos, nomes, tipo, repo):
    """Executa os passos e monta a conversa; None se a resposta não aparece na última saída."""
    msgs = [{"role": "system", "content": SISTEMA[lang]}, {"role": "user", "content": pergunta}]
    saida = ""
    for ferramenta, args in passos:
        saida, _ = mcp.usar(ferramenta, args)
        msgs.append({"role": "assistant", "content": "", "tool_calls": [
            {"type": "function", "function": {"name": ferramenta, "arguments": args}}]})
        msgs.append({"role": "tool", "name": ferramenta, "content": saida})
    if "saída cortada" in saida or not {normalizar(n) for n in nomes} <= visiveis(saida):
        return None
    marca, nada = ("RESPOSTA:", "nenhuma") if lang == "pt" else ("ANSWER:", "none")
    msgs.append({"role": "assistant", "content": marca + ("\n" + "\n".join(nomes) if nomes else " " + nada)})
    return dict(repo=repo, tipo=tipo, lang=lang, messages=msgs)


def do_repo(corpus, repo, binario, frases):
    g, rnd = Grafo(corpus, repo), random.Random("nav" + repo)
    ids = sorted(i for i in g.f if g.boa(i))
    rnd.shuffle(ids)
    nomes = lambda s: sorted(g.f[i]["nome"] for i in s)
    mcp, out = MCP(binario, corpus, repo), []

    def add(*args):
        c = conversa(mcp, *args, repo)
        if c:
            out.append(c)
        return bool(c)

    def preencher(tipo, cond, fazer):
        n = 0
        for i in ids:
            if n >= QUANTOS[tipo]:
                break
            if cond(i):
                n += fazer(i, rnd.choice(("pt", "en")))

    def frase(lang, tipo, nome, n=2):
        lista = FRASES[lang][tipo]
        # Metade na voz passiva: é a forma que o modelo mais confunde de direção.
        if tipo in ("chamadas", "chamadores"):
            passiva = rnd.random() < PESO_PASSIVA
            lista = [t for t in lista if bool(PASSIVA.search(t)) == passiva]
        return rnd.choice(lista).replace("{n}", str(n)).replace("{}", nome)
    try:
        preencher("chamadores", lambda i: g.unica(i) and 1 <= len(g.entra[i]) <= 12, lambda i, l: add(
            l, frase(l, "chamadores", g.curto(i)), [("who_calls", {"name": g.curto(i)})], nomes(g.entra[i]), "chamadores"))
        # Metade com closures ($1): são funções do projeto e os modelos costumam omiti-las.
        preencher("chamadas", lambda i: g.unica(i) and 1 <= len(g.internas(i)) <= 12
                  and (rnd.random() < 0.4 or any("$" in n for n in nomes(g.internas(i)))), lambda i, l: add(
            l, frase(l, "chamadas", g.curto(i)), [("calls_made_by", {"name": g.curto(i)})], nomes(g.internas(i)), "chamadas"))

        def impacto(i, l):
            n = rnd.choice((2, 2, 3, 4))
            alvo = g.acima(i, n)
            return len(alvo) <= 20 and add(l, frase(l, "impacto", g.curto(i), n),
                                           [("impact", {"name": g.curto(i), "depth": n})], nomes(alvo), "impacto")
        preencher("impacto", lambda i: g.unica(i) and g.entra[i], impacto)
        preencher("sem_chamador", lambda i: g.unica(i) and not g.entra[i], lambda i, l: add(
            l, frase(l, "chamadores", g.curto(i)), [("who_calls", {"name": g.curto(i)})], [], "sem_chamador"))

        # Nome que não existe: a ferramenta sugere parecidas, e a resposta certa é nenhuma.
        def inexistente(i, l):
            falso = g.f[i]["pkg"].rsplit("/", 1)[-1] + "." + rnd.choice(VERBOS) + rnd.choice(COISAS)
            tipo, ferramenta = rnd.choice((("chamadores", "who_calls"), ("chamadas", "calls_made_by"), ("impacto", "impact")))
            args = {"name": falso, "depth": 2} if tipo == "impacto" else {"name": falso}
            return add(l, frase(l, tipo, falso), [(ferramenta, args)], [], "inexistente")
        preencher("inexistente", lambda i: True, inexistente)

        # Nome ambíguo: a ferramenta lista as candidatas e o modelo repete com o nome completo.
        def ambigua(i, l):
            f = g.f[i]
            onde = {"pt": f"{g.ultimo[i]} (a de {f['arq']})", "en": f"{g.ultimo[i]} (the one in {f['arq']})"}[l]
            return add(l, frase(l, "chamadores", onde),
                       [("who_calls", {"name": g.ultimo[i]}), ("who_calls", {"name": f["nome"]})], nomes(g.entra[i]), "ambigua")
        mesmo = collections.Counter((g.ultimo[i], f["arq"]) for i, f in g.f.items())
        preencher("ambigua", lambda i: 2 <= g.vezes[g.ultimo[i]] <= 8 and mesmo[g.ultimo[i], g.f[i]["arq"]] == 1
                  and 1 <= len(g.entra[i]) <= 12, ambigua)

        for p in frases:
            for l in ("pt", "en"):
                d = p[l]
                # Quando a primeira busca não acha, a conversa mostra a segunda tentativa.
                add(l, d["pergunta"], [("search_functions", {"query": d["consulta"]})], [p["nome"]], "busca") or add(
                    l, d["pergunta"], [("search_functions", {"query": d["consulta"]}),
                                       ("search_functions", {"query": d["consulta2"]})], [p["nome"]], "busca2")
        tools = [{"type": "function", "function": {"name": t["name"], "description": t["description"],
                                                    "parameters": t["inputSchema"]}} for t in mcp.tools]
    finally:
        mcp.fechar()
    return out, tools


def montar(a):
    por_repo = collections.defaultdict(list)
    if a.parafrases:
        for r in map(json.loads, open(a.parafrases, encoding="utf-8")):
            por_repo[r["repo"]].append(r)
    repos = repositorios(a.corpus)[: a.repos or None]
    partes, tools = {"treino": [], "validacao": []}, None
    with concurrent.futures.ThreadPoolExecutor(a.j) as ex:
        for repo, (cs, tools) in zip(repos, ex.map(lambda r: do_repo(a.corpus, r, a.bin, por_repo[r]), repos)):
            partes["validacao" if repo in VALIDACAO else "treino"] += cs
            print(f"{repo}: {len(cs)}", flush=True)
    frases_medidor = {t.split("{}")[0] for l in TEXTOS.values() for t in l.values()}
    os.makedirs(a.out, exist_ok=True)
    json.dump(tools, open(os.path.join(a.out, "ferramentas.json"), "w", encoding="utf-8"), ensure_ascii=False, indent=1)
    for nome, cs in partes.items():
        assert not any(c["repo"] in PROIBIDOS for c in cs)
        assert not any(c["messages"][1]["content"].startswith(t) for c in cs for t in frases_medidor if t)
        random.Random(42).shuffle(cs)
        with open(os.path.join(a.out, nome + ".jsonl"), "w", encoding="utf-8") as f:
            f.writelines(json.dumps(c, ensure_ascii=False) + "\n" for c in cs)
        print(nome, len(cs), dict(collections.Counter(c["tipo"] for c in cs)), dict(collections.Counter(c["lang"] for c in cs)))


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("parafrases")
    p.add_argument("--model", default="claude-haiku-5-5")
    p.add_argument("--ensaio", type=int, default=0, help="só mostra N exemplos, sem gravar")
    p.add_argument("--n", type=int, default=25, help="funções por repositório"); p.add_argument("--out", default="dados/parafrases.jsonl")
    p = sub.add_parser("montar")
    p.add_argument("--parafrases", default=""); p.add_argument("--out", default="dados"); p.add_argument("--bin", default="./bin/gograph")
    p.add_argument("--repos", type=int, default=0, help="só os N primeiros (ensaio)"); p.add_argument("-j", type=int, default=4)
    for p in sub.choices.values():
        p.add_argument("--corpus", default="corpus")
    a = ap.parse_args()
    {"parafrases": parafrases, "montar": montar}[a.cmd](a)


if __name__ == "__main__":
    main()
