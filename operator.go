package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"

	bastionmcp "github.com/roselabs-io/bastionhub/mcp"
	"github.com/urfave/cli/v3"
)

// -----------------------------------------------------------------------------
// Daily-use top-level commands
// -----------------------------------------------------------------------------

// sshCmd: bastionhub ssh <endpoint> [extra ssh args...]
//
// Uses exec.Command + Run() with inherited stdio rather than syscall.Exec
// so it works on Windows. On Unix this means Go's runtime stays in the
// middle of the process tree (vs. syscall.Exec which would replace it),
// but signal forwarding via inherited stdio is correct: Ctrl+C reaches
// ssh as expected.
func sshCmd(_ context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if name == "" {
		return cli.Exit("usage: bastionhub ssh <endpoint-name> [extra ssh args]", 1)
	}
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	ep, ok := cfg.Endpoints[name]
	if !ok {
		return cli.Exit(fmt.Sprintf("unknown endpoint %q (run `bastionhub list` to see available)", name), 1)
	}

	args := []string{
		"-J", cfg.BastionAlias,
		ep.User + "@" + loopbackIP,
		"-p", fmt.Sprintf("%d", ep.Port),
	}
	if ep.Identity != "" {
		args = append(args, "-i", ep.Identity, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, cmd.Args().Tail()...)

	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return cli.Exit("ssh binary not found in PATH (install OpenSSH client: brew/apt install openssh-client, or Windows Optional Feature 'OpenSSH Client')", 1)
	}
	sshExec := exec.Command(sshPath, args...)
	sshExec.Stdin = os.Stdin
	sshExec.Stdout = os.Stdout
	sshExec.Stderr = os.Stderr
	if err := sshExec.Run(); err != nil {
		// Propagate ssh's exit code (e.g. 255 for connection failure)
		// so callers can react. Other Go-side errors fall through to cli.Exit.
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		return cli.Exit(err.Error(), 1)
	}
	return nil
}

func listCmd(_ context.Context, _ *cli.Command) error {
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if len(cfg.Endpoints) == 0 {
		fmt.Printf("(no endpoints configured in %s)\n", configPath())
		return nil
	}
	names := make([]string, 0, len(cfg.Endpoints))
	for n := range cfg.Endpoints {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Printf("Bastion alias: %s   (config: %s)\n\n", cfg.BastionAlias, configPath())
	fmt.Printf("%-20s %-7s %-25s %s\n", "NAME", "PORT", "USER", "DESCRIPTION")
	for _, n := range names {
		ep := cfg.Endpoints[n]
		fmt.Printf("%-20s %-7d %-25s %s\n", n, ep.Port, ep.User, ep.Description)
	}
	return nil
}

func statusCmd(ctx context.Context, _ *cli.Command) error {
	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if len(cfg.Endpoints) == 0 {
		fmt.Printf("(no endpoints configured in %s)\n", configPath())
		return nil
	}
	tunnels, source, listeners, err := readTunnelStatus(ctx, cfg)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Printf("Querying %s — %d configured endpoint(s), %d live listener(s)\n\n",
		source, len(cfg.Endpoints), listeners)
	fmt.Printf("%-20s %-7s %-6s %-12s %s\n", "NAME", "PORT", "STATUS", "UPTIME", "DESCRIPTION")
	for _, tunnel := range tunnels {
		fmt.Printf("%-20s %-7d %-6s %-12s %s\n", tunnel.Name, tunnel.Port, tunnel.Status, tunnel.Uptime, tunnel.Description)
	}
	return nil
}

// readTunnelStatus returns the status of each configured endpoint, the host
// queried, and the number of IPv4 loopback listeners found there, endpoints or not.
func readTunnelStatus(ctx context.Context, cfg *Config) ([]bastionmcp.Tunnel, string, int, error) {
	remoteCmd := `ss -Hltnp 2>/dev/null | awk '/127\.0\.0\.1:/ {
        n = split($4, parts, ":"); port = parts[n]
        match($6, /pid=[0-9]+/); pid = substr($6, RSTART+4, RLENGTH-4)
        cmd = "ps -o etime= -p " pid " 2>/dev/null"
        cmd | getline etime; close(cmd)
        gsub(/ /, "", etime)
        print port " " etime
    }'`
	// When bastionhub runs on the bastion itself — as it does under sshboard
	// deployed there — SSHing to admin_alias would mean the host connecting to
	// itself. Run the query directly instead. The environment variable exists
	// so a parent process can set it once and have child invocations inherit
	// it, without every caller growing a flag.
	local := os.Getenv("BASTIONHUB_LOCAL") != ""

	var out []byte
	var err error
	if local {
		out, err = exec.CommandContext(ctx, "sh", "-c", remoteCmd).Output()
		if err != nil {
			return nil, "", 0, fmt.Errorf("local status query failed: %w", err)
		}
	} else {
		out, err = exec.CommandContext(ctx, "ssh",
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=5",
			cfg.AdminAlias,
			remoteCmd,
		).Output()
		if err != nil {
			return nil, "", 0, fmt.Errorf("status query to %s failed: %w", cfg.AdminAlias, err)
		}
	}
	live := map[int]string{}
	lineRE := regexp.MustCompile(`^(\d+)\s+(\S*)$`)
	for _, line := range strings.Split(string(out), "\n") {
		m := lineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		port, _ := strconv.Atoi(m[1])
		live[port] = m[2]
	}
	names := make([]string, 0, len(cfg.Endpoints))
	for n := range cfg.Endpoints {
		names = append(names, n)
	}
	sort.Strings(names)
	source := cfg.AdminAlias
	if local {
		source = "this host"
	}
	tunnels := make([]bastionmcp.Tunnel, 0, len(names))
	for _, n := range names {
		ep := cfg.Endpoints[n]
		status, uptime := "DOWN", "—"
		if u, ok := live[ep.Port]; ok {
			status = "UP"
			uptime = u
			if uptime == "" {
				uptime = "?"
			}
		}
		tunnels = append(tunnels, bastionmcp.Tunnel{Name: n, Port: ep.Port, Status: status, Uptime: uptime, Description: ep.Description})
	}
	return tunnels, source, len(live), nil
}
