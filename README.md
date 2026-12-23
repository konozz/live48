# live48

`live48` downloads live audio and danmaku, and can optionally keep the video for danmaku burning.

Commands:

- `list` lists recent live records for an owner
- `get` saves audio, available danmaku, replay metadata and stills
- `visuals` adds stills to an existing completed recording
- `clip` retrieves a replay interval using a fresh playlist
- `watch` monitors owners and downloads newly available lives
- `burn` turns that `.lrc` into an `.ass` subtitle file and burns it into the video

## Requirements

- Go
- `ffmpeg` available in `PATH`
- Pocket48 API credentials in environment variables

Before using `live48 get`, set both of these variables:

```sh
export POCKET_TOKEN='your-pocket-token'
export POCKET_PA='your-pocket-pa'
```

`POCKET_TOKEN` is used as the Pocket48 API `token` header, and `POCKET_PA` is used as the `pa` header. If either value is empty, `live48 get` fails before requesting live info.

If you keep them in `~/.zshrc`, open a new shell or reload it before running the command:

```sh
source ~/.zshrc
```

## Usage

List recent live records for an owner:

```sh
go run . list --limit 10 <ownerid>
```

`--limit` defaults to 10. `list` calls the Pocket48 history API once and truncates the returned rows locally if needed.

Download a live audio track by live ID:

```sh
go run . get <liveid>
```

By default, `get` remuxes the downloaded TS segments directly into `.m4a` without transcoding and removes the TS files afterwards.

Keep the video as well:

```sh
go run . get <liveid> --video
```

Burn the danmaku into a video that `get` already downloaded:

```sh
go run . burn <liveid>
```

`burn` fails if the video has not been downloaded yet. To download video and burn in one go:

```sh
go run . get <liveid> --video --burn
```

Run in test mode, which downloads only the first 10 TS segments:

```sh
go run . get <liveid> --test
```

Pass `--test` to `burn` as well to work on a `-test` download.

Watch multiple owners and download new lives:

```sh
go run . watch --interval 10s --initial 3 <ownerid1>,<ownerid2>
```

`watch` stores progress in `~/.cache/live48.json` as a simple owner-to-latest-liveid map. On first run, it checks the latest `--initial` lives for each owner. A live whose playlist is not ready yet is left unseen and retried on the next poll. If the target `.m4a` already exists, `watch` treats that live as downloaded and advances the cached liveid.

### Download location

`get`, `watch`, `burn` and Notion audio discovery share one download parent.
Use `--output-dir` to override `LIVE48_OUTPUT_DIR`. The default is `~/Downloads`.
Use the same parent for later commands. The watch cache and Notion queue keep
their existing locations.

```sh
live48 get 1341186051671920640 --video --output-dir "$HOME/Recordings"
export LIVE48_OUTPUT_DIR="$HOME/Recordings"
live48 burn 1341186051671920640  # requires an existing MP4 and LRC
```

New recordings use `PARENT/YYYY-MM/NAME-YYMMDD-HHMM-LIVEID`. Both the month
and the timestamp come from the replay start (`ctime` in milliseconds) in
`Asia/Shanghai`, regardless of the host time zone or download date. For example,
with `LIVE48_OUTPUT_DIR=/Volumes/Nora/live48-data` the new path would be

```text
/Volumes/Nora/live48-data/2026-12/GNZ48-唐果-261219-2314-1341186051671920640
```

On macOS, a path under `/Volumes/<drive>/` requires that volume to be mounted.
The CLI searches the selected parent, its `YYYY-MM` directories and its `old`
directory for the exact Live ID. Test recordings stay separate. If a verified
monthly MP4/M4A pair coexists with an original under `old`, the monthly copy
is used without removing the archive. Other ambiguous matches stop processing.
Existing same-name, nonempty M4A files are reused
in place even without a marker. Notion still requires a matching completion
marker for automatic discovery. If an existing recording lacks video,
`get --video` stops to avoid overwriting the audio. Choose `--video` on the
initial download when video is needed. Watch skips existing audio.

`get` writes `.m4a` and `.lrc` by default. With `--video`, it also writes `.mp4`; `burn` adds `.danmaku.ass` and `.danmaku.mp4`.

New `get` and `watch` downloads require ffmpeg and ffprobe. Before deleting TS files,
they create a private `visuals/` directory containing:

- `source.m3u8` (original playlist, may contain temporary signed URLs, keep private)
- `index.json` (Live ID, owner, title, UTC start and ordered segment starts/durations in seconds)
- `thumbnails/` (JPEG up to 320 px wide, roughly every 30 seconds)
- `stills/` (up to 15 original-resolution JPEGs)

