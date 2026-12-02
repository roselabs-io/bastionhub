# Known vulnerabilities in the Go module dependencies (needs the network).
audit:
    go install golang.org/x/vuln/cmd/govulncheck@latest
    "$(go env GOPATH)/bin/govulncheck" ./...
