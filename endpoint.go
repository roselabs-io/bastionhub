package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

// -----------------------------------------------------------------------------
// Endpoint management — engineer-side
// -----------------------------------------------------------------------------

func endpointRegisterCmd(_ context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if name == "" {
		return cli.Exit("usage: bastionhub endpoint register <name> [--user root] [--port N] [--description '...']", 1)
	}
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if _, exists := cfg.Endpoints[name]; exists {
		return cli.Exit(fmt.Sprintf("endpoint %q already exists (use `bastionhub endpoint unregister %s` first)", name, name), 1)
	}
	port := int(cmd.Int("port"))
	if port == 0 {
		port, err = allocatePort(cfg)
		if err != nil {
			return cli.Exit(err.Error(), 1)
		}
	} else {
		for _, e := range cfg.Endpoints {
			if e.Port == port {
				return cli.Exit(fmt.Sprintf("port %d already used by another endpoint", port), 1)
			}
		}
	}
	user := cmd.String("user")
	if user == "" {
		user = "root"
	}

	cfg.Endpoints[name] = Endpoint{
		Port:        port,
		User:        user,
		Identity:    cmd.String("identity"),
		Description: cmd.String("description"),
	}
	if err := saveConfig(cfg); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Printf("✓ endpoint %q registered\n  port: %d\n  user: %s\n", name, port, user)
	if id := cmd.String("identity"); id != "" {
		fmt.Printf("  identity: %s\n", id)
	}
	fmt.Println()
	fmt.Printf("Next: issue a tunnel cert for this endpoint, then run setup on the endpoint device.\n")
	fmt.Printf("  sshca cert sign --ca user --principal gw-tunnel --valid +52w \\\n")
	fmt.Printf("      --key-id %q <path-to-endpoint-pubkey>\n", name+"-tunnel-"+time.Now().UTC().Format("20060102"))
	fmt.Printf("  sudo bastionhub endpoint setup --port %d --bastion <bastion-host>   # on the endpoint device\n", port)
	return nil
}

func endpointUnregisterCmd(_ context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if name == "" {
		return cli.Exit("usage: bastionhub endpoint unregister <name>", 1)
	}
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if _, ok := cfg.Endpoints[name]; !ok {
		return cli.Exit(fmt.Sprintf("unknown endpoint %q", name), 1)
	}
	delete(cfg.Endpoints, name)
	if err := saveConfig(cfg); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Printf("✓ endpoint %q unregistered\n", name)
	fmt.Printf("Note: any active cert for this endpoint remains valid until expiry. To revoke immediately:\n")
	fmt.Printf("  sshca cert revoke --ca user --key-id <key-id> --ship <bastion>:/etc/ssh/revoked_keys.krl\n")
	return nil
}

// endpointEnrollCmd: one-shot — sign tunnel cert (via sshca) + register endpoint.
func endpointEnrollCmd(_ context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if name == "" {
		return cli.Exit("usage: bastionhub endpoint enroll <name> --pubkey-file <path> [--port N] [--user root] [--description '...']", 1)
	}
	pubkeyFile := cmd.String("pubkey-file")
	if pubkeyFile == "" {
		return cli.Exit("--pubkey-file is required (the endpoint's outbound SSH pubkey, e.g. from `bastionhub endpoint install`)", 1)
	}
	if _, err := os.Stat(pubkeyFile); err != nil {
		return cli.Exit(fmt.Sprintf("pubkey file: %v", err), 1)
	}
	if _, err := exec.LookPath("sshca"); err != nil {
		return cli.Exit("sshca not found in PATH — install from https://github.com/roselabs-io/sshca first", 1)
	}
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if _, exists := cfg.Endpoints[name]; exists {
		return cli.Exit(fmt.Sprintf("endpoint %q already registered. To re-issue its cert, run `sshca cert sign ...`. To start over: `bastionhub endpoint unregister %s` first.", name, name), 1)
	}
	port := int(cmd.Int("port"))
	if port == 0 {
		port, err = allocatePort(cfg)
		if err != nil {
			return cli.Exit(err.Error(), 1)
		}
	} else {
		for _, e := range cfg.Endpoints {
			if e.Port == port {
				return cli.Exit(fmt.Sprintf("port %d already used by another endpoint", port), 1)
			}
		}
	}
	user := cmd.String("user")
	if user == "" {
		user = "root"
	}
	valid := cmd.String("valid")
	if valid == "" {
		valid = "+52w"
	}
	principal := cmd.String("principal")
	if principal == "" {
		principal = "gw-tunnel"
	}
	keyID := fmt.Sprintf("%s-tunnel-%s", name, time.Now().UTC().Format("20060102T1504Z"))

	sshcaArgs := []string{
		"cert", "sign",
		"--ca", "user",
		"--principal", principal,
		"--valid", valid,
		"--key-id", keyID,
	}
	if caDir := cmd.String("ca-dir"); caDir != "" {
		sshcaArgs = append(sshcaArgs, "--dir", caDir)
	}
	sshcaArgs = append(sshcaArgs, pubkeyFile)

	out, err := exec.Command("sshca", sshcaArgs...).CombinedOutput()
	if err != nil {
		return cli.Exit(fmt.Sprintf("sshca cert sign failed: %v\n%s", err, out), 1)
	}
	fmt.Print(string(out))

	certFile := strings.TrimSuffix(pubkeyFile, ".pub") + "-cert.pub"
	if _, err := os.Stat(certFile); err != nil {
		return cli.Exit(fmt.Sprintf("sshca succeeded but expected cert at %s not found", certFile), 1)
	}

	cfg.Endpoints[name] = Endpoint{
		Port:        port,
		User:        user,
		Identity:    cmd.String("identity"),
		Description: cmd.String("description"),
	}
	if err := saveConfig(cfg); err != nil {
		return cli.Exit(fmt.Sprintf("cert signed but registry save failed: %v", err), 1)
	}
	fmt.Printf("\n✓ endpoint %q enrolled\n  port:   %d\n  user:   %s\n  cert:   %s\n  valid:  %s\n  key-id: %s\n\n",
		name, port, user, certFile, valid, keyID)
	fmt.Println("Next:")
	fmt.Printf("  1. Ship the cert back to the endpoint (path depends on its OS):\n")
	fmt.Printf("       Linux:  scp %s endpoint:/etc/bastionhub-tunnel/id_ed25519-cert.pub\n", certFile)
	fmt.Printf("       macOS:  scp %s endpoint:~/.bastionhub-tunnel/id_ed25519-cert.pub\n", certFile)
	fmt.Printf("  2. On the endpoint device, run setup (sudo on Linux; no sudo on macOS):\n")
	fmt.Printf("       bastionhub endpoint setup --port %d --bastion <bastion-host>\n", port)
	fmt.Printf("  3. From this laptop, verify: `bastionhub status`\n")
	return nil
}
