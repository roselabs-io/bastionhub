// serve.go — the invite/relay service (`bastionhub serve`). The operator-side
// `bastionhub invite` that drives it is in invite.go.
//
// The service is a RENDEZVOUS POINT, NOT A SIGNING AUTHORITY.
// It never holds the CA and never signs anything. It
// stores public keys and certificates and hands them between two parties who
// cannot otherwise reach each other:
//
//	far end                  bastion (this service)         operator's laptop
//	   |                              |                              |
//	   |  GET  /j/<code>   ---------> |                              |
//	   |  <--- bootstrap script       |                              |
//	   |  POST /e/<code>/pubkey ----> | (stores pubkey)              |
//	   |                              | <---- GET /api/invite/<code> | (polls)
//	   |                              |       pubkey ---->           |
//	   |                              |                        [sshca cert sign]
//	   |                              | <---- POST .../cert          |
//	   |  GET  /e/<code>/cert  -----> |                              |
//	   |  <--- certificate            |                              |
//
// Everything crossing this service is public material. A full compromise of the
// VPS yields a list of public keys and some expired codes; it cannot mint a
// certificate. That property is the reason the operator must be online when an
// invite is redeemed.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

// -----------------------------------------------------------------------------
// `bastionhub serve` — runs on the bastion VPS
// -----------------------------------------------------------------------------

func serveStatePath() string {
	if p := os.Getenv("BASTIONHUB_SERVE_STATE"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "bastionhub", "invites.json")
}

func adminTokenPath() string {
	if p := os.Getenv("BASTIONHUB_ADMIN_TOKEN_FILE"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "bastionhub", "admin-token")
}

// resolveAdminToken returns $BASTIONHUB_ADMIN_TOKEN when it is set and
// non-empty, and writes no file in that case. Otherwise it loads or creates
// the token file.
func resolveAdminToken(path string) (tok string, fresh, fromEnv bool, err error) {
	if v := strings.TrimSpace(os.Getenv("BASTIONHUB_ADMIN_TOKEN")); v != "" {
		return v, false, true, nil
	}
	tok, fresh, err = loadOrCreateAdminToken(path)
	return tok, fresh, false, err
}

// loadOrCreateAdminToken reads the admin token, minting one on first run.
func loadOrCreateAdminToken(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		tok := strings.TrimSpace(string(data))
		if tok != "" {
			return tok, false, nil
		}
	} else if !os.IsNotExist(err) {
		return "", false, err
	}
	tok, err := newAdminToken()
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", false, err
	}
	return tok, true, nil
}

func parseTrustedProxies(value string) ([]*net.IPNet, error) {
	var networks []*net.IPNet
	if strings.TrimSpace(value) == "" {
		return networks, nil
	}
	for _, entry := range strings.Split(value, ",") {
		_, network, err := net.ParseCIDR(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", entry, err)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

func serveCmd(ctx context.Context, cmd *cli.Command) error {
	bastion := cmd.String("bastion")
	if bastion == "" {
		return cli.Exit("--bastion is required: the public hostname far-end devices dial for SSH (e.g. bastion.example.io)", 1)
	}
	trustedProxies, err := parseTrustedProxies(cmd.String("trusted-proxies"))
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	listen := cmd.String("listen")
	baseURL := cmd.String("base-url")
	if baseURL == "" {
		baseURL = "https://" + bastion
	}
	baseURL = strings.TrimSuffix(baseURL, "/")

	token, fresh, fromEnv, err := resolveAdminToken(adminTokenPath())
	if err != nil {
		return cli.Exit(fmt.Sprintf("admin token: %v", err), 1)
	}
	store, err := newInviteStore(serveStatePath())
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}

	srv := &server{store: store, trustedProxies: trustedProxies, adminToken: token, bastion: bastion, baseURL: baseURL}

	httpSrv := &http.Server{
		Addr:              listen,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	fmt.Printf("bastionhub serve %s\n", version)
	fmt.Printf("  listening:  %s\n", listen)
	fmt.Printf("  public URL: %s\n", baseURL)
	fmt.Printf("  bastion:    %s (what far ends dial for SSH)\n", bastion)
	fmt.Printf("  state:      %s\n", serveStatePath())
	fmt.Println()
	if fromEnv {
		fmt.Println("Admin token read from $BASTIONHUB_ADMIN_TOKEN.")
		fmt.Println()
	} else if fresh {
		fmt.Println("A new admin token was generated. Put it on the operator's laptop:")
		fmt.Printf("\n    export BASTIONHUB_ADMIN_TOKEN=%s\n\n", token)
		fmt.Printf("It is stored at %s (0600). This is the last time it is printed in full.\n\n", adminTokenPath())
	} else {
		fmt.Printf("Admin token loaded from %s (%s…).\n\n", adminTokenPath(), token[:8])
	}
	fmt.Println("This service holds no CA and signs nothing. Signing stays on the operator's machine.")

	certFile, keyFile := cmd.String("tls-cert"), cmd.String("tls-key")
	if (certFile == "") != (keyFile == "") {
		return cli.Exit("--tls-cert and --tls-key must be given together", 1)
	}

	errc := make(chan error, 1)
	go func() {
		if certFile != "" {
			errc <- httpSrv.ListenAndServeTLS(certFile, keyFile)
			return
		}
		if !isLoopback(listen) {
			fmt.Println("\nWARNING: serving plain HTTP on a non-loopback address.")
			fmt.Println("Put a TLS-terminating proxy in front, or pass --tls-cert/--tls-key.")
			fmt.Println("The bootstrap line tells strangers to pipe this URL into a shell;")
			fmt.Println("without TLS, anyone on the path can change what they run.")
		}
		errc <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return cli.Exit(err.Error(), 1)
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	}
}

// isLoopback reports whether a listen address is bound to loopback only.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
