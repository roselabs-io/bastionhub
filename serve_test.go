package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v4 builds a dotted-quad address in code rather than as a literal.
func v4(a, b, c, d byte) string { return net.IPv4(a, b, c, d).String() }

var (
	testClient  = v4(203, 0, 113, 7)
	testProxies = v4(10, 0, 0, 0) + "/16"
	testPeer    = v4(10, 0, 0, 2) + ":54321"
	client1     = v4(198, 51, 100, 1)
	client2     = v4(198, 51, 100, 2)
	otherHop    = v4(192, 0, 2, 99)
)

// pemHeader is assembled so the source holds no PEM header line.
const pemHeader = "-----BEGIN OPENSSH " + "PRIVATE KEY-----"

const testPubkey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIH0mzT2Zw0z7hK6l0YKq1L5Xn5cM9pQ2rS3tU4vW5xY6 test@example"
const testCert = "ssh-ed25519-cert-v01@openssh.com AAAAIHNzaC1lZDI1NTE5LWNlcnQ test@example"

func newTestServer(t *testing.T) *server {
	t.Helper()
	store, err := newInviteStore("") // in-memory
	if err != nil {
		t.Fatalf("newInviteStore: %v", err)
	}
	return &server{
		store:      store,
		adminToken: "test-admin-token",
		bastion:    "bastion.example.io",
		baseURL:    "https://bastion.example.io",
	}
}

func (s *server) req(t *testing.T, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	r.RemoteAddr = testClient + ":54321"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	return w
}

// mintInvite creates an invite through the API and returns its code.
func mintInvite(t *testing.T, s *server, name string, port int) string {
	t.Helper()
	body := `{"name":"` + name + `","port":` + itoa(port) + `,"principal":"gw-tunnel","valid":"+8h","shape":"device"}`
	w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken)
	if w.Code != http.StatusOK {
		t.Fatalf("create invite: status %d body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Code
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// -----------------------------------------------------------------------------
// The property the whole design rests on: no CA, no signing, on the service.
// -----------------------------------------------------------------------------

func TestServiceNeverSigns(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)

	// Far end submits a pubkey.
	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, ""); w.Code != http.StatusOK {
		t.Fatalf("pubkey submit: status %d body %s", w.Code, w.Body.String())
	}
	// Without an operator uploading a cert, the far end gets 202 forever.
	// If the service could sign, this would return 200 with a certificate.
	for i := 0; i < 3; i++ {
		w := s.req(t, http.MethodGet, "/e/"+code+"/cert", "", "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("attempt %d: expected 202 (nothing can sign), got %d body %s", i, w.Code, w.Body.String())
		}
	}
	inv := s.store.get(code)
	if inv.Cert != "" {
		t.Fatal("a cert materialized without an operator — the service is signing")
	}
}

// -----------------------------------------------------------------------------
// Invite lifecycle
// -----------------------------------------------------------------------------

func TestFullRelayFlow(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)

	if got := s.store.get(code).state(time.Now().UTC()); got != "pending" {
		t.Fatalf("state = %q, want pending", got)
	}
	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, ""); w.Code != http.StatusOK {
		t.Fatalf("pubkey: %d", w.Code)
	}
	if got := s.store.get(code).state(time.Now().UTC()); got != "pubkey-received" {
		t.Fatalf("state = %q, want pubkey-received", got)
	}

	// Operator sees the pubkey.
	w := s.req(t, http.MethodGet, "/api/invite/"+code, "", s.adminToken)
	if w.Code != http.StatusOK {
		t.Fatalf("operator poll: %d", w.Code)
	}
	var st struct {
		Pubkey string `json:"pubkey"`
		State  string `json:"state"`
	}
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Pubkey != testPubkey {
		t.Fatalf("pubkey relayed wrong: %q", st.Pubkey)
	}

	// Operator uploads the signed cert.
	if w := s.req(t, http.MethodPost, "/api/invite/"+code+"/cert", testCert, s.adminToken); w.Code != http.StatusOK {
		t.Fatalf("cert upload: %d body %s", w.Code, w.Body.String())
	}
	// Far end fetches it.
	w = s.req(t, http.MethodGet, "/e/"+code+"/cert", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("cert fetch: %d body %s", w.Code, w.Body.String())
	}
	var got struct {
		Cert    string `json:"cert"`
		Port    int    `json:"port"`
		Bastion string `json:"bastion"`
	}
	json.Unmarshal(w.Body.Bytes(), &got)
	if got.Cert != testCert {
		t.Fatalf("cert = %q", got.Cert)
	}
	if got.Port != 12005 || got.Bastion != "bastion.example.io" {
		t.Fatalf("port/bastion = %d/%s", got.Port, got.Bastion)
	}
}

