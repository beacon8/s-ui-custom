package service

import (
	"bytes"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"gorm.io/gorm"
)

func TestVLESSUsageOriginRenderAndRebuild252(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	const name = "usage-origin-252"
	const uuid = "25200000-1111-4111-8111-000000000001"
	client := saveVLESSClientNew(t, name, uuid, []uint{inbound.Id})
	inbounds := &InboundService{}
	plainSQL, sourcedSQL := &clientPageSQLLogger{}, &clientPageSQLLogger{}
	plain, err := inbounds.renderInboundConfig(db.Session(&gorm.Session{Logger: plainSQL}), inbound, nil)
	if err != nil {
		t.Fatal(err)
	}
	var origins []core.VLESSUsageOrigin
	raw, err := inbounds.renderInboundConfig(db.Session(&gorm.Session{Logger: sourcedSQL}), inbound, &inboundUserSources{vless: &origins})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, raw) || len(origins) != 1 {
		t.Fatalf("render changed config bytes or lost sidecar: equal=%v origins=%d", bytes.Equal(plain, raw), len(origins))
	}
	const idProjection = ", clients.id AS client_id"
	plainQuery, sourcedQuery := plainSQL.all(), sourcedSQL.all()
	if plainSQL.count() != 1 || sourcedSQL.count() != 1 || strings.Count(sourcedQuery, idProjection) != 1 || strings.Replace(sourcedQuery, idProjection, "", 1) != plainQuery || !strings.Contains(sourcedQuery, "SELECT client_id FROM client_inbounds WHERE inbound_id =") {
		t.Fatalf("bound-client query changed beyond ID projection: plain=%q sourced=%q", plainQuery, sourcedQuery)
	}
	t.Logf("same config bytes (%d), one bound-client SQL query in each render; only delta %q", len(raw), idProjection)

	box := corePtr.GetInstance()
	tracker := box.SessionTracker()
	target := iv306aStartEcho(t)
	openFresh := func() *iv306aEchoConn {
		return iv306aOpenSocks(t, startApplySmuxClient(t, port, uuid), target)
	}
	confirmed := openFresh()
	var confirmedUp, confirmedDown, unknownUp, unknownDown int64
	exchangeAndAccumulate(t, confirmed, "confirmed-before-update", &confirmedUp, &confirmedDown)
	// A raw in-place update carries no evidence. It keeps the same token and
	// authenticated client ID, and new connections must remain unverified.
	if handled, err := corePtr.UpdateInboundUsers(raw); err != nil || !handled {
		t.Fatalf("raw update: handled=%v err=%v", handled, err)
	}
	unknown := openFresh()
	exchangeAndAccumulate(t, unknown, "unknown-before-rebuild", &unknownUp, &unknownDown)
	// Drive the regular apply pipeline through structural handover.
	handle, err := RunCoreApplyTx(CoreApplyRequest{InboundUpsertIDs: []uint{inbound.Id}, IdentityChanged: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result := PublishCoreApply(handle); result.State != "applied" {
		t.Fatalf("rebuild failed: %+v", result)
	}
	if corePtr.GetInstance() != box {
		t.Fatal("structural handover should use the original box")
	}
	fresh := openFresh()
	exchangeAndAccumulate(t, fresh, "confirmed-on-replacement", &confirmedUp, &confirmedDown)
	exchangeAndAccumulate(t, confirmed, "confirmed-after-rebuild", &confirmedUp, &confirmedDown)
	exchangeAndAccumulate(t, unknown, "still-unknown-after-rebuild", &unknownUp, &unknownDown)
	for _, conn := range []*iv306aEchoConn{fresh, unknown, confirmed} {
		if err := conn.conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	finalWaitSessions(t, tracker, 0)
	sample := tracker.DrainLegacyStats()
	wantConfirmed := core.UserTrafficDelta{ClientID: uint64(client.Id), Name: name, Up: confirmedUp, Down: confirmedDown}
	wantUnknown := core.UserTrafficDelta{ClientID: uint64(client.Id), Name: name, Up: unknownUp, Down: unknownDown}
	if len(sample.ConfirmedUsers) != 1 || sample.ConfirmedUsers[0] != wantConfirmed || len(sample.UnverifiedUsers) != 1 || sample.UnverifiedUsers[0] != wantUnknown || len(sample.UnmanagedSources) != 0 {
		t.Fatalf("bad generation-local accounting: confirmed=%v want=%+v unknown=%v want=%+v unmanaged=%v", sample.ConfirmedUsers, wantConfirmed, sample.UnverifiedUsers, wantUnknown, sample.UnmanagedSources)
	}
	t.Logf("handover preserved old confirmed and unknown carriers; new confirmed: total confirmed=%d/%d unknown=%d/%d", confirmedUp, confirmedDown, unknownUp, unknownDown)
}
