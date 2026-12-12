# JAVBeacon Subtitles

A Go subtitle service optimized for Japanese dialogue in JAV, GIGA/tokusatsu heroine action, and similarly difficult material. It accepts a browser upload, exact media files, or folders; queues jobs; extracts clean mono audio with FFmpeg; runs a Japanese-forced Qwen-first recognition pipeline; and writes atomic SRT, ASS, and diagnostic JSON outputs. Jobs survive restarts in an embedded SQLite database.

Generated SRT files are strict subtitle payloads beginning directly with cue `1`; generator comments are intentionally excluded because non-standard headers can prevent players such as Haruna from loading them. Readability normalization runs after translation, preserves every word, and splits oversized cues using, in order: existing Qwen forced-alignment anchors, then, when no trustworthy anchors exist, proportional redistribution of the original timing envelope by visible-character weight. It never invents text and always keeps every child cue inside its source cue's start/end. Splitting only happens when the source duration can hold every child at the configured minimum cue duration; otherwise the cue is wrapped to two lines and left at its original timing.

Generator identity and integrity live primarily in the existing `.subtitles.json` project/job metadata. When enabled, a portable `<name>.srt.json` sidecar contains the same `javbeaconsubs.subtitle-provenance.v1` record and SHA-256 of the exact SRT bytes. A matching hash is `valid`; edited subtitles are `modified`; the old first-line marker is recognized read-only as `legacy` and is never written to new files.

## Why this pipeline is different

The old implementation auto-detected the language, removed short lines, and sent isolated fragments to MyMemory/Google-free translation. The primary pipeline now forces Japanese in Qwen3-ASR-1.7B, uses recall-biased padded dialogue detection, validates suspicious text before timing it, and rejects impossible or out-of-order timestamps instead of silently collapsing hours of audio into one subtitle.

