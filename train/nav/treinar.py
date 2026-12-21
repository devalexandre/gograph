"""LoRA do Qwen3.5 para usar as ferramentas do gograph. Roda no Colab (L4 ou A100).

Uso: python3 treinar.py --dados dados --out out/nav [--max-steps 200] [--resume]
     python3 treinar.py --juntar out/nav/adapter --out out/nav   (grava out/nav/merged)

A perda conta só o que o assistente escreve: as chamadas e a resposta final. O
texto das ferramentas e das perguntas entra como contexto.
"""

import argparse, json, os, re, time

os.environ.setdefault("PYTORCH_CUDA_ALLOC_CONF", "expandable_segments:True")
import torch
from peft import LoraConfig, PeftModel, get_peft_model
from transformers import AutoModelForImageTextToText, AutoProcessor, AutoTokenizer, Trainer, TrainingArguments

# O bloco de pensamento vazio é posto pelo template, não pelo modelo: fica fora da perda.
TURNO = re.compile(r"<\|im_start\|>assistant\n(?:<think>\n\n</think>\n\n)?(.*?<\|im_end\|>)", re.S)


def ler(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(l) for l in f if l.strip()]


def codificar(tok, tools, conversa):
    texto = tok.apply_chat_template(conversa["messages"], tools=tools, tokenize=False, enable_thinking=False)
    enc = tok(texto, add_special_tokens=False, return_offsets_mapping=True)
    ids, labels = enc["input_ids"], [-100] * len(enc["input_ids"])
    turnos = [m.span(1) for m in TURNO.finditer(texto)]
    assert len(turnos) == sum(m["role"] == "assistant" for m in conversa["messages"]), "turnos do assistente não encontrados"
    for i, (a, b) in enumerate(enc["offset_mapping"]):
        if any(ini <= a and b <= fim for ini, fim in turnos):
            labels[i] = ids[i]
    return {"input_ids": ids, "labels": labels}


class SoResposta(Trainer):
    """Calcula os logits só nas posições que contam: o vocabulário é grande e o prompt é quase tudo."""

    def compute_loss(self, model, inputs, return_outputs=False, num_items_in_batch=None):
        base = model.get_base_model()
        h = base.model(input_ids=inputs["input_ids"], attention_mask=inputs["attention_mask"], use_cache=False).last_hidden_state
        labels = inputs["labels"][:, 1:]
        fica = labels != -100
        perda = torch.nn.functional.cross_entropy(base.lm_head(h[:, :-1][fica]).float(), labels[fica])
        return (perda, {"logits": None}) if return_outputs else perda

    def prediction_step(self, model, inputs, prediction_loss_only, ignore_keys=None):
        with torch.no_grad(), self.compute_loss_context_manager():
            return self.compute_loss(model, self._prepare_inputs(inputs)).detach(), None, None


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", default="Qwen/Qwen3.5-2B")
    ap.add_argument("--dados", default="dados"); ap.add_argument("--out", default="out/nav")
    ap.add_argument("--epochs", type=float, default=2); ap.add_argument("--max-steps", type=int, default=-1)
    ap.add_argument("--lr", type=float, default=1e-4); ap.add_argument("--rank", type=int, default=16)
    ap.add_argument("--batch", type=int, default=4); ap.add_argument("--accum", type=int, default=4)
    ap.add_argument("--max-tokens", type=int, default=4096, help="conversas maiores são descartadas, nunca cortadas")
    ap.add_argument("--resume", action="store_true"); ap.add_argument("--juntar", default="")
    a = ap.parse_args()

    modelo = AutoModelForImageTextToText.from_pretrained(a.model, dtype=torch.bfloat16, device_map={"": 0})
    if a.juntar:
        PeftModel.from_pretrained(modelo, a.juntar).merge_and_unload().save_pretrained(f"{a.out}/merged")
        AutoProcessor.from_pretrained(a.model).save_pretrained(f"{a.out}/merged")
        print(f"modelo juntado em {a.out}/merged")
        return

    tok = AutoTokenizer.from_pretrained(a.model)
    tools = json.load(open(f"{a.dados}/ferramentas.json", encoding="utf-8"))

    def preparar(nome):
        todos = [codificar(tok, tools, c) for c in ler(f"{a.dados}/{nome}.jsonl")]
        ficam = [e for e in todos if len(e["input_ids"]) <= a.max_tokens]
        tam = sorted(len(e["input_ids"]) for e in ficam) or [0]
        print(f"{nome}: {len(ficam)} conversas ({len(todos) - len(ficam)} acima de {a.max_tokens} tokens), "
              f"mediana {tam[len(tam) // 2]}, maior {tam[-1]}", flush=True)
        return ficam

    treino, val = preparar("treino"), preparar("validacao")
    ex = treino[0]
    print("conta na perda:", repr(tok.decode([t for t in ex["labels"] if t != -100])), flush=True)

    def juntar_lote(lote):
        n = max(len(e["input_ids"]) for e in lote)
        enche = lambda chave, v: torch.tensor([e[chave] + [v] * (n - len(e[chave])) for e in lote])
        return {"input_ids": enche("input_ids", tok.pad_token_id), "labels": enche("labels", -100),
                "attention_mask": torch.tensor([[1] * len(e["input_ids"]) + [0] * (n - len(e["input_ids"])) for e in lote])}

    # Só a parte de linguagem: a de visão não participa.
    alvo = r".*language_model.*\.(q_proj|k_proj|v_proj|o_proj|in_proj|out_proj|in_proj_qkvz|gate_proj|up_proj|down_proj)"
    modelo = get_peft_model(modelo, LoraConfig(r=a.rank, lora_alpha=2 * a.rank, lora_dropout=0.0, task_type="CAUSAL_LM", target_modules=alvo))
    modelo.print_trainable_parameters()
    print("módulos:", sorted({n.split(".lora_A")[0].rsplit(".", 1)[-1] for n, _ in modelo.named_modules() if ".lora_A" in n}))
    modelo.enable_input_require_grads()

    t = SoResposta(model=modelo, train_dataset=treino, eval_dataset=val[:200] or None, data_collator=juntar_lote, args=TrainingArguments(
        output_dir=a.out, num_train_epochs=a.epochs, max_steps=a.max_steps, per_device_train_batch_size=a.batch,
        per_device_eval_batch_size=a.batch, gradient_accumulation_steps=a.accum, learning_rate=a.lr, lr_scheduler_type="cosine",
        warmup_steps=0.03, bf16=True, optim="adamw_torch", gradient_checkpointing=True, seed=42, logging_steps=5,
        gradient_checkpointing_kwargs={"use_reentrant": False}, train_sampling_strategy="group_by_length",
        eval_strategy="steps" if val else "no", eval_steps=100, save_steps=100, save_total_limit=2,
        remove_unused_columns=False, report_to="none"))
    ini = time.time()
    t.train(resume_from_checkpoint=a.resume)
    passos = t.state.global_step
    print(f"{passos} passos, {(time.time() - ini) / max(passos, 1):.1f} s/passo, pico {torch.cuda.max_memory_allocated() / 2**30:.1f} GB")
    modelo.save_pretrained(f"{a.out}/adapter")
    print("FIM-TREINO")


if __name__ == "__main__":
    main()
