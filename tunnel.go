package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

// -----------------------------------------------------------------------------
// Endpoint-side paths (where bastionhub installs autossh on a Linux endpoint)
// -----------------------------------------------------------------------------

const (
	endpointKeyDir      = "/etc/bastionhub-tunnel"
	endpointKeyPath     = "/etc/bastionhub-tunnel/id_ed25519"
	endpointKnownHosts  = "/etc/bastionhub-tunnel/known_hosts"
	endpointServiceUnit = "/etc/systemd/system/bastionhub-tunnel.service"
)

// -----------------------------------------------------------------------------
// Endpoint install / setup — runs ON the endpoint device (Linux or macOS)
// -----------------------------------------------------------------------------

func sanitizeForComment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// endpointInstallCmd dispatches on GOOS.
func endpointInstallCmd(ctx context.Context, cmd *cli.Command) error {
	switch runtime.GOOS {
	case "linux":
		return endpointInstallLinux(ctx, cmd)
	case "darwin":
		return endpointInstallDarwin(ctx, cmd)
	default:
		return cli.Exit("`bastionhub endpoint install` only supports Linux and macOS (current OS: "+runtime.GOOS+")", 1)
	}
}

// endpointSetupCmd dispatches on GOOS.
func endpointSetupCmd(ctx context.Context, cmd *cli.Command) error {
	switch runtime.GOOS {
	case "linux":
		return endpointSetupLinux(ctx, cmd)
	case "darwin":
		return endpointSetupDarwin(ctx, cmd)
	default:
		return cli.Exit("`bastionhub endpoint setup` only supports Linux and macOS (current OS: "+runtime.GOOS+")", 1)
	}
}

// -----------------------------------------------------------------------------
// Linux — systemd + apt/dnf/yum/apk + /etc/bastionhub-tunnel/
// -----------------------------------------------------------------------------

func installAutosshLinux() error {
	for _, mgr := range []struct {
		bin     string
		preArgs [][]string
		args    []string
	}{
		{"apt-get", [][]string{{"apt-get", "update", "-qq"}}, []string{"install", "-y", "autossh"}},
		{"dnf", nil, []string{"install", "-y", "autossh"}},
		{"yum", nil, []string{"install", "-y", "autossh"}},
		{"apk", nil, []string{"add", "--no-cache", "autossh"}},
	} {
		if _, err := exec.LookPath(mgr.bin); err != nil {
			continue
		}
		for _, pre := range mgr.preArgs {
			if out, err := exec.Command(pre[0], pre[1:]...).CombinedOutput(); err != nil {
				return fmt.Errorf("%v: %w\n%s", pre, err, out)
			}
		}
		out, err := exec.Command(mgr.bin, mgr.args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %v: %w\n%s", mgr.bin, mgr.args, err, out)
		}
		return nil
	}
	return fmt.Errorf("no supported package manager (need apt-get / dnf / yum / apk)")
}

func endpointInstallLinux(_ context.Context, _ *cli.Command) error {
	if os.Geteuid() != 0 {
		return cli.Exit("on Linux, must run as root: `sudo bastionhub endpoint install`", 1)
	}

	if _, err := exec.LookPath("autossh"); err != nil {
		fmt.Println("Installing autossh…")
		if err := installAutosshLinux(); err != nil {
			return cli.Exit(fmt.Sprintf("autossh install failed: %v", err), 1)
		}
	} else {
		fmt.Println("autossh already installed")
	}

	if err := os.MkdirAll(endpointKeyDir, 0o700); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if _, err := os.Stat(endpointKeyPath); os.IsNotExist(err) {
		host, _ := os.Hostname()
		comment := fmt.Sprintf("bastionhub-%s-%s", sanitizeForComment(host), time.Now().Format("20060102"))
		out, err := exec.Command("ssh-keygen", "-t", "ed25519", "-f", endpointKeyPath, "-N", "", "-C", comment, "-q").CombinedOutput()
		if err != nil {
			return cli.Exit(fmt.Sprintf("ssh-keygen failed: %v\n%s", err, out), 1)
		}
		fmt.Println("Generated", endpointKeyPath)
	} else {
		fmt.Println("Key exists at", endpointKeyPath, "(reusing)")
	}

	pubkey, err := os.ReadFile(endpointKeyPath + ".pub")
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	pubkeyStr := strings.TrimSpace(string(pubkey))

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Println("  Public key (ship this to your engineer):")
	fmt.Println("============================================================")
	fmt.Println(pubkeyStr)
	fmt.Println("============================================================")
	fmt.Println()
	fmt.Println("Next steps:")
	fmt.Println("  1. Ship the pubkey to the engineer's laptop, then run there:")
	fmt.Printf("       bastionhub endpoint enroll <name> --pubkey-file <path>\n")
	fmt.Println("  2. Note the assigned port (from the enroll output) and the bastion hostname.")
	fmt.Printf("  3. Ship the resulting -cert.pub back here next to %s, then:\n", endpointKeyPath)
	fmt.Println("       sudo bastionhub endpoint setup --port <N> --bastion <host>")
	return nil
}

