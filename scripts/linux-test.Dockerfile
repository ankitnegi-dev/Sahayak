# Linux parity image for the integration suite.
#
# The deployment target is Linux and CI installs ffmpeg on the runner, so the
# local Linux run must include it too. Building this once keeps repeated runs
# fast instead of installing ffmpeg inside every docker run.
FROM golang:1.26.12

RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/*

# Pin goose so the parity run applies migrations the same way on every host.
RUN go install github.com/pressly/goose/v3/cmd/goose@v3.30.2
