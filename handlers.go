package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// --- Operator-facing API (admin token required) ------------------------------

// handleInviteCreate: POST /api/invite
func (s *server) handleInviteCreate(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
		return
	}
	var req struct {
		Name       string `json:"name"`
		Port       int    `json:"port"`
		Principal  string `json:"principal"`
		Valid      string `json:"valid"`
		Shape      string `json:"shape"`
		User       string `json:"user"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return
	}
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.Port == 0 && inviteShape(req.Shape) != shapeAccess {
		writeErr(w, http.StatusBadRequest, "port is required for device and session invites")
		return
	}
	shape := inviteShape(req.Shape)
	if shape != shapeDevice && shape != shapeSession && shape != shapeAccess {
		shape = shapeDevice
	}
	ttl := defaultInviteTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	code, err := newInviteCode()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not generate code")
		return
	}
	now := s.clock()
	inv := &Invite{
		Code:      code,
		Name:      req.Name,
		Port:      req.Port,
		Principal: req.Principal,
		Valid:     req.Valid,
		Shape:     shape,
		User:      req.User,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	if err := s.store.create(inv); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not store invite")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":       code,
		"expires_at": inv.ExpiresAt,
		"unix_cmd":   fmt.Sprintf("curl -sSL %s/j/%s | sh", s.baseURL, code),
		"windows_cmd": fmt.Sprintf("iwr -useb %s/j/%s | iex",
			s.baseURL, code),
	})
}

// handleInviteGet: GET /api/invite/<code> — the operator polls this.
func (s *server) handleInviteGet(w http.ResponseWriter, r *http.Request, code string) {
	if !s.authAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
		return
	}
	inv := s.store.get(normalizeCode(code))
	if inv == nil {
		writeErr(w, http.StatusNotFound, "no such invite")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":       inv.Code,
		"name":       inv.Name,
		"port":       inv.Port,
		"principal":  inv.Principal,
		"valid":      inv.Valid,
		"shape":      inv.Shape,
		"state":      inv.state(s.clock()),
		"pubkey":     inv.Pubkey,
		"expires_at": inv.ExpiresAt,
	})
}

// handleInviteCert: POST /api/invite/<code>/cert — the operator uploads the
// signed certificate. This is the only way a cert enters the service, and it
// arrives already signed: the service has no CA and no signing path.
func (s *server) handleInviteCert(w http.ResponseWriter, r *http.Request, code string) {
	if !s.authAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
		return
	}
	body, err := readLimited(r, maxCertBytes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read body")
		return
	}
	cert := strings.TrimSpace(string(body))
	if !strings.Contains(cert, "-cert-v01@openssh.com") {
		writeErr(w, http.StatusBadRequest, "body does not look like an OpenSSH certificate")
		return
	}
	err = s.store.update(normalizeCode(code), func(inv *Invite) error {
		if inv.expired(s.clock()) {
			return errors.New("invite expired")
		}
		if inv.Pubkey == "" {
			return errors.New("no pubkey submitted yet")
		}
		inv.Cert = cert
		inv.CertAt = s.clock()
		return nil
	})
	if err != nil {
		if errors.Is(err, errNoSuchInvite) {
			writeErr(w, http.StatusNotFound, "no such invite")
			return
		}
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cert stored"})
}

// handleInviteList: GET /api/invites
func (s *server) handleInviteList(w http.ResponseWriter, r *http.Request) {
	if !s.authAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
		return
	}
	now := s.clock()
	out := []map[string]any{}
	for _, inv := range s.store.list() {
		out = append(out, map[string]any{
			"code": inv.Code, "name": inv.Name, "port": inv.Port,
			"state": inv.state(now), "expires_at": inv.ExpiresAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleInviteRevoke: DELETE /api/invite/<code> — burn an unredeemed invite.
func (s *server) handleInviteRevoke(w http.ResponseWriter, r *http.Request, code string) {
	if !s.authAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
		return
	}
	err := s.store.update(normalizeCode(code), func(inv *Invite) error {
		inv.ExpiresAt = s.clock().Add(-time.Second)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, "no such invite")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

// --- Far-end API (invite code is the only credential) ------------------------

// handlePubkeySubmit: POST /e/<code>/pubkey
//
// The far end sends the public half of a keypair it generated locally. The
// private half never leaves that machine — which is the entire difference
// between this flow and the one that failed on 2026-08-20.
func (s *server) handlePubkeySubmit(w http.ResponseWriter, r *http.Request, code string) {
	inv := s.lookupForFarEnd(w, r, code)
	if inv == nil {
		return
	}
	body, err := readLimited(r, maxPubkeyBytes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read body")
		return
	}
	pubkey := strings.TrimSpace(string(body))
	if !looksLikeSSHPubkey(pubkey) {
		writeErr(w, http.StatusBadRequest, "body does not look like an SSH public key")
		return
	}
	err = s.store.update(normalizeCode(code), func(inv *Invite) error {
		if inv.expired(s.clock()) || inv.claimed() {
			return errors.New("invite no longer valid")
		}
		// First submission wins. Without this, anyone who learns the code
		// could overwrite a pubkey the operator is already looking at, and
		// the fingerprint the operator confirmed out-of-band would no longer
		// be the key that gets signed.
		if inv.Pubkey != "" && inv.Pubkey != pubkey {
			return errors.New("a different key was already submitted for this invite")
		}
		inv.Pubkey = pubkey
		inv.PubkeyAt = s.clock()
		return nil
	})
	if err != nil {
		if errors.Is(err, errNoSuchInvite) {
			writeErr(w, http.StatusNotFound, "invite not found")
			return
		}
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "waiting for operator to sign"})
}

// handleCertFetch: GET /e/<code>/cert
//
// Returns 202 while the operator has not signed yet, so the bootstrap script
// can poll. On success the invite is marked claimed and is spent.
func (s *server) handleCertFetch(w http.ResponseWriter, r *http.Request, code string) {
	inv := s.lookupForFarEnd(w, r, code)
	if inv == nil {
		return
	}
	if inv.Cert == "" {
		w.Header().Set("Retry-After", "2")
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "not signed yet"})
		return
	}
	var cert string
	var meta *Invite
	err := s.store.update(normalizeCode(code), func(inv *Invite) error {
		if inv.claimed() {
			return errors.New("already claimed")
		}
		if inv.Cert == "" {
			return errors.New("not signed yet")
		}
		inv.ClaimedAt = s.clock()
		cert = inv.Cert
		cp := *inv
		meta = &cp
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// Record the endpoint locally now that it is actually in use. Without
	// this the bastion has no registry of its own, and anything running here
	// — sshboard in particular — depends on a copy of the operator's file,
	// which drifts from the moment it is made.
	//
	// An access invite is not an endpoint: nothing listens for it.
	if meta.Shape != shapeAccess {
		if err := recordEndpoint(meta); err != nil {
			// The far end already holds its certificate; failing the request
			// now would strand it for the sake of bookkeeping.
			fmt.Fprintf(os.Stderr, "warning: could not record endpoint %q: %v\n", meta.Name, err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cert":    cert,
		"port":    meta.Port,
		"bastion": s.bastion,
		"shape":   meta.Shape,
		"name":    meta.Name,
	})
}

// recordEndpoint upserts a claimed invite into the local endpoints registry,
// the same endpoints.yaml the CLI reads.
func recordEndpoint(inv *Invite) error {
	cfg, err := loadConfig()
	if err != nil {
		// No registry yet on a fresh bastion. Start one.
		cfg = &Config{
			BastionAlias: "bastion",
			AdminAlias:   "bastion-root",
			Endpoints:    map[string]Endpoint{},
		}
	}
	user := inv.User
	if user == "" {
		user = "root"
	}
	cfg.Endpoints[inv.Name] = Endpoint{
		Port:        inv.Port,
		User:        user,
		Description: fmt.Sprintf("enrolled %s via invite (%s)", inv.ClaimedAt.Format("2006-01-02"), inv.Shape),
	}
	return saveConfig(cfg)
}

// handleBootstrap: GET /j/<code> — serves the script the far end pipes to a
// shell. Windows clients get PowerShell, everyone else gets sh.
//
// This endpoint deliberately does NOT consume the invite: fetching the script
// is not redeeming it. Only fetching the cert is.
func (s *server) handleBootstrap(w http.ResponseWriter, r *http.Request, code string) {
	inv := s.lookupForFarEnd(w, r, code)
	if inv == nil {
		return
	}
	ps := wantsPowerShell(r)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if ps {
		fmt.Fprint(w, powershellBootstrap(s.baseURL, inv))
		return
	}
	fmt.Fprint(w, shellBootstrap(s.baseURL, inv))
}

// wantsPowerShell guesses the far end's shell. `iwr -useb` sends a
// WindowsPowerShell user-agent; an explicit ?ps=1 overrides for the case where
// someone fetches the script in a browser to read it first.
func wantsPowerShell(r *http.Request) bool {
	if r.URL.Query().Get("ps") == "1" {
		return true
	}
	ua := strings.ToLower(r.Header.Get("User-Agent"))
	return strings.Contains(ua, "powershell") || strings.Contains(ua, "windowspowershell")
}

func readLimited(r *http.Request, n int64) ([]byte, error) {
	defer r.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 4096)
	var total int64
	for {
		m, err := r.Body.Read(tmp)
		if m > 0 {
			total += int64(m)
			if total > n {
				return nil, errors.New("body too large")
			}
			buf = append(buf, tmp[:m]...)
		}
		if err != nil {
			if err.Error() == "EOF" {
				return buf, nil
			}
			return buf, nil
		}
	}
}

// looksLikeSSHPubkey is a shape check, not validation. The authoritative check
// is ssh-keygen on the operator's machine, which refuses to sign garbage.
func looksLikeSSHPubkey(s string) bool {
	if strings.Contains(s, "PRIVATE KEY") {
		return false // never accept a private key, even by accident
	}
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return false
	}
	switch fields[0] {
	case "ssh-ed25519", "ssh-rsa", "ecdsa-sha2-nistp256",
		"ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521", "sk-ssh-ed25519@openssh.com":
		return true
	}
	return false
}
