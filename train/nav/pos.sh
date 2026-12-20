#!/usr/bin/env bash
# Roda no Colab depois do treino: junta o adaptador, converte para GGUF Q8_0 (a
# mesma quantização do qwen3.5:2b do Ollama), cria o modelo com os mesmos
# parâmetros do base e mede nos mesmos conjuntos.
# Uso: pos.sh out/nav
set -euo pipefail
cd /content/nav
export PATH=/usr/local/go/bin:$PATH OLLAMA_MODELS=/content/nav/ollama PYTHONUNBUFFERED=1
OUT=$1
python3 train/nav/treinar.py --juntar "$OUT/adapter" --out "$OUT"
[ -d llama.cpp ] || git clone -q --depth 1 https://github.com/ggml-org/llama.cpp
pip install -q -e llama.cpp/gguf-py sentencepiece
python3 llama.cpp/convert_hf_to_gguf.py "$OUT/merged" --outtype q8_0 --outfile "$OUT/nav-q8_0.gguf"
# Mesmos parâmetros do base: a diferença medida tem de vir do treino.
{ echo "FROM ./nav-q8_0.gguf"; ollama show qwen3.5:2b --modelfile | grep -E '^(RENDERER|PARSER|PARAMETER)'; } > "$OUT/Modelfile"
cat "$OUT/Modelfile"
(cd "$OUT" && ollama create gograph-nav-2b -f Modelfile)
for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
  echo "=== gograph-nav-2b | $q"
  python3 bench/navegar.py medir --corpus corpus --perguntas medicao/$q.json --model gograph-nav-2b \
    --out saida/gograph-nav-2b-$q.jsonl | grep -v '^certo\|^ERRADO'
done
for q in navegacao navegacao-parafrase navegacao-en navegacao-parafrase-en; do
  echo "##### $q: treinado contra o base"
  python3 bench/navegar.py comparar saida/qwen3.5_2b-$q.jsonl saida/gograph-nav-2b-$q.jsonl | tail -3 || true
  echo "##### $q: treinado contra o 4b"
  python3 bench/navegar.py comparar saida/qwen3.5_4b-$q.jsonl saida/gograph-nav-2b-$q.jsonl | tail -3 || true
done
echo FIM-POS
