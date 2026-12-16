package core

import (
	"fmt"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestPanelReadsUseSingleImmutableIdentitySnapshot(t *testing.T) {
	const n = 200
	tracker := NewSessionTracker()
	registry := identity.NewRegistry()
	tracker.SetIdentityRegistry(registry)
	oldMap := make(map[string]uint64, n)
	newMap := make(map[string]uint64, n)
	names := make([]string, n)
	tracker.access.Lock()
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("snap-%03d", i)
		names[i] = name
		oldID := uint64(i + 1)
		newID := uint64(10_000 + i)
		oldMap[name] = oldID
		newMap[name] = newID
		oldCounter := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: oldID, Name: name})
		oldCounter.read.Store(10)
		oldCounter.write.Store(1)
		newCounter := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: newID, Name: name})
		newCounter.read.Store(20)
		newCounter.write.Store(2)
	}
	tracker.access.Unlock()
	registry.Replace(oldMap)

	page := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		page = append(page, names[i*3])
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		useNew := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			useNew = !useNew
			if useNew {
				registry.Replace(newMap)
			} else {
				registry.Replace(oldMap)
			}
		}
	}()

	checkVersions := func(label string, values []UserTraffic, wantCount int) {
		if len(values) != wantCount {
			t.Fatalf("%s len=%d want=%d", label, len(values), wantCount)
		}
		if len(values) == 0 {
			return
		}
		first := values[0]
		if first != (UserTraffic{Up: 10, Down: 1}) && first != (UserTraffic{Up: 20, Down: 2}) {
			t.Fatalf("%s first=%+v", label, first)
		}
		for _, value := range values[1:] {
			if value != first {
				t.Fatalf("%s mixed authorization versions: first=%+v got=%+v", label, first, value)
			}
		}
	}
	for iter := 0; iter < 500; iter++ {
		pageSnap := tracker.UserSpeedSnapshot(page)
		values := make([]UserTraffic, 0, len(page))
		for _, name := range page {
			values = append(values, pageSnap.Users[name])
		}
		checkVersions("UserSpeedSnapshot page", values, len(page))

		runtimeSnap := tracker.UserRuntimeSnapshot(page)
		values = values[:0]
		for _, entry := range runtimeSnap.Users {
			values = append(values, UserTraffic{Up: entry.Up, Down: entry.Down})
		}
		checkVersions("UserRuntimeSnapshot page", values, len(page))

		fullSnap := tracker.UserSpeedSnapshot(nil)
		values = values[:0]
		for _, name := range names {
			values = append(values, fullSnap.Users[name])
		}
		checkVersions("UserSpeedSnapshot full", values, n)
	}
	close(stop)
	wg.Wait()
}
