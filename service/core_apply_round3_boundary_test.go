package service

import (
	"testing"
)

// TestCoreApplyCredentialRotationOldMuxBoundary verifies the safe contract
// after wiring Core.RevokeInvalidInboundAuth on the VLESS in-place auth-table
// switch: old existing streams/carriers for the rotated credential are cut,
// the old mux carrier cannot open new streams, old credentials cannot create
// new carriers, and the new credential works on a new carrier with the same
// stable ClientID/name. (The former known-boundary probe that asserted old
// carriers may keep opening streams was recorded red before wiring.)
func TestCoreApplyCredentialRotationOldMuxBoundary(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuid1 = "18181818-1818-4181-8181-181818181811"
			uuid2 = "18181818-1818-4181-8181-181818181812"
		)
		alice := saveVLESSClientMany(t, "cred-rot", uuid1, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuid1)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		oldConn.exchange(t, "before-rotation")
		iv306aWaitSession(t, corePtr, "cred-rot", uint64(alice.Id))
		if err := saveClientEdit(t, alice, func(p map[string]any) {
			p["uuid"] = uuid2
			p["config"] = map[string]any{"vless": map[string]any{"name": "cred-rot", "uuid": uuid2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate credential: %v", err)
		}
		// Old credential cannot establish a brand-new carrier.
		freshOld := startApplySmuxClient(t, port, uuid1)
		if ok, _ := tryOpenSocks(t, freshOld, echoPort); ok {
			t.Fatal("old credential authenticated a brand-new carrier after rotation")
		}
		// Safe contract: the already-authenticated old carrier and its stream
		// are cut and cannot open new streams after the in-place switch revoke.
		exchangeOrClosed(t, oldConn, true, "old-existing-stream-after-rotation")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old same-id mux carrier opened a new stream after credential rotation")
		}
		// New credential works on a new carrier and remains isolated by ID.
		newPort := startApplySmuxClient(t, port, uuid2)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "new-credential")
		iv306aWaitSession(t, corePtr, "cred-rot", uint64(alice.Id))
	})
}
