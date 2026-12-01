package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// -----------------------------------------------------------------------------
// Bootstrap scripts
// -----------------------------------------------------------------------------

func TestBootstrapScriptNeverCarriesSecrets(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	w := s.req(t, http.MethodGet, "/j/"+code, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("bootstrap: %d", w.Code)
	}
	script := w.Body.String()
	if strings.Contains(script, s.adminToken) {
		t.Fatal("bootstrap script leaks the admin token")
	}
	for _, forbidden := range []string{"PRIVATE KEY", "user_ca", "host_ca", "sshca"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("bootstrap script mentions %q — the far end must not touch the CA", forbidden)
		}
	}
	// It must generate a key locally rather than receive one.
	if !strings.Contains(script, "ssh-keygen -t ed25519") {
		t.Error("bootstrap script does not generate a keypair on the far end")
	}
}

func TestBootstrapDoesNotConsumeInvite(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	// Fetching the script twice must both work — reading is not redeeming.
	for i := 0; i < 2; i++ {
		if w := s.req(t, http.MethodGet, "/j/"+code, "", ""); w.Code != http.StatusOK {
			t.Fatalf("fetch %d: %d", i, w.Code)
		}
	}
	if s.store.get(code).claimed() {
		t.Fatal("fetching the script claimed the invite")
	}
}

func TestPowerShellVariantServed(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	r := httptest.NewRequest(http.MethodGet, "/j/"+code, nil)
	r.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT; WindowsPowerShell/5.1.19041)")
	r.RemoteAddr = testClient + ":1234"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "Invoke-RestMethod") {
		t.Error("PowerShell user-agent did not get the PowerShell script")
	}
}

func TestSessionShapeLeavesNothingBehind(t *testing.T) {
	s := newTestServer(t)
	body := `{"name":"work-mac","port":12003,"principal":"gw-user","valid":"+12h","shape":"session"}`
	w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken)
	var resp struct {
		Code string `json:"code"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)

	script := s.req(t, http.MethodGet, "/j/"+resp.Code, "", "").Body.String()
	if !strings.Contains(script, "trap 'rm -rf") {
		t.Error("session script does not clean up its key directory")
	}
	if strings.Contains(script, "systemctl enable") {
		t.Error("session script installs a persistent service")
	}
}

func TestDeviceShapeInstallsService(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	script := s.req(t, http.MethodGet, "/j/"+code, "", "").Body.String()
	if !strings.Contains(script, "systemctl enable --now") {
		t.Error("device script does not install a systemd service")
	}
	if !strings.Contains(script, "launchctl load") {
		t.Error("device script has no macOS path")
	}
}

func TestShellQuoteHandlesQuotes(t *testing.T) {
	if got := shellQuote(`o'brien`); got != `'o'\''brien'` {
		t.Errorf("shellQuote = %s", got)
	}
}

