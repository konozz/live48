# live48

`live48` downloads a live video, extracts audio, and can generate danmaku subtitle files.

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

Run in test mode, which downloads only the first 10 TS segments:

```sh
go run . get <liveid> --test
```

Outputs are written under `~/Downloads`.
