#!/bin/sh
set -eu

BASE_IMAGE='golang@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd'
IMAGE="${1:-}"
PLATFORM="${2:-}"
BUILDER=${BUILDER:-default}

if [ -z "$IMAGE" ]; then
  echo "用法: $0 <镜像名> linux/amd64|linux/arm64" >&2
  exit 2
fi

case "$PLATFORM" in
  linux/amd64|linux/arm64) ;;
  *)
    echo "用法: $0 <镜像名> linux/amd64|linux/arm64" >&2
    exit 2
    ;;
esac

if ! docker image inspect "$BASE_IMAGE" >/dev/null 2>&1; then
  echo "缺少已预热基础镜像: $BASE_IMAGE" >&2
  exit 3
fi

ARCH=${PLATFORM#linux/}
TAG="$IMAGE"
HOST_MANIFEST=$(mktemp)
CONTAINER_MANIFEST=$(mktemp)
cleanup() {
  rm -f "$HOST_MANIFEST" "$CONTAINER_MANIFEST"
}
trap cleanup EXIT INT TERM

echo "使用本地 buildx 和缓存断网构建 $PLATFORM -> $TAG"
docker buildx build \
  --builder "$BUILDER" \
  --platform "$PLATFORM" \
  --network none \
  --pull=false \
  --load \
  --tag "$TAG" \
  .

echo "验证镜像平台和默认命令"
ACTUAL_PLATFORM=$(docker image inspect "$TAG" --format '{{.Os}}/{{.Architecture}}')
DEFAULT_CMD=$(docker image inspect "$TAG" --format '{{json .Config.Cmd}}')
test "$ACTUAL_PLATFORM" = "$PLATFORM"
test "$DEFAULT_CMD" = '["bash"]'
printf '%s %s\n' "$ACTUAL_PLATFORM" "$DEFAULT_CMD"

echo "验证容器内源码、工具链和离线构建"
docker run --rm --platform "$PLATFORM" --network none "$TAG" bash -c '
  set -eu
  test "$PWD" = /workspace
  test ! -e /workspace/.git
  test -f /workspace/go.mod
  test -f /workspace/internal/tickets/service.go
  go version
  go env GOOS GOARCH GOTOOLCHAIN GOPROXY GOSUMDB
  test "$(go env GOTOOLCHAIN)" = local
  test "$(go env GOPROXY)" = off
  test "$(go env GOSUMDB)" = off
  go test ./... -count=1
  go build ./...
  go run ./cmd/server -self-test
'

echo "核对宿主 Docker context 与容器源码逐文件哈希"
find . -type f \
  ! -path './.git/*' \
  ! -path './.generation-logs/*' \
  ! -path './bin/*' \
  ! -name '*.log' \
  -print | LC_ALL=C sort | while IFS= read -r file; do
    shasum -a 256 "$file"
  done >"$HOST_MANIFEST"
docker run --rm --platform "$PLATFORM" --network none "$TAG" bash -c '
  cd /workspace
  find . -type f -print | LC_ALL=C sort | while IFS= read -r file; do
    sha256sum "$file"
  done
' >"$CONTAINER_MANIFEST"
diff -u "$HOST_MANIFEST" "$CONTAINER_MANIFEST"
shasum -a 256 "$HOST_MANIFEST"

echo "验证 bash 可启动"
docker run --rm --platform "$PLATFORM" --network none "$TAG" bash -c 'printf "bash startup ok: %s\n" "$BASH_VERSION"'
echo "$PLATFORM 断网构建、源码、工具链和 bash 启动验收通过"
