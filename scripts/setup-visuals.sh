#!/bin/sh
# Optional, per-user MediaPipe runtime. Never download models during get.
set -eu
dir="$HOME/.local/share/live48-visuals"
mkdir -p "$dir"
cd "$dir"
uv venv --allow-existing --python 3.12 .venv
uv pip install --python .venv/bin/python mediapipe==1.5.0
model() {
    name=$1
    url=$2
    checksum="$3  $name.task"
    if echo "$checksum" | shasum -a 256 -c - >/dev/null 2>&1; then return; fi
    curl -fSL --retry 2 "https://storage.googleapis.com/mediapipe-models/$url" -o "$name.task.part"
    echo "$checksum.part" | shasum -a 256 -c -
    mv "$name.task.part" "$name.task"
}
model land face_landmarker/face_landmarker/float16/1/face_landmarker.task 64184e229b263107bc2b804c6625db1341ff2bb731874b0bcc2fe6544e0bc9ff
model pose pose_landmarker/pose_landmarker_lite/float16/1/pose_landmarker_lite.task 59929e1d1ee95287735ddd833b19cf4ac46d29bc7afddbbf6753c459690d574a
