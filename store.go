package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// -----------------------------------------------------------------------------
// Invite state
// -----------------------------------------------------------------------------

// inviteAlphabet omits 0/O/1/I/L — codes get read aloud over a phone to someone
// standing next to a controller, and "was that a one or an ell" costs more than
// the two bits it saves. 32 symbols x 8 chars = 40 bits of entropy.
const inviteAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

const (
	inviteCodeLen     = 8
	defaultInviteTTL  = 30 * time.Minute
	adminTokenBytes   = 32
	maxPubkeyBytes    = 4 << 10  // an ed25519 pubkey line is ~100 bytes
	maxCertBytes      = 16 << 10 // a cert is larger but still small
	pollInterval      = 2 * time.Second
	maxCodeAttempts   = 20 // per source address, per TTL window
	attemptWindowSize = 30 * time.Minute
)

// inviteShape decides what the bootstrap script does once it holds a cert.
type inviteShape string

const (
	// shapeDevice: a machine that stays. The tunnel runs under systemd/launchd
	// and survives reboots.
	shapeDevice inviteShape = "device"
	// shapeSession: a laptop, one sitting. The tunnel runs in the foreground of
	// the terminal window; close it and nothing remains on the machine.
	shapeSession inviteShape = "session"
	// shapeAccess: a machine that needs to REACH the fleet rather than be
	// reached by it — the operator's other laptop. It gets a gw-user cert and
	// an ssh config block for ProxyJump, and opens no tunnel at all.
	//
	// The distinction is the whole security model: gw-tunnel may listen but
	// gets no shell and no local forwards; gw-user may open local forwards so
	// ProxyJump works, but may not listen. Neither can do the other's job, so
	// one script serving both would be handing out the wrong credential half
	// the time.
	shapeAccess inviteShape = "access"
)

// defaultPrincipalFor returns the only principal that makes sense for a shape.
// Getting this wrong is silent and confusing: a gw-user cert on a machine
// trying to open a reverse tunnel authenticates and then fails to listen.
func defaultPrincipalFor(shape inviteShape) string {
	if shape == shapeAccess {
		return "gw-user"
	}
	return "gw-tunnel"
}

// defaultValidityFor: a device that stays is renewed as a scheduled event; a
// laptop is a sitting.
func defaultValidityFor(shape inviteShape) string {
	if shape == shapeDevice {
		return "+52w"
	}
	return "+12h"
}

// Invite is one pending enrollment. It is created by the operator, redeemed by
// the far end, and holds only public material at every stage.
type Invite struct {
	Code      string      `json:"code"`
	Name      string      `json:"name"`
	Port      int         `json:"port"`
	Principal string      `json:"principal"`
	Valid     string      `json:"valid"`
	Shape     inviteShape `json:"shape"`
	User      string      `json:"user,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`

	Pubkey   string    `json:"pubkey,omitempty"`
	PubkeyAt time.Time `json:"pubkey_at,omitempty"`

	Cert   string    `json:"cert,omitempty"`
	CertAt time.Time `json:"cert_at,omitempty"`

	// ClaimedAt is set the moment the far end successfully fetches the cert.
	// A claimed invite is spent: it cannot be redeemed again.
	ClaimedAt time.Time `json:"claimed_at,omitempty"`
}

func (i *Invite) expired(now time.Time) bool { return now.After(i.ExpiresAt) }
func (i *Invite) claimed() bool              { return !i.ClaimedAt.IsZero() }

// state reports where an invite is in its lifecycle. The operator's `invite`
// command drives off this string.
func (i *Invite) state(now time.Time) string {
	switch {
	case i.claimed():
		return "claimed"
	case i.expired(now):
		return "expired"
	case i.Cert != "":
		return "cert-ready"
	case i.Pubkey != "":
		return "pubkey-received"
	default:
		return "pending"
	}
}

// -----------------------------------------------------------------------------
// Store — invites on disk, guarded by a mutex
// -----------------------------------------------------------------------------

