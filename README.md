# live48

`live48` downloads a live video, extracts audio, and can burn danmaku into the video.

The work is split into two commands:

- `get` downloads the video, extracts the audio track, and downloads the raw danmaku `.lrc`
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

Download a live by live ID:

```sh
go run . get <liveid>
```

Burn the danmaku into a video that `get` already downloaded:

```sh
go run . burn <liveid>
```

`burn` fails if the video has not been downloaded yet. To do both in one go:

```sh
go run . get <liveid> --burn
```

Run in test mode, which downloads only the first 10 TS segments:

```sh
go run . get <liveid> --test
```

Pass `--test` to `burn` as well to work on a `-test` download.

Outputs are written under `~/Downloads`.

`get` writes `.mp4`, `.m4a` and `.lrc`; `burn` adds `.danmaku.ass` and `.danmaku.mp4`.

Burning requires an `ffmpeg` built with libass. The regular Homebrew `ffmpeg`
formula does not include it — install `ffmpeg-full` and put it first in `PATH`.
