FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates ffmpeg fonts-noto-cjk tzdata \
    && rm -rf /var/lib/apt/lists/*

ENV HOME=/data TZ=Asia/Tokyo
WORKDIR /data
RUN mkdir -p /data/Downloads /data/.cache

# Built locally by scripts/build-image.sh; no Go or GitHub access is needed here.
ARG TARGETARCH
COPY dist/linux-${TARGETARCH}/live48 /usr/local/bin/live48

STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/live48"]
CMD ["--help"]
