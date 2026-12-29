# Known vulnerabilities in the Go module dependencies with OSV-Scanner (needs the network).
audit:
    #!/usr/bin/env bash
    set -euo pipefail
    version="2.7.1"
    # Run osv-scanner from the PATH when it is the pinned version; else fetch that release.
    if command -v osv-scanner >/dev/null 2>&1 \
        && osv-scanner --version 2>/dev/null | grep -q "^osv-scanner version: ${version}$"; then
        exec osv-scanner scan source --recursive --config osv-scanner.toml .
    fi
    os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    arch="$(uname -m)"
    case "${os}/${arch}" in
        linux/x86_64)
            asset="osv-scanner_linux_amd64"
            expected="fb7dab19a8bd9bbe5c3189f09d4b7ee1820c9553a23bac202648a56efd2f6ee8" ;;
        linux/aarch64)
            asset="osv-scanner_linux_arm64"
            expected="983d22fbad9724514e3fcc6acc83b5fa64c5ffa6b0d9f510028f22c1b223ff81" ;;
        darwin/x86_64)
            asset="osv-scanner_darwin_amd64"
            expected="b8420d5485ba792626315f1bf9a5a2046e971d38eea75bf9090c38852dbc3b1b" ;;
        darwin/arm64)
            asset="osv-scanner_darwin_arm64"
            expected="b22c02877a811c8f78956e8643efa554932b7378f590d13f8e97d4e9448a29f3" ;;
        *)
            echo "no OSV-Scanner ${version} release for ${os}/${arch}; put osv-scanner ${version} on the PATH" >&2
            exit 1 ;;
    esac
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL -o "${tmp}/osv-scanner" "https://github.com/google/osv-scanner/releases/download/v${version}/${asset}"
    if command -v sha256sum >/dev/null 2>&1; then
        echo "${expected}  ${tmp}/osv-scanner" | sha256sum -c -
    else
        echo "${expected}  ${tmp}/osv-scanner" | shasum -a 256 -c -
    fi
    chmod +x "${tmp}/osv-scanner"
    "${tmp}/osv-scanner" scan source --recursive --config osv-scanner.toml .

# The test suite.
test:
    go test ./...

# Formatting check, vet and tests, as the CI check job runs them for the host platform.
gate:
    test -z "$(gofmt -l .)"
    go vet ./...
    go test ./...

# Applies gofmt.
fix:
    gofmt -w .

# Switches to main and fast-forwards it from origin.
ff:
    test -z "$(git status --porcelain)"
    git switch main
    git pull --ff-only origin main
