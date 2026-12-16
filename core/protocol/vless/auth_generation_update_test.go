package vless

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	vmess "github.com/sagernet/sing-vmess"
	singvless "github.com/sagernet/sing-vmess/vless"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func TestUpdateUsersSingleAcquireBarrierAndOrderedPublishWithRevoke(t *testing.T) {
	const (
		uuid1 = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuid2 = "11111111-2222-4333-8444-555555555555"
		uuid3 = "22222222-3333-4444-8555-666666666666"
	)
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	s := newService(nil, nil, "vless-a", registry)
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid1}, {Name: "bob", UUID: uuid2}}); err != nil {
		t.Fatal(err)
	}
	initialAlice, _ := authRecordFor(t, s, uuid1)
	initialBob, _ := authRecordFor(t, s, uuid2)
	tokAlice := initialAlice.principal.AuthGeneration()
	tokBob := initialBob.principal.AuthGeneration()

	// Pause after resolving the first row, then Replace the live registry. The
	// whole table must still come from the single Acquire already captured, so
	// the first row cannot be old-ID and the second row new-ID.
	reached := make(chan struct{})
	release := make(chan struct{})
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- s.updateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid1}, {Name: "bob", UUID: uuid2}}, &updateHooks{
			afterFirstIdentity: func() {
				close(reached)
				<-release
			},
		})
	}()
	<-reached
	registry.Replace(map[string]uint64{"alice": 99, "bob": 88})
	close(release)
	if err := <-updateDone; err != nil {
		t.Fatal(err)
	}
	aliceAfter, _ := authRecordFor(t, s, uuid1)
	bobAfter, _ := authRecordFor(t, s, uuid2)
	if aliceAfter.principal.ClientID != 42 || aliceAfter.principal.Name != "alice" || bobAfter.principal.ClientID != 77 || bobAfter.principal.Name != "bob" {
		t.Fatalf("one auth table mixed identity versions: alice=%+v bob=%+v", aliceAfter.principal, bobAfter.principal)
	}
	if aliceAfter.principal.AuthGeneration() != tokAlice || bobAfter.principal.AuthGeneration() != tokBob {
		t.Fatal("unchanged content did not reuse tokens")
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 0 {
		t.Fatalf("mid-build Replace retired tokens: %v", retired)
	}

	// The next ordered update captures the replaced snapshot once and rotates
	// both changed IDs.
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid1}, {Name: "bob", UUID: uuid2}}); err != nil {
		t.Fatal(err)
	}
	aliceNew, _ := authRecordFor(t, s, uuid1)
	bobNew, _ := authRecordFor(t, s, uuid2)
	if aliceNew.principal.ClientID != 99 || bobNew.principal.ClientID != 88 || aliceNew.principal.Name != "alice" || bobNew.principal.Name != "bob" {
		t.Fatalf("second update identity = alice %+v bob %+v", aliceNew.principal, bobNew.principal)
	}
	tokAliceNew := aliceNew.principal.AuthGeneration()
	tokBobNew := bobNew.principal.AuthGeneration()
	if tokAliceNew == tokAlice || tokBobNew == tokBob || tokAliceNew.Retired() || tokBobNew.Retired() {
		t.Fatalf("changed IDs did not rotate cleanly: old=%v/%v new=%v/%v", tokAlice, tokBob, tokAliceNew, tokBobNew)
	}
	retired := s.retireInvalidGenerations()
	if len(retired) != 2 {
		t.Fatalf("retired = %v, want exactly two replaced tokens", retired)
	}
	seen := map[*identity.AuthGeneration]bool{}
	for _, token := range retired {
		seen[token] = true
		if !token.Retired() {
			t.Fatal("returned token not retired")
		}
	}
	if !seen[tokAlice] || !seen[tokBob] {
		t.Fatalf("retired set = %v, want old alice+bob tokens", retired)
	}
	if tokAliceNew.Retired() || tokBobNew.Retired() {
		t.Fatal("current tokens retired")
	}

	// Old and new UpdateUsers calls interleaved with a concurrent revoke:
	// Update #1 is paused after Acquire; Update #2 starts before #1 finishes;
	// revoke runs concurrently; final published snapshot must be Update #2,
	// with every stale token retired exactly once and current token untouched.
	registry2 := identity.NewRegistry()
	registry2.Replace(map[string]uint64{"alice": 42})
	s2 := newService(nil, nil, "vless-b", registry2)
	if err := s2.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid1}}); err != nil {
		t.Fatal(err)
	}
	rec0, _ := authRecordFor(t, s2, uuid1)
	tok0 := rec0.principal.AuthGeneration()
	reached1 := make(chan struct{})
	entered2 := make(chan struct{})
	release1 := make(chan struct{})
	var wg sync.WaitGroup
	update1Done := make(chan error, 1)
	update2Done := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		update1Done <- s2.updateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid2}}, &updateHooks{
			afterFirstIdentity: func() {
				close(reached1)
				<-release1
			},
		})
	}()
	<-reached1
	registry2.Replace(map[string]uint64{"alice": 99})
	wg.Add(1)
	go func() {
		defer wg.Done()
		update2Done <- s2.updateUsers([]option.VLESSUser{{Name: "alice", UUID: uuid3}}, &updateHooks{
			beforeLock: func() { close(entered2) },
		})
	}()
	<-entered2
	revokeDone := make(chan []*identity.AuthGeneration, 1)
	go func() { revokeDone <- s2.retireInvalidGenerations() }()
	close(release1)
	wg.Wait()
	if err := <-update1Done; err != nil {
		t.Fatal(err)
	}
	if err := <-update2Done; err != nil {
		t.Fatal(err)
	}
	firstRetired := <-revokeDone
	finalRetired := s2.retireInvalidGenerations()
	allRetired := append(append([]*identity.AuthGeneration{}, firstRetired...), finalRetired...)
	finalRec, ok := authRecordFor(t, s2, uuid3)
	if !ok {
		t.Fatal("final update #2 snapshot was not published last")
	}
	if finalRec.principal.ClientID != 99 || finalRec.principal.Name != "alice" {
		t.Fatalf("final snapshot identity = %+v, want captured post-Replace 99", finalRec.principal)
	}
	finalToken := finalRec.principal.AuthGeneration()
	if finalToken == nil || finalToken.Retired() {
		t.Fatal("final current token invalid")
	}
	if _, ok := authRecordFor(t, s2, uuid1); ok {
		t.Fatal("old uuid1 leaked into final snapshot")
	}
	if _, ok := authRecordFor(t, s2, uuid2); ok {
		t.Fatal("interleaved earlier update uuid2 published after newer update")
	}
	if len(allRetired) != 2 {
		t.Fatalf("interleaved retire count = %d (%v + %v), want 2", len(allRetired), firstRetired, finalRetired)
	}
	seen = map[*identity.AuthGeneration]bool{}
	for _, token := range allRetired {
		if token == nil || token == finalToken || seen[token] || !token.Retired() {
			t.Fatalf("bad retired token in interleaved test: %v final=%v seen=%v", token, finalToken, seen[token])
		}
		seen[token] = true
	}
	if !seen[tok0] {
		t.Fatal("initial token not retired across interleaved updates")
	}
	if s2.retireInvalidGenerations() != nil {
		t.Fatal("repeat retire after interleaving returned tokens")
	}
}

