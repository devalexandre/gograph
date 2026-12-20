#!/usr/bin/env bash
# Roda no Colab depois do treino: junta o adaptador, converte para GGUF Q8_0 (a
# mesma quantização do qwen3.5:2b do Ollama), cria o modelo com os mesmos
# parâmetros do base e mede nos mesmos conjuntos.
# Uso: pos.sh out/nav [adaptador] [nome]   (padrão: out/nav/adapter, gograph-nav-2b)
set -euo pipefail
cd /content/nav
export PATH=/usr/local/go/bin:$PATH OLLAMA_MODELS=/content/nav/ollama PYTHONUNBUFFERED=1
OUT=$1
AD=${2:-$OUT/adapter}
NOME=${3:-gograph-nav-2b}
python3 train/nav/treinar.py --juntar "$AD" --out "$OUT"
[ -d llama.cpp ] || git clone -q --depth 1 https://github.com/ggml-org/llama.cpp
pip install -q -e llama.cpp/gguf-py sentencepiece
python3 llama.cpp/convert_hf_to_gguf.py "$OUT/merged" --outtype q8_0 --outfile "$OUT/nav-q8_0.gguf"
# Mesmos parâmetros do base: a diferença medida tem de vir do treino.
{ echo "FROM ./nav-q8_0.gguf"; ollama show qwen3.5:2b --modelfile | grep -E '^(RENDERER|PARSER|PARAMETER)'; } > "$OUT/Modelfile"
cat "$OUT/Modelfile"
(cd "$OUT" && ollama create $NOME -f Modelfile)
for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
  echo "=== $NOME | $q"
  python3 bench/navegar.py medir --corpus corpus --perguntas medicao/$q.json --model $NOME \
    --out saida/$NOME-$q.jsonl | grep -v '^certo\|^ERRADO'
done
for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
  echo "##### $q: treinado contra o base"
  python3 bench/navegar.py comparar saida/qwen3.5_2b-$q.jsonl saida/$NOME-$q.jsonl | tail -3 || true
  echo "##### $q: treinado contra o 4b"
  python3 bench/navegar.py comparar saida/qwen3.5_4b-$q.jsonl saida/$NOME-$q.jsonl | tail -3 || true
done
echo FIM-POS
