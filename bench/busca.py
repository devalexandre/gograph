"""Mede a busca de funções sem LLM: em que posição a função certa aparece.

Uso: python3 bench/busca.py --corpus DIR --modelos nomic-embed-text,... PERGUNTAS.json...

Gera os vetores no próprio índice de --corpus: use uma cópia.
"""

import argparse, json, os, subprocess, sys, time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from navegar import normalizar


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("perguntas", nargs="+")
    ap.add_argument("--corpus", required=True)
    ap.add_argument("--modelos", default="nomic-embed-text")
    ap.add_argument("--bin", default="./bin/gograph")
    ap.add_argument("--detalhe", action="store_true")
    a = ap.parse_args()
    qs = [q for p in a.perguntas for q in json.load(open(p, encoding="utf-8")) if q["tipo"] == "parafrase"]
    db = lambda repo: os.path.join(a.corpus, "db", repo + ".db")

    def medir(nome, modo):
        pos = []
        for q in qs:
            r = subprocess.run([a.bin, "search", "-db", db(q["repo"]), "-search", modo, "-n", "50", q["pergunta"]],
                               capture_output=True, text=True)
            if r.returncode or "indisponível" in r.stderr:
                sys.exit(f"{nome}/{modo}: {r.stderr}")
            achados = [normalizar(l.split(" (")[0] if " (" in l else l) for l in r.stdout.splitlines() if not l.startswith("    ")]
            # O nome pode conter "(*Tipo)": corta só em " (arquivo:linha)".
            ouro = normalizar(q["gabarito"][0])
            pos.append(achados.index(ouro) + 1 if ouro in achados else 0)
        top = lambda k: sum(0 < p <= k for p in pos)
        print(f"{nome:24} {modo:8} 1º {top(1):3}  top3 {top(3):3}  top5 {top(5):3}  top10 {top(10):3}  de {len(qs)}  "
              f"MRR {sum(1 / p for p in pos if p) / len(qs):.3f}", flush=True)
        if a.detalhe:
            print("   ", {q["id"]: p for q, p in zip(qs, pos)})

    medir("-", "texto")
    for m in a.modelos.split(","):
        ini = time.time()
        for repo in dict.fromkeys(q["repo"] for q in qs):
            subprocess.run([a.bin, "embed", "-db", db(repo), "-model", m], check=True, stdout=subprocess.DEVNULL)
        print(f"{m}: vetores em {time.time() - ini:.0f}s")
        medir(m, "vetores")
        medir(m, "auto")


if __name__ == "__main__":
    main()
