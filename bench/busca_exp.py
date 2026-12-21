"""Experimentos com a busca de funções, sem modelo de linguagem: em que posição a
função certa aparece para cada variação de texto, de modelo e de mistura.

Uso: python3 bench/busca_exp.py --corpus DIR --parafrases train/nav/dados/parafrases.jsonl \
        --modelos qwen3-embedding:0.6b,qwen3-embedding:4b [--repos N]

As perguntas vêm das paráfrases dos repositórios de treino. Os de REPOS e
REPOS_FINAL ficam de fora: o conjunto final é só do veredito.
Os vetores ficam em cache em --cache, por repositório, modelo e variação.
"""

import argparse, collections, glob, hashlib, json, math, os, re, sqlite3, subprocess, sys, time, urllib.request

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from navegar import REPOS, REPOS_FINAL, curto, normalizar

PREFIXO = {
    "qwen3-embedding": ("Instruct: Given a question about a Go project, retrieve the function that does what is described\nQuery: ", ""),
    "nomic-embed-text": ("search_query: ", "search_document: "),
    "embeddinggemma": ("task: search result | query: ", "title: none | text: "),
}


def prefixo(modelo):
    for k, v in PREFIXO.items():
        if modelo.startswith(k):
            return v
    return "", ""


def funcoes(corpus, repo):
    db = sqlite3.connect(f"file:{os.path.join(corpus, 'db', repo + '.db')}?mode=ro", uri=True)
    out = []
    for nome, pkg, arq, assin, desc in db.execute(
            "SELECT name, package, file, signature, COALESCE(description,'') FROM functions WHERE external = 0 ORDER BY name"):
        try:
            d = json.loads(desc) if desc else {}
        except ValueError:
            d = {"purpose": desc}
        if not isinstance(d, dict):
            d = {}
        out.append(dict(nome=nome, curto=curto(nome, pkg), arq=arq, assin=assin, prop=d.get("purpose", ""),
                        porque=[c.get("why", "") for c in d.get("calls", []) if isinstance(c, dict) and c.get("why")],
                        efeitos=[e for e in d.get("effects", []) if isinstance(e, str)]))
    return out


# Como cada função vira texto para o vetor. "atual" é o que internal/search faz hoje.
def doc_atual(f):
    if not f["prop"]:
        return f"{f['curto']}\n{f['assin']}"
    return f"{f['curto']}\n{f['prop']}" + ("\n" + "; ".join(f["porque"]) if f["porque"] else "")


def doc_proposito(f):
    return f"{f['curto']}\n{f['prop'] or f['assin']}"


def doc_completo(f):
    partes = [f["curto"], f["prop"] or ""]
    if f["porque"]:
        partes.append("; ".join(f["porque"]))
    if f["efeitos"]:
        partes.append("; ".join(f["efeitos"]))
    partes += [f["assin"], f["arq"]]
    return "\n".join(p for p in partes if p)


DOCS = {"atual": doc_atual, "proposito": doc_proposito, "completo": doc_completo}