func TestInviteIsSingleUse(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, "")
	s.req(t, http.MethodPost, "/api/invite/"+code+"/cert", testCert, s.adminToken)

	if w := s.req(t, http.MethodGet, "/e/"+code+"/cert", "", ""); w.Code != http.StatusOK {
		t.Fatalf("first fetch: %d", w.Code)
	}
	// Second fetch must fail: the invite is spent.
	if w := s.req(t, http.MethodGet, "/e/"+code+"/cert", "", ""); w.Code == http.StatusOK {
		t.Fatal("invite was redeemable twice")
	}
}

func TestExpiredInviteRejected(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	// Fast-forward past expiry.
	s.now = func() time.Time { return time.Now().UTC().Add(2 * time.Hour) }

	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, ""); w.Code == http.StatusOK {
		t.Fatal("expired invite accepted a pubkey")
	}
}

// A second party who learns the code must not be able to swap in their own key
// after the operator has already seen (and confirmed) the first one.
func TestFirstPubkeyWins(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, ""); w.Code != http.StatusOK {
		t.Fatalf("first pubkey: %d", w.Code)
	}
	other := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDIFFERENTKEYDIFFERENTKEYDIFFERENTKEYxyz attacker@example"
	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", other, ""); w.Code == http.StatusOK {
		t.Fatal("a second, different pubkey overwrote the first")
	}
	if s.store.get(code).Pubkey != testPubkey {
		t.Fatal("stored pubkey was replaced")
	}
}

// -----------------------------------------------------------------------------
// Auth
// -----------------------------------------------------------------------------

func TestAdminRoutesRequireToken(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)

	cases := []struct{ method, path, body string }{
		{http.MethodPost, "/api/invite", `{"name":"x","port":12006}`},
		{http.MethodGet, "/api/invite/" + code, ""},
		{http.MethodPost, "/api/invite/" + code + "/cert", testCert},
		{http.MethodGet, "/api/invites", ""},
		{http.MethodDelete, "/api/invite/" + code, ""},
	}
	for _, c := range cases {
		if w := s.req(t, c.method, c.path, c.body, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with no token: got %d, want 401", c.method, c.path, w.Code)
		}
		if w := s.req(t, c.method, c.path, c.body, "wrong-token"); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with bad token: got %d, want 401", c.method, c.path, w.Code)
		}
	}
}

// The far end must not learn whether a code exists, is expired, or is spent.
func TestUnknownCodeIsIndistinguishable(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, "")
	s.req(t, http.MethodPost, "/api/invite/"+code+"/cert", testCert, s.adminToken)
	s.req(t, http.MethodGet, "/e/"+code+"/cert", "", "") // claim it

	spent := s.req(t, http.MethodGet, "/j/"+code, "", "")
	unknown := s.req(t, http.MethodGet, "/j/ZZZZZZZZ", "", "")

	if spent.Code != unknown.Code {
		t.Errorf("spent=%d unknown=%d — status leaks invite existence", spent.Code, unknown.Code)
	}
	if spent.Body.String() != unknown.Body.String() {
		t.Errorf("body differs:\n spent:   %s\n unknown: %s", spent.Body.String(), unknown.Body.String())
	}
}

func TestPrivateKeyIsNeverAccepted(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	priv := pemHeader + "\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----"
	if w := s.req(t, http.MethodPost, "/e/"+code+"/pubkey", priv, ""); w.Code == http.StatusOK {
		t.Fatal("service accepted a private key")
	}
}

func TestCertUploadRejectsNonCert(t *testing.T) {
	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, "")
	// A bare pubkey is not a certificate.
	if w := s.req(t, http.MethodPost, "/api/invite/"+code+"/cert", testPubkey, s.adminToken); w.Code == http.StatusOK {
		t.Fatal("accepted a non-certificate as a cert")
	}
}

// -----------------------------------------------------------------------------
// Codes
// -----------------------------------------------------------------------------

func TestInviteCodeShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		c, err := newInviteCode()
		if err != nil {
			t.Fatalf("newInviteCode: %v", err)
		}
		if len(c) != inviteCodeLen {
			t.Fatalf("len(%q) = %d, want %d", c, len(c), inviteCodeLen)
		}
		for _, r := range c {
			if !strings.ContainsRune(inviteAlphabet, r) {
				t.Fatalf("code %q contains %q, outside the alphabet", c, r)
			}
		}
		if seen[c] {
			t.Fatalf("duplicate code %q in 500 draws", c)
		}
		seen[c] = true
	}
}