Audio-only sources omit both image directories. Image names are approximate
elapsed HH-MM-SS.mmm at the nearest sampled segment start. The index,
file names and clip intervals all use cumulative EXTINF durations. Remuxed
audio and wall-clock LRC times can drift from this timeline. Use the nearest
thumbnail to locate a scene before clipping. Existing recordings are skipped. Test mode
retains the original playlist but only indexes the sample.

### Add stills to an existing recording

```sh
go run . visuals <liveid> --prefix-bytes 262144
```

The recording must have a nonempty M4A and a matching completion marker. If two
folders share an ID, pass `--archive-dir /path/to/recording` under the configured
output parent. The command uses the existing LRC when available. It leaves audio,
video and danmaku untouched and skips recordings with an existing visual index.

The command samples the same segments as `get`, with 100 concurrent requests.
By default it fetches each sampled segment in full. The optional byte limit asks
for the beginning of each segment and falls back to the whole segment if the
first video packet sequence cannot be isolated. The saved playlist and timeline
still cover the whole replay. Use `--proxy http://127.0.0.1:8080` to route metadata,
playlist and segment requests through the same proxy without direct fallback.

The default segment timeout is 120 seconds with no retries. To reduce the
wait for a stalled segment, use `--segment-timeout 25s --segment-retries 2`.
Up to three retries are allowed for timeouts, interrupted transfers and HTTP
502 or 504 without Retry-After. Retries stay on the same route. A refusal or
rate limit stops the job. Check the cause before resuming.

By default every planned sample is required. `--allow-missing-percent 2` allows
up to 2% of the planned samples, rounded down, to be omitted after transient
request failures exhaust the configured attempts. The first segment is always
required. Access refusals and rate limits stop the job regardless of this option.
When samples are omitted, `visuals/missing-samples.json` records the planned
sample count and zero-based missing segment numbers in the full playlist.
The original timeline and thumbnail schedule are preserved.

Rerunning the same command reuses finished segments from
`.visuals-cache/<liveid>/` under the output parent. Once extraction succeeds the
command publishes `visuals/` as a unit and removes the temporary cache.

### Overlap two replays

For a list of ended Live IDs, run
`python3 scripts/lookahead.py get ID1 ID2 ID3` or
`python3 scripts/lookahead.py visuals ID1 ID2 ID3 --prefix-bytes 262144`.
The script expects a local `./live48` binary and exits on failure.

For custom queues, while replay A prints `Processing segments` (get) or `Extracting frames`
(visuals), start **one** lookahead job for replay B in the same output root:

- For audio and chat, run `live48 get B --prefetch-only` to stage the TS files.
- For existing audio, run `live48 visuals B --prefetch-only` with the same
  archive directory and sampling options as the subsequent visuals command.

Wait for both commands to succeed before running B without `--prefetch-only`.
The normal command refreshes the playlist and reuses cached segments. Only
the normal run creates final outputs. Keep enough disk space for both replays.
Stop on access refusals or rate limits. Do not combine get prefetch with
`--test`, `--video` or `--burn`.

### Optional MediaPipe still selection

Run `./scripts/setup-visuals.sh` once with uv, curl and shasum installed.
It sets up Python 3.12, MediaPipe and two checksum-verified models in
`~/.local/share/live48-visuals`. The Go binary embeds the scoring script.
No extra flags or network model downloads are needed during capture.

For each video the script runs once on local samples. Face and Pose Landmarker
estimate smiles, eye closure, mouth opening, face framing, tilt and visible
shoulders. The ranking also rewards varied expressions, sharpness, brightness,
visual differences, time separation and nearby LRC reactions. In split screens
it favors the left pane and may select a guest. Shoulder visibility is only a
proxy for outfit coverage. Missing runtime, failed inference or no eligible
faces fall back to the built-in Pigo detector. The stock Docker image uses Pigo.

To retrieve a scene later, supply elapsed times and a new local MP4 filename:

```sh
live48 clip 1341186051671920640 1h28m30s 1h29m30s scene.mp4
```

This needs API credentials and a replay still available on the server. It downloads
only overlapping whole segments and reports the actual interval. The destination
filesystem must support hard links. No existing recording is required.

Burning requires an `ffmpeg` built with libass. The regular Homebrew `ffmpeg`
formula does not include it — install `ffmpeg-full` and put it first in `PATH`.

## Docker

The runtime image includes FFmpeg (with libass) and CJK fonts. The Go binary is
cross-compiled locally, so neither the image build nor the deployment server
needs to fetch Go packages from GitHub. Source code and credentials are excluded
from the Docker build context.

Build and push an x86_64 Linux image using dependencies already in your local
Go module cache:

```sh
./scripts/build-image.sh zuoyoufengyuan/live48:latest --push
```

