package sharding

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockingWireConn struct {
	readStarted  chan struct{}
	writeStarted chan struct{}
	readRelease  chan struct{}
	writeRelease chan struct{}
	closed       chan struct{}
	closeOnce    sync.Once
	closeErr     error
}

func newBlockingWireConn(closeErr error) *blockingWireConn {
	return &blockingWireConn{
		readStarted:  make(chan struct{}, 1),
		writeStarted: make(chan struct{}, 1),
		readRelease:  make(chan struct{}),
		writeRelease: make(chan struct{}),
		closed:       make(chan struct{}),
		closeErr:     closeErr,
	}
}

func (c *blockingWireConn) Read([]byte) (int, error) {
	select {
	case c.readStarted <- struct{}{}:
	default:
	}
	<-c.readRelease
	return 5, io.EOF
}

func (c *blockingWireConn) Write([]byte) (int, error) {
	select {
	case c.writeStarted <- struct{}{}:
	default:
	}
	<-c.writeRelease
	return 3, nil
}

func (c *blockingWireConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.closeErr
}

func (c *blockingWireConn) LocalAddr() net.Addr              { return nil }
func (c *blockingWireConn) RemoteAddr() net.Addr             { return nil }
func (c *blockingWireConn) SetDeadline(time.Time) error      { return nil }
func (c *blockingWireConn) SetReadDeadline(time.Time) error  { return nil }
func (c *blockingWireConn) SetWriteDeadline(time.Time) error { return nil }

func TestCountingConnCloseWaitsForInflightReadWriteCounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		closeErr error
	}{
		{"clean close", nil},
		{"close result uncertain", errors.New("simulated close result unknown")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := newBlockingWireConn(tc.closeErr)
			meter := newWireMeter()
			conn := &countingConn{Conn: base, meter: meter}
			meter.attach(conn)

			readDone := make(chan struct{})
			writeDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = conn.Read(make([]byte, 8))
			}()
			go func() {
				defer close(writeDone)
				_, _ = conn.Write([]byte("abc"))
			}()
			<-base.readStarted
			<-base.writeStarted

			closeDone := make(chan error, 1)
			go func() { closeDone <- conn.Close() }()
			select {
			case <-base.closed:
			case <-time.After(2 * time.Second):
				t.Fatal("underlying Close was not called")
			}
			select {
			case err := <-closeDone:
				if !errors.Is(err, tc.closeErr) {
					t.Fatalf("Close error = %v, want %v", err, tc.closeErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Close did not return after underlying Close")
			}
			// New reads/writes are stopped immediately.
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Read after Close error = %v, want net.ErrClosed", err)
			}
			if _, err := conn.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Write after Close error = %v, want net.ErrClosed", err)
			}
			// Close returned, but the existing Read/Write are still blocked:
			// the meter must not be marked closed and counts must stay zero.
			if meter.waitClosed(50 * time.Millisecond) {
				t.Fatal("meter closed before in-flight Read/Write exited")
			}
			if meter.readBytes.Load() != 0 || meter.writeBytes.Load() != 0 {
				t.Fatalf("counts changed before release: %d/%d", meter.readBytes.Load(), meter.writeBytes.Load())
			}
			close(base.readRelease)
			close(base.writeRelease)
			<-readDone
			<-writeDone
			if !meter.waitClosed(time.Second) {
				t.Fatal("meter did not close after in-flight Read/Write exited")
			}
			if meter.readBytes.Load() != 5 || meter.writeBytes.Load() != 3 {
				t.Fatalf("final counts = %d/%d, want 5/3", meter.readBytes.Load(), meter.writeBytes.Load())
			}
			if !errors.Is(meter.closeResult(), tc.closeErr) {
				t.Fatalf("meter close result = %v, want %v", meter.closeResult(), tc.closeErr)
			}
		})
	}
}

