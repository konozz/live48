#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
image=${1:-zuoyoufengyuan/live48:latest}
arch=${TARGETARCH:-amd64}
case "$arch" in
    amd64|arm64) ;;
    *) echo "Unsupported TARGETARCH: $arch" >&2; exit 1 ;;
esac

mkdir -p "dist/linux-$arch"
# All dependencies must already be in the local module cache. This avoids
# contacting GitHub, including for github.com/konozz/pocketgo.
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOPROXY=off GOSUMDB=off \
    go build -mod=readonly -trimpath -ldflags='-s -w' -o "dist/linux-$arch/live48" .

# Extra arguments can include --push or --load.
if [ "$#" -gt 0 ]; then shift; fi
docker buildx build --platform "linux/$arch" -t "$image" "$@" .
