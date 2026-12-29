package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

// -----------------------------------------------------------------------------
// `bastionhub invite` — runs on the operator's laptop, where the CA is
// -----------------------------------------------------------------------------

// inviteClient talks to a `bastionhub serve` instance as the operator.
type inviteClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newInviteClient(baseURL, token string) *inviteClient {
	return &inviteClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *inviteClient) do(ctx context.Context, method, path string, body []byte, out any) error {
	var rdr *strings.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	} else {
		rdr = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return fmt.Errorf("%s: %s", path, e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func inviteCmd(ctx context.Context, cmd *cli.Command) error {
	name := cmd.Args().First()
	if name == "" {
		return cli.Exit("usage: bastionhub invite <name> [--shape device|session] [--port N] [--valid +52w]", 1)
	}
	serviceURL := cmd.String("url")
	if serviceURL == "" {
		serviceURL = os.Getenv("BASTIONHUB_SERVE_URL")
	}
	if serviceURL == "" {
		return cli.Exit("--url is required (or set BASTIONHUB_SERVE_URL) — the public URL of `bastionhub serve`", 1)
	}
	token := cmd.String("admin-token")
	if token == "" {
		token = os.Getenv("BASTIONHUB_ADMIN_TOKEN")
	}
	if token == "" {
		return cli.Exit("--admin-token is required (or set BASTIONHUB_ADMIN_TOKEN) — printed by `bastionhub serve` on first run", 1)
	}
	if _, err := exec.LookPath("sshca"); err != nil {
		return cli.Exit("sshca not found in PATH — this laptop holds the CA and does the signing. Install from https://github.com/roselabs-io/sshca", 1)
	}

	shape := inviteShape(cmd.String("shape"))
	switch shape {
	case shapeDevice, shapeSession, shapeAccess:
	default:
		return cli.Exit("--shape must be one of:\n"+
			"  device   a machine that stays and must be REACHABLE (controller, gateway box)\n"+
			"  session  a machine that must be reachable for one sitting, leaving nothing behind\n"+
			"  access   a machine that needs to REACH the fleet (your other laptop)", 1)
	}

	// Principal follows from shape unless overridden. Mismatching them is
	// silent and confusing — a gw-user cert authenticates fine and then cannot
	// open the tunnel the script just set up.
	principal := cmd.String("principal")
	if principal == "" {
		principal = defaultPrincipalFor(shape)
	} else if principal != defaultPrincipalFor(shape) {
		fmt.Printf("note: --shape %s normally uses principal %q; you asked for %q.\n",
			shape, defaultPrincipalFor(shape), principal)
	}
	valid := cmd.String("valid")
	if valid == "" {
		valid = defaultValidityFor(shape)
	}

	// An access invite grants a machine the ability to reach the fleet. It is
	// not an endpoint: nothing listens for it, so it takes no port and gets no
	// registry entry.
	isEndpoint := shape != shapeAccess

	cfg, err := loadConfig()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if _, exists := cfg.Endpoints[name]; isEndpoint && exists {
		return cli.Exit(fmt.Sprintf("endpoint %q already registered — `bastionhub endpoint unregister %s` first, or pick another name", name, name), 1)
	}
	port := int(cmd.Int("port"))
	if !isEndpoint {
		port = 0
	} else if port == 0 {
		if port, err = allocatePort(cfg); err != nil {
			return cli.Exit(err.Error(), 1)
		}
	} else {
		for n, e := range cfg.Endpoints {
			if e.Port == port {
				return cli.Exit(fmt.Sprintf("port %d already used by endpoint %q", port, n), 1)
			}
		}
	}

	client := newInviteClient(serviceURL, token)

	// 1. Mint the invite.
	reqBody, _ := json.Marshal(map[string]any{
		"name": name, "port": port, "principal": principal,
		"valid": valid, "shape": string(shape), "user": cmd.String("user"),
		"ttl_seconds": int(cmd.Duration("ttl").Seconds()),
	})
	var created struct {
		Code       string    `json:"code"`
		ExpiresAt  time.Time `json:"expires_at"`
		UnixCmd    string    `json:"unix_cmd"`
		WindowsCmd string    `json:"windows_cmd"`
	}
	if err := client.do(ctx, http.MethodPost, "/api/invite", reqBody, &created); err != nil {
		return cli.Exit(fmt.Sprintf("could not create invite: %v", err), 1)
	}

	mins := int(time.Until(created.ExpiresAt).Round(time.Minute).Minutes())
	fmt.Printf("Read this to whoever is on site (expires in %d min):\n\n", mins)
	fmt.Printf("    %s      # mac / linux\n", created.UnixCmd)
	fmt.Printf("    %s     # windows\n\n", created.WindowsCmd)
	fmt.Printf("Code: %s\n\n", formatCodeForReading(created.Code))

	// 2. Wait for the far end to submit its public key.
	fmt.Print("waiting for the far end… ")
	pubkey, err := waitForPubkey(ctx, client, created.Code, created.ExpiresAt)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	fmt.Println("✓ public key received")

	// 3. Show the operator what they are about to sign. The fingerprint is the
	//    only thing tying this key to the person on the phone; anyone who
	//    learned the code could have raced them to it.
	fp, err := fingerprintOf(pubkey)
	if err == nil {
		fmt.Printf("\n  fingerprint: %s\n", fp)
		fmt.Printf("  will sign as: principal=%s valid=%s shape=%s\n\n", principal, valid, shape)
	}
	if !cmd.Bool("yes") {
		fmt.Print("Ask them to read their fingerprint back. Sign it? [y/N] ")
		var answer string
		_, _ = fmt.Scanln(&answer)
		if !strings.EqualFold(strings.TrimSpace(answer), "y") {
			_ = client.do(ctx, http.MethodDelete, "/api/invite/"+created.Code, nil, nil)
			return cli.Exit("aborted; invite revoked", 1)
		}
	}

	// 4. Sign locally. The CA never leaves this machine.
	certPEM, keyID, err := signPubkeyLocally(pubkey, name, principal, valid, cmd.String("ca-dir"))
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}

	// 5. Hand the certificate back through the service.
	if err := client.do(ctx, http.MethodPost, "/api/invite/"+created.Code+"/cert", []byte(certPEM), nil); err != nil {
		return cli.Exit(fmt.Sprintf("signed, but could not upload the cert: %v", err), 1)
	}
	fmt.Println("✓ certificate signed and sent")

	// 6. Register the endpoint locally.
	if isEndpoint {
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
			return cli.Exit(fmt.Sprintf("cert delivered but registry save failed: %v", err), 1)
		}
	}

	// 7. Confirm the far end actually picked it up.
	claimed := waitForClaim(ctx, client, created.Code, 60*time.Second)
	switch {
	case !isEndpoint && claimed:
		fmt.Printf("\n✓ %s can now reach the fleet\n", name)
	case !isEndpoint:
		fmt.Printf("\n✓ %s: cert waiting (they have not run the command yet)\n", name)
	case claimed:
		fmt.Printf("\n✓ %s enrolled on port %d\n", name, port)
	default:
		fmt.Printf("\n✓ %s registered on port %d (cert waiting; the far end has not fetched it yet)\n", name, port)
	}
	fmt.Printf("  key-id: %s\n", keyID)
	fmt.Printf("  verify: bastionhub status\n")
	switch shape {
	case shapeDevice:
		fmt.Printf("  reach:  bastionhub ssh %s\n", name)
	case shapeAccess:
		fmt.Printf("  they run: ssh bastionhub true\n")
	}
	return nil
}

