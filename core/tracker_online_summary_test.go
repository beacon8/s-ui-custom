package core

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
)

func TestActiveUsersOutsideBoundedAndStable(t *testing.T) {
	tracker := NewSessionTracker()
	if count, preview := tracker.ActiveUsersOutside(nil, 20); count != 0 || len(preview) != 0 || preview == nil {
		t.Fatalf("empty active summary count=%d preview=%v", count, preview)
	}
	tracker.userConns = map[string]int{
		"alice": 2, "bob": 1, "carol": 3, "dave": 1, "": 1,
	}
	count, preview := tracker.ActiveUsersOutside(map[string]struct{}{"alice": {}, "carol": {}}, 2)
	if count != 2 || !reflect.DeepEqual(preview, []string{"bob", "dave"}) {
		t.Fatalf("idle summary count=%d preview=%v, want 2 [bob dave]", count, preview)
	}
	count, preview = tracker.ActiveUsersOutside(map[string]struct{}{"alice": {}, "bob": {}, "carol": {}, "dave": {}}, 20)
	if count != 0 || preview == nil || len(preview) != 0 {
		t.Fatalf("all excluded summary count=%d preview=%v", count, preview)
	}
	count, preview = tracker.ActiveUsersOutside(nil, 1)
	if count != 4 || !reflect.DeepEqual(preview, []string{"alice"}) {
		t.Fatalf("capped summary count=%d preview=%v, want 4 [alice]", count, preview)
	}
	count, preview = tracker.ActiveUsersOutside(nil, 0)
	if count != 4 || len(preview) != 0 {
		t.Fatalf("zero-preview summary count=%d preview=%v", count, preview)
	}
}

func TestActiveUsersOutsideConcurrentWithSessionMap(t *testing.T) {
	tracker := NewSessionTracker()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			name := fmt.Sprintf("u-%02d", i%7)
			tracker.access.Lock()
			tracker.userConns[name]++
			tracker.access.Unlock()
			if i%2 == 0 {
				tracker.access.Lock()
				if tracker.userConns[name] <= 1 {
					delete(tracker.userConns, name)
				} else {
					tracker.userConns[name]--
				}
				tracker.access.Unlock()
			}
		}
		close(stop)
	}()
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					count, preview := tracker.ActiveUsersOutside(map[string]struct{}{"u-00": {}}, 3)
					if count < 0 || len(preview) > 3 {
						t.Errorf("invalid active summary count=%d preview=%v", count, preview)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
