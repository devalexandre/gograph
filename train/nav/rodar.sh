#!/usr/bin/env bash
cd /content/nav
python3 train/nav/treinar.py --dados dados --out out/nav --epochs 1 --batch 4 --accum 4 --lr 1e-4 > treino.log 2>&1 && bash train/nav/pos.sh out/nav > pos.log 2>&1
