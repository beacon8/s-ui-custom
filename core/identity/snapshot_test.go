package identity

import (
	"sync"
	"testing"
)

func TestSnapshotStaysConsistentAcrossReplace(t *testing.T) {
	registry := NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 7})
	first := registry.Acquire()
	if first.Revision() != 1 {
		t.Fatalf("revision = %d, want 1", first.Revision())
	}

	registry.Replace(map[string]uint64{"alice": 99, "carol": 11})
	second := registry.Acquire()
	if second.Revision() != 2 {
		t.Fatalf("revision = %d, want 2", second.Revision())
	}

	// The old snapshot must not observe the later Replace, even when looked up
	// after ForEachName in a separate step.
	var seen []string
	first.ForEachName(func(name string, id uint64) {
		seen = append(seen, name)
		if id, ok := first.Lookup(name); !ok || id != map[string]uint64{"alice": 42, "bob": 7}[name] {
			t.Fatalf("first snapshot lookup %q = %d/%v", name, id, ok)
		}
	})
	if len(seen) != 2 {
		t.Fatalf("first snapshot names = %v", seen)
	}
	if id, ok := first.Lookup("alice"); !ok || id != 42 {
		t.Fatalf("first alice = %d/%v, want 42", id, ok)
	}
	if id, ok := first.Lookup("carol"); ok || id != 0 {
		t.Fatalf("first carol = %d/%v, want absent", id, ok)
	}
	if id, ok := second.Lookup("alice"); !ok || id != 99 {
		t.Fatalf("second alice = %d/%v, want 99", id, ok)
	}
	if id, ok := second.Lookup("bob"); ok || id != 0 {
		t.Fatalf("second bob = %d/%v, want absent", id, ok)
	}
	// Snapshot() returns a detached copy.
	copied := first.Snapshot()
	copied["alice"] = 1
	if id, _ := first.Lookup("alice"); id != 42 {
		t.Fatalf("Snapshot copy mutated snapshot: %d", id)
	}
}

func TestSnapshotConcurrentReplaceAndRead(t *testing.T) {
	registry := NewRegistry()
	registry.Replace(map[string]uint64{"alice": 1, "bob": 2})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap := registry.Acquire()
				var names []string
				snap.ForEachName(func(name string, id uint64) {
					names = append(names, name)
					if got, ok := snap.Lookup(name); !ok || got != id {
						t.Errorf("snapshot inconsistent for %q: %d/%v want %d", name, got, ok, id)
					}
				})
				if !((len(names) == 2 && names[0] != names[1]) || len(names) == 1) {
					t.Errorf("unexpected names %v", names)
				}
			}
		}()
	}
	for i := uint64(1); i <= 200; i++ {
		if i%2 == 0 {
			registry.Replace(map[string]uint64{"alice": i})
		} else {
			registry.Replace(map[string]uint64{"alice": i, "bob": i + 1})
		}
	}
	close(stop)
	wg.Wait()
}
