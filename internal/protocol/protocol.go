// Package protocol implements the wire protocol used by the official Seafile
// desktop client (seaf-daemon 8.x): the seahub REST API under /api2/ and the
// binary sync protocol under /seafhttp/.
//
// Everything here was written against the observable behaviour of
// haiwen/seafile daemon/http-tx-mgr.c and haiwen/seafile-server
// fileserver/sync_api.go — i.e. the client is the source of truth, not the
// internal Python/C server convenience APIs.
package protocol

import (
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"seafile-go/internal/authn"
	"seafile-go/internal/db"
	"seafile-go/internal/repoenc"
	"seafile-go/internal/store"
)

// Server serves /api2/* and /seafhttp/*.
type Server struct {
	Meta *db.Store
	Obj  *store.Local
	Log  *slog.Logger
	Auth *authn.Service

	Keyring *repoenc.Keyring // unlocked libraries, per user, in memory only

	// SeadocKey signs/verifies the HS256 JWT sdoc-server uses. Empty disables
	// the whole /api/v2.1/seadoc/* bridge.
	SeadocKey []byte

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex

	wopiLockMu sync.Mutex
	wopiLocks  map[string]wopiLock
	lockFn     func(string) func() // shared with the web layer so writes serialise
}

// New builds the protocol layer on top of the metadata DB and object store.
// lockFn hands out the per-library write lock; the web layer passes its own so
// the two surfaces never write the same library concurrently.
func New(meta *db.Store, obj *store.Local, log *slog.Logger, lockFn func(string) func()) *Server {
	if lockFn == nil {
		lockFn = nil
	}
	s := &Server{Meta: meta, Obj: obj, Log: log, locks: map[string]*sync.Mutex{},
		wopiLocks: map[string]wopiLock{},
		Keyring:   repoenc.NewKeyring(),
		Auth:      authn.New(meta, authn.Config{})}
	s.lockFn = lockFn
	return s
}

// SetAuthService replaces the local-only authenticator with the deployment's
// configured LDAP-aware one. The official client's /api2/auth-token must use
// exactly the same identity decisions as the web login.
func (s *Server) SetAuthService(a *authn.Service) {
	if a != nil {
		s.Auth = a
	}
}

func (s *Server) repoLock(repoID string) func() {
	if s.lockFn != nil {
		return s.lockFn(repoID)
	}
	s.lockMu.Lock()
	m, ok := s.locks[repoID]
	if !ok {
		m = &sync.Mutex{}
		s.locks[repoID] = m
	}
	s.lockMu.Unlock()
	m.Lock()
	return m.Unlock
}

// RepoLock exposes the per-library lock so the web layer and the sync layer
// serialise their writes against each other.
func (s *Server) RepoLock(repoID string) func() { return s.repoLock(repoID) }

// Mount registers both protocol surfaces on an existing mux. The sync
// protocol is also reachable without the /seafhttp prefix, which is what
// clients use when the file server runs on its own port.
func (s *Server) Mount(mux *http.ServeMux) {
	s.mountAPI2(mux)
	s.mountAPIFiles(mux)
	s.mountSeadoc(mux)
	s.mountWopi(mux)
	// the client calls /seafhttp/* in the default deployment; the bare paths
	// exist for setups where the file server has its own port
	s.mountSeafhttp(mux, "/seafhttp")
	s.mountSeafhttp(mux, "")
}

func (s *Server) mountSeafhttp(mux *http.ServeMux, prefix string) {
	p := func(p string) string { return prefix + p }

	mux.HandleFunc("GET "+p("/protocol-version"), s.handleProtocolVersion)
	mux.HandleFunc("GET "+p("/protocol-version/"), s.handleProtocolVersion)

	// the official file server does not restrict methods per route, and the
	// client is not consistent about them (quota-check is a GET, for instance),
	// so one dispatcher handles every verb
	mux.HandleFunc(p("/repo/{repo}/{rest...}"), s.handleSync)
	s.mountFileserver(mux, prefix)
}

func (s *Server) handleProtocolVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"version": 2})
}

// ---- small helpers -----------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := jsonMarshal(v)
	if err != nil {
		http.Error(w, `{"error":"encoding"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
	w.WriteHeader(code)
	w.Write(b)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