If dependencies are missing, run `go mod download` on a machine with access to
them first. For an ARM64 server, prefix the build command with `TARGETARCH=arm64`.
Use `--load` instead of `--push` to load an image into local Docker.

On the server, copy `compose.yaml` and `.env.example` into a deployment directory,
then configure the credentials and comma-separated owner IDs:

```sh
cp .env.example .env
chmod 600 .env
# Edit .env before starting.
docker compose pull
docker compose up -d
docker compose logs -f --tail 100
```

Downloads persist in the host user's `~/Downloads`, and watch progress in
`./cache/live48.json`. Set `LIVE48_UID` and `LIVE48_GID` in `.env` to the host
user's numeric IDs (`id -u` and `id -g`) so downloaded files belong to that user.
Set `LIVE48_INITIAL=0` to skip existing lives on the first run for an uncached
owner. Stop monitoring with `docker compose down`; the persistent directories
are retained. To update, run `docker compose pull && docker compose up -d`.

The image can also run other commands:

```sh
docker run --rm zuoyoufengyuan/live48:latest watch --help
docker run --rm --env-file .env -v "$PWD/downloads:/data/Downloads" \
  zuoyoufengyuan/live48:latest get <liveid> --video
```

## Notion integration

Notion integration is opt-in. Existing download-only commands still work without
Notion credentials. It uses the public Notion API (version `2026-03-11`) with no
additional Go dependencies.

### Setup

Create a Notion internal integration with **Read content** and **Insert content**
capabilities, and grant it access to your live database. Keep its secret in your
own protected runtime environment; do not commit it or paste it into chat.
The connected Notion app in an assistant does not supply a token to this CLI.

Set `NOTION_TOKEN` securely on the machine running `live48`. Set the non-secret
`NOTION_DATA_SOURCE_ID` to the data source ID, not the database/view/page ID.
Set this value to the data source ID of the database you explicitly intend to
use. No database ID is supplied by default. When switching databases, use a
separate `--notion-state` file; an existing queue is bound to its original data
source.

The current property mapping is `Live ID` (rich text), `标题` (title), `人物`
(select), `日期` (date in China time), and `类型` (select, `直播`). Existing person
options 唐果, 王睿琦, 林舒晴, and 朱怡欣 are matched, including group-prefixed names
such as `GNZ48-朱怡欣`. Unknown names are left unset rather than adding schema
options. Existing rows found by exact Live ID are preserved, not overwritten.

### Watch and create database entries

```sh
live48 watch --notion --initial 0 <ownerid1>,<ownerid2>
```

Notion discovery runs separately from downloading, so an unavailable recording
or slow download does not block new database entries. `--initial` applies
independently to the recording cache and the Notion queue. Use `--initial 0` to
baseline an uncached owner without importing old lives, or `--initial 3` to queue
its three latest records. Discovery still uses the existing recent-history API;
it is polling, not a push/live-start subscription, and cannot guarantee recovery
of records that disappear from that API during a long outage.

### Optional audio upload and AI Meeting Notes

```sh
live48 watch --notion --notion-audio --initial 0 <ownerid1>,<ownerid2>
```

`--notion-audio` explicitly enables sending completed `.m4a` files to Notion and
attaching an audio block, then creating AI Meeting Notes inside the corresponding database page. It requires
the integration user's AI Meeting Notes entitlement and applicable workspace
upload capacity. Without this flag, only database metadata is sent.

The downloader now writes audio to a temporary file, renames it after successful
processing, and writes an `.m4a.complete` marker. Only marked, non-test audio is
eligible for upload. Legacy audio files are not uploaded automatically, and
existing recordings are not redownloaded merely to create a marker. Do not add
markers to incomplete files. Audio is uploaded as `audio/mp4`, using single-part
uploads up to 20 MiB and 10 MiB multipart chunks above that size (maximum 5 GiB;
your workspace may impose lower limits). Unattached failed uploads expire.

