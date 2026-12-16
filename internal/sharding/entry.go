package sharding

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// StableEntry is the loopback test fixture for a fixed client access address:
// it authenticates the stable client credential first, resolves the current
// owner entry via EntryResolver on every request, and forwards without
// following 3xx redirects. It is not wired into production ingress or
// subscriptions; a real integration must preserve stable subscription URLs
// and authenticate identity before selecting the current owner.
type StableEntry struct {
	resolver    EntryResolver
	credentials map[string]ClientID
	client      *http.Client

	mu     sync.RWMutex
	ln     net.Listener
	server *http.Server
	addr   string
}

func NewStableEntry(resolver EntryResolver) *StableEntry {
	return &StableEntry{
		resolver:    resolver,
		credentials: make(map[string]ClientID),
		client:      newHTTPClient(3 * time.Second),
	}
}

// RegisterCredential registers a synthetic credential hash for a stable client
// ID. The fixture stores only the one-way hash.
func (e *StableEntry) RegisterCredential(token string, clientID ClientID) error {
	if strings.TrimSpace(token) == "" || clientID == 0 {
		return ErrInvalidGrant
	}
	hash := CredentialHash(token)
	e.mu.Lock()
	defer e.mu.Unlock()
	if existing, ok := e.credentials[hash]; ok && existing != clientID {
		return errCmd(CodeCredentialCollision, "credential already registered for another client")
	}
	e.credentials[hash] = clientID
	return nil
}

func (e *StableEntry) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.ln = ln
	e.addr = ln.Addr().String()
	e.server = &http.Server{Handler: http.HandlerFunc(e.serve)}
	server := e.server
	e.mu.Unlock()
	go func() { _ = server.Serve(ln) }()
	return nil
}

// Addr is the fixed loopback client-facing entry address after Start.
func (e *StableEntry) Addr() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.addr
}

func (e *StableEntry) Close() error {
	e.mu.Lock()
	server := e.server
	e.mu.Unlock()
	var first error
	if server != nil {
		if err := server.Close(); err != nil {
			first = err
		}
	}
	if e.client != nil {
		e.client.CloseIdleConnections()
	}
	return first
}

func (e *StableEntry) serve(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		denyEntry(w, http.StatusUnauthorized, CodeUnknownClient)
		return
	}
	hash := CredentialHash(token)
	e.mu.RLock()
	clientID, ok := e.credentials[hash]
	e.mu.RUnlock()
	if !ok {
		denyEntry(w, http.StatusUnauthorized, CodeUnknownClient)
		return
	}
	_, entry, err := e.resolver.Entry(clientID)
	if err != nil {
		denyEntry(w, http.StatusServiceUnavailable, "owner_unavailable")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSampleBody+1))
	if err != nil {
		denyEntry(w, http.StatusBadGateway, "request_body_failed")
		return
	}
	if len(body) > maxSampleBody {
		denyEntry(w, http.StatusRequestEntityTooLarge, "request_body_too_large")
		return
	}
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, "http://"+entry+r.URL.RequestURI(), bodyReader)
	if err != nil {
		denyEntry(w, http.StatusBadGateway, "owner_entry_unavailable")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		outReq.Header.Set("Content-Type", ct)
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		outReq.Header.Set("Authorization", auth)
	}
	resp, err := e.client.Do(outReq)
	if err != nil {
		denyEntry(w, http.StatusBadGateway, "owner_entry_unavailable")
		return
	}
	defer resp.Body.Close()
	for k, values := range resp.Header {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Keep-Alive") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
