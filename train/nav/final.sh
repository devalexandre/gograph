#!/usr/bin/env bash
# Roda no Colab: veredito no conjunto final (REPOS_FINAL), que nenhum modelo nem
# ajuste de dados viu. Uso: final.sh candidato base
set -uo pipefail
cd /content/nav
export PATH=/usr/local/go/bin:$PATH PYTHONUNBUFFERED=1
CAND=$1; BASE=$2
for r in $(python3 -c 'import sys; sys.path.insert(0,"bench"); import navegar; print(*navegar.REPOS_FINAL)'); do
  echo "vetores $r"; ./bin/gograph embed -db corpus/db/$r.db | head -1
done
for m in "$BASE" "$CAND"; do
  for q in navegacao-final navegacao-final-en; do
    echo "=== $m | $q"
    python3 bench/navegar.py medir --corpus corpus --perguntas medicao/$q.json --model "$m" \
      --out "saida/${m//:/_}-$q.jsonl" | grep -v '^certo\|^ERRADO'
  done
done
for q in navegacao-final navegacao-final-en; do
  echo "##### $q: $CAND contra $BASE"
  python3 bench/navegar.py comparar "saida/${BASE//:/_}-$q.jsonl" "saida/$CAND-$q.jsonl"
done
echo FIM-FINAL
