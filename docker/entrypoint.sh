#!/usr/bin/env bash
set -euo pipefail

configure_media_alias() {
  local mapping="${JAVBEACONSUBS_MEDIA_ALIAS:-}"
  [[ -z "$mapping" ]] && return 0
  if [[ "$mapping" != *=* ]]; then
    echo "JAVBEACONSUBS_MEDIA_ALIAS must be /alias=/mounted/target." >&2
    exit 1
  fi
  local alias_path="${mapping%%=*}"
  local target_path="${mapping#*=}"
  if [[ ! "$alias_path" =~ ^/[A-Za-z0-9_-]+$ ]] || [[ "$target_path" != /* ]]; then
    echo "JAVBEACONSUBS_MEDIA_ALIAS requires a root-level /alias and absolute target." >&2
    exit 1
  fi
  if [[ -L "$alias_path" ]]; then
    if [[ "$(readlink "$alias_path")" == "$target_path" ]]; then
      return 0
    fi
    echo "Updating media alias $alias_path to $target_path" >&2
    ln -sfnT "$target_path" "$alias_path"
    return 0
  fi
  if [[ -d "$alias_path" ]]; then
    if mountpoint -q "$alias_path"; then
      echo "Media alias $alias_path is covered by a direct mount; using that mount. Remove the direct bind and recreate the container for late NFS remount support." >&2
      return 0
    fi
    if rmdir "$alias_path" 2>/dev/null; then
      ln -s "$target_path" "$alias_path"
      return 0
    fi
  fi
  if [[ -e "$alias_path" ]]; then
    echo "Media alias path is occupied by a non-empty directory or file: $alias_path. Remove or rename it in the image/container, or choose another alias." >&2
    exit 1
  fi
  ln -s "$target_path" "$alias_path"
}
configure_media_alias

download_model() {
  local destination="$1"
  local url="$2"
  local expected_sha1="${3:-}"
  local verified_marker="${destination}.verified-sha1"
  if [[ -s "$destination" ]]; then
    if [[ -z "$expected_sha1" ]]; then
      return
    fi
    if [[ -f "$verified_marker" ]] && [[ "$(<"$verified_marker")" == "$expected_sha1" ]]; then
      return
    fi
    echo "Verifying cached $(basename "$destination")..."
    if [[ "$(sha1sum "$destination" | awk '{print $1}')" == "$expected_sha1" ]]; then
      printf '%s' "$expected_sha1" > "$verified_marker"
      return
    fi
    echo "Cached $(basename "$destination") does not match the pinned revision; replacing it."
  fi
  if [[ "${JAVBEACONSUBS_DOWNLOAD_MODELS:-true}" != "true" ]]; then
    echo "Missing model: $destination" >&2
    echo "Mount the model or set JAVBEACONSUBS_DOWNLOAD_MODELS=true." >&2
    exit 1
  fi
  echo "Downloading $(basename "$destination"); the first startup can take several minutes..."
  mkdir -p "$(dirname "$destination")"
  curl --fail --location --retry 5 --retry-delay 3 --output "${destination}.part" "$url"
  if [[ -n "$expected_sha1" ]]; then
    local actual_sha1
    actual_sha1="$(sha1sum "${destination}.part" | awk '{print $1}')"
    if [[ "$actual_sha1" != "$expected_sha1" ]]; then
      rm -f "${destination}.part"
      echo "Checksum mismatch for $(basename "$destination"): expected $expected_sha1, got $actual_sha1" >&2
      exit 1
    fi
  fi
  mv "${destination}.part" "$destination"
  if [[ -n "$expected_sha1" ]]; then
    printf '%s' "$expected_sha1" > "$verified_marker"
  fi
}

whisper_model="${JAVBEACONSUBS_WHISPER_MODEL:-/models/ggml-large-v3.bin}"
if [[ "$whisper_model" == "/models/ggml-large-v3.bin" ]]; then
  download_model "$whisper_model" \
    "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3.bin?download=true" \
    "ad82bf6a9043ceed055076d0fd39f5f186ff8062"
elif [[ ! -s "$whisper_model" ]]; then
  echo "Missing custom Whisper model: $whisper_model" >&2
  echo "Mount a whisper.cpp-compatible model at that path or select /models/ggml-large-v3.bin." >&2
  exit 1
fi
download_model "${JAVBEACONSUBS_VAD_MODEL:-/models/ggml-silero-v6.2.0.bin}" \
  "https://huggingface.co/ggml-org/whisper-vad/resolve/main/ggml-silero-v6.2.0.bin?download=true"

# Cohere Transcribe 2 (CrispASR GGUF) is cached so the UI can switch recognizers without a restart.
# A failed download only disables that option; it must not stop the container.
( download_model "${JAVBEACONSUBS_COHERE_MODEL:-/models/cohere-transcribe-2-q8_0.gguf}" \
  "https://huggingface.co/cstr/cohere-transcribe-2.0-GGUF/resolve/main/cohere-transcribe-2-q8_0.gguf?download=true" ) || echo "Cohere Transcribe 2 model unavailable; that recognizer will be disabled." >&2

if [[ "${JAVBEACONSUBS_ASR_BACKEND:-qwen}" == "qwen" ]]; then
  qwen_marker="${JAVBEACONSUBS_QWEN_READY_MARKER:-/models/huggingface/.javbeaconsubs-qwen-ready.json}"
  qwen_model="${JAVBEACONSUBS_QWEN_MODEL:-Qwen/Qwen3-ASR-1.7B}"
  qwen_revision="${JAVBEACONSUBS_QWEN_REVISION:-7278e1e70fe206f11671096ffdd38061171dd6e5}"
  aligner_model="${JAVBEACONSUBS_ALIGNER_MODEL:-Qwen/Qwen3-ForcedAligner-0.6B}"
  aligner_revision="${JAVBEACONSUBS_ALIGNER_REVISION:-c7cbfc2048c462b0d63a45797104fc9db3ad62b7}"
  if [[ ! -s "$qwen_marker" ]] || ! grep -Fq "$qwen_model" "$qwen_marker" || ! grep -Fq "$qwen_revision" "$qwen_marker" || ! grep -Fq "$aligner_model" "$qwen_marker" || ! grep -Fq "$aligner_revision" "$qwen_marker"; then
    if [[ "${JAVBEACONSUBS_DOWNLOAD_MODELS:-true}" != "true" ]]; then
      echo "Missing cached Qwen ASR and forced-alignment models." >&2
      exit 1
    fi
    echo "Caching Qwen Japanese ASR and forced-alignment models..."
    "${JAVBEACONSUBS_QWEN_PYTHON:-/opt/qwen-asr/bin/python}" "${JAVBEACONSUBS_QWEN_SCRIPT:-/app/asr/qwen_pipeline.py}" \
      --download-only \
      --qwen-model "$qwen_model" \
      --qwen-revision "$qwen_revision" \
      --aligner-model "$aligner_model" \
      --aligner-revision "$aligner_revision" \
      --ready-marker "$qwen_marker"
  fi
fi

if [[ "${JAVBEACONSUBS_ASR_BACKEND:-qwen}" == "reazon" ]] || [[ "${JAVBEACONSUBS_REAZON_ENABLED:-false}" == "true" ]]; then
  reazon_model="${JAVBEACONSUBS_REAZON_MODEL:-reazon-research/reazonspeech-nemo-v2}"
  reazon_marker="${JAVBEACONSUBS_REAZON_READY_MARKER:-/models/reazonspeech/.javbeaconsubs-ready}"
  if [[ ! -f "$reazon_marker" ]] || [[ "$(<"$reazon_marker")" != "$reazon_model" ]]; then
    if [[ "${JAVBEACONSUBS_DOWNLOAD_MODELS:-true}" != "true" ]]; then
      echo "Missing cached ReazonSpeech model: $reazon_model" >&2
      exit 1
    fi
    echo "Caching ReazonSpeech model $reazon_model..."
    "${JAVBEACONSUBS_REAZON_PYTHON:-/opt/reazon/bin/python}" "${JAVBEACONSUBS_REAZON_SCRIPT:-/app/asr/reazon_worker.py}" \
      --download-only --device cpu --model "$reazon_model" --ready-marker "$reazon_marker"
  fi
fi

puid="${PUID:-1000}"
pgid="${PGID:-${GID:-${GUID:-1000}}}"
if [[ ! "$puid" =~ ^[0-9]+$ ]] || [[ ! "$pgid" =~ ^[0-9]+$ ]]; then
  echo "PUID and PGID/GID/GUID must be numeric user and group IDs." >&2
  exit 1
fi

# Models are prepared as root, then the long-running service drops privileges.
# Application data and the writable Hugging Face cache are re-owned; media mounts
# must already permit this UID/GID.
mkdir -p /data/uploads
reazon_cache="${HF_HOME:-/models/huggingface}"
mkdir -p "$reazon_cache"
chown -R "$puid:$pgid" /data "$reazon_cache"
umask "${UMASK:-0002}"
# Intel Arc: the render node is root:render; grant the service user that group.
extra_groups=""
for node in /dev/dri/renderD* /dev/dri/card*; do
  [[ -e "$node" ]] || continue
  gid="$(stat -c %g "$node")"
  [[ "$gid" == "0" ]] && continue
  case ",$extra_groups," in *",$gid,"*) ;; *) extra_groups="${extra_groups:+$extra_groups,}$gid" ;; esac
done
if [[ -n "$extra_groups" ]]; then
  exec setpriv --reuid="$puid" --regid="$pgid" --groups="$extra_groups" "$@"
fi
exec setpriv --reuid="$puid" --regid="$pgid" --clear-groups "$@"
