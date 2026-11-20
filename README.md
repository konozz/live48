# live48

`live48` downloads live audio and danmaku, and can optionally keep the video for danmaku burning.

The work is split into two commands:

- `list` lists recent live records for an owner
- `get` downloads the audio track and raw danmaku `.lrc`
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

Outputs are written under `~/Downloads`.

`get` writes `.m4a` and `.lrc` by default. With `--video`, it also writes `.mp4`; `burn` adds `.danmaku.ass` and `.danmaku.mp4`.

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
live48 watch --notion --notion-audio --notion-ai-hours 2 --initial 0 <ownerid1>,<ownerid2>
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
live48 notion sync --audio --notion-ai-hours 2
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
in the protected server environment. Set `LIVE48_NOTION_AUDIO=true` and an explicit `LIVE48_NOTION_AI_HOURS` budget only when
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
live48 notion sync --audio --notion-ai-hours 2
```

The live must already be in the queue. Registration refuses entries with an
existing or uncertain meeting, and never assumes an arbitrary legacy file is
complete. Restart the watcher after registration, or continue using `sync`.

To avoid treating a live HLS snapshot as a full recording, `get` and `watch` now
wait for the media playlist's `#EXT-X-ENDLIST`. Notion metadata can still be
created as soon as the history API reports the live. Sources that never publish
an end marker remain pending rather than generating summaries from partial audio.


### Stage audio separately and control AI usage

The account's reported allowance is 10 hours per user per day. The public API
does not document how that limit applies to API requests, its reset time, or a
specific quota-exhaustion error. This CLI cannot see manual Notion use or usage
from other machines. Its local budget is a safety control, not a guarantee of
remaining account allowance.

Choose one stage explicitly:

```sh
# Metadata only. No files or AI processing.
live48 watch --notion --initial 0 <ownerid>

# Attach completed audio, but do not start transcription or summaries.
live48 watch --notion --notion-upload-only --initial 0 <ownerid>
live48 notion sync --upload-only

# Start AI only with a user-selected rolling-24-hour local budget.
# This example allows at most two hours; choose based on your remaining allowance.
live48 notion sync --audio --notion-ai-hours 2
```

There is no default AI budget: zero disables AI and an AI request without an
explicit positive budget is rejected before work starts. Budgets must not exceed
10 hours. `ffprobe` measures recording duration before starting AI. The queue
reserves that duration durably before sending the non-idempotent request and
retains reservations for 24 hours. Documented validation/authentication/access/not-found/rate-limit rejections
release only that request's reservation. Uncertain outcomes retain their
reservation, since consumption cannot be verified. Do not reset or
split the queue to evade this accounting. Budget exhaustion leaves the entry in
`waiting_for_local_budget`; later watch polls or `sync --audio` can resume it.
Other Notion use must be allowed for by choosing a smaller budget.

Upload-only attaches an ordinary audio block to the database page, so it remains
available after the one-hour unattached-upload expiry. It does not start any AI.
Later AI processing uses that stored audio block, without uploading it again.
Keep the local file until duration measurement has succeeded. This mode does not
use `kickoff_summary:false`, which would still start transcription.

API rejections are reported as their HTTP status, not guessed to be quota errors.
They leave the entry pending and do not prevent recording or database-page
creation. To defer all AI after a rejection, restart with metadata-only or
upload-only mode. Already started Notion jobs are not canceled by changing modes.


### Transcription language and token compatibility

Chinese broadcasts use an explicit `zh-CN` language hint by default. Change it
with `--notion-language`, or set `NOTION_LANGUAGE` in the runtime environment.
The command-line flag takes precedence. Use `auto` only when automatic language
detection is intended; it omits the API language field.

```sh
live48 notion sync --audio --notion-ai-hours 2 --notion-language zh-CN
live48 watch --notion --notion-audio --notion-ai-hours 2 --notion-language zh-CN <ownerid>
```

The language setting applies only to newly created meeting notes. It does not
regenerate, edit, or duplicate notes that already exist. The requested language
is recorded with a new meeting attempt in the queue.

`NOTION_LIVE48_TOKEN` is accepted as a compatibility fallback when `NOTION_TOKEN`
is unset or empty. If both are set, `NOTION_TOKEN` takes precedence. Neither token
is printed or stored in the queue. No existing shell configuration is changed.
