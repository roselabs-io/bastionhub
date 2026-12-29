package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// -----------------------------------------------------------------------------
// The server
// -----------------------------------------------------------------------------

type server struct {
	store          *inviteStore
	trustedProxies []*net.IPNet
	adminToken     string
	bastion        string // public hostname the far end dials for SSH
	baseURL        string // public base URL of this service, for the bootstrap line
	now            func() time.Time
	metrics        requestCounts
}

// requestCounts counts responses by route pattern and status code. The route
// is the matched ServeMux pattern, so the label set is fixed and holds no
// invite code, user name or address.
type requestCounts struct {
	mu sync.Mutex
	n  map[[2]string]uint64
}

func (c *requestCounts) add(route string, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[[2]string]uint64{}
	}
	c.n[[2]string{route, strconv.Itoa(status)}]++
}

// write emits the Prometheus text exposition format, version 0.0.4.
func (c *requestCounts) write(w io.Writer) {
	c.mu.Lock()
	keys := make([][2]string, 0, len(c.n))
	vals := make(map[[2]string]uint64, len(c.n))
	for k, v := range c.n {
		keys = append(keys, k)
		vals[k] = v
	}
	c.mu.Unlock()
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	fmt.Fprintln(w, "# HELP bastionhub_http_requests_total HTTP responses by route pattern and status code.")
	fmt.Fprintln(w, "# TYPE bastionhub_http_requests_total counter")
	for _, k := range keys {
		fmt.Fprintf(w, "bastionhub_http_requests_total{route=%q,code=%q} %d\n", k[0], k[1], vals[k])
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (s *server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now().UTC()
}

// authAdmin reports whether the request carries the admin token. Comparison is
// constant-time: the token is a bearer secret and a timing oracle on it would
// let an attacker mint invites, which is the one privileged operation here.
func (s *server) authAdmin(r *http.Request) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.adminToken)) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *server) sourceAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	peer := net.ParseIP(host)
	for _, network := range s.trustedProxies {
		if network.Contains(peer) {
			forwarded := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
			client := net.ParseIP(strings.TrimSpace(forwarded[strings.LastIndex(forwarded, ",")+1:]))
			if client != nil {
				return client.String()
			}
			break
		}
	}
	return host
}

// lookupForFarEnd resolves a code submitted by an untrusted party. Every
// failure mode returns the same 404 and the same message: an attacker probing
// codes must not learn whether a code exists, is expired, or is already spent.
func (s *server) lookupForFarEnd(w http.ResponseWriter, r *http.Request, code string) *Invite {
	addr := s.sourceAddr(r)
	if s.store.blocked(addr) {
		w.Header().Set("Retry-After", strconv.Itoa(int(attemptWindowSize/time.Second)))
		writeErr(w, http.StatusTooManyRequests, "too many attempts; wait and ask the operator for a fresh code")
		return nil
	}
	inv := s.store.get(normalizeCode(code))
	if inv == nil || inv.expired(s.clock()) || inv.claimed() {
		if s.store.recordAttempt(addr) {
			w.Header().Set("Retry-After", strconv.Itoa(int(attemptWindowSize/time.Second)))
			writeErr(w, http.StatusTooManyRequests, "too many attempts; wait and ask the operator for a fresh code")
			return nil
		}
		writeErr(w, http.StatusNotFound, "invite not found, already used, or expired — ask the operator for a fresh code")
		return nil
	}
	return inv
}

// routes wires the handlers. Paths carry the code as a segment, so this uses a
// small manual router rather than pulling in a dependency — bastionhub ships
// with two.
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/invite", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		s.handleInviteCreate(w, r)
	})
	mux.HandleFunc("/api/invites", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "GET only")
			return
		}
		s.handleInviteList(w, r)
	})
	mux.HandleFunc("/api/invite/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/invite/")
		code, tail, _ := strings.Cut(rest, "/")
		switch {
		case tail == "cert" && r.Method == http.MethodPost:
			s.handleInviteCert(w, r, code)
		case tail == "" && r.Method == http.MethodGet:
			s.handleInviteGet(w, r, code)
		case tail == "" && r.Method == http.MethodDelete:
			s.handleInviteRevoke(w, r, code)
		default:
			writeErr(w, http.StatusNotFound, "no such route")
		}
	})
	mux.HandleFunc("/e/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/e/")
		code, tail, _ := strings.Cut(rest, "/")
		switch {
		case tail == "pubkey" && r.Method == http.MethodPost:
			s.handlePubkeySubmit(w, r, code)
		case tail == "cert" && r.Method == http.MethodGet:
			s.handleCertFetch(w, r, code)
		default:
			writeErr(w, http.StatusNotFound, "no such route")
		}
	})
	mux.HandleFunc("/j/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "GET only")
			return
		}
		s.handleBootstrap(w, r, strings.TrimPrefix(r.URL.Path, "/j/"))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeErr(w, http.StatusMethodNotAllowed, "GET or HEAD only")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			fmt.Fprintln(w, `{"status":"ok"}`)
		}
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeErr(w, http.StatusMethodNotAllowed, "GET or HEAD only")
			return
		}
		if !s.authAdmin(r) {
			writeErr(w, http.StatusUnauthorized, "bad or missing admin token")
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			s.metrics.write(w)
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Deliberately terse. This service is not a website and every byte it
		// serves to an unauthenticated stranger is surface.
		writeErr(w, http.StatusNotFound, "no such route")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, route := mux.Handler(r)
		rec := &statusRecorder{ResponseWriter: w}
		mux.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		s.metrics.add(route, rec.status)
	})
}
