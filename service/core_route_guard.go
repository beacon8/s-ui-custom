package service

import (
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// coreRouteWriteGuard serializes a managed route-shaping legacy write against
// core lifecycle transitions. The caller must hold lifecycleMu from before
// commit through commit or rollback, and must release it before PublishCoreApply
// or StartCore. It is deliberately narrow and package-internal so the online
// API route-write guard can share the same primitive after branch integration.
type coreRouteWriteGuard struct {
	held bool
}

func (g *coreRouteWriteGuard) release() {
	if g == nil || !g.held {
		return
	}
	g.held = false
	lifecycleMu.Unlock()
}

// tryAcquireCoreRouteWriteGuard non-blockingly acquires lifecycleMu and only
// permits a route-shaping write when the actual core instance is not running.
// Maintenance alone is not used as the signal: a stopped core with
// maintenance off (or an uninitialized core) is also stable under this lock,
// while a running core is rejected even if the maintenance flag was toggled.
func tryAcquireCoreRouteWriteGuard() (*coreRouteWriteGuard, error) {
	if !lifecycleMu.TryLock() {
		return nil, common.NewError("managed route change requires core maintenance: core lifecycle is busy; stop the core for maintenance and retry")
	}
	guard := &coreRouteWriteGuard{held: true}
	if corePtr != nil && corePtr.IsRunning() {
		guard.release()
		return nil, common.NewError("managed route change requires core maintenance: stop the core for maintenance before changing managed routing")
	}
	return guard, nil
}

// managedRenamedClientHasBinding reports whether any client whose actual
// stored name changed in this transaction has an exclusive egress binding.
// It uses the already-locked before/after fingerprint maps and only queries
// bindings for real rename candidates, in bounded chunks.
func managedRenamedClientHasBinding(tx *gorm.DB, oldFP, newFP map[uint]clientCoreFingerprint) (bool, error) {
	candidates := make([]uint, 0)
	for id, oldRow := range oldFP {
		newRow, ok := newFP[id]
		if !ok {
			continue
		}
		if oldRow.Name != newRow.Name {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	bindings, err := GetBindingByClientIDs(tx, normalizeUintList(candidates))
	if err != nil {
		return false, err
	}
	return len(bindings) > 0, nil
}