func TestSmallQuotaConcurrentRequestBusyAndExhausted(t *testing.T) {
	f := newFixture(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("12345"))
	}))
	t.Cleanup(srv.Close)
	addr := srv.URL[len("http://"):]
	const (
		alice      = ClientID(9901)
		tokenAlice = "synthetic-alice-token-small-quota"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), addr, time.Hour, 15)
	requireNoError(t, err)

	done := make(chan rawEntryReply, 1)
	go func() {
		done <- f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/hold", "")
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first request never reached egress")
	}
	second := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/concurrent", "")
	if second.status != http.StatusTooManyRequests || second.errCode != "quota_busy" {
		t.Fatalf("concurrent small-quota request status=%d code=%q", second.status, second.errCode)
	}
	if hits.Load() != 1 {
		t.Fatalf("concurrent request reached egress: hits=%d", hits.Load())
	}
	close(release)
	select {
	case first := <-done:
		if first.status != http.StatusOK || first.body != "12345" {
			t.Fatalf("first request status=%d body=%q", first.status, first.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not finish")
	}
	if got := f.nodeA.Status(alice).RemainingQuota; got != 10 {
		t.Fatalf("remaining after first 5 bytes = %d, want 10", got)
	}
	for i := 0; i < 2; i++ {
		reply := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/consume", "")
		if reply.status != http.StatusOK || reply.body != "12345" {
			t.Fatalf("sequential request %d status=%d body=%q", i, reply.status, reply.body)
		}
	}
	if got := f.nodeA.Status(alice).RemainingQuota; got != 0 {
		t.Fatalf("remaining after 15 bytes = %d, want 0", got)
	}
	denied := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/over", "")
	if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
		t.Fatalf("exhausted request status=%d code=%q", denied.status, denied.errCode)
	}
	if hits.Load() != 3 {
		t.Fatalf("egress hits = %d, want 3 (no over-quota forwarding)", hits.Load())
	}
}

func TestSmallQuotaAmbiguousDisconnectStopsServing(t *testing.T) {
	f := newFixture(t)
	firstSent := make(chan struct{}, 1)
	releaseNext := make(chan struct{})
	var hits atomic.Int64
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		firstSent <- struct{}{}
		select {
		case <-releaseNext:
		case <-time.After(3 * time.Second):
			return
		}
		for i := 0; i < 64; i++ {
			if _, err := w.Write([]byte("0123456789abcdef")); err != nil {
				return
			}
		}
	}))
	t.Cleanup(slow.Close)
	addr := slow.URL[len("http://"):]
	const (
		alice      = ClientID(9911)
		tokenAlice = "synthetic-alice-token-quota-disconnect"
	)
	ctx := context.Background()
	_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), addr, time.Hour, 100)
	requireNoError(t, err)

	reqCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+f.nodeA.EntryAddr()+"/disconnect", nil)
		req.Header.Set("Authorization", "Bearer "+tokenAlice)
		resp, err := f.client.Do(req)
		if err != nil {
			done <- err
			return
		}
		buf := make([]byte, len("partial-"))
		_, err = io.ReadFull(resp.Body, buf)
		cancel()
		_ = resp.Body.Close()
		done <- err
	}()
	select {
	case <-firstSent:
	case <-time.After(3 * time.Second):
		t.Fatal("slow egress never flushed")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("client cancel did not finish")
	}
	time.Sleep(30 * time.Millisecond)
	close(releaseNext)
	st := waitNodeStatus(t, f.nodeA, alice, func(st NodeStatus) bool { return st.Inflight == 0 && st.Ambiguous != "" })
	if st.RemainingQuota != 100 || st.Settled {
		t.Fatalf("unexpected ambiguous finite-quota status: %+v", st)
	}
	denied := f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/after-ambiguous", "")
	if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
		t.Fatalf("finite quota continued serving after ambiguous disconnect: status=%d code=%q", denied.status, denied.errCode)
	}
	if hits.Load() != 1 {
		t.Fatalf("egress hits = %d, want 1", hits.Load())
	}
}
