# Go CLI recipes of the command contract. `check` and `gate` are what the local preflight runs.

# The six release targets of `release.yml` (the build matrix of `ci.yml`).
targets := "linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"

# Static checks: formatting, and `go vet` for each target. The code selects Linux-only and Darwin-only
# paths with `runtime.GOOS`, so each target is vetted and compiled.
check:
    #!/usr/bin/env sh
    set -eu
    unformatted="$(gofmt -l .)"
    if [ -n "$unformatted" ]; then echo "gofmt: unformatted files:" >&2; echo "$unformatted" >&2; exit 1; fi
    for target in {{targets}}; do
        echo "go vet $target"
        GOOS="${target%/*}" GOARCH="${target#*/}" go vet ./...
    done

# The test suite.
test:
    go test ./...

# `go build` with CGO_ENABLED=0 for each target. The binaries are written to a temporary directory and removed.
build:
    #!/usr/bin/env sh
    set -eu
    out="$(mktemp -d)"
    trap 'rm -rf "$out"' EXIT
    for target in {{targets}}; do
        echo "go build $target"
        CGO_ENABLED=0 GOOS="${target%/*}" GOARCH="${target#*/}" go build -o "$out/bastionhub-${target%/*}-${target#*/}" .
    done

# Known vulnerabilities in the Go module dependencies. Needs the network, so it is not part of the gate;
# `.github/workflows/audit.yml` runs it. OSV-Scanner 2.7.1 runs outside the lock: it is not a dependency of
# this repository. The recipe runs the `osv-scanner` on `PATH` when that is 2.7.1, else the release binary
# it downloads and checks against its SHA-256.
audit:
    #!/usr/bin/env sh
    set -eu
    version=2.7.1
    if command -v osv-scanner >/dev/null 2>&1 && osv-scanner --version 2>/dev/null | grep -qx "osv-scanner version: $version"; then
        scanner=osv-scanner
    else
        case "$(uname -s)_$(uname -m)" in
            Darwin_arm64) target=darwin_arm64; sum=b22c02877a811c8f78956e8643efa554932b7378f590d13f8e97d4e9448a29f3 ;;
            Darwin_x86_64) target=darwin_amd64; sum=b8420d5485ba792626315f1bf9a5a2046e971d38eea75bf9090c38852dbc3b1b ;;
            Linux_arm64|Linux_aarch64) target=linux_arm64; sum=983d22fbad9724514e3fcc6acc83b5fa64c5ffa6b0d9f510028f22c1b223ff81 ;;
            Linux_x86_64) target=linux_amd64; sum=fb7dab19a8bd9bbe5c3189f09d4b7ee1820c9553a23bac202648a56efd2f6ee8 ;;
            *) echo "audit: no osv-scanner $version build for $(uname -s) $(uname -m)" >&2; exit 1 ;;
        esac
        dir=$(mktemp -d)
        trap 'rm -rf "$dir"' EXIT
        curl -fsSL -o "$dir/osv-scanner" "https://github.com/google/osv-scanner/releases/download/v$version/osv-scanner_$target"
        actual=$( (sha256sum "$dir/osv-scanner" 2>/dev/null || shasum -a 256 "$dir/osv-scanner") | cut -d" " -f1 )
        [ "$actual" = "$sum" ] || { echo "audit: osv-scanner_$target SHA-256 mismatch" >&2; exit 1; }
        chmod +x "$dir/osv-scanner"
        scanner="$dir/osv-scanner"
    fi
    "$scanner" scan source --recursive --config osv-scanner.toml .

# The deterministic gate CI runs.
gate: check test build

# Apply the formatter.
fix:
    gofmt -w .

# Switch to main and fast-forward it from origin; refuses local changes or a diverged main.
ff:
    #!/usr/bin/env sh
    set -eu
    if [ -n "$(git status --porcelain)" ]; then echo "ff: the working tree has changes" >&2; exit 1; fi
    git switch main
    git fetch origin main
    git merge --ff-only origin/main