// inviteStore persists invites as one JSON file. The volume is a handful of
// records with a 30-minute TTL; a database would be more machinery than the
// problem has. Every mutation rewrites the file atomically.
type inviteStore struct {
	mu      sync.Mutex
	path    string
	invites map[string]*Invite

	// attempts tracks failed code lookups per source address, so a brute-force
	// sweep across the 40-bit code space runs out of budget rather than time.
	attempts map[string]*attemptCounter
}

type attemptCounter struct {
	n     int
	since time.Time
}

func newInviteStore(path string) (*inviteStore, error) {
	s := &inviteStore{
		path:     path,
		invites:  map[string]*Invite{},
		attempts: map[string]*attemptCounter{},
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(data) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.invites); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if s.invites == nil {
		s.invites = map[string]*Invite{}
	}
	return s, nil
}

// saveLocked writes the store to disk. Caller must hold s.mu.
func (s *inviteStore) saveLocked() error {
	if s.path == "" {
		return nil // in-memory (tests)
	}
	data, err := json.MarshalIndent(s.invites, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// gcLocked drops invites that expired long enough ago to be uninteresting.
// Claimed and expired invites are kept for one extra TTL so the operator sees
// "expired" rather than "no such code" when they are a few minutes late.
func (s *inviteStore) gcLocked(now time.Time) {
	for code, inv := range s.invites {
		if now.After(inv.ExpiresAt.Add(defaultInviteTTL)) {
			delete(s.invites, code)
		}
	}
	for addr, a := range s.attempts {
		if now.Sub(a.since) > attemptWindowSize {
			delete(s.attempts, addr)
		}
	}
}

func (s *inviteStore) create(inv *Invite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked(time.Now().UTC())
	s.invites[inv.Code] = inv
	return s.saveLocked()
}

// get looks up an invite. It returns nil for both "no such code" and "expired
// past the grace window" — the far end must not be able to tell those apart.
func (s *inviteStore) get(code string) *Invite {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invites[code]
	if !ok {
		return nil
	}
	// Return a copy so callers can't mutate store state without going through
	// an update method.
	cp := *inv
	return &cp
}

// update applies fn to the stored invite under the lock and persists the result.
func (s *inviteStore) update(code string, fn func(*Invite) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.invites[code]
	if !ok {
		return errNoSuchInvite
	}
	if err := fn(inv); err != nil {
		return err
	}
	return s.saveLocked()
}

func (s *inviteStore) list() []*Invite {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Invite, 0, len(s.invites))
	for _, inv := range s.invites {
		cp := *inv
		out = append(out, &cp)
	}
	return out
}

// recordAttempt counts a failed code lookup from addr and reports whether the
// source has burned its budget.
func (s *inviteStore) recordAttempt(addr string) (blocked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	a, ok := s.attempts[addr]
	if !ok || now.Sub(a.since) > attemptWindowSize {
		a = &attemptCounter{since: now}
		s.attempts[addr] = a
	}
	a.n++
	return a.n > maxCodeAttempts
}

func (s *inviteStore) blocked(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[addr]
	if !ok {
		return false
	}
	if time.Now().UTC().Sub(a.since) > attemptWindowSize {
		return false
	}
	return a.n > maxCodeAttempts
}

var errNoSuchInvite = errors.New("no such invite")

// -----------------------------------------------------------------------------
// Code + token generation
// -----------------------------------------------------------------------------

// newInviteCode returns a fresh code. Uses crypto/rand with rejection sampling
// so the alphabet stays uniform (len is 31, not a power of two).
func newInviteCode() (string, error) {
	b := make([]byte, 0, inviteCodeLen)
	buf := make([]byte, 1)
	limit := byte(256 - (256 % len(inviteAlphabet)))
	for len(b) < inviteCodeLen {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		if buf[0] >= limit {
			continue // would bias the distribution; draw again
		}
		b = append(b, inviteAlphabet[int(buf[0])%len(inviteAlphabet)])
	}
	return string(b), nil
}

// newAdminToken returns a fresh admin token as lowercase hex.
func newAdminToken() (string, error) {
	b := make([]byte, adminTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// normalizeCode uppercases and strips separators, so an operator reading
// "k7p2-9xmn" aloud and a technician typing "K7P29XMN" agree.
func normalizeCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if strings.ContainsRune(inviteAlphabet, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