type testCapturedHandler struct {
	entered chan identity.Principal
	release chan struct{}
}

func (h *testCapturedHandler) deliver(ctx context.Context, conn io.Closer) {
	principal, _ := auth.UserFromContext[identity.Principal](ctx)
	if h.entered != nil {
		h.entered <- principal
	}
	if h.release != nil {
		<-h.release
	}
	_ = conn.Close()
}

func (h *testCapturedHandler) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	h.deliver(ctx, conn)
}

func (h *testCapturedHandler) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	h.deliver(ctx, conn)
}

func marshalTestVLESSRequest(t *testing.T, userUUID string, command byte, flow string, destination string) []byte {
	t.Helper()
	parsed, err := uuid.FromString(userUUID)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", userUUID, err)
	}
	request := singvless.Request{UUID: parsed, Command: command, Flow: flow}
	if command != vmess.CommandMux {
		request.Destination = M.ParseSocksaddr(destination)
	}
	var buffer bytes.Buffer
	if err := singvless.WriteRequest(&buffer, request, nil); err != nil {
		t.Fatalf("write request: %v", err)
	}
	return buffer.Bytes()
}

type signalAfterBytesConn struct {
	net.Conn
	mu     sync.Mutex
	read   int
	limit  int
	once   sync.Once
	signal chan struct{}
}

