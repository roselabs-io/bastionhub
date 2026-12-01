// bastionhub — SSH bastion + reverse-tunnel substrate.
//
// Single Go binary. Manages a small fleet of "endpoints" that hold persistent
// reverse SSH tunnels to a central bastion VPS. Pairs with sshca for cert auth.
//
// See docs/decisions/inherited.md for the upstream ADRs that motivated this tool.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/urfave/cli/v3"
)

// version is the bastionhub tool version. Defaults to "0.1.0-dev"
// during local development; release builds override via:
//
//	go build -ldflags "-X main.version=<tag>"
//
// See .github/workflows/release.yml.
var version = "0.1.0-dev"

// loopbackIP is the IPv4 loopback address: the endpoint host requested through
// the bastion and the default listen host of serve.
var loopbackIP = net.IPv4(127, 0, 0, 1).String()

// -----------------------------------------------------------------------------
// main — wire up commands
// -----------------------------------------------------------------------------

func main() {
	app := &cli.Command{
		Name:    "bastionhub",
		Usage:   "SSH bastion + reverse-tunnel substrate (pairs with sshca for cert auth)",
		Version: version,
		Commands: []*cli.Command{
			{
				Name:      "ssh",
				Usage:     "SSH into a configured endpoint via the bastion",
				ArgsUsage: "<endpoint-name> [-- extra-ssh-args]",
				Action:    sshCmd,
			},
			{
				Name:   "list",
				Usage:  "list configured endpoints",
				Action: listCmd,
			},
			{
				Name:  "status",
				Usage: "show which endpoints have an active reverse tunnel",
				Description: "Queries the bastion over SSH using admin_alias. Set BASTIONHUB_LOCAL=1\n" +
					"when running on the bastion itself, to query the local host directly.",
				Action: statusCmd,
			},
			{
				Name:   "mcp",
				Usage:  "serve read-only endpoint and tunnel tools over MCP",
				Flags:  []cli.Flag{&cli.StringFlag{Name: "transport", Usage: "MCP transport: stdio or local HTTP (default: stdio; environment: $BASTIONHUB_MCP_TRANSPORT); HTTP requires the bearer token it writes to $BASTIONHUB_MCP_TOKEN_FILE, default ~/.config/bastionhub/mcp-token", Value: "stdio", Sources: cli.EnvVars("BASTIONHUB_MCP_TRANSPORT")}},
				Action: mcpCmd,
			},
			{
				Name:  "bastion",
				Usage: "inspect the bastion",
				Commands: []*cli.Command{
					{
						Name:  "verify",
						Usage: "[engineer-side] check the bastion's sshd drop-ins, role accounts, CA trust and KRL",
						Description: "Connects to admin_alias over SSH and prints PASS or FAIL for each check:\n" +
							"the sshd drop-ins 10-bastionhub.conf and 30-passthrough-acl.conf exist; the\n" +
							"gw-tunnel, gw-user and gw-passthrough accounts exist; the TrustedUserCAKeys file\n" +
							"lists the user CA that `sshca ca show` prints locally; the RevokedKeys file is\n" +
							"readable. Exits 1 when a check fails or the bastion cannot be reached. Changes\n" +
							"nothing on the bastion.",
						Action: bastionVerifyCmd,
					},
				},
			},
			{
				Name:   "init",
				Usage:  "create a starter endpoints.yaml at ~/.config/bastionhub/",
				Action: initCmd,
			},
			{
				Name:      "invite",
				Usage:     "[engineer-side] create a single-use enrollment code and sign the key it returns",
				ArgsUsage: "<name>",
				Description: "Creates a single-use invite on a `bastionhub serve` instance and prints the\n" +
					"command for the far end to run. Waits for the far end's public key, displays\n" +
					"its fingerprint for confirmation, signs it locally via sshca, and returns the\n" +
					"certificate through the service. Signing requires this machine to be online.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "url", Usage: "public URL of `bastionhub serve` (or $BASTIONHUB_SERVE_URL)"},
					&cli.StringFlag{Name: "admin-token", Usage: "admin token from `bastionhub serve` (or $BASTIONHUB_ADMIN_TOKEN)"},
					&cli.StringFlag{Name: "shape", Usage: "'device' (must be reachable, survives reboots), 'session' (reachable for one sitting), or 'access' (needs to reach the fleet — your other laptop)", Value: "device"},
					&cli.IntFlag{Name: "port", Usage: "bastion-side listen port (default: next free in 12001-12099)"},
					&cli.StringFlag{Name: "principal", Usage: "cert principal (default: gw-tunnel for device/session, gw-user for access)"},
					&cli.StringFlag{Name: "valid", Usage: "cert validity (default '+52w' for device, '+12h' otherwise)"},
					&cli.DurationFlag{Name: "ttl", Usage: "how long the invite code is redeemable", Value: 30 * time.Minute},
					&cli.StringFlag{Name: "user", Usage: "the user to SSH as on the endpoint", Value: "root"},
					&cli.StringFlag{Name: "identity", Usage: "path to SSH key to use for auth to this endpoint"},
					&cli.StringFlag{Name: "description", Aliases: []string{"d"}, Usage: "free-form description"},
					&cli.StringFlag{Name: "ca-dir", Usage: "passed through to `sshca cert sign --dir`"},
					&cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "skip the fingerprint confirmation prompt"},
				},
				Action: inviteCmd,
			},
			{
				Name:  "serve",
				Usage: "[bastion-side] run the invite and relay service",
				Description: "Runs on the bastion. Issues single-use invite codes, serves the bootstrap\n" +
					"script at /j/<code>, and relays a public key to the operator and a signed\n" +
					"certificate back. Stores no private material and cannot sign certificates.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "bastion", Usage: "public hostname far-end devices dial for SSH (e.g. bastion.example.io)", Required: true},
					&cli.StringFlag{Name: "listen", Usage: "address to listen on", Value: loopbackIP + ":8420"},
					&cli.StringFlag{Name: "trusted-proxies", Usage: "comma-separated proxy CIDRs allowed to supply X-Forwarded-For (default: none)", Sources: cli.EnvVars("BASTIONHUB_TRUSTED_PROXIES")},
					&cli.StringFlag{Name: "base-url", Usage: "public base URL of this service (default: https://<bastion>)"},
					&cli.StringFlag{Name: "tls-cert", Usage: "TLS certificate file (serve HTTPS directly instead of behind a proxy)"},
					&cli.StringFlag{Name: "tls-key", Usage: "TLS key file"},
				},
				Action: serveCmd,
			},
			{
				Name:  "endpoint",
				Usage: "manage endpoints (hosts that hold reverse tunnels)",
				Commands: []*cli.Command{
					{
						Name:      "register",
						Usage:     "[engineer-side] add an endpoint to endpoints.yaml",
						ArgsUsage: "<name>",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "user", Usage: "the user to SSH as on the endpoint", Value: "root"},
							&cli.IntFlag{Name: "port", Usage: "bastion-side listen port (default: next free in 12001-12099)"},
							&cli.StringFlag{Name: "identity", Usage: "path to SSH key to use for auth to this endpoint (sets -i + IdentitiesOnly=yes)"},
							&cli.StringFlag{Name: "description", Aliases: []string{"d"}, Usage: "free-form description"},
						},
						Action: endpointRegisterCmd,
					},
					{
						Name:      "unregister",
						Usage:     "[engineer-side] remove an endpoint from endpoints.yaml (cert revocation is separate; see `sshca cert revoke`)",
						ArgsUsage: "<name>",
						Action:    endpointUnregisterCmd,
					},
					{
						Name:      "enroll",
						Usage:     "[engineer-side] one-shot: sign a tunnel cert (via sshca) + register the endpoint",
						ArgsUsage: "<name>",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "pubkey-file", Usage: "path to the endpoint's outbound SSH public key (from `bastionhub endpoint install`)", Required: true},
							&cli.StringFlag{Name: "user", Usage: "the user to SSH as on the endpoint", Value: "root"},
							&cli.IntFlag{Name: "port", Usage: "bastion-side listen port (default: next free in 12001-12099)"},
							&cli.StringFlag{Name: "identity", Usage: "path to SSH key to use for auth to this endpoint"},
							&cli.StringFlag{Name: "description", Aliases: []string{"d"}, Usage: "free-form description"},
							&cli.StringFlag{Name: "valid", Usage: "cert validity window (default '+52w' for daemons)"},
							&cli.StringFlag{Name: "principal", Usage: "cert principal (default 'gw-tunnel')"},
							&cli.StringFlag{Name: "ca-dir", Usage: "passed through to `sshca cert sign --dir`"},
						},
						Action: endpointEnrollCmd,
					},
					{
						Name:   "install",
						Usage:  "[endpoint-side, Linux/macOS] install autossh + generate key + print pubkey",
						Action: endpointInstallCmd,
					},
					{
						Name:  "setup",
						Usage: "[endpoint-side, Linux/macOS] write service unit/plist and start the tunnel",
						Flags: []cli.Flag{
							&cli.IntFlag{Name: "port", Usage: "the port allocated by enroll/register", Required: true},
							&cli.StringFlag{Name: "bastion", Usage: "the bastion's public hostname or IP", Required: true},
							&cli.StringFlag{Name: "bastion-user", Usage: "the bastion-side user (default: gw-tunnel)", Value: "gw-tunnel"},
							&cli.BoolFlag{Name: "dry-run", Usage: "print the service unit / plist + commands without writing or loading"},
						},
						Action: endpointSetupCmd,
					},
				},
			},
		},
	}
	if err := app.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
