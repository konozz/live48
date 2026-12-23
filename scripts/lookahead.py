"""Run a list of ended replays, downloading at most one replay ahead."""
import argparse
import subprocess


def run(binary, command, ids, options):
    marker = "Processing segments" if command == "get" else "Extracting frames"
    for pos, live_id in enumerate(ids):
        ahead = None
        args = [binary, command, live_id, *options]
        with subprocess.Popen(args, stdout=subprocess.PIPE, text=True) as current:
            for line in current.stdout:
                print(line, end="", flush=True)
                if line.strip() == marker and ahead is None and pos + 1 < len(ids):
                    ahead = subprocess.Popen(
                        [binary, command, ids[pos + 1], *options, "--prefetch-only"],
                        stdout=subprocess.DEVNULL,
                    )
            code = current.wait()
        # Don't let the next command race the cache writer or start after a refusal.
        next_code = ahead.wait() if ahead is not None else 0
        if code or next_code:
            raise SystemExit(code or next_code)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", default="./live48")
    parser.add_argument("command", choices=["get", "visuals"])
    parser.add_argument("ids", nargs="+")
    parser.add_argument("--prefix-bytes", type=int)
    args = parser.parse_args()
    if not all(i.isascii() and i.isdigit() for i in args.ids):
        parser.error("expected numeric Live IDs")
    options = []
    if args.prefix_bytes is not None:
        if args.command != "visuals":
            parser.error("--prefix-bytes requires visuals")
        options = ["--prefix-bytes", str(args.prefix_bytes)]
    run(args.binary, args.command, list(dict.fromkeys(args.ids)), options)