func (c *signalAfterBytesConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		c.read += n
		hit := c.read >= c.limit
		c.mu.Unlock()
		if hit {
			c.once.Do(func() { close(c.signal) })
		}
	}
	return n, err
}

func TestSlowHandshakeAcrossSwitchAndRevokeRejectsOldCredential(t *testing.T) {
	const (
		uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNew = "11111111-2222-4333-8444-555555555555"
	)
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	handler := &testCapturedHandler{entered: make(chan identity.Principal, 2)}
	s := newService(nil, handler, "vless-a", registry)
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
		t.Fatal(err)
	}
	oldRec, _ := authRecordFor(t, s, uuidOld)
	oldToken := oldRec.principal.AuthGeneration()

	// A request arrived before the switch, but only partially completed the
	// handshake (blocked mid-request). Switching auth table and revoking must
	// make the old credential fail; it must not complete against the old table.
	rawOld := marshalTestVLESSRequest(t, uuidOld, vmess.CommandTCP, "", "example.com:80")
	partial := len(rawOld) / 2
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	gated := &signalAfterBytesConn{Conn: server, limit: partial, signal: make(chan struct{})}
	connResult := make(chan error, 1)
	go func() {
		connResult <- s.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	partialWrite := make(chan error, 1)
	go func() {
		_, err := client.Write(rawOld[:partial])
		partialWrite <- err
	}()
	select {
	case <-gated.signal:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handshake did not reach partial-read barrier")
	}
	if err := <-partialWrite; err != nil {
		t.Fatalf("partial write: %v", err)
	}
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidNew}}); err != nil {
		t.Fatal(err)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != oldToken || !oldToken.Retired() {
		t.Fatalf("retire old token = %v", retired)
	}
	go func() {
		_, _ = client.Write(rawOld[partial:])
	}()
	select {
	case err := <-connResult:
		if err != errVLESSAuthRejected {
			t.Fatalf("old credential across switch error = %v, want sanitized auth rejection", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow old handshake did not finish after switch")
	}
	select {
	case principal := <-handler.entered:
		t.Fatalf("old handshake crossed switch and invoked handler with %+v", principal)
	default:
	}
	_ = server.Close()
	_ = client.Close()

	// A new credential on a fresh connection authenticates against the new table.
	rawNew := marshalTestVLESSRequest(t, uuidNew, vmess.CommandTCP, "", "example.com:80")
	client2, server2 := net.Pipe()
	defer client2.Close()
	defer server2.Close()
	newResult := make(chan error, 1)
	go func() {
		newResult <- s.NewConnection(context.Background(), server2, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	go func() {
		_, _ = client2.Write(rawNew)
	}()
	var newPrincipal identity.Principal
	select {
	case newPrincipal = <-handler.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("new credential did not reach handler")
	}
	if err := <-newResult; err != nil {
		t.Fatalf("new credential connection: %v", err)
	}
	newRec, _ := authRecordFor(t, s, uuidNew)
	newToken := newRec.principal.AuthGeneration()
	if newPrincipal.ClientID != 42 || newPrincipal.Name != "alice" || newPrincipal.AuthGeneration() != newToken || newToken.Retired() {
		t.Fatalf("new credential principal = %+v token=%v", newPrincipal, newToken)
	}

	// Second interleaving: authentication had already captured the old token
	// and is blocked in the handler when the switch/revoke happens.
	registry2 := identity.NewRegistry()
	registry2.Replace(map[string]uint64{"alice": 42})
	blockingHandler := &testCapturedHandler{entered: make(chan identity.Principal, 1), release: make(chan struct{})}
	s2 := newService(nil, blockingHandler, "vless-b", registry2)
	if err := s2.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
		t.Fatal(err)
	}
	oldRec2, _ := authRecordFor(t, s2, uuidOld)
	oldToken2 := oldRec2.principal.AuthGeneration()
	client3, server3 := net.Pipe()
	defer client3.Close()
	defer server3.Close()
	connDone2 := make(chan error, 1)
	go func() {
		connDone2 <- s2.NewConnection(context.Background(), server3, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	go func() {
		_, _ = client3.Write(rawOld)
	}()
	captured := <-blockingHandler.entered
	if captured.AuthGeneration() != oldToken2 || oldToken2.Retired() {
		t.Fatalf("captured pre-switch token invalid too early: %v", captured.AuthGeneration())
	}
	if err := s2.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidNew}}); err != nil {
		t.Fatal(err)
	}
	if retired := s2.retireInvalidGenerations(); len(retired) != 1 || retired[0] != oldToken2 || !oldToken2.Retired() {
		t.Fatalf("blocked authenticated handshake old token retire = %v", retired)
	}
	if !captured.AuthGeneration().Retired() {
		t.Fatal("captured pre-switch principal remains valid after revoke")
	}
	close(blockingHandler.release)
	if err := <-connDone2; err != nil {
		t.Fatalf("blocked handler connection error: %v", err)
	}
}

type recordContextLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *recordContextLogger) record(args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprint(args...))
	l.mu.Unlock()
}