AI transcription and summary generation are asynchronous. The queue polls the
meeting block until `notes_ready`; `transcription_failed` is retained for manual
review. The default transcription language is explicitly `zh-CN` to avoid unreliable
automatic detection for Chinese broadcasts. Use `--notion-language` to override it. This feature uses the
public [Create Meeting Note API](https://developers.notion.com/reference/create-meeting-note),
not browser automation. Real workspace entitlement and end-to-end API behavior
must be verified after configuring the runtime integration.

### Queue, retries, and recovery

```sh
live48 notion status
live48 notion sync
live48 notion sync --audio
```

The queue is stored independently in `~/.cache/live48-notion.json` (override with
`--notion-state /path/to/queue.json`). Keep this file across upgrades and restarts.
It contains discovery progress, live metadata, page/upload/meeting IDs, and retry
state; it never stores your token. Writes use private permissions, an atomic
rename, and filesystem synchronization. A process lock permits only one writer
per queue, while `status` can read the latest snapshot during a running watch.
Stop the watcher before running a separate `sync` process against its queue.

Failed entries remain queued with backoff. Every page create first queries the
remote database for the Live ID, including after restart. An uncertain page
create (for example, a lost response or server error) is **query-only** until the
page can be found: it is not blindly repeated. An uncertain meeting-note create
also stops automatic creation, because that API is not idempotent. Inspect
Notion and the queue before manually resolving such cases; do not delete the
queue to force retries. Already existing duplicate Live IDs are reported rather
than choosing a page. Run only one writer for this database across machines:
Notion does not enforce a unique Live ID or provide atomic query-and-create.

`--notion` cannot be combined with `--test`. Automated tests use local mock HTTP
servers and do not write to your real database or upload recordings.

For Docker, set `NOTION_TOKEN`, `NOTION_DATA_SOURCE_ID`, and `LIVE48_NOTION=true`
in the protected server environment. Set `LIVE48_NOTION_AUDIO=true` only when
ready to enable audio uploads and AI summaries. Alternatively, use
`LIVE48_NOTION_UPLOAD_ONLY=true` to attach audio without AI. Both features default to false.
The existing cache volume also persists the Notion queue. Rebuild the image on
the Mac with cached Go modules, then deploy separately when ready; changing this
checkout does not update a running server or your installed binary.

For an existing full recording without a completion marker, or recovery from an
interruption between finalizing the audio and writing its marker, first inspect
the recording and stop the Notion watcher. Explicitly register it without
uploading:

```sh
live48 notion register-audio <liveid> /path/to/full-recording.m4a --confirm-complete
live48 notion sync --audio
```

The live must already be in the queue. Registration refuses entries with an
existing or uncertain meeting, and never assumes an arbitrary legacy file is
complete. Restart the watcher after registration, or continue using `sync`.

To avoid treating a live HLS snapshot as a full recording, `get` and `watch` now
wait for the media playlist's `#EXT-X-ENDLIST`. Notion metadata can still be
created as soon as the history API reports the live. Sources that never publish
an end marker remain pending rather than generating summaries from partial audio.


### Audio modes and service limits

```sh
# Sync page metadata only.
live48 notion sync

# Attach completed audio without transcription or summaries.
live48 watch --notion --notion-upload-only --initial 0 <ownerid>
live48 notion sync --upload-only

# Process eligible recordings across the queue, reusing attached audio.
live48 notion sync --audio
```

AI requires `--audio` for sync or `--notion-audio` for watch. Keep the full
recording until `ffprobe` verifies its duration. The CLI applies no local duration
budget. It preserves historical `ai_reservations` and can process old
`waiting_for_local_budget` entries on the next requested AI sync. Remove legacy
`--notion-ai-hours` and `LIVE48_NOTION_AI_HOURS` settings when migrating.
An explicit zero still prevents AI. Positive values no longer limit usage.
Use upload-only to stage files for later processing.

Notion controls availability. HTTP 429, a quota or rate-limit error, or a
`Retry-After` header pauses the entire Notion queue, including subsequent
invocations. Local recording and discovery can continue. Check
`live48 notion status` for the saved service error, including any retry instruction.
The client redacts credentials and URLs. Stop submitting across all helpers and
machines. Keep the queue and any attached audio intact.

Wait for any indicated delay and confirm that service access has recovered.
Check existing pages, audio and meeting blocks by Live ID before continuing.
Stop any watcher holding the queue lock, then run
`live48 notion confirm-limit-cleared` to acknowledge recovery locally.
This command refuses early clearance and sends no requests. It leaves uncertain
writes protected. Resume only the intended entries. Use `sync --audio` only
when the whole pending queue is in scope.

### Transcription language and token compatibility

Chinese broadcasts use an explicit `zh-CN` language hint by default. Change it
with `--notion-language`, or set `NOTION_LANGUAGE` in the runtime environment.
The command-line flag takes precedence. Use `auto` only when automatic language
detection is intended; it omits the API language field.

```sh
live48 notion sync --audio --notion-language zh-CN
live48 watch --notion --notion-audio --notion-language zh-CN <ownerid>
```

The language setting applies only to newly created meeting notes. It does not
regenerate, edit, or duplicate notes that already exist. The requested language
is recorded with a new meeting attempt in the queue.

`NOTION_LIVE48_TOKEN` is accepted as a compatibility fallback when `NOTION_TOKEN`
is unset or empty. If both are set, `NOTION_TOKEN` takes precedence. Neither token
is printed or stored in the queue. No existing shell configuration is changed.
