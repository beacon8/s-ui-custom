package sharding

import (
	"bytes"
	"context"
	"encoding/json"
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

type maybeReply struct {
	status  int
	body    string
	errCode string
	err     error
}

func (f *shardFixture) rawMaybe(entryAddr, token, method, path, body string) maybeReply {
	f.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	}
	req, err := http.NewRequest(method, "http://"+entryAddr+path, reader)
	if err != nil {
		f.t.Fatalf("build request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return maybeReply{err: err}
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(resp.Body)
	reply := maybeReply{status: resp.StatusCode, body: string(respBody), err: readErr}
	if readErr == nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		var ee entryError
		if json.Unmarshal(respBody, &ee) == nil {
			reply.errCode = ee.Error
		}
	}
	return reply
}

type readEnteredConn struct {
	net.Conn
	entered chan struct{}
	once    *sync.Once
}

func (c *readEnteredConn) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Read(p)
}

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

func TestSmallQuotaConcurrentReservationAndSufficientParallel(t *testing.T) {
	t.Run("parallel with sufficient quota succeeds", func(t *testing.T) {
		f := newFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("12345"))
		}))
		t.Cleanup(srv.Close)
		addr := srv.URL[len("http://"):]
		const (
			alice      = ClientID(9899)
			tokenAlice = "synthetic-alice-token-parallel"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), addr, time.Hour, 200)
		requireNoError(t, err)
		var wg sync.WaitGroup
		replies := make([]rawEntryReply, 2)
		for i := range replies {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				replies[i] = f.rawRequest(f.nodeA.EntryAddr(), tokenAlice, http.MethodPost, "/parallel", "up")
			}(i)
		}
		wg.Wait()
		for i, reply := range replies {
			if reply.status != http.StatusOK || reply.body != "12345" {
				t.Fatalf("parallel request %d status=%d body=%q", i, reply.status, reply.body)
			}
		}
		// 2 * (2 bytes request + 5 bytes response) = 14 consumed.
		if got := f.nodeA.Status(alice).RemainingQuota; got != 186 {
			t.Fatalf("remaining after two parallel requests = %d, want 186", got)
		}
	})

	t.Run("concurrent total respects shared small quota", func(t *testing.T) {
		f := newFixture(t)
		release := make(chan struct{})
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			<-release
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("0123456789"))
		}))
		t.Cleanup(srv.Close)
		addr := srv.URL[len("http://"):]
		const (
			alice      = ClientID(9901)
			tokenAlice = "synthetic-alice-token-shared-small"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(tokenAlice), addr, time.Hour, 15)
		requireNoError(t, err)
		results := make(chan maybeReply, 2)
		for i := 0; i < 2; i++ {
			go func() {
				results <- f.rawMaybe(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/concurrent-shared", "")
			}()
		}
		time.Sleep(30 * time.Millisecond)
		close(release)
		success := 0
		delivered := 0
		for i := 0; i < 2; i++ {
			select {
			case reply := <-results:
				delivered += len(reply.body)
				fullSuccess := reply.err == nil && reply.status == http.StatusOK && reply.body == "0123456789"
				if fullSuccess {
					success++
				} else if reply.err == nil && reply.status == http.StatusOK {
					t.Fatalf("partial request reported as complete success: body=%q code=%q", reply.body, reply.errCode)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("concurrent quota request did not finish")
			}
		}
		if success != 1 {
			t.Fatalf("full successes = %d, want exactly 1 under shared quota 15 with two 10-byte responses", success)
		}
		if delivered > 15 {
			t.Fatalf("total delivered bytes = %d exceeded quota 15", delivered)
		}
		st := f.nodeA.Status(alice)
		if st.RemainingQuota < 0 || st.RemainingQuota > 15 {
			t.Fatalf("remaining quota out of bounds: %d", st.RemainingQuota)
		}
		if st.RemainingQuota != 0 {
			t.Fatalf("remaining quota = %d, want 0 after 10 + partial 5", st.RemainingQuota)
		}
		denied := f.rawMaybe(f.nodeA.EntryAddr(), tokenAlice, http.MethodGet, "/over", "")
		if denied.status != http.StatusTooManyRequests || denied.errCode != "quota_exhausted" {
			t.Fatalf("exhausted request status=%d code=%q err=%v", denied.status, denied.errCode, denied.err)
		}
		if hits.Load() != 2 {
			t.Fatalf("egress hits = %d, want 2 concurrent requests", hits.Load())
		}
	})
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
	if st.RemainingQuota < 0 || st.RemainingQuota > 100 || st.Settled {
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

func TestCountingConnWireQuotaReservation(t *testing.T) {
	t.Run("write caps at remaining and rejects next write", func(t *testing.T) {
		f := newFixture(t)
		egress := newFixedEgress(t, "ok")
		const (
			alice = ClientID(9921)
			token = "synthetic-alice-token-wire-quota-write"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(token), egress.addr, time.Hour, 10)
		requireNoError(t, err)
		left, right := net.Pipe()
		meter := &wireMeter{node: f.nodeA, clientID: alice, generation: 1, closed: make(chan struct{})}
		conn := &countingConn{Conn: left, meter: meter}
		meter.attach(conn)
		readDone := make(chan int, 1)
		go func() {
			buf := make([]byte, 10)
			n, _ := io.ReadFull(right, buf)
			readDone <- n
		}()
		n, err := conn.Write([]byte("0123456789AB"))
		if n != 10 || !errors.Is(err, errWireQuotaExceeded) {
			t.Fatalf("capped Write = %d, %v; want 10, quota exceeded", n, err)
		}
		if got := <-readDone; got != 10 {
			t.Fatalf("peer read = %d, want 10", got)
		}
		if st := f.nodeA.Status(alice); st.RemainingQuota != 0 {
			t.Fatalf("remaining quota = %d, want 0", st.RemainingQuota)
		}
		if n, err := conn.Write([]byte("x")); n != 0 || !errors.Is(err, errWireQuotaExceeded) {
			t.Fatalf("Write after exhaustion = %d, %v", n, err)
		}
		_ = right.Close()
		_ = conn.Close()
	})

	t.Run("read only returns reservable bytes and rejects excess", func(t *testing.T) {
		f := newFixture(t)
		egress := newFixedEgress(t, "ok")
		const (
			alice = ClientID(9922)
			token = "synthetic-alice-token-wire-quota-read"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(token), egress.addr, time.Hour, 10)
		requireNoError(t, err)
		left, right := net.Pipe()
		meter := &wireMeter{node: f.nodeA, clientID: alice, generation: 1, closed: make(chan struct{})}
		conn := &countingConn{Conn: left, meter: meter}
		meter.attach(conn)
		writeDone := make(chan int, 1)
		go func() {
			n, _ := right.Write([]byte("0123456789AB"))
			writeDone <- n
		}()
		buf := make([]byte, 16)
		total := 0
		var lastErr error
		for total <= 10 {
			n, err := conn.Read(buf)
			total += n
			if err != nil {
				lastErr = err
				break
			}
		}
		if total != 10 || !errors.Is(lastErr, errWireQuotaExceeded) {
			t.Fatalf("capped reads total=%d err=%v; want 10, quota exceeded", total, lastErr)
		}
		if st := f.nodeA.Status(alice); st.RemainingQuota != 0 {
			t.Fatalf("remaining quota = %d, want 0", st.RemainingQuota)
		}
		// The peer still has 2 bytes pending on net.Pipe; close our side and
		// bound the wait instead of deadlocking on those bytes.
		_ = conn.Close()
		select {
		case got := <-writeDone:
			if got > 10 {
				t.Fatalf("peer wrote = %d, underlying read exceeded quota 10", got)
			}
		case <-time.After(time.Second):
			t.Fatal("peer writer did not exit after close")
		}
		_ = right.Close()
	})

	t.Run("short read refunds unused reservation", func(t *testing.T) {
		f := newFixture(t)
		egress := newFixedEgress(t, "ok")
		const (
			alice = ClientID(9923)
			token = "synthetic-alice-token-wire-quota-short"
		)
		ctx := context.Background()
		_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(token), egress.addr, time.Hour, 100)
		requireNoError(t, err)
		left, right := net.Pipe()
		meter := &wireMeter{node: f.nodeA, clientID: alice, generation: 1, closed: make(chan struct{})}
		conn := &countingConn{Conn: left, meter: meter}
		meter.attach(conn)
		writeDone := make(chan int, 1)
		go func() {
			n, _ := right.Write([]byte("short"))
			writeDone <- n
		}()
		buf := make([]byte, 16)
		n, err := conn.Read(buf)
		if err != nil || n != 5 || string(buf[:n]) != "short" {
			t.Fatalf("short Read = %d %q %v", n, string(buf[:n]), err)
		}
		if got := <-writeDone; got != 5 {
			t.Fatalf("peer wrote = %d, want 5", got)
		}
		if st := f.nodeA.Status(alice); st.RemainingQuota != 95 {
			t.Fatalf("remaining after short read = %d, want 95 (11-byte reservation refunded)", st.RemainingQuota)
		}
		if meter.readBytes.Load() != 5 {
			t.Fatalf("meter read bytes = %d, want 5", meter.readBytes.Load())
		}
		_ = right.Close()
		_ = conn.Close()
	})

	for _, tc := range []struct {
		name        string
		remaining   int64
		readBufSize int
		wantLeft    int64
	}{
		{"balance 32 buf 64", 32, 64, 7},
		{"balance 64 buf 64", 64, 64, 39},
		{"balance 32 buf 31", 32, 31, 7},
		{"balance 4097 buf 4096", 4097, 4096, 4072},
	} {
		t.Run("blocked read leaves room "+tc.name, func(t *testing.T) {
			f := newFixture(t)
			egress := newFixedEgress(t, "ok")
			const token = "synthetic-alice-token-wire-quota-fair"
			alice := ClientID(9924 + tc.remaining)
			ctx := context.Background()
			_, err := f.coord.Assign(ctx, alice, "node-a", CredentialHash(token), egress.addr, time.Hour, tc.remaining)
			requireNoError(t, err)
			left, right := net.Pipe()
			entered := make(chan struct{})
			var once sync.Once
			barrier := &readEnteredConn{Conn: left, entered: entered, once: &once}
			meter := &wireMeter{node: f.nodeA, clientID: alice, generation: 1, closed: make(chan struct{})}
			conn := &countingConn{Conn: barrier, meter: meter}
			meter.attach(conn)
			readCh := make(chan []byte, 1)
			readErrCh := make(chan error, 1)
			go func() {
				got := make([]byte, 0, 20)
				buf := make([]byte, tc.readBufSize)
				for len(got) < 20 {
					n, err := conn.Read(buf)
					if n > 0 {
						got = append(got, buf[:n]...)
					}
					if err != nil {
						readErrCh <- err
						readCh <- got
						return
					}
				}
				readCh <- got
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("blocked Read never entered underlying conn")
			}
			// The underlying Read is now blocked, before any response bytes.
			peerReq := make(chan string, 1)
			peerResp := make(chan error, 1)
			go func() {
				req := make([]byte, 5)
				if _, err := io.ReadFull(right, req); err != nil {
					peerResp <- err
					return
				}
				peerReq <- string(req)
				if _, err := right.Write([]byte("0123456789abcdefghij")); err != nil {
					peerResp <- err
					return
				}
				peerResp <- nil
			}()
			if n, err := conn.Write([]byte("hello")); err != nil || n != 5 {
				t.Fatalf("same-connection Write during blocked Read = %d, %v", n, err)
			}
			if got := <-peerReq; got != "hello" {
				t.Fatalf("peer received request %q", got)
			}
			select {
			case err := <-peerResp:
				requireNoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("peer response write did not finish")
			}
			var got []byte
			select {
			case got = <-readCh:
			case <-time.After(2 * time.Second):
				t.Fatal("blocked Read did not finish")
			}
			select {
			case err := <-readErrCh:
				if err != nil && !errors.Is(err, errWireQuotaExceeded) {
					t.Fatalf("read loop error = %v", err)
				}
			default:
			}
			if string(got) != "0123456789abcdefghij" {
				t.Fatalf("read bytes = %q", got)
			}
			if st := f.nodeA.Status(alice); st.RemainingQuota != tc.wantLeft {
				t.Fatalf("remaining = %d, want %d", st.RemainingQuota, tc.wantLeft)
			}
			_ = right.Close()
			_ = conn.Close()
		})
	}
}
