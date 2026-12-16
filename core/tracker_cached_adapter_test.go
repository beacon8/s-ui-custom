package core

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
)

type scriptedConn struct {
	writeFn func(p []byte) (int, error)
}

func (c *scriptedConn) Read(p []byte) (int, error)       { return 0, io.EOF }
func (c *scriptedConn) Write(p []byte) (int, error)      { return c.writeFn(p) }
func (c *scriptedConn) Close() error                     { return nil }
func (c *scriptedConn) LocalAddr() net.Addr              { return nil }
func (c *scriptedConn) RemoteAddr() net.Addr             { return nil }
func (c *scriptedConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedConn) SetWriteDeadline(time.Time) error { return nil }

func TestCachedStreamWriteBufferHoldsBufferUntilWriteCompletes(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var written []byte
	var mu sync.Mutex
	writer := &scriptedConn{writeFn: func(p []byte) (int, error) {
		close(started)
		<-release
		mu.Lock()
		written = append([]byte(nil), p...)
		mu.Unlock()
		return len(p), nil
	}}
	cached := &cachedStreamConn{Conn: writer}
	const payload = "managed-payload"
	buffer := buf.NewSize(len(payload))
	if _, err := buffer.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cached.WriteBuffer(buffer) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not start")
	}
	if buffer.Len() != len(payload) || string(buffer.Bytes()) != payload {
		t.Fatalf("buffer released/reused before Write completed: len=%d bytes=%q", buffer.Len(), buffer.Bytes())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("WriteBuffer error: %v", err)
	}
	mu.Lock()
	got := string(written)
	mu.Unlock()
	if got != payload {
		t.Fatalf("written payload = %q, want %q", got, payload)
	}
	if buffer.Len() != 0 {
		t.Fatalf("buffer not released after WriteBuffer returned: len=%d", buffer.Len())
	}
}

func TestCachedStreamWriteBufferShortWriteAndError(t *testing.T) {
	cached := &cachedStreamConn{Conn: &scriptedConn{writeFn: func(p []byte) (int, error) {
		return len(p) - 1, nil
	}}}
	buffer := buf.NewSize(4)
	_, _ = buffer.Write([]byte("abcd"))
	if err := cached.WriteBuffer(buffer); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v, want io.ErrShortWrite", err)
	}
	if buffer.Len() != 0 {
		t.Fatalf("short-write buffer not released once: len=%d", buffer.Len())
	}

	boom := errors.New("write boom")
	cachedErr := &cachedStreamConn{Conn: &scriptedConn{writeFn: func(p []byte) (int, error) {
		return 0, boom
	}}}
	errorBuffer := buf.NewSize(4)
	_, _ = errorBuffer.Write([]byte("abcd"))
	if err := cachedErr.WriteBuffer(errorBuffer); !errors.Is(err, boom) {
		t.Fatalf("error path = %v, want %v", err, boom)
	}
	if errorBuffer.Len() != 0 {
		t.Fatalf("error-path buffer not released once: len=%d", errorBuffer.Len())
	}
}

// upperConn is a non-transparent transform: bytes read from the connection are
// uppercased, and it exposes Upstream() for inspection. A cache beneath it must
// still flow through the transform, never be hoisted above it.
type upperConn struct {
	net.Conn
}

func (c *upperConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	for i := 0; i < n; i++ {
		if p[i] >= 'a' && p[i] <= 'z' {
			p[i] -= 'a' - 'A'
		}
	}
	return n, err
}

func (c *upperConn) Upstream() any { return c.Conn }

func TestAbsorbSkipsNonTransparentUpstreamTransform(t *testing.T) {
	tracker := NewSessionTracker()
	client, server := net.Pipe()
	defer client.Close()
	cachedBuf := buf.NewSize(3)
	_, _ = cachedBuf.Write([]byte("abc"))
	cached := bufio.NewCachedConn(server, cachedBuf)
	transformed := &upperConn{Conn: cached}
	tracked := tracker.RoutedConnection(context.Background(), transformed, adapter.InboundContext{
		Inbound: "in",
		User:    "alice",
		Source:  M.ParseSocksaddr("10.0.0.1:1234"),
	}, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()

	out := make([]byte, 3)
	if _, err := io.ReadFull(tracked, out); err != nil {
		t.Fatalf("read transformed bytes: %v", err)
	}
	if string(out) != "ABC" {
		t.Fatalf("cached bytes bypassed non-transparent transform: %q, want ABC", out)
	}
}

func TestAbsorbThroughRealCounterWrapperAndReadBufferSemantics(t *testing.T) {
	tracker := NewSessionTracker()
	client, server := net.Pipe()
	defer client.Close()
	inner := buf.NewSize(2)
	_, _ = inner.Write([]byte("cd"))
	outer := buf.NewSize(2)
	_, _ = outer.Write([]byte("ab"))
	cached := bufio.NewCachedConn(bufio.NewCachedConn(server, inner), outer)
	// Same transparent counter wrapper another tracker (e.g. v2ray stats) uses.
	counted := bufio.NewInt64CounterConn(cached, nil, nil)
	tracked := tracker.RoutedConnection(context.Background(), counted, adapter.InboundContext{
		Inbound: "in",
		User:    "alice",
		Source:  M.ParseSocksaddr("10.0.0.1:1234"),
	}, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()

	out := make([]byte, 4)
	if _, err := io.ReadFull(tracked, out); err != nil {
		t.Fatalf("read cached through counter wrapper: %v", err)
	}
	if string(out) != "abcd" {
		t.Fatalf("cached order through transparent wrapper = %q, want abcd", out)
	}
	// A tiny buffer ReadBuffer must preserve all bytes/order across the wrapper.
	reader := tracked.(interface{ ReadBuffer(*buf.Buffer) error })
	go func() { _, _ = client.Write([]byte("efgh")) }()
	var got strings.Builder
	for got.Len() < 4 {
		buffer := buf.NewSize(2)
		if err := reader.ReadBuffer(buffer); err != nil {
			buffer.Release()
			t.Fatalf("ReadBuffer: %v", err)
		}
		got.Write(buffer.Bytes())
		buffer.Release()
	}
	if got.String() != "efgh" {
		t.Fatalf("ReadBuffer bytes = %q, want efgh", got.String())
	}
}