Balanced mode (the default) runs [Qwen3-ASR-1.7B](https://huggingface.co/Qwen/Qwen3-ASR-1.7B) for every detected region, retries only genuinely suspicious lexical output once without context, and then verifies unresolved candidates with Whisper Large-v3. Whisper clips are hard-bounded to 30 seconds and grouped into one CUDA-capable process instead of reloading Large-v3 per segment. [Qwen3-ForcedAligner-0.6B](https://huggingface.co/Qwen/Qwen3-ForcedAligner-0.6B) supplies timing without replacing canonical ASR text; material aligner omissions fall back to timing-only or VAD timing. Fast skips normal fallback ASR, while prompt leakage still receives its existing no-context Qwen retry. Models run in separate lifecycle phases so they do not all occupy GPU memory at once.

Two English modes are available:

- `direct`: the Qwen Japanese transcript remains canonical, while the existing Whisper speech-to-English path supplies a legacy fully local English track. It is retained for compatibility, not maximum quality.
- `contextual`: the validated Japanese transcript is translated through an OpenAI-compatible chat endpoint with neighboring dialogue and an optional glossary. This is the recommended high-quality mode. Ollama's `/v1`, LocalAI, vLLM, and compatible hosted APIs work.
- `none`: Japanese transcription only.

Go remains the service and orchestration layer. The Qwen-first pipeline runs in a dedicated Python worker process per media file; `whisper.cpp` is the targeted Balanced fallback and also powers legacy direct translation. Reazon remains available as an experimental standalone compatibility backend but is inactive in normal Qwen jobs.

## Docker Compose for Intel Arc GPUs (XPU)

For Intel Arc (Alchemist/Battlemage) hosts use the separate XPU image. It needs only `/dev/dri` (no NVIDIA toolkit):

```sh
docker compose -f compose.xpu.yaml up --build -d
```

Cohere Transcribe 2 (CrispASR, Vulkan) can be selected in Settings → Recognition model & hardware. Qwen3-ASR and the aligner run through PyTorch XPU; whisper.cpp uses Vulkan. ReazonSpeech is not included in this image. An Arc A380 has 6 GB of VRAM; the pipeline's phases load one model at a time, so it fits, but expect slower throughput than a desktop NVIDIA card. Use Settings → Hardware acceleration to switch to CPU-only when needed.

## Docker Compose for NVIDIA GPUs (CUDA)

The default Compose stack is NVIDIA/CUDA accelerated and uses host GPU device `0` by default. It includes pinned ReazonSpeech v3 tooling and a pinned whisper.cpp fallback with CUDA VMM disabled, explicitly reserves the NVIDIA device, and enables the `compute` capability for CUDA plus `utility` for `nvidia-smi` health checks. Install the NVIDIA driver and NVIDIA Container Toolkit on the Docker host first.

The CUDA image defaults to architecture targets `75;86` and two compiler workers. `CUDA_ARCHITECTURES` can be changed for a different NVIDIA generation, and `WHISPER_BUILD_JOBS` can be raised on build hosts with more memory. The conservative defaults prevent GitHub-hosted runners from being overwhelmed by simultaneous CUDA compiler processes.

Compose bind-mounts the configurable `JAVBEACONSUBS_MODELS_PATH` at `/models`. Qwen3-ASR-1.7B, Qwen3-ForcedAligner-0.6B, the checksum-verified Whisper fallback, and Silero assets are downloaded on first startup into that persistent cache. ReazonSpeech weights are cached only when its standalone backend or explicit compatibility flag is enabled. Hugging Face snapshots and ready markers reuse unchanged model revisions across container rebuilds; model weights are never baked into the image. `JAVBEACONSUBS_DATA_PATH` is mounted at `/data` for SQLite and uploaded files.

Qwen ASR/aligner and ReazonSpeech are Apache-2.0 licensed. Qwen integration uses the official `qwen-asr` 0.0.6 package, while ReazonSpeech tooling is pinned to its official v3.0.0 commit. Qwen and NeMo run in isolated Python environments because they require different Transformers releases; both reuse one shared PyTorch/CUDA runtime. The first image build is substantially larger than whisper.cpp-only because it includes PyTorch and NVIDIA NeMo; subsequent GHCR builds reuse BuildKit layers, while model weights remain in the host-mounted cache rather than the image.

Set `PUID` and `PGID` in `.env` to the numeric IDs of the host account that should own generated subtitles, uploads, and SQLite data (`id -u` and `id -g` show the usual values). `GID` and `GUID` are accepted as compatibility aliases when `PGID` is blank. The container prepares models as root, fixes ownership of `/data`, and then runs JAVBeaconSubs as that unprivileged numeric user/group. Every media bind mount must grant that owner write access; generated SRT files are group-readable and group-writable.

```sh
cp .env.example .env
# Set an external API token and any host paths you want to expose.
docker compose up --build -d
docker compose logs -f javbeaconsubs
```

Verify that Docker can see the NVIDIA GPU before starting the service:

```sh
docker run --rm --gpus all nvidia/cuda:12.9.0-base-ubuntu22.04 nvidia-smi
```

Open `http://localhost:8097`, or the port selected by `SUBTITLE_PORT`. The application listener, published port, and health check all use that same value. Application state, uploaded media, and `javbeaconsubs.db` live under `JAVBEACONSUBS_DATA_PATH`. Models live under `JAVBEACONSUBS_MODELS_PATH`, outside the Docker build context, so rebuilding or replacing the container does not copy or download `large-v3` again.

When upgrading an installation that used the previous named Docker volume, copy its database and uploads into `JAVBEACONSUBS_DATA_PATH` before starting this version. Docker does not migrate named-volume contents into a host bind mount automatically; the old volume is not deleted.

`NVIDIA_GPU_DEVICE_ID=0` selects the first GPU. Run `nvidia-smi -L` on the host and change it in `.env` when the intended NVIDIA GPU has another device index. The model revision is pinned to upstream SHA-1 `ad82bf6a9043ceed055076d0fd39f5f186ff8062`. A verified marker avoids hashing 2.9 GiB on every start; the model is replaced only when missing, corrupt, or the pinned revision changes.

For a host without NVIDIA support, use the standalone CPU definition:

```sh
docker compose -f compose.cpu.yaml up --build -d
```

`MEDIA_PATH` is only a convenient default mount at `/media`; it is not an allowlist. The service accepts any file or folder path visible inside the container and never scans a mount automatically. Add as many read/write bind mounts as needed, preferably preserving the same host and container path so JAVBeacon can submit paths without translation:

```yaml
services:
  javbeaconsubs:
    environment:
      PUID: "1000"
      PGID: "1000"
    volumes:
      - type: bind
        source: /mnt/data
        target: /mnt/data
        bind:
          propagation: rslave
      - "/srv/archive:/srv/archive"
```

For NFS media that can mount late or reconnect after sleep, bind a **stable local parent** above the NFS mountpoint. For example, when the host mounts NFS at `/mnt/data/movies`, bind `/mnt/data` and submit `/mnt/data/movies` to the API. Set `MEDIA_PATH=/mnt/data` to expose the same tree at `/media/movies`, or use the path-preserving bind shown above. Compose uses `rslave` for its `/media` bind, so host mounts and remounts underneath that parent appear inside an already running container without restarting it. Additional NFS binds must also use `rslave`. Binding the NFS mountpoint itself can leave Docker attached to the old mount after a remount.

For an existing installation that submits `/collections/jav/MOVIE.mp4` while the host NFS mount is `/srv/example/media`, replace the direct `/srv/example/media/collections:/collections` bind with a stable parent bind and an alias:

```yaml
services:
  javbeaconsubs:
    environment:
      JAVBEACONSUBS_MEDIA_ALIAS: /collections=/srv/example/media/collections
    volumes:
      - type: bind
        source: /srv/example
        target: /srv/example
        bind:
          propagation: rslave
```

Do not keep the old direct `/collections` bind: it would cover the alias and retain the stale NFS mount. The alias does not need the NFS share to be present when the container starts; jobs can use `/collections/...` after the host share becomes available. Changes to bind mounts require one container recreation.

If `/collections` is already a direct Docker mount, startup now warns and continues, but that mount will still be vulnerable to a stale NFS bind after remount. Remove the direct bind and recreate the container to get the stable-parent behavior. Existing symlinks are updated when the configured alias target changes; an empty placeholder directory is converted into a symlink. A non-empty, non-mounted directory is rejected rather than overwritten.

The host parent mount must have `shared` propagation. Check it with `findmnt -T /mnt/data -o TARGET,PROPAGATION`; if it says `private`, arrange `mount --make-rshared /mnt/data` on the host before starting Docker Compose, and make that host mount setup persistent across boot. The NFS mount must still reconnect on the host; Docker cannot repair an unavailable NFS server. After changing a bind source or propagation, recreate the container once with `docker compose up -d --force-recreate`, then later NFS mounts should become visible without further restarts. Avoid creating subtitles in the empty underlying mountpoint while NFS is offline.

To attach this service to an existing JAVBeacon Compose network, set `JAVBEACON_NETWORK` to that network's actual Docker name and add the optional overlay:

```sh
docker compose -f compose.yaml -f compose.javbeacon.yaml up --build -d
```

JAVBeacon can then address this API by its Compose service name, `http://javbeaconsubs:8097`. Keep `MEDIA_PATH` pointed at the same host media tree JAVBeacon uses so a submitted JAVBeacon path maps predictably to `/media/...` here.

## Native install

Requirements: Go 1.25+, FFmpeg, Python 3, `qwen-asr` 0.0.6, Qwen3-ASR-1.7B, Qwen3-ForcedAligner-0.6B, and `whisper-cli` with multilingual `large-v3`. ReazonSpeech NeMo tooling remains optional for the experimental standalone backend.

```sh
cp config.example.json config.json
# Edit the model paths.
go test ./...
go build -o javbeaconsubs ./cmd/javbeaconsubs
./javbeaconsubs -config config.json
```

The Python suite includes an opt-in real Whisper-wrapper smoke test. Point it at a short known-good Japanese speech WAV and the same binary/model used in production:

```sh
JAVBEACONSUBS_WHISPER_SMOKE_WAV=/path/to/japanese-speech.wav \
JAVBEACONSUBS_WHISPER_SMOKE_MODEL=/models/ggml-large-v3.bin \
JAVBEACONSUBS_WHISPER_SMOKE_BINARY=/app/build/bin/whisper-cli \
python3 -m unittest asr.test_qwen_pipeline.PipelineUtilitiesTest.test_real_whisper_wrapper_smoke
```

Open `http://127.0.0.1:8097`.

There is no application-level path allowlist. Native installs can process any readable path supplied through the API. Containers can process any path mounted into the container. Because submitted paths can cause media to be read and subtitles to be written beside it, protect remotely reachable installations with `JAVBEACONSUBS_API_TOKEN` and a trusted reverse proxy.

Authentication and translation credentials have separate purposes:

- The web interface uses a username/password account stored in SQLite. On first launch it asks you to create the administrator account, then uses a secure, HTTP-only session cookie. Optional `JAVBEACONSUBS_WEB_USERNAME` and `JAVBEACONSUBS_WEB_PASSWORD` values can seed the first account for unattended deployments.
- `JAVBEACONSUBS_API_TOKEN` is only for JAVBeacon, curl, and other external REST clients. Send it as `Authorization: Bearer <token>` or `X-API-Key: <token>`. It is never required in the browser after web login.
- `JAVBEACONSUBS_TRANSLATION_API_KEY` is sent as a Bearer credential to the configured OpenAI-compatible endpoint only when contextual translation is used. It is not used to access JAVBeaconSubs. Leave it blank for direct Whisper translation or an unauthenticated local endpoint such as Ollama.
- `JAVBEACONSUBS_JAVBEACON_BASE_URL` and `JAVBEACONSUBS_JAVBEACON_API_KEY` (or the `javbeacon.base_url`/`javbeacon.api_key` config fields) point at a JAVBeacon instance for optional release-metadata lookups (`javbeacon_release_id`/`release_external_id`). The API key is the one shown in JAVBeacon's own Settings (sent as `Authorization: Bearer <key>`). Leave both blank to skip JAVBeacon lookups entirely — manual `release_title`/`release_story` still work.

## Web interface

The workspace opens on **Dashboard**, with spacious activity cards showing the current video's cover, title, processing phase, progress, ETA, and links to JAVBeacon and Stash. **Job history** groups completed jobs and jobs needing attention; **New subtitle job** has its own page. **Schedules** manages recurring scans. **Configuration** brings translation and integrations, recognition and vocabulary, models, and API installation guidance together under one navigation item.

The dashboard fits the viewport, with compact counts in the header, one focused job, and the next four releases. Use the job arrows to move through active batches. **Job history** scrolls inside its panel and loads further pages automatically. Open **View batch** or **Details & downloads** to inspect a job; its searchable release list loads another 12 files as you scroll, with expandable stories and paths and individual subtitle downloads. Schedules have a separate editor organized into Source, Timing, Processing, and Release filters.

The dashboard refreshes lightweight summaries every five seconds while visible. Detailed job payloads are loaded only when inspected. SQLite maintains summary records and searchable job text atomically with durable job saves, and existing databases are backfilled once without changing job state. REST clients retain the full paginated job response by default; `GET /api/v1/jobs?view=summary` opts into the lightweight response.

File outcomes use the same labels and colors in the dashboard and batch details: **Completed** means new subtitles were written, **Skipped** means existing subtitles were kept, and **Failed** means processing was attempted and failed. Untouched files in a stopped job are **Not processed**. Select an outcome count to open its filtered file list. The dashboard includes the six most recent filename results. Batch progress is separate from current-file progress, and ETA remains unavailable until actual processing supplies a timing sample.

Output write access is checked before recognition. Contextual translation retries a transient request failure once; cancellation and permanent errors do not retry. Adjust saved translation timeout and batch size for slower providers in Configuration.

The job form opens on **Server paths** by default and separates the normal workflow from a collapsible Advanced options area:

- **Upload one file** streams one video/audio file into managed storage. Supporting browsers securely retain the last selected file handle and start the next Browse action in that location; other browsers retain whatever location their native picker supports. A web page cannot direct a client file dialog to an arbitrary container path, so when no local location is available the form displays the first Server paths entry and provides **Use server path** instead. When processing finishes, English SRT/ASS, optional Japanese SRT/ASS, and diagnostic JSON downloads appear on its job card. `.ass` export is on by default and can be turned off per job (or by default for every job via `output.write_ass` in configuration) to generate only `.srt` files.
- **Server paths** accepts one or more exact files and/or folders already visible to the service. Folder traversal happens only when requested.

Enable **Only translate recent JAVBeacon releases** and enter a number of days. The service resolves an inclusive cutoff from the current UTC date whenever the job starts. The choice and day count are remembered in browser storage across page and service reloads; scheduled values are stored in SQLite. Files that do not match a JAVBeacon release, have no valid release date, or predate the boundary are not translated; every included and excluded file remains visible in the job's Discovery & release decisions report.

The canonical content profiles are `standard`, `jav`, and `giga`; legacy `tokusatsu` and `akiba` inputs normalize to `giga`. Their Qwen hints are deliberately minimal Japanese-only strings to prevent prompt text leaking into subtitles. Profile and recognition accuracy can each be Auto, explicitly selected, or resolved independently per file by case-insensitive path mappings in the Profiles tab. **Also keep Japanese** writes `.ja.srt` and `.ja.ass` from the canonical Japanese transcript without another ASR pass.

Pipeline `qwen-first-v2.5` rejects punctuation-only ASR output, splits oversized VAD and fallback regions near local energy valleys, and bounds tiny unaligned vocalizations around the strongest speech-like activity. Fast uses Qwen plus alignment only, except its existing no-context prompt-leak recovery. Balanced retries genuinely suspicious lexical Qwen output once without context, then sends only strong unresolved lexical candidates to one supported multi-file Whisper Large-v3 process. High Accuracy additionally verifies a controlled set of long or medium-confidence lexical lines. Vocalizations and timing/alignment-only problems never invoke Whisper. Qwen primary and retry phases share one terminating child process, so its complete PyTorch CUDA context is gone before Whisper starts; the aligner loads only after Whisper exits. With `JAVBEACONSUBS_WHISPER_DEVICE=auto`, at least 4096 MB free VRAM is required before attempting full Large-v3 CUDA, otherwise the selective batch goes directly to the reliable CPU path. A CUDA allocation/initialization failure still retries the whole batch once on CPU using `JAVBEACONSUBS_WHISPER_CPU_TIMEOUT_SECONDS` (7200 by default).

Whisper CPU fallback defaults to 12 threads after a focused 4/8/12/16-thread benchmark on a 16-logical-CPU host. Decode remains at beam 5/best-of 5 because the faster settings were not yet proven against both full correction sets. Tune `JAVBEACONSUBS_WHISPER_THREADS`, `JAVBEACONSUBS_WHISPER_BEAM_SIZE`, and `JAVBEACONSUBS_WHISPER_BEST_OF` explicitly if your hardware has been benchmarked. Diagnostics record these effective values, model path/size/quantization, CUDA preflight, allocator state, process-exit cleanup, and fallback value grouped by reason.

Compare an old and new debug export without printing dialogue using `PYTHONPATH=asr python3 asr/compare_diagnostics.py old.subtitles.json new.subtitles.json`. The report includes long/tiny/punctuation row counts, fallback benefit, alignment totals, runtime, and RTF.

The Profiles tab also manages the bundled Japanese Recognition Vocabulary v1 and Translation Glossary v2. Recognition vocabulary contains Japanese recognition guidance only and is never blindly substituted or injected wholesale into Qwen. Translation mappings inherit Global plus JAV or GIGA scope and are filtered to terms occurring in the active translation window. Title/series overrides take precedence when present.

The separate **Settings** tab switches between direct local translation, Japanese-only transcription, and higher-quality contextual translation. It stores the endpoint URL, model, key, batching, timeout, scene-gap threshold, translation-memory preference, and glossaries in SQLite. Saved API keys are never returned to the browser; leaving the key blank keeps the existing value.

Contextual requests use scene-aware windows with up to three preceding rows and one following row, stopping at the configured `context_gap_ms` silence boundary (8 seconds by default). Timestamps remain local and are never included in translation requests. Rows are serialized compactly as `[id,t,text]`, and a payload budget prevents the selected window from exceeding the previous serializer's request payload for the same transcript and batch.

The legacy free-form `glossary` remains supported. The optional `structured_glossary` separates global `style` rules from Japanese `terms`; style rules are always included, while a term mapping is sent only when its Japanese source appears in that request's dialogue. There is no fixed mapping-count limit, and large glossaries are indexed once per translation job so each batch checks only plausible candidates. Optional exact translation memory is scoped to one submitted job, normalizes whitespace, and deliberately excludes very short reactions.

The Settings tab can import UTF-8 `.txt` mapping files using one `Japanese=English` entry per line. Blank lines and identical duplicate sources are removed automatically. Conflicting translations for the same normalized Japanese source are rejected instead of silently choosing one. Imports merge with mappings already in the editor and remain local to the browser until **Save settings** is selected.

The repository includes an optional [Japanese-to-English JAV base glossary](mappings/japanese-english-jav-mappings-base.txt) that can be imported from the Settings tab and adapted for your collection. It focuses on high-confidence vocabulary used in JAV, GIGA/tokusatsu heroine action, and Akiba-web-style adult/action content. It is intentionally not a general Japanese dictionary: ambiguous everyday words are excluded where a forced mapping could damage the contextual translation. Only mappings whose Japanese term occurs in the current dialogue window are sent to the contextual translation provider.

The same tab can run post-processing after a successful subtitle job. Choose a Bash script mounted under `/scripts`, or an HTTP webhook sent through curl. The full terminal job JSON is supplied to standard input/request body. Bash scripts also receive `JAVBEACONSUBS_JOB_ID`, `JAVBEACONSUBS_EXTERNAL_ID`, `JAVBEACONSUBS_STATUS`, and `JAVBEACONSUBS_FILES`. Both Bash and curl are included in the image, and post-processing status/errors appear on the job card.

`JAVBEACONSUBS_SCRIPTS_PATH` controls the host directory mounted read-only at `/scripts`. Post-processing settings and write-only webhook credentials persist in SQLite.

Running activity cards show the current absolute path, filename, file number, resolved recognition mode/profile and their sources, live ASR phase progress, and an estimated completion time. History is server-side paginated (25/50/100), supports case-insensitive `*` wildcard filtering over job name, filename, and full path, and can export selected Japanese/English subtitles and diagnostics as a collision-safe streaming ZIP with `manifest.json`.

SQLite stores the job request, state, progress, results, and JAVBeacon correlation ID. Queued or running jobs found after an unclean restart are marked failed rather than silently left running forever. SQLite uses WAL mode and a busy timeout; one database file is sufficient for the deliberately small worker pool.

## Translation usage and limits

The default `translation.mode=direct` uses local whisper.cpp and therefore consumes no OpenAI API tokens, ChatGPT messages, or Codex five-hour/weekly allowance.

The example contextual endpoint, `http://host.docker.internal:11434/v1`, is local Ollama. It also consumes no OpenAI usage. “OpenAI-compatible” describes the HTTP protocol; it does not mean requests automatically go to OpenAI.

If `translation.base_url` is changed to `https://api.openai.com/v1` and an OpenAI API key is supplied, calls are billed to that API account using the selected model's input/output token rates. API billing and API rate limits are separate from ChatGPT/Codex plan limits. Exact usage depends on dialogue length; completed job results record input/output/total tokens, batch and row counts, and tokens per source minute whenever the endpoint returns standard usage metadata. Enter the provider's current input/output price per million tokens in Settings to also record estimated cost and cost per source hour. Prices default to zero because an OpenAI-compatible endpoint does not identify its provider or billing rate reliably.

## CUDA recovery and VRAM behavior

Each media file runs in a separate ASR pipeline process, and Qwen primary/retry inference additionally shares one short-lived child process. Child exit destroys the otherwise persistent PyTorch CUDA allocator/context before the batched Whisper process starts; Whisper exits before the forced aligner loads. Models are reused across each relevant segment batch but are not kept resident between phases or jobs. The service records `nvidia-smi`, PyTorch allocated/reserved/peak memory, an idle CUDA-context baseline, cleanup excess, and a debug-only metadata sweep of surviving tensors without retaining tensor data.

Automatic GPU reset is disabled by default because NVIDIA refuses to reset a primary/display GPU. If the Qwen worker fails, its process exit first releases its CUDA context; configured CPU and whole-file compatibility fallbacks can then run. Whisper output is rejected when a segment exceeds the configured safety limit, preventing the observed multi-hour tail from being reported as successful.

On a dedicated compute GPU, guarded reset can be enabled with `JAVBEACONSUBS_GPU_AUTO_RESET=true`. The service will try the reset and one GPU retry, then still fall back to CPU when enabled. A genuinely wedged host driver can require a host driver/module reload or reboot; a container cannot safely force-reset the active display GPU.

CPU fallback can be disabled when a hard failure is preferred:

```sh
JAVBEACONSUBS_GPU_FALLBACK_CPU=false docker compose up -d
```

## JAVBeacon REST contract

Create one job from any mixture of files and folders. This curl example recursively scans `/mnt/data/movies` while preserving existing subtitle files:

```sh
curl --fail-with-body --request POST 'http://localhost:8097/api/v1/jobs' \
  --header 'Authorization: Bearer YOUR_API_TOKEN' \
  --header 'Content-Type: application/json' \
  --data '{
    "inputs": ["/mnt/data/movies"],
    "recursive": true,
    "overwrite": false,
    "keep_japanese": true,
    "write_ass": true,
    "auto_detect_release": true,
    "release_within_days": 30,
    "asr_mode": "balanced",
    "profile": "jav",
    "debug_mode": false
  }'
```

The equivalent request body, including optional JAVBeacon integration fields, is:

```http
POST /api/v1/jobs
Content-Type: application/json

{
  "inputs": [
    "/mnt/data/movies/ABC-123.mkv",
    "/srv/archive/incoming/batch-7"
  ],
  "recursive": true,
  "overwrite": false,
  "keep_japanese": true,
  "write_ass": false,
  "asr_mode": "high_accuracy",
  "profile": "giga",
  "debug_mode": true,
  "auto_detect_release": true,
  "external_id": "javbeacon-movie-4182",
  "callback_url": "http://127.0.0.1:8080/api/subtitles/callback",
  "release_external_id": "ADN-803",
  "javbeacon_release_id": 12345,
  "release_title": "",
  "release_story": ""
}
```

The response is `202 Accepted`, immediately includes a queued job, and sets `Location: /api/v1/jobs/{id}`. Filesystem discovery and JAVBeacon matching continue asynchronously while `phase`, `progress`, `current_path`, `current_file_number`, and `message` update. JAVBeacon can then:

- `GET /api/v1/jobs/{id}` — poll one job.
- `GET /api/v1/jobs?page=1&page_size=50&filter=*SPSF*` — paginated/filterable history.
- `POST /api/v1/jobs/export` — stream selected job artifacts and a manifest as ZIP.
- `GET /api/v1/events` — server-sent `job` events for live UI updates.
- `DELETE /api/v1/jobs/{id}` — cancel queued/running work.
- `GET /api/v1/health` — dependency and model readiness.
- `GET /api/v1/backends` — the `transcription_backend`/`translation_backend` identities a job started right now would write into a completed subtitle's `.en.srt.json` provenance sidecar, for example `{"transcription_backend":"Qwen/Qwen3-ASR-1.7B","translation_backend":"gpt-5.6-luna"}`. The JAVBeacon Stash plugin compares these, byte for byte, against what is already recorded in a scene's sidecar to detect stale subtitles before offering to regenerate them.
- `GET /api/v1/settings` and `PUT /api/v1/settings` — read/update persistent translation and post-processing settings (credentials are write-only).

### Scheduled jobs

The Schedules tab and `/api/v1/schedules` API store multiple independent recurring job templates in SQLite. Each schedule has its own paths and job options. Supported recurrence forms are every N hours, daily at a fixed time, every N days at a chosen time, and selected weekdays at a fixed time. `timezone` accepts an IANA timezone such as `Europe/Amsterdam`, so wall-clock times follow daylight-saving changes.

```json
{
  "name": "Nightly JAV scan",
  "enabled": true,
  "cadence": "daily",
  "interval": 1,
  "time_of_day": "03:00",
  "timezone": "Europe/Amsterdam",
  "job": {
    "inputs": ["/mnt/data/movies"],
    "recursive": true,
    "overwrite": false,
    "profile": "jav",
    "asr_mode": "balanced",
    "debug_mode": true,
    "keep_japanese": true,
    "write_ass": true,
    "auto_detect_release": true,
    "release_within_days": 30
  }
}
```

- `GET /api/v1/schedules` — list schedules and their next/last run details.
- `POST /api/v1/schedules` — create a schedule.
- `PUT /api/v1/schedules/{id}` — replace a schedule or enable/pause it.
- `DELETE /api/v1/schedules/{id}` — delete the schedule without removing jobs it created.
- `POST /api/v1/schedules/{id}/run` — immediately queue one job without changing the next automatic run.

For `cadence: "hourly"`, omit `time_of_day` and `weekdays`. Daily schedules require `time_of_day` in 24-hour `HH:MM` form; use interval `1` for a simple fixed time every day. Weekly schedules require `time_of_day` and one or more full lowercase names in `weekdays`, for example `"weekdays":["monday","wednesday","saturday"]`. The legacy singular `weekday` field remains accepted. The nested `job` object accepts the same fields as `POST /api/v1/jobs`.

Jobs created by automation include `schedule_id` and `schedule_name` in their job record and display their source schedule in Activity.

The browser single-file endpoint is multipart `POST /api/v1/jobs/upload` with a `file` field and optional `external_id`, `callback_url`, `overwrite`, `keep_japanese`, `write_ass`, `asr_mode`, `profile`, `debug_mode`, `auto_detect_release`, `release_within_days`, `release_external_id`, `javbeacon_release_id`, `release_title`, and `release_story` fields. The legacy `asr_profile` field and the older `only_new_releases` plus `release_start_date` combination remain accepted. For JSON and multipart jobs, omitting `keep_japanese` uses `output.keep_japanese` from service configuration, and omitting `write_ass` uses `output.write_ass` (`true` by default).

For manual scans, single-file uploads, and each schedule's `job` object, `"overwrite_if_model_newer": true` replaces an existing English subtitle only when its verified `.subtitles.json` or `.en.srt.json` provenance records an older numeric GPT translation model (for example, GPT-5.6 to GPT-6). It does not treat a different model family or tier as proof of an upgrade. Add `"overwrite_unverified_provenance": true` to also replace subtitles whose provenance is missing, invalid, or edited; this second option requires the first. Both default to false. `"overwrite": true` remains the unconditional override. For multipart uploads, send the same names as `true`/`false` form fields.

Set `"only_watchlist": true` in a JSON job or nested schedule `job`, or send `only_watchlist=true` in a multipart upload, to translate only files whose matched JAVBeacon release has `watchlist: true`. The option automatically enables release matching. Unmatched, non-watchlisted, and ambiguously matched files are excluded before transcription and reported in `scan_results`; a JAVBeacon outage likewise cannot admit a file by accident. It can be combined with `release_within_days` to require both Watchlist membership and a recent release date. Existing-subtitle and overwrite behavior is unchanged. The web form and schedule editor expose the same option.

The two output fields are independent and have the same behavior in JSON, multipart, and the web form:

- `"keep_japanese": true` always retains the Japanese `.ja.srt` track.
- `"write_ass": true` exports `.en.ass`; it also exports `.ja.ass` when `keep_japanese` resolves to `true`.
- `"write_ass": false` generates SRT files only, so Japanese retention produces `.ja.srt` but never `.ja.ass`.

Generated files are available through `GET /api/v1/jobs/{id}/outputs/{zeroBasedResultIndex}/{en|ja|en-ass|ja-ass|json|en-provenance|ja-provenance}`; the `-ass` outputs return `404` for a job that had ASS export disabled.

If `callback_url` is supplied, the terminal job document is POSTed there. `external_id` round-trips unchanged so JAVBeacon can associate it with its own movie or task record.

All release fields are optional and every existing client/job keeps working unchanged. When auto-detection is disabled, `release_external_id` (a catalog/DVD code such as `ADN-803`) falls back to `external_id` when omitted. With auto-detection enabled, `external_id` remains a correlation value and does not prevent media-based matching. When `javbeacon.base_url`/`javbeacon.api_key` are configured (see below), a supplied `javbeacon_release_id` or `release_external_id` is resolved against JAVBeacon's own `GET /api/releases/{id}` / `GET /api/releases?video_id=...` endpoints. Exact IDs take precedence.

Set `"auto_detect_release": true` (JSON), send `auto_detect_release=true` (multipart), or enable the matching web checkbox to resolve each discovered media file automatically. The lookup order is deterministic and case-insensitive: exact full file path against `GET /api/releases?stash_file_path=...`, filename without its extension against `GET /api/releases?video_id=...`, then that filename with ASCII hyphens removed against the same `video_id` endpoint. For example, `/p2p/http/ADN-816.mp4` tries the path, `ADN-816`, and `ADN816`; a direct lower-case lookup such as `video_id=ssis-001` is also valid. There is no fuzzy matching, and ambiguous matches fail instead of selecting an arbitrary release. Full-path matching requires JAVBeacon v1.0.71 or newer and requires both containers to see the same media path; filename fallback still works when their mount paths differ.

Set `"release_within_days": 30` to translate only positively matched JAVBeacon releases dated within the last 30 days. The cutoff is inclusive, is recalculated from the current UTC date for every job (including each scheduled run), and automatically enables release matching. Zero or omission disables the rolling filter. Unknown, missing-date, and older releases are excluded conservatively and listed in `scan_results` with their match state and reason. For backward compatibility, `"only_new_releases": true` with an explicit `"release_start_date": "YYYY-MM-DD"` remains supported.

Matched `release_title`/`release_story` values are auto-filled unless supplied manually (manual values always win). The resolved job document also carries `release_title_source`, `release_story_source`, `release_lookup_method`, `release_lookup_matched`, `release_lookup_error`, `release_provider`, `release_date`, `release_stash_file_path`, and (when the matched release is locally present in the operator's StashApp library) `release_stash_scene_id`/`release_stash_url`. Folder jobs expose independently resolved entries in `file_release_metadata`. Release metadata is translation context only — it is never sent to speech recognition and never changes the recognized Japanese text.

Each completed file result and its `.subtitles.json` project include a compact `release_context` diagnostic block when release metadata was resolved. It records the external/internal ID, title/story presence, metadata sources, actual lookup method, match state, and whether the guarded context reached at least one successful contextual-translation request. It deliberately does not duplicate the title or full story text. Translation usage also records title/story-context use, Japanese-script leak and selective-repair counts, repair successes, and proper-name variant flags.

External clients send `Authorization: Bearer …` or `X-API-Key: …` to `/api/*` requests. Browser requests are authorized by the web login session instead; the browser never stores or asks for the external API token.

## Backups and updates

Back up `JAVBEACONSUBS_DATA_PATH` to preserve SQLite history and uploaded files. SQLite's main database, WAL, and SHM files must be captured together while the service is running; the simplest consistent backup is to stop the container first. `docker compose down` preserves both host directories. Models are ordinary files under `JAVBEACONSUBS_MODELS_PATH`.

## Versioned releases

`VERSION` is the release source for normal `main` builds. To publish a version, update `VERSION` and `CHANGELOG.md`, commit those changes, then create and push the matching `v` tag (for example `v0.3.0`). The publish workflow injects that version into the application, publishes `latest`, commit, and semantic-version GHCR tags, and creates the matching GitHub release. A tag version should always match `VERSION`.

## Quality profile

For the highest-quality Japanese-to-English output, use the default Qwen backend, High Accuracy for the hardest titles (Balanced is usually the better speed/quality tradeoff), GPU acceleration, and `translation.mode=contextual` with a strong Japanese-capable instruction model. Put global preferences in `structured_glossary.style` and recurring Japanese names or vocabulary in `structured_glossary.terms`; the legacy `translation.glossary` remains available. `direct` mode avoids a separate translation model but remains a compatibility path without wider dialogue context.

The Qwen path uses recall-biased, configurable pre/post padding and a 30-second maximum region. Ambiguous vocalizations are retained and scored rather than expanded into invented sentences. Do not compensate for noisy recognition by deleting all short segments—Japanese reactions are often short.
