#!/usr/bin/env bash
set -euo pipefail
# Networked provisioning only. Application startup and inference never download artifacts.
# Xenova's exported MiniLM model is Apache-2.0. Review upstream artifacts before trusting these pins.
model_revision="751bff37182d3f1213fa05d7196b954e230abad9"
model_dir="${1:-models}"
mkdir -p "$model_dir"
curl -fL --retry 3 "https://huggingface.co/Xenova/all-MiniLM-L6-v2/resolve/${model_revision}/onnx/model.onnx" -o "$model_dir/model.onnx"
curl -fL --retry 3 "https://huggingface.co/Xenova/all-MiniLM-L6-v2/resolve/${model_revision}/vocab.txt" -o "$model_dir/vocab.txt"
(cd "$model_dir" && sha256sum -c <<'CHECKSUMS'
759c3cd2b7fe7e93933ad23c4c9181b7396442a2ed746ec7c1d46192c469c46e  model.onnx
07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3  vocab.txt
CHECKSUMS
)