func (l *recordContextLogger) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (l *recordContextLogger) Trace(args ...any)                             { l.record(args...) }
func (l *recordContextLogger) Debug(args ...any)                             { l.record(args...) }
func (l *recordContextLogger) Info(args ...any)                              { l.record(args...) }
func (l *recordContextLogger) Warn(args ...any)                              { l.record(args...) }
func (l *recordContextLogger) Error(args ...any)                             { l.record(args...) }
func (l *recordContextLogger) Fatal(args ...any)                             { l.record(args...) }
func (l *recordContextLogger) Panic(args ...any)                             { l.record(args...) }
func (l *recordContextLogger) TraceContext(ctx context.Context, args ...any) { l.record(args...) }
func (l *recordContextLogger) DebugContext(ctx context.Context, args ...any) { l.record(args...) }
func (l *recordContextLogger) InfoContext(ctx context.Context, args ...any)  { l.record(args...) }
func (l *recordContextLogger) WarnContext(ctx context.Context, args ...any)  { l.record(args...) }
func (l *recordContextLogger) ErrorContext(ctx context.Context, args ...any) { l.record(args...) }
func (l *recordContextLogger) FatalContext(ctx context.Context, args ...any) { l.record(args...) }
func (l *recordContextLogger) PanicContext(ctx context.Context, args ...any) { l.record(args...) }

var _ logger.ContextLogger = (*recordContextLogger)(nil)