// A name with shell metacharacters must not escape into the script.
func TestBootstrapQuotesName(t *testing.T) {
	s := newTestServer(t)
	body := `{"name":"evil; rm -rf /","port":12009,"shape":"device"}`
	w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken)
	var resp struct {
		Code string `json:"code"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	script := s.req(t, http.MethodGet, "/j/"+resp.Code, "", "").Body.String()
	if strings.Contains(script, "NAME=evil; rm -rf /") {
		t.Fatal("endpoint name injected unquoted into the bootstrap script")
	}
	if !strings.Contains(script, `NAME='evil; rm -rf /'`) {
		t.Errorf("name not single-quoted; script has:\n%s", firstLineContaining(script, "NAME="))
	}
}

func firstLineContaining(s, sub string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, sub) {
			return line
		}
	}
	return "(not found)"
}

// The bootstrap scripts are shipped as text and piped straight into a shell on
// a machine we do not control. `sh -n` is the cheapest way to be sure a syntax
// error never reaches a technician standing next to a controller.
func TestBootstrapScriptsAreValidShell(t *testing.T) {
	s := newTestServer(t)
	for _, shape := range []inviteShape{shapeDevice, shapeSession} {
		inv := &Invite{Code: "TESTCODE", Name: "tex-mmv2", Port: 12005, Shape: shape}
		script := shellBootstrap(s.baseURL, inv)
		dir := t.TempDir()
		path := dir + "/bootstrap.sh"
		if err := osWriteFile(path, script); err != nil {
			t.Fatal(err)
		}
		if out, err := runCmd("sh", "-n", path); err != nil {
			t.Errorf("shape %s: script is not valid sh: %v\n%s", shape, err, out)
		}
	}
}

func osWriteFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

func runCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

// A session invite promises that closing the window leaves nothing behind.
// `exec ssh` would replace the shell and discard the EXIT trap, stranding the
// private key in TMPDIR — which is exactly what happened the first time this
// script was run end to end.
func TestSessionScriptDoesNotExecAwayItsCleanup(t *testing.T) {
	s := newTestServer(t)
	inv := &Invite{Code: "TESTCODE", Name: "work-mac", Port: 12003, Shape: shapeSession}
	script := shellBootstrap(s.baseURL, inv)

	if strings.Contains(script, "exec ssh") {
		t.Error("session script uses `exec ssh` — that discards the EXIT trap and the key survives the session")
	}
	if !strings.Contains(script, `rm -rf "$KEYDIR"`) {
		t.Error("session script never removes its key directory")
	}
	// The removal must come after ssh returns, not before it runs.
	sshAt := strings.Index(script, "ssh $SSH_ARGS")
	rmAt := strings.LastIndex(script, `rm -rf "$KEYDIR"`)
	if sshAt < 0 || rmAt < sshAt {
		t.Error("cleanup does not follow the ssh invocation")
	}
}

func TestPowerShellSessionCleansUpOnInterrupt(t *testing.T) {
	s := newTestServer(t)
	inv := &Invite{Code: "TESTCODE", Name: "work-mac", Port: 12003, Shape: shapeSession}
	script := powershellBootstrap(s.baseURL, inv)
	if !strings.Contains(script, "finally {") {
		t.Error("PowerShell session path has no finally{} — Ctrl-C would strand the key")
	}
}

// The far end must not give up while its invite is still live. Hardcoding the
// poll bound made `--ttl 2h` fail at 30 minutes with nothing actually wrong.
func TestPollBoundTracksInviteTTL(t *testing.T) {
	s := newTestServer(t)
	now := time.Now().UTC()
	for _, tc := range []struct{ ttl, minPolls time.Duration }{
		{30 * time.Minute, 30 * time.Minute},
		{2 * time.Hour, 2 * time.Hour},
		{5 * time.Minute, 5 * time.Minute},
	} {
		inv := &Invite{Code: "TESTCODE", Name: "x", Port: 12005, Shape: shapeDevice,
			CreatedAt: now, ExpiresAt: now.Add(tc.ttl)}
		covered := time.Duration(pollsUntil(inv)) * pollInterval
		if covered < tc.minPolls {
			t.Errorf("ttl %v: script polls cover only %v", tc.ttl, covered)
		}
		for _, script := range []string{shellBootstrap(s.baseURL, inv), powershellBootstrap(s.baseURL, inv)} {
			if strings.Contains(script, "900") {
				t.Errorf("ttl %v: script still carries the hardcoded bound", tc.ttl)
			}
		}
	}
}

// -----------------------------------------------------------------------------
// The access shape — a machine that reaches the fleet rather than being reached
// -----------------------------------------------------------------------------

func TestAccessShapeOpensNoTunnel(t *testing.T) {
	s := newTestServer(t)
	inv := &Invite{Code: "TESTCODE", Name: "work-mac", Shape: shapeAccess}
	script := shellBootstrap(s.baseURL, inv)

	for _, forbidden := range []string{"-R ", "systemctl enable", "launchctl load", "gw-tunnel@"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("access script contains %q — it must not open or persist a tunnel", forbidden)
		}
	}
	if !strings.Contains(script, "User gw-user") {
		t.Error("access script does not configure gw-user")
	}
	if !strings.Contains(script, "Host bastionhub") {
		t.Error("access script writes no ssh config block")
	}
}

// The cert is the access; a temp dir with a cleanup trap would throw it away.
func TestAccessShapeKeepsItsCert(t *testing.T) {
	s := newTestServer(t)
	inv := &Invite{Code: "TESTCODE", Name: "work-mac", Shape: shapeAccess}
	script := shellBootstrap(s.baseURL, inv)
	if strings.Contains(script, "trap 'rm -rf") {
		t.Error("access script deletes its own key on exit")
	}
	if !strings.Contains(script, `KEYDIR="$HOME/.ssh"`) {
		t.Error("access script does not write into ~/.ssh")
	}
}

// Re-running must not stack duplicate Host stanzas in ~/.ssh/config.
func TestAccessShapeIsIdempotent(t *testing.T) {
	s := newTestServer(t)
	inv := &Invite{Code: "TESTCODE", Name: "work-mac", Shape: shapeAccess}
	script := shellBootstrap(s.baseURL, inv)
	if !strings.Contains(script, "awk") || !strings.Contains(script, "grep -q") {
		t.Error("access script does not strip a previously written block before appending")
	}
}

func TestPrincipalFollowsShape(t *testing.T) {
	cases := map[inviteShape]string{
		shapeDevice:  "gw-tunnel",
		shapeSession: "gw-tunnel",
		shapeAccess:  "gw-user",
	}
	for shape, want := range cases {
		if got := defaultPrincipalFor(shape); got != want {
			t.Errorf("defaultPrincipalFor(%s) = %q, want %q", shape, got, want)
		}
	}
}

func TestAccessInviteNeedsNoPort(t *testing.T) {
	s := newTestServer(t)
	body := `{"name":"work-mac","shape":"access","principal":"gw-user","valid":"+12h"}`
	w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken)
	if w.Code != http.StatusOK {
		t.Fatalf("access invite without a port was rejected: %d %s", w.Code, w.Body.String())
	}
	// Device invites still require one — nothing would listen otherwise.
	body = `{"name":"tex","shape":"device","principal":"gw-tunnel"}`
	if w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken); w.Code == http.StatusOK {
		t.Error("device invite without a port was accepted")
	}
}

func TestAllThreeShapesProduceValidShell(t *testing.T) {
	s := newTestServer(t)
	for _, shape := range []inviteShape{shapeDevice, shapeSession, shapeAccess} {
		inv := &Invite{Code: "TESTCODE", Name: "x", Port: 12005, Shape: shape}
		dir := t.TempDir()
		path := dir + "/b.sh"
		if err := osWriteFile(path, shellBootstrap(s.baseURL, inv)); err != nil {
			t.Fatal(err)
		}
		if out, err := runCmd("sh", "-n", path); err != nil {
			t.Errorf("shape %s: invalid sh: %v\n%s", shape, err, out)
		}
	}
}
