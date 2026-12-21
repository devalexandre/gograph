#!/usr/bin/env bash
# Roda no Colab: gera os vetores dos repositórios de treino e monta o dataset.
# As paráfrases vêm prontas do PC (dados.py parafrases), em dados/parafrases.jsonl:
# a chave da Anthropic nunca sobe para o Colab.
# Uso: dados.sh   (retomável)
set -euo pipefail
cd /content/nav
export PATH=/usr/local/go/bin:$PATH PYTHONUNBUFFERED=1
while pgrep -f 'nav/base[.]sh' >/dev/null; do sleep 5; done
for r in $(python3 -c 'import sys; sys.path.insert(0,"train/nav"); import dados; print(*dados.repositorios("corpus"))'); do
  ./bin/gograph embed -db corpus/db/$r.db >/dev/null || echo "FALHOU vetores $r"
done
echo "vetores prontos"
until [ -s dados/parafrases.jsonl ]; do sleep 5; done
python3 train/nav/dados.py montar --corpus corpus --parafrases dados/parafrases.jsonl --out dados
echo FIM-DADOS