func TestVLESSRejectedCredentialsSanitizeErrorsAndLogs(t *testing.T) {
	const (
		uuidKnown               = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidSentinel            = "deadbeef-dead-4ead-8ead-deadbeefdead"
		flowSentinel            = "SENTINEL_FLOW_AUTH_PAYLOAD_9f3c"
		unsupportedFlowSentinel = "SENTINEL_CONFIGURED_FLOW_7b2a"
	)
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	handler := &testCapturedHandler{entered: make(chan identity.Principal, 4)}
	s := newService(nil, handler, "vless-a", registry)
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidKnown}}); err != nil {
		t.Fatal(err)
	}
	runRaw := func(req []byte) error {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		done := make(chan error, 1)
		go func() {
			done <- s.NewConnection(context.Background(), server, M.ParseSocksaddr("127.0.0.1:1234"), nil)
		}()
		go func() {
			_, _ = client.Write(req)
		}()
		err := <-done
		_ = server.Close()
		return err
	}
	assertNoHandler := func() {
		t.Helper()
		select {
		case principal := <-handler.entered:
			t.Fatalf("rejected credential reached handler: %+v", principal)
		default:
		}
	}

	// Unknown UUID with sentinel bytes and flow mismatch with sentinel auth
	// payload must both return the fixed sanitized sentinel error.
	unknownErr := runRaw(marshalTestVLESSRequest(t, uuidSentinel, vmess.CommandTCP, "", "example.com:80"))
	if unknownErr != errVLESSAuthRejected {
		t.Fatalf("unknown UUID error = %v, want sanitized sentinel", unknownErr)
	}
	if msg := unknownErr.Error(); strings.Contains(strings.ToLower(msg), uuidSentinel) || strings.Contains(strings.ToLower(msg), "deadbeef") {
		t.Fatalf("unknown UUID error leaked request UUID: %s", msg)
	}
	assertNoHandler()
	flowErr := runRaw(marshalTestVLESSRequest(t, uuidKnown, vmess.CommandTCP, flowSentinel, "example.com:80"))
	if flowErr != errVLESSAuthRejected {
		t.Fatalf("flow mismatch error = %v, want sanitized sentinel", flowErr)
	}
	if strings.Contains(flowErr.Error(), flowSentinel) || strings.Contains(flowErr.Error(), uuidKnown) {
		t.Fatalf("flow mismatch error leaked auth payload: %s", flowErr)
	}
	assertNoHandler()

	// A configured unknown flow is also not echoed back.
	registry2 := identity.NewRegistry()
	registry2.Replace(map[string]uint64{"alice": 42})
	s2 := newService(nil, handler, "vless-b", registry2)
	if err := s2.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidKnown, Flow: unsupportedFlowSentinel}}); err != nil {
		t.Fatal(err)
	}
	client2, server2 := net.Pipe()
	defer client2.Close()
	unsupportedDone := make(chan error, 1)
	go func() {
		unsupportedDone <- s2.NewConnection(context.Background(), server2, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	go func() {
		_, _ = client2.Write(marshalTestVLESSRequest(t, uuidKnown, vmess.CommandTCP, unsupportedFlowSentinel, "example.com:80"))
	}()
	unsupportedErr := <-unsupportedDone
	_ = server2.Close()
	if unsupportedErr == nil || unsupportedErr == errVLESSAuthRejected {
		t.Fatalf("unsupported flow error = %v, want distinct non-nil error", unsupportedErr)
	}
	if strings.Contains(unsupportedErr.Error(), unsupportedFlowSentinel) || strings.Contains(unsupportedErr.Error(), uuidKnown) {
		t.Fatalf("unsupported flow error leaked auth payload: %s", unsupportedErr)
	}

	// Non-auth malformed protocol traffic is not swallowed.
	malformedErr := runRaw([]byte{0x7f})
	if malformedErr == nil || malformedErr == errVLESSAuthRejected {
		t.Fatalf("malformed request error = %v, want propagated protocol error", malformedErr)
	}

	// Inbound logging path must not expose the sentinel UUID or flow either.
	rec := &recordContextLogger{}
	inbound := &Inbound{logger: rec, service: s}
	logHandshake := func(req []byte) {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		go func() {
			_, _ = client.Write(req)
		}()
		inbound.NewConnection(context.Background(), server, adapter.InboundContext{Source: M.ParseSocksaddr("127.0.0.1:23456")}, nil)
		_ = server.Close()
	}
	logHandshake(marshalTestVLESSRequest(t, uuidSentinel, vmess.CommandTCP, "", "example.com:80"))
	logHandshake(marshalTestVLESSRequest(t, uuidKnown, vmess.CommandTCP, flowSentinel, "example.com:80"))
	logged := rec.String()
	if logged == "" {
		t.Fatal("inbound handshake rejection was not logged")
	}
	if strings.Contains(strings.ToLower(logged), uuidSentinel) || strings.Contains(strings.ToLower(logged), "deadbeef") || strings.Contains(logged, flowSentinel) || strings.Contains(logged, uuidKnown) {
		t.Fatalf("inbound log leaked request UUID or auth payload: %s", logged)
	}
	if !strings.Contains(logged, errVLESSAuthRejected.Error()) {
		t.Fatalf("inbound log missing sanitized rejection category: %s", logged)
	}
}
