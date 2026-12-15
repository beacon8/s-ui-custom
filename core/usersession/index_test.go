package usersession

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingCloser struct {
	n atomic.Int64
}

func (c *countingCloser) Close() error {
	c.n.Add(1)
	return nil
}

func TestKickUserSessionsUsesOnlyThatUsersIndex(t *testing.T) {
	registry := NewRegistry()
	var aliceClosers []*countingCloser
	var bobClosers []*countingCloser
	for i := 0; i < 3; i++ {
		source := fmt.Sprintf("10.0.0.1:%d", 1000+i)
		closer := &countingCloser{}
		registry.Track(source, closer)
		registry.Bind("alice", source)
		aliceClosers = append(aliceClosers, closer)
	}
	for i := 0; i < 50; i++ {
		source := fmt.Sprintf("10.0.0.2:%d", 2000+i)
		closer := &countingCloser{}
		registry.Track(source, closer)
		registry.Bind("bob", source)
		bobClosers = append(bobClosers, closer)
	}

	if kicked := registry.KickUserSessions("alice"); kicked != 3 {
		t.Fatalf("kicked = %d, want 3", kicked)
	}
	for i, closer := range aliceClosers {
		if closer.n.Load() != 1 {
			t.Fatalf("alice closer %d closed %d times", i, closer.n.Load())
		}
	}
	for i, closer := range bobClosers {
		if closer.n.Load() != 0 {
			t.Fatalf("bob closer %d was closed by alice kick", i)
		}
	}
	for i := 0; i < 50; i++ {
		source := fmt.Sprintf("10.0.0.2:%d", 2000+i)
		if !registry.Allowed(source) {
			t.Fatalf("bob source %s was muted", source)
		}
	}
	if registry.KickUserSessions("alice") != 0 {
		t.Fatal("second kick found stale sessions")
	}
	registry.access.Lock()
	_, aliceIndexed := registry.byUser["alice"]
	bobIndexed := len(registry.byUser["bob"])
	registry.access.Unlock()
	if aliceIndexed || bobIndexed != 50 {
		t.Fatalf("index after kick: alice=%v bob=%d", aliceIndexed, bobIndexed)
	}
}

func TestRegistryIndexFollowsRebindUntrackAndSweep(t *testing.T) {
	registry := NewRegistry()
	closer := &countingCloser{}
	registry.Track("10.0.0.1:1000", closer)
	registry.Bind("alice", "10.0.0.1:1000")

	// Re-authenticating the same source as bob moves it in the index.
	registry.Bind("bob", "10.0.0.1:1000")
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("alice kick after rebind = %d, want 0", kicked)
	}
	if closer.n.Load() != 0 {
		t.Fatal("closer was cut by the stale user")
	}
	if kicked := registry.KickUserSessions("bob"); kicked != 1 || closer.n.Load() != 1 {
		t.Fatalf("bob kick = %d calls=%d", kicked, closer.n.Load())
	}

	// Untrack removes the source from the index.
	registry.Bind("alice", "10.0.0.1:1001")
	registry.Untrack("10.0.0.1:1001")
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("untracked source still kicked: %d", kicked)
	}

	// Idle sweep removes both the source and its index entry.
	registry.Bind("alice", "10.0.0.1:1002")
	registry.access.Lock()
	registry.sources["10.0.0.1:1002"].lastSeen = time.Now().Add(-2 * idleTimeout)
	registry.swept = time.Time{}
	registry.access.Unlock()
	registry.Bind("bob", "10.0.0.2:1000")
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("swept source still kicked: %d", kicked)
	}
	registry.access.Lock()
	_, stale := registry.byUser["alice"]
	registry.access.Unlock()
	if stale {
		t.Fatal("sweep left stale user index")
	}
}

func TestCloseUsersIndexCleanup(t *testing.T) {
	registry := NewRegistry()
	aliceCloser := &countingCloser{}
	bobCloser := &countingCloser{}
	registry.Track("10.0.0.1:1000", aliceCloser)
	registry.Bind("alice", "10.0.0.1:1000")
	registry.Track("10.0.0.2:1000", bobCloser)
	registry.Bind("bob", "10.0.0.2:1000")

	if cut := registry.CloseUsers(map[string]struct{}{"bob": {}}); cut != 1 {
		t.Fatalf("cut = %d, want 1", cut)
	}
	registry.access.Lock()
	_, aliceStale := registry.byUser["alice"]
	bobCount := len(registry.byUser["bob"])
	registry.access.Unlock()
	if aliceStale || bobCount != 1 {
		t.Fatalf("index after CloseUsers: aliceStale=%v bob=%d", aliceStale, bobCount)
	}
	if aliceCloser.n.Load() != 1 || bobCloser.n.Load() != 0 {
		t.Fatal("unexpected closers called")
	}
}

func TestRegistryConcurrentBindKick(t *testing.T) {
	registry := NewRegistry()
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			user := "alice"
			if worker%2 == 1 {
				user = "bob"
			}
			for i := 0; i < 200; i++ {
				source := fmt.Sprintf("10.0.0.%d:%d", worker, 3000+i%10)
				registry.Bind(user, source)
				if i%5 == 0 {
					registry.KickUserSessions(user)
				}
				if i%7 == 0 {
					registry.Untrack(source)
				}
			}
		}(worker)
	}
	wg.Wait()
	registry.access.Lock()
	defer registry.access.Unlock()
	total := 0
	for _, set := range registry.byUser {
		total += len(set)
	}
	if len(registry.sources) != total {
		t.Fatalf("index/source drift: sources=%d indexed=%d", len(registry.sources), total)
	}
	for source := range registry.sources {
		e := registry.sources[source]
		if e.user == "" {
			continue
		}
		if _, ok := registry.byUser[e.user][source]; !ok {
			t.Fatalf("source %s missing from user index for %q", source, e.user)
		}
	}
}
