#!/usr/bin/env bash
# Roda no Colab: instala Go e Ollama, compila o gograph, gera os vetores e mede
# os modelos sem treino nas perguntas de desenvolvimento.
# Não usa medicao/navegacao-final*.json: esse conjunto é só do veredito final.
# Uso: base.sh modelo...   (retomável: perguntas já respondidas são puladas)
set -euo pipefail
R=/content/nav
cd $R
export PATH=/usr/local/go/bin:$PATH OLLAMA_MODELS=$R/ollama PYTHONUNBUFFERED=1
command -v zstd >/dev/null || { apt-get -qq update; apt-get -qq install -y zstd >/dev/null; }
if ! /usr/local/go/bin/go version 2>/dev/null | grep -q go1.27.0; then
  curl -fsSL https://go.dev/dl/go1.27.0.linux-amd64.tar.gz | tar -C /usr/local -xz
fi
command -v ollama >/dev/null || curl -fsSL https://ollama.com/install.sh | sh >/dev/null 2>&1
curl -sf localhost:11434/api/version >/dev/null || { nohup ollama serve > ollama.log 2>&1 & }
for _ in $(seq 60); do curl -sf localhost:11434/api/version >/dev/null && break; sleep 1; done
curl -sf localhost:11434/api/version; echo
go build -o bin/gograph ./cmd/gograph
ollama pull qwen3-embedding:0.6b >/dev/null 2>&1
for r in $(python3 -c 'import sys; sys.path.insert(0,"bench"); import navegar; print(*navegar.REPOS)'); do
  echo "vetores $r"; ./bin/gograph embed -db corpus/db/$r.db | head -1
done
mkdir -p saida
for m in "$@"; do
  ollama pull "$m" >/dev/null 2>&1
  for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
    echo "=== $m | $q"
    python3 bench/navegar.py medir --corpus corpus --perguntas medicao/$q.json --model "$m" \
      --out "saida/${m//:/_}-$q.jsonl" | grep -v '^certo\|^ERRADO'
  done
done
ollama list
echo FIM-BASE
