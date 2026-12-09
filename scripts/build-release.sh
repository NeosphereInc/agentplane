#!/usr/bin/env bash
# Build a complete release in a caller-supplied empty directory.
set -euo pipefail
if [[ $# != 2 || ! $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Usage: $0 MAJOR.MINOR.PATCH OUTPUT_DIRECTORY" >&2
  exit 2
fi
version=$1
mkdir -p "$2"
output=$(cd "$2" && pwd)
if [[ -n $(ls -A "$output") ]]; then
  echo "Choose an empty output directory: $output" >&2
  exit 2
fi
cd "$(dirname "$0")/../cmd/agent-engine"
host_module=$(cd ../../host && go list -m)
for os in linux darwin; do
  for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false \
      -ldflags "-s -w -X ${host_module}.Version=$version" -o "$output/agent-engine-$os-$arch" .
  done
done
cd "$output"
if command -v sha256sum >/dev/null; then
  sha256sum agent-engine-* > SHA256SUMS
else
  shasum -a 256 agent-engine-* > SHA256SUMS
fi