func endpointSetupLinux(_ context.Context, cmd *cli.Command) error {
	if os.Geteuid() != 0 {
		return cli.Exit("on Linux, must run as root: `sudo bastionhub endpoint setup ...`", 1)
	}
	port := int(cmd.Int("port"))
	bastion := cmd.String("bastion")
	bastionUser := cmd.String("bastion-user")
	if bastionUser == "" {
		bastionUser = "gw-tunnel"
	}
	if port == 0 || bastion == "" {
		return cli.Exit("--port and --bastion are required", 1)
	}
	if _, err := os.Stat(endpointKeyPath); os.IsNotExist(err) {
		return cli.Exit(fmt.Sprintf("no key at %s — run `sudo bastionhub endpoint install` first", endpointKeyPath), 1)
	}

	unit := fmt.Sprintf(`[Unit]
Description=Reverse SSH tunnel to bastion (port %d) — bastionhub
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
Environment=AUTOSSH_GATETIME=30
Environment=AUTOSSH_LOGFILE=/var/log/bastionhub-tunnel-autossh.log
ExecStart=/usr/bin/autossh -M 0 -N \
    -i %s \
    -o IdentitiesOnly=yes \
    -o StrictHostKeyChecking=accept-new \
    -o UserKnownHostsFile=%s \
    -o ServerAliveInterval=30 \
    -o ServerAliveCountMax=3 \
    -o ExitOnForwardFailure=yes \
    -R %d:localhost:22 \
    %s@%s
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
`, port, endpointKeyPath, endpointKnownHosts, port, bastionUser, bastion)

	if cmd.Bool("dry-run") {
		fmt.Printf("--dry-run: would write %s:\n\n%s\n", endpointServiceUnit, unit)
		fmt.Println("--dry-run: would run: systemctl daemon-reload && systemctl enable --now bastionhub-tunnel.service")
		return nil
	}

	if err := os.WriteFile(endpointServiceUnit, []byte(unit), 0o644); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Println("Wrote", endpointServiceUnit)

	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return cli.Exit(fmt.Sprintf("daemon-reload failed: %v\n%s", err, out), 1)
	}
	if out, err := exec.Command("systemctl", "enable", "--now", "bastionhub-tunnel.service").CombinedOutput(); err != nil {
		return cli.Exit(fmt.Sprintf("enable+start failed: %v\n%s", err, out), 1)
	}
	time.Sleep(3 * time.Second)
	out, _ := exec.Command("systemctl", "status", "bastionhub-tunnel.service", "--no-pager", "-l").CombinedOutput()
	fmt.Println(string(out))
	fmt.Println("Done. From the engineer laptop: `bastionhub status` to verify UP.")
	return nil
}

// -----------------------------------------------------------------------------
// macOS — launchd + brew + per-user ~/.bastionhub-tunnel + ~/Library/LaunchAgents
// -----------------------------------------------------------------------------

const darwinLaunchLabel = "com.roselabs.bastionhub-tunnel"

func darwinKeyDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bastionhub-tunnel")
}

func darwinKeyPath() string {
	return filepath.Join(darwinKeyDir(), "id_ed25519")
}

func darwinKnownHostsPath() string {
	return filepath.Join(darwinKeyDir(), "known_hosts")
}

func darwinLaunchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", darwinLaunchLabel+".plist")
}

func darwinLogDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Logs", "bastionhub")
}

func endpointInstallDarwin(_ context.Context, _ *cli.Command) error {
	if os.Geteuid() == 0 {
		return cli.Exit("on macOS, run `bastionhub endpoint install` as your user (not sudo) — launchd agents live in ~/Library/LaunchAgents/", 1)
	}

	if _, err := exec.LookPath("brew"); err != nil {
		return cli.Exit("Homebrew not found. Install from https://brew.sh, then re-run.", 1)
	}

	if _, err := exec.LookPath("autossh"); err != nil {
		fmt.Println("Installing autossh via Homebrew…")
		out, err := exec.Command("brew", "install", "autossh").CombinedOutput()
		if err != nil {
			return cli.Exit(fmt.Sprintf("brew install autossh failed: %v\n%s", err, out), 1)
		}
	} else {
		fmt.Println("autossh already installed")
	}

	keyDir := darwinKeyDir()
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	keyPath := darwinKeyPath()
	if _, err := os.Stat(keyPath); os.IsNotExist(err) {
		host, _ := os.Hostname()
		comment := fmt.Sprintf("bastionhub-%s-%s", sanitizeForComment(host), time.Now().Format("20060102"))
		out, err := exec.Command("ssh-keygen", "-t", "ed25519", "-f", keyPath, "-N", "", "-C", comment, "-q").CombinedOutput()
		if err != nil {
			return cli.Exit(fmt.Sprintf("ssh-keygen failed: %v\n%s", err, out), 1)
		}
		fmt.Println("Generated", keyPath)
	} else {
		fmt.Println("Key exists at", keyPath, "(reusing)")
	}

	pubkey, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	pubkeyStr := strings.TrimSpace(string(pubkey))

	fmt.Println()
	fmt.Println("============================================================")
	fmt.Println("  Public key (ship this to your engineer):")
	fmt.Println("============================================================")
	fmt.Println(pubkeyStr)
	fmt.Println("============================================================")
	fmt.Println()
	fmt.Println("Next steps:")
	fmt.Println("  1. Ship the pubkey to the engineer's laptop, then run there:")
	fmt.Printf("       bastionhub endpoint enroll <name> --pubkey-file <path>\n")
	fmt.Println("  2. Note the assigned port (from the enroll output) and the bastion hostname.")
	fmt.Printf("  3. Ship the resulting -cert.pub back here next to %s, then:\n", keyPath)
	fmt.Println("       bastionhub endpoint setup --port <N> --bastion <host>")
	return nil
}

