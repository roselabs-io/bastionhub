# Known vulnerabilities in the Go module dependencies (needs the network).
audit:
    go install golang.org/x/vuln/cmd/govulncheck@latest
    "$(go env GOPATH)/bin/govulncheck" ./...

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
