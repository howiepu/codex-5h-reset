#!/usr/bin/env bash
set -euo pipefail

plugin_version=${1:?请指定插件版本 X.Y.Z}
python3 -c 'import re, sys; assert re.fullmatch(r"\d+\.\d+\.\d+", sys.argv[1]), "版本必须是 X.Y.Z"' "$plugin_version"
project_dir=$(cd -- "$(dirname -- "$0")/.." && pwd)
mkdir -p "$project_dir/dist"
build_container="codex-5h-reset-build-$$"
trap 'docker rm -f "$build_container" >/dev/null 2>&1 || true' EXIT

docker run --rm --name "$build_container" --platform linux/amd64 \
  -v "$project_dir:/src" -w /src \
  -e GO_VERSION="$(go env GOVERSION)" -e PLUGIN_VERSION="$plugin_version" \
  quay.io/pypa/manylinux2014_x86_64 \
  bash -euo pipefail -c '
    curl -fsSL --retry 3 "https://go.dev/dl/${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tar.gz
    tar -C /usr/local -xzf /tmp/go.tar.gz
    export PATH="/usr/local/go/bin:$PATH" GOTOOLCHAIN=local
    mkdir -p dist
    CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -buildvcs=false -buildmode=c-shared \
      -ldflags "-s -w -X main.version=$PLUGIN_VERSION" -o dist/codex-5h-reset.so .
    max_glibc=$(readelf --version-info dist/codex-5h-reset.so | sed -n "s/.*Name: GLIBC_\([0-9.]*\).*/\1/p" | sort -Vu | tail -n 1)
    test -n "$max_glibc"
    test "$(printf "2.17\n%s\n" "$max_glibc" | sort -V | tail -n 1)" = 2.17
    printf "共享库最高 GLIBC 要求：%s\n" "$max_glibc"
    /opt/python/cp312-cp312/bin/python3 scripts/abi_smoke.py dist/codex-5h-reset.so "$PLUGIN_VERSION"
  '
