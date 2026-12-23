#!/usr/bin/env python3
"""Rebuilds prices.json from LiteLLM's public price file (MIT licence).

Run it before a release: go generate ./modules/genai
A file can be given instead of the download: update_prices.py model_prices.json
"""
import json
import os
import re
import sys
import urllib.request

URL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
PROVIDERS = {"openai", "anthropic", "gemini", "mistral", "deepseek", "xai", "groq"}
FIELDS = {
    "in": "input_cost_per_token",
    "out": "output_cost_per_token",
    "cr": "cache_read_input_token_cost",
    "cw": "cache_creation_input_token_cost",
    "cw_1h": "cache_creation_input_token_cost_above_1hr",
}


def price(entry, suffix=""):
    out = {}
    for name, field in FIELDS.items():
        value = entry.get(field + suffix)
        if value:
            out[name] = round(value * 1e6, 6)
    return out


def main():
    if len(sys.argv) > 1:
        with open(sys.argv[1], encoding="utf-8") as f:
            source = json.load(f)
    else:
        with urllib.request.urlopen(URL, timeout=60) as r:
            source = json.load(r)

    models = {}
    for key, entry in source.items():
        if not isinstance(entry, dict) or entry.get("litellm_provider") not in PROVIDERS:
            continue
        if entry.get("mode") not in ("chat", "responses", "completion"):
            continue
        p = price(entry)
        if "in" not in p or "out" not in p:
            continue
        over = sorted(int(m[1]) for m in (re.fullmatch(r"input_cost_per_token_above_(\d+)k_tokens", f) for f in entry) if m)
        if over:
            long = price(entry, f"_above_{over[0]}k_tokens")
            if "in" in long and "out" in long:
                p["over"], p["long"] = over[0] * 1000, long
        provider = entry["litellm_provider"]
        models[provider + "/" + key.removeprefix(provider + "/").lower()] = p

    out = os.path.join(os.path.dirname(os.path.abspath(__file__)), "prices.json")
    with open(out, "w", encoding="utf-8") as f:
        f.write('{\n"_source": "USD per million tokens, from github.com/BerriAI/litellm model_prices_and_context_window.json, MIT License, Copyright (c) 2023 Berri AI",\n"models": {\n')
        f.write(",\n".join(json.dumps(k) + ": " + json.dumps(models[k]) for k in sorted(models)))
        f.write("\n}\n}\n")
    print(len(models), "models")


if __name__ == "__main__":
    main()