def embed(host, modelo, textos, lote=64):
    vs = []
    for i in range(0, len(textos), lote):
        corpo = json.dumps({"model": modelo, "input": textos[i:i + lote], "truncate": True}).encode()
        req = urllib.request.Request(host + "/api/embed", corpo, {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=600) as r:
            vs += json.load(r)["embeddings"]
    m = np.asarray(vs, dtype=np.float32)
    return m / np.maximum(np.linalg.norm(m, axis=1, keepdims=True), 1e-9)


def vetores(a, repo, fs, modelo, variacao):
    os.makedirs(a.cache, exist_ok=True)
    chave = hashlib.sha256(f"{repo}|{modelo}|{variacao}|{len(fs)}".encode()).hexdigest()[:20]
    p = os.path.join(a.cache, chave + ".npy")
    if os.path.exists(p):
        return np.load(p)
    _, pd = prefixo(modelo)
    m = embed(a.host, modelo, [pd + DOCS[variacao](f) for f in fs])
    np.save(p, m)
    return m


def texto(a, repo, consulta):
    """Ordem da busca por texto do próprio gograph (internal/search.Lexical)."""
    r = subprocess.run([a.bin, "search", "-db", os.path.join(a.corpus, "db", repo + ".db"), "-search", "texto", "-n", "50", consulta],
                       capture_output=True, text=True)
    return [normalizar(l.split(" (")[0]) for l in r.stdout.splitlines() if not l.startswith("    ")]


def posicao(lista, ouro):
    return lista.index(ouro) + 1 if ouro in lista else 0


def resumo(nome, pos):
    n = len(pos)
    top = lambda k: sum(0 < p <= k for p in pos) / n
    mrr = sum(1 / p for p in pos if p) / n
    print(f"{nome:46} 1º {top(1):.2f}  top3 {top(3):.2f}  top5 {top(5):.2f}  top10 {top(10):.2f}  MRR {mrr:.3f}  (n={n})", flush=True)
    return dict(top1=top(1), top5=top(5), top10=top(10), mrr=mrr)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--corpus", default="corpus"); ap.add_argument("--parafrases", required=True)
    ap.add_argument("--modelos", default="qwen3-embedding:0.6b"); ap.add_argument("--host", default="http://localhost:11434")
    ap.add_argument("--bin", default="./bin/gograph"); ap.add_argument("--cache", default="cache-busca")
    ap.add_argument("--repos", type=int, default=25, help="quantos repositórios, espalhados por tamanho")
    ap.add_argument("--variacoes", default="atual,proposito,completo")
    ap.add_argument("--out", default="busca-exp.json")
    a = ap.parse_args()

    proibidos = set(REPOS) | set(REPOS_FINAL)
    par = collections.defaultdict(list)
    for l in open(a.parafrases, encoding="utf-8"):
        r = json.loads(l)
        if r["repo"] not in proibidos:
            par[r["repo"]].append(r)
    tam = {r: sqlite3.connect(f"file:{os.path.join(a.corpus, 'db', r + '.db')}?mode=ro", uri=True)
           .execute("SELECT count(*) FROM functions WHERE external = 0").fetchone()[0] for r in par}
    ordem = sorted(par, key=lambda r: tam[r])
    passo = max(1, len(ordem) // a.repos)
    repos = ordem[::passo][: a.repos]
    print(len(repos), "repositórios,", sum(tam[r] for r in repos), "funções,", sum(len(par[r]) for r in repos), "funções-alvo", flush=True)

    # pos[(modelo, variação, mistura, forma)] = lista de posições
    pos = collections.defaultdict(list)
    for repo in repos:
        fs = funcoes(a.corpus, repo)
        nomes = [normalizar(f["nome"]) for f in fs]
        perguntas = [(lang, forma, p[lang][forma], normalizar(p["nome"])) for p in par[repo]
                     for lang in ("pt", "en") for forma in ("pergunta", "consulta")]
        lex = [texto(a, repo, q) for _, _, q, _ in perguntas]
        for (lang, forma, q, ouro), l in zip(perguntas, lex):
            pos[("-", "-", "texto", f"{lang}-{forma}")].append(posicao(l, ouro))
        for modelo in a.modelos.split(","):
            pq, _ = prefixo(modelo)
            mq = embed(a.host, modelo, [pq + q for _, _, q, _ in perguntas])
            for var in a.variacoes.split(","):
                ini = time.time()
                md = vetores(a, repo, fs, modelo, var)
                notas = mq @ md.T
                for (lang, forma, q, ouro), sc, l in zip(perguntas, notas, lex):
                    sem = [nomes[i] for i in np.argsort(-sc)[:50]]
                    pos[(modelo, var, "vetores", f"{lang}-{forma}")].append(posicao(sem, ouro))
                    # Mistura por posição (RRF), com o texto pesando menos.
                    for w in (0.3, 0.6, 1.0):
                        s = collections.Counter()
                        for i, n in enumerate(sem):
                            s[n] += 1 / (20 + i + 1)
                        for i, n in enumerate(l):
                            s[n] += w / (20 + i + 1)
                        pos[(modelo, var, f"rrf{w}", f"{lang}-{forma}")].append(posicao([n for n, _ in s.most_common(50)], ouro))
        print(f"  {repo}: {len(fs)} funções, {len(perguntas)} perguntas", flush=True)

    res = {}
    for chave in sorted(pos):
        res["|".join(chave)] = resumo(" | ".join(chave), pos[chave])
    print("\n== média das 4 formas (pt/en x pergunta/consulta)")
    grupos = collections.defaultdict(list)
    for (m, v, mix, forma), p in pos.items():
        grupos[(m, v, mix)] += p
    for g in sorted(grupos, key=lambda g: -sum(1 / p for p in grupos[g] if p)):
        resumo(" | ".join(g), grupos[g])
    json.dump(res, open(a.out, "w"), indent=1)


if __name__ == "__main__":
    main()
