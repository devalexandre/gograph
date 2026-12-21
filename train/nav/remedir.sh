#!/usr/bin/env bash
# Roda no Colab: mede de novo modelos já criados no Ollama e compara com os de base.
# Uso: remedir.sh nome...
set -uo pipefail
cd /content/nav
export PYTHONUNBUFFERED=1
for NOME in "$@"; do
  for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
    echo "=== $NOME | $q"
    rm -f "saida/$NOME-$q.jsonl"
    python3 bench/navegar.py medir --corpus corpus --perguntas medicao/$q.json --model "$NOME" \
      --out "saida/$NOME-$q.jsonl" | grep -v '^certo\|^ERRADO'
  done
  for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
    for base in qwen3.5_2b qwen3.5_4b; do
      echo "##### $NOME | $q contra $base"
      python3 bench/navegar.py comparar saida/$base-$q.jsonl saida/$NOME-$q.jsonl | tail -2
    done
  done
done
echo FIM-REMEDIR
