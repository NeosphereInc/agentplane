# Test and build release binaries

## Building from source

From the engine directory, build `./agent-engine` with Go 1.25 or later.

```sh
(cd cmd/agent-engine && go build -o ../../agent-engine .)
```

## Tests and release binaries

Run these commands from the engine directory with Go 1.25 or later.

```sh
go test -race ./...
(cd mcptools && go test -race ./...)
(cd host && go test -race ./...)
(cd cmd/agent-engine && go test -race ./...)
output=$(mktemp -d)
./scripts/build-release.sh 0.1.1 "$output"
ls "$output"
```

The build script produces Linux and macOS binaries for amd64 and arm64, plus SHA-256 checksums.
