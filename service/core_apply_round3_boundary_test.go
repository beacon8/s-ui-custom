package service

import (
	"testing"
)

// TestCoreApplyCredentialRotationOldMuxBoundary documents a known boundary:
// after rotating credentials for the SAME stable ClientID and display name,
// new connections with the old credential are rejected, but an already
// authenticated multiplex carrier keeps its captured Principal and can still
// open new streams. Distinguishing old-credential carriers from new-credential
// carriers of the same ClientID requires a credential generation/fingerprint
// in the authentication principal or carrier registry; the merged sessions
// CarrierCloser only indexes by Captured ClientID (no generation). Until
// sessions provides (ClientID, generation) carrier revocation, this test keeps
// the observed behaviour explicit instead of claiming it is solved.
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
		// Known boundary: the already-authenticated old carrier keeps its
		// captured Principal and can continue opening streams.
		oldConn.exchange(t, "old-existing-stream-after-rotation")
		oldExtra := iv306aOpenSocks(t, oldPort, echoPort)
		oldExtra.exchange(t, "old-new-stream-on-existing-carrier")
		t.Logf("KNOWN BOUNDARY: old same-id carrier still opens new streams after credential rotation (needs carrier credential generation)")
		// New credential works on a new carrier and remains isolated by ID.
		newPort := startApplySmuxClient(t, port, uuid2)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "new-credential")
		iv306aWaitSession(t, corePtr, "cred-rot", uint64(alice.Id))
	})
}