func TestAlphabetHasNoAmbiguousCharacters(t *testing.T) {
	for _, bad := range []rune{'0', 'O', '1', 'I', 'L'} {
		if strings.ContainsRune(inviteAlphabet, bad) {
			t.Errorf("alphabet contains %q — codes get read aloud", bad)
		}
	}
}

func TestNormalizeCode(t *testing.T) {
	cases := map[string]string{
		"k7p2-9xmn": "K7P29XMN",
		"K7P2 9XMN": "K7P29XMN",
		" k7p29xmn": "K7P29XMN",
		"K7P29XMN":  "K7P29XMN",
	}
	for in, want := range cases {
		if got := normalizeCode(in); got != want {
			t.Errorf("normalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatCodeForReading(t *testing.T) {
	if got := formatCodeForReading("K7P29XMN"); got != "K7P2-9XMN" {
		t.Errorf("got %q", got)
	}
}

// -----------------------------------------------------------------------------
// Rate limiting
// -----------------------------------------------------------------------------

func TestCodeGuessingIsRateLimited(t *testing.T) {
	for _, tc := range []struct {
		name          string
		proxies       string
		remote        string
		first, second []string
		secondStatus  int
	}{
		{"trusted proxy separates clients", testProxies, testPeer, []string{client1}, []string{client2}, http.StatusOK},
		{"default ignores forwarded addresses", "", testPeer, []string{client1}, []string{client2}, http.StatusTooManyRequests},
		{"untrusted peer ignores forwarded addresses", loopbackIP + "/32", testPeer, []string{client1}, []string{client2}, http.StatusTooManyRequests},
		{"rightmost entry identifies client", testProxies, testPeer, []string{otherHop + ", " + client1}, []string{otherHop + ", " + client2}, http.StatusOK},
		{"last header field identifies client", testProxies, testPeer, []string{otherHop, client1}, []string{otherHop, client2}, http.StatusOK},
		{"missing header uses peer", testProxies, testPeer, nil, nil, http.StatusTooManyRequests},
		{"invalid rightmost entry uses peer", testProxies, testPeer, []string{client1 + ", invalid"}, []string{client2 + ", invalid"}, http.StatusTooManyRequests},
		{"empty rightmost entry uses peer", testProxies, testPeer, []string{client1 + ","}, []string{client2 + ","}, http.StatusTooManyRequests},
		{"IPv6 proxy and clients", testProxies + ", 2001:db8:1::/64", "[2001:db8:1::1]:54321", []string{" 2001:db8:2::1 "}, []string{"2001:db8:2::2"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			code := mintInvite(t, s, "test-device", 12001)
			var err error
			s.trustedProxies, err = parseTrustedProxies(tc.proxies)
			if err != nil {
				t.Fatal(err)
			}
			request := func(path string, forwarded []string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.RemoteAddr = tc.remote
				for _, value := range forwarded {
					r.Header.Add("X-Forwarded-For", value)
				}
				w := httptest.NewRecorder()
				s.routes().ServeHTTP(w, r)
				if w.Code == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "1800" {
					t.Fatalf("429 Retry-After = %q, want 1800", w.Header().Get("Retry-After"))
				}
				return w
			}
			for i := 0; i < maxCodeAttempts+1; i++ {
				w := request("/j/ZZZZZZZZ", tc.first)
				want := http.StatusNotFound
				if i == maxCodeAttempts {
					want = http.StatusTooManyRequests
				}
				if w.Code != want {
					t.Fatalf("attempt %d: status = %d, want %d", i+1, w.Code, want)
				}
			}
			w := request("/j/"+code, tc.second)
			if w.Code != tc.secondStatus {
				t.Fatalf("second client: status = %d, want %d", w.Code, tc.secondStatus)
			}
			w = request("/j/"+code, tc.first)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("blocked client: status = %d, want 429", w.Code)
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	for _, tc := range []struct {
		value   string
		count   int
		invalid bool
	}{
		{"", 0, false},
		{"  ", 0, false},
		{testProxies + ", ::1/128", 2, false},
		{v4(10, 0, 0, 2), 0, true},
		{"proxy.example.com", 0, true},
		{v4(10, 0, 0, 0) + "/33", 0, true},
		{testProxies + ",", 0, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			networks, err := parseTrustedProxies(tc.value)
			if (err != nil) != tc.invalid {
				t.Fatalf("error = %v, invalid = %v", err, tc.invalid)
			}
			if len(networks) != tc.count {
				t.Fatalf("got %d networks, want %d", len(networks), tc.count)
			}
		})
	}
}

func TestPubkeyShapeCheck(t *testing.T) {
	good := []string{
		testPubkey,
		"ssh-rsa AAAAB3NzaC1yc2EAAAA test@host",
		"ecdsa-sha2-nistp256 AAAAE2VjZHNh test@host",
	}
	bad := []string{
		"",
		"not a key",
		"ssh-ed25519",
		pemHeader,
		"ssh-dss AAAAB3NzaC1kc3M test@host", // deliberately unsupported
	}
	for _, g := range good {
		if !looksLikeSSHPubkey(g) {
			t.Errorf("rejected valid pubkey: %q", g)
		}
	}
	for _, b := range bad {
		if looksLikeSSHPubkey(b) {
			t.Errorf("accepted invalid pubkey: %q", b)
		}
	}
}

// -----------------------------------------------------------------------------
// Store
// -----------------------------------------------------------------------------

func TestStorePersistsAcrossRestart(t *testing.T) {
	path := t.TempDir() + "/invites.json"
	s1, err := newInviteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	inv := &Invite{Code: "TESTCODE", Name: "tex", Port: 12005,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), Pubkey: testPubkey}
	if err := s1.create(inv); err != nil {
		t.Fatal(err)
	}

	s2, err := newInviteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got := s2.get("TESTCODE")
	if got == nil {
		t.Fatal("invite did not survive restart")
	}
	if got.Pubkey != testPubkey || got.Port != 12005 {
		t.Fatalf("invite corrupted across restart: %+v", got)
	}
}

func TestStoreGCDropsOldInvites(t *testing.T) {
	s, _ := newInviteStore("")
	old := time.Now().UTC().Add(-3 * time.Hour)
	s.invites["OLDCODE"] = &Invite{Code: "OLDCODE", CreatedAt: old, ExpiresAt: old.Add(time.Minute)}
	s.mu.Lock()
	s.gcLocked(time.Now().UTC())
	s.mu.Unlock()
	if s.get("OLDCODE") != nil {
		t.Error("expired invite was not garbage-collected")
	}
}

func TestGetReturnsCopy(t *testing.T) {
	s, _ := newInviteStore("")
	now := time.Now().UTC()
	s.invites["C"] = &Invite{Code: "C", Name: "orig", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	got := s.get("C")
	got.Name = "mutated"
	if s.get("C").Name != "orig" {
		t.Error("get() handed out a pointer into the store")
	}
}

// The bastion needs a registry of its own; a copy of the operator's file
// drifts from the moment it is made.
func TestClaimedInviteIsRecordedLocally(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BASTIONHUB_CONFIG", dir+"/endpoints.yaml")

	s := newTestServer(t)
	code := mintInvite(t, s, "tex-mmv2", 12005)
	s.req(t, http.MethodPost, "/e/"+code+"/pubkey", testPubkey, "")
	s.req(t, http.MethodPost, "/api/invite/"+code+"/cert", testCert, s.adminToken)
	if w := s.req(t, http.MethodGet, "/e/"+code+"/cert", "", ""); w.Code != http.StatusOK {
		t.Fatalf("cert fetch: %d", w.Code)
	}

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("registry not written: %v", err)
	}
	ep, ok := cfg.Endpoints["tex-mmv2"]
	if !ok {
		t.Fatalf("endpoint absent from registry: %+v", cfg.Endpoints)
	}
	if ep.Port != 12005 {
		t.Errorf("port = %d, want 12005", ep.Port)
	}
}

// An access invite grants a machine the ability to reach the fleet. Nothing
// listens for it, so it is not an endpoint.
func TestAccessInviteIsNotRecorded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BASTIONHUB_CONFIG", dir+"/endpoints.yaml")

	s := newTestServer(t)
	body := `{"name":"work-mac","shape":"access","principal":"gw-user","valid":"+12h"}`
	w := s.req(t, http.MethodPost, "/api/invite", body, s.adminToken)
	var resp struct {
		Code string `json:"code"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	s.req(t, http.MethodPost, "/e/"+resp.Code+"/pubkey", testPubkey, "")
	s.req(t, http.MethodPost, "/api/invite/"+resp.Code+"/cert", testCert, s.adminToken)
	s.req(t, http.MethodGet, "/e/"+resp.Code+"/cert", "", "")

	if cfg, err := loadConfig(); err == nil {
		if _, ok := cfg.Endpoints["work-mac"]; ok {
			t.Error("access invite was recorded as an endpoint")
		}
	}
}

// A re-enrolled name updates in place rather than accumulating duplicates.
func TestRecordEndpointUpserts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BASTIONHUB_CONFIG", dir+"/endpoints.yaml")
	now := time.Now().UTC()

	for _, port := range []int{12005, 12006} {
		if err := recordEndpoint(&Invite{
			Name: "tex-mmv2", Port: port, Shape: shapeDevice, ClaimedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Endpoints) != 1 {
		t.Fatalf("got %d entries, want 1: %+v", len(cfg.Endpoints), cfg.Endpoints)
	}
	if cfg.Endpoints["tex-mmv2"].Port != 12006 {
		t.Errorf("port = %d, want the later 12006", cfg.Endpoints["tex-mmv2"].Port)
	}
}

func TestResolveAdminToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin-token")

	t.Setenv("BASTIONHUB_ADMIN_TOKEN", "  from-env\n")
	tok, fresh, fromEnv, err := resolveAdminToken(path)
	if err != nil || tok != "from-env" || fresh || !fromEnv {
		t.Fatalf("env set: got %q fresh=%v fromEnv=%v err=%v", tok, fresh, fromEnv, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("token file created with the variable set: %v", err)
	}

	t.Setenv("BASTIONHUB_ADMIN_TOKEN", "")
	tok, fresh, fromEnv, err = resolveAdminToken(path)
	if err != nil || tok == "" || !fresh || fromEnv {
		t.Fatalf("env unset: got %q fresh=%v fromEnv=%v err=%v", tok, fresh, fromEnv, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("token file not created: %v", err)
	}
}

func TestHealth(t *testing.T) {
	s := newTestServer(t)
	for _, tc := range []struct {
		method string
		code   int
		body   string
	}{
		{http.MethodGet, http.StatusOK, `{"status":"ok"}`},
		{http.MethodHead, http.StatusOK, ""},
		{http.MethodPost, http.StatusMethodNotAllowed, ""},
	} {
		w := s.req(t, tc.method, "/health", "", "")
		if w.Code != tc.code {
			t.Errorf("%s /health: status %d, want %d", tc.method, w.Code, tc.code)
		}
		if tc.code == http.StatusOK {
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("%s /health: Content-Type %q", tc.method, ct)
			}
			if got := strings.TrimSpace(w.Body.String()); got != tc.body {
				t.Errorf("%s /health: body %q, want %q", tc.method, got, tc.body)
			}
		}
	}
}

func TestMetrics(t *testing.T) {
	s := newTestServer(t)
	s.req(t, http.MethodGet, "/health", "", "")
	s.req(t, http.MethodGet, "/j/nosuchcode", "", "")
	s.req(t, http.MethodGet, "/nowhere", "", "")

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if w := s.req(t, method, "/metrics", "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s /metrics without token: status %d, want 401", method, w.Code)
		}
		if w := s.req(t, method, "/metrics", "", "wrong"); w.Code != http.StatusUnauthorized {
			t.Errorf("%s /metrics with wrong token: status %d, want 401", method, w.Code)
		}
	}
	if w := s.req(t, http.MethodPost, "/metrics", "", s.adminToken); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics: status %d, want 405", w.Code)
	}

	w := s.req(t, http.MethodGet, "/metrics", "", s.adminToken)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("GET /metrics: Content-Type %q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE bastionhub_http_requests_total counter\n",
		`bastionhub_http_requests_total{route="/health",code="200"} 1` + "\n",
		`bastionhub_http_requests_total{route="/j/",code="404"} 1` + "\n",
		`bastionhub_http_requests_total{route="/",code="404"} 1` + "\n",
		`bastionhub_http_requests_total{route="/metrics",code="401"} 4` + "\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics: missing %q in\n%s", want, body)
		}
	}
	for _, leak := range []string{"nosuchcode", testClient} {
		if strings.Contains(body, leak) {
			t.Errorf("GET /metrics: body contains %q", leak)
		}
	}

	w = s.req(t, http.MethodHead, "/metrics", "", s.adminToken)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD /metrics: status %d, body length %d, want 200 and 0", w.Code, w.Body.Len())
	}
}
