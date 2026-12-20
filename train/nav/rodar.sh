#!/usr/bin/env bash
# Roda no Colab: refaz o dataset, treina e mede. Uso: rodar.sh SAIDA PASSOS NOME
set -euo pipefail
cd /content/nav
OUT=${1:-out/nav}; PASSOS=${2:--1}; NOME=${3:-gograph-nav-2b}
python3 train/nav/dados.py montar --corpus corpus --parafrases dados/parafrases.jsonl --out dados > dados-montar.log 2>&1
python3 train/nav/treinar.py --dados dados --out "$OUT" --epochs 1 --max-steps "$PASSOS" --batch 4 --accum 4 --lr 1e-4 > treino.log 2>&1
bash train/nav/pos.sh "$OUT" "$OUT/adapter" "$NOME" > "pos-$NOME.log" 2>&1
