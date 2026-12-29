package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	bastionmcp "github.com/roselabs-io/bastionhub/mcp"
	"github.com/urfave/cli/v3"
)

func mcpEndpoints(context.Context) ([]bastionmcp.Endpoint, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfg.Endpoints))
	for name := range cfg.Endpoints {
		names = append(names, name)
	}
	sort.Strings(names)
	endpoints := make([]bastionmcp.Endpoint, 0, len(names))
	for _, name := range names {
		ep := cfg.Endpoints[name]
		endpoints = append(endpoints, bastionmcp.Endpoint{Name: name, Port: ep.Port, User: ep.User, Description: ep.Description})
	}
	return endpoints, nil
}

func mcpTunnels(ctx context.Context) ([]bastionmcp.Tunnel, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	if len(cfg.Endpoints) == 0 {
		return []bastionmcp.Tunnel{}, nil
	}
	tunnels, _, _, err := readTunnelStatus(ctx, cfg)
	return tunnels, err
}

func mcpCmd(ctx context.Context, cmd *cli.Command) error {
	server := bastionmcp.NewServer(version, mcpEndpoints, mcpTunnels)
	switch cmd.String("transport") {
	case "stdio":
		return server.Run(ctx, &mcp.StdioTransport{})
	case "http":
		return serveMCPHTTP(ctx, server)
	default:
		return cli.Exit("--transport must be stdio or http", 1)
	}
}

func mcpTokenPath() string {
	if p := os.Getenv("BASTIONHUB_MCP_TOKEN_FILE"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "bastionhub", "mcp-token")
}

// writeMCPToken writes a fresh token to path with mode 0600. An existing file
// is removed first, so the token is never written into a file of another mode
// or through a symlink.
func writeMCPToken(path string) (string, error) {
	token, err := newAdminToken()
	if err != nil {
		return "", fmt.Errorf("generating MCP token: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("removing %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("creating %s: %w", path, err)
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		f.Close()
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("writing %s: %w", path, err)
	}
	return token, nil
}

// serveMCPHTTP serves the MCP server on HTTPAddress until SIGINT or SIGTERM.
// The bearer token file exists only while the listener is open.
func serveMCPHTTP(ctx context.Context, server *mcp.Server) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", bastionmcp.HTTPAddress)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	path := mcpTokenPath()
	token, err := writeMCPToken(path)
	if err != nil {
		listener.Close()
		return cli.Exit(err.Error(), 1)
	}
	defer os.Remove(path)
	httpSrv := &http.Server{Handler: mcpPathHandler(bastionmcp.HTTPHandler(server, token))}
	fmt.Printf("bastionhub MCP listening at http://%s%s\n", bastionmcp.HTTPAddress, bastionmcp.HTTPPath)
	fmt.Printf("Bearer token in %s (0600); it is deleted when the server stops.\n", path)
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(listener) }()
	select {
	case err := <-errc:
		return cli.Exit(err.Error(), 1)
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	}
}

func mcpPathHandler(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != bastionmcp.HTTPPath {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
}
