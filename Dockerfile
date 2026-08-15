FROM golang@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd

ENV GOTOOLCHAIN=local \
    GOPROXY=off \
    GOSUMDB=off \
    GOMODCACHE=/go/pkg/mod \
    GOCACHE=/root/.cache/go-build \
    HTTP_ADDR=:8080
WORKDIR /workspace

COPY go.mod go.sum ./
RUN --network=none --mount=type=cache,target=/go/pkg/mod,sharing=locked go mod download
COPY . .
RUN --network=none --mount=type=cache,target=/go/pkg/mod,sharing=locked --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    rm -rf /tmp/source-check && \
    mkdir -p /tmp/source-check && \
    cp -a /workspace/. /tmp/source-check/ && \
    cd /tmp/source-check && \
    go version && \
    go env GOOS GOARCH GOTOOLCHAIN GOPROXY GOSUMDB && \
    go build ./... && \
    rm -rf /tmp/source-check

EXPOSE 8080
CMD ["bash"]
