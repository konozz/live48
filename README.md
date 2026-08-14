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