func endpointSetupDarwin(_ context.Context, cmd *cli.Command) error {
	if os.Geteuid() == 0 {
		return cli.Exit("on macOS, run `bastionhub endpoint setup` as your user (not sudo)", 1)
	}
	port := int(cmd.Int("port"))
	bastion := cmd.String("bastion")
	bastionUser := cmd.String("bastion-user")
	if bastionUser == "" {
		bastionUser = "gw-tunnel"
	}
	if port == 0 || bastion == "" {
		return cli.Exit("--port and --bastion are required", 1)
	}

	keyPath := darwinKeyPath()
	if _, err := os.Stat(keyPath); os.IsNotExist(err) {
		return cli.Exit(fmt.Sprintf("no key at %s — run `bastionhub endpoint install` first", keyPath), 1)
	}
	certPath := keyPath + "-cert.pub"
	if _, err := os.Stat(certPath); os.IsNotExist(err) {
		fmt.Printf("Note: no cert at %s — autossh will rely on raw-key auth, which a cert-only bastion will reject.\n", certPath)
		fmt.Printf("Run `bastionhub endpoint enroll <name> --pubkey-file %s.pub` on the engineer laptop, then ship the resulting -cert.pub back here.\n\n", keyPath)
	}

	brewPrefixOut, err := exec.Command("brew", "--prefix").Output()
	if err != nil {
		return cli.Exit("can't detect brew prefix — is Homebrew installed? Run `bastionhub endpoint install` first", 1)
	}
	brewPrefix := strings.TrimSpace(string(brewPrefixOut))
	autosshPath := filepath.Join(brewPrefix, "bin", "autossh")
	if _, err := os.Stat(autosshPath); os.IsNotExist(err) {
		return cli.Exit(fmt.Sprintf("autossh not found at %s — run `bastionhub endpoint install` first", autosshPath), 1)
	}

	logDir := darwinLogDir()
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	knownHostsPath := darwinKnownHostsPath()

	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>-M</string><string>0</string>
        <string>-N</string>
        <string>-i</string><string>%s</string>
        <string>-o</string><string>IdentitiesOnly=yes</string>
        <string>-o</string><string>StrictHostKeyChecking=accept-new</string>
        <string>-o</string><string>UserKnownHostsFile=%s</string>
        <string>-o</string><string>ServerAliveInterval=30</string>
        <string>-o</string><string>ServerAliveCountMax=3</string>
        <string>-o</string><string>ExitOnForwardFailure=yes</string>
        <string>-R</string><string>%d:localhost:22</string>
        <string>%s@%s</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>EnvironmentVariables</key>
    <dict>
        <key>AUTOSSH_GATETIME</key><string>30</string>
        <key>AUTOSSH_LOGFILE</key><string>%s/autossh.log</string>
    </dict>
    <key>StandardOutPath</key>
    <string>%s/stdout.log</string>
    <key>StandardErrorPath</key>
    <string>%s/stderr.log</string>
</dict>
</plist>
`, darwinLaunchLabel, autosshPath, keyPath, knownHostsPath, port, bastionUser, bastion, logDir, logDir, logDir)

	plistPath := darwinLaunchAgentPath()
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return cli.Exit(err.Error(), 1)
	}

	if cmd.Bool("dry-run") {
		fmt.Printf("--dry-run: would write %s:\n\n%s\n", plistPath, plist)
		fmt.Printf("--dry-run: would run: launchctl bootstrap gui/%d %s\n", os.Getuid(), plistPath)
		return nil
	}

	// If already loaded, bootout first (idempotent re-setup). Failure is OK
	// if it wasn't loaded.
	if _, err := os.Stat(plistPath); err == nil {
		_ = exec.Command("launchctl", "bootout", fmt.Sprintf("gui/%d", os.Getuid()), plistPath).Run()
	}

	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Println("Wrote", plistPath)

	bootstrapOut, err := exec.Command("launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plistPath).CombinedOutput()
	if err != nil {
		return cli.Exit(fmt.Sprintf("launchctl bootstrap failed: %v\n%s", err, bootstrapOut), 1)
	}

	time.Sleep(2 * time.Second)

	listOut, _ := exec.Command("launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), darwinLaunchLabel)).CombinedOutput()
	fmt.Println()
	fmt.Println(string(listOut))
	fmt.Println("Done. From the engineer laptop: `bastionhub status` to verify UP.")
	fmt.Printf("Logs: %s/{stdout,stderr,autossh}.log\n", logDir)
	return nil
}