// formatCodeForReading splits a code into two groups so it survives being read
// aloud over a bad phone line.
func formatCodeForReading(code string) string {
	if len(code) != inviteCodeLen {
		return code
	}
	return code[:4] + "-" + code[4:]
}

func waitForPubkey(ctx context.Context, c *inviteClient, code string, deadline time.Time) (string, error) {
	for {
		var st struct {
			State  string `json:"state"`
			Pubkey string `json:"pubkey"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/invite/"+code, nil, &st); err != nil {
			return "", fmt.Errorf("polling: %w", err)
		}
		switch st.State {
		case "pubkey-received", "cert-ready":
			return st.Pubkey, nil
		case "expired":
			return "", errors.New("invite expired before anyone redeemed it")
		case "claimed":
			return "", errors.New("invite was already claimed")
		}
		if time.Now().After(deadline) {
			return "", errors.New("invite expired before anyone redeemed it")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func waitForClaim(ctx context.Context, c *inviteClient, code string, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		var st struct {
			State string `json:"state"`
		}
		if err := c.do(ctx, http.MethodGet, "/api/invite/"+code, nil, &st); err == nil && st.State == "claimed" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pollInterval):
		}
	}
	return false
}

// signPubkeyLocally writes the pubkey to a temp file, shells out to
// `sshca cert sign`, and returns the resulting certificate.
//
// This is the same path `bastionhub endpoint enroll` already uses. The service
// is not involved: the CA, the signing, and the audit-log entry all stay here.
func signPubkeyLocally(pubkey, name, principal, valid, caDir string) (cert string, keyID string, err error) {
	dir, err := os.MkdirTemp("", "bastionhub-sign-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)

	pubPath := filepath.Join(dir, "invite.pub")
	if err := os.WriteFile(pubPath, []byte(strings.TrimSpace(pubkey)+"\n"), 0o600); err != nil {
		return "", "", err
	}
	keyID = fmt.Sprintf("%s-%s", name, time.Now().UTC().Format("20060102T1504Z"))

	args := []string{"cert", "sign", "--ca", "user", "--principal", principal,
		"--valid", valid, "--key-id", keyID}
	if caDir != "" {
		args = append(args, "--dir", caDir)
	}
	args = append(args, pubPath)

	if out, err := exec.Command("sshca", args...).CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("sshca cert sign failed: %v\n%s", err, out)
	}
	certPath := filepath.Join(dir, "invite-cert.pub")
	data, err := os.ReadFile(certPath)
	if err != nil {
		return "", "", fmt.Errorf("sshca succeeded but no cert at %s: %w", certPath, err)
	}
	return strings.TrimSpace(string(data)), keyID, nil
}

// fingerprintOf returns the SHA256 fingerprint of a pubkey, via ssh-keygen so
// the format matches exactly what the far end prints.
func fingerprintOf(pubkey string) (string, error) {
	f, err := os.CreateTemp("", "bhfp-*.pub")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(strings.TrimSpace(pubkey) + "\n"); err != nil {
		return "", err
	}
	f.Close()
	out, err := exec.Command("ssh-keygen", "-lf", f.Name()).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
