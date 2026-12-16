package service

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

// The positive and negative cases both have real authenticated principals
// with nonzero IDs. Only the panel renderer can prove which credential had a
// client row. Exercise the accounting drain after the live sessions are gone.
func TestVLESSAccountingOriginFromPanelRender249(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	db, inbound, panelPort := setupProductionApplyCore(t, nil)
	const oldName, newName = "origin-249-old", "origin-249-renamed"
	const originalUUID = "24900000-1111-4111-8111-000000000001"
	const reusedUUID = "24900000-2222-4222-8222-000000000002"
	original := saveVLESSClientNew(t, oldName, originalUUID, []uint{inbound.Id})
	// Start from a committed snapshot, then exercise the live user update
	// path for rename and reuse on that same box and tracker.
	if err := (&ConfigService{}).RestartCore(); err != nil {
		t.Fatal(err)
	}
	panel := corePtr.GetInstance()
	target := iv306aStartEcho(t)
	originalPort := iv306aStartClientCore(t, panelPort, originalUUID)
	type bytes [2]int64
	exchange := func(t *testing.T, tracker *core.SessionTracker, port int, name string, id uint, payload string) bytes {
		t.Helper()
		conn := iv306aOpenSocks(t, port, target)
		up, down := conn.exchange(t, payload)
		session := waitWireCounter(t, tracker, name, up, down)
		if session.ClientID != uint64(id) || session.User != name {
			t.Fatalf("unexpected authenticated principal: id=%d name=%q, want %d/%q", session.ClientID, session.User, id, name)
		}
		if err := conn.conn.Close(); err != nil {
			t.Fatal(err)
		}
		finalWaitSessions(t, tracker, 0)
		return bytes{int64(up), int64(down)}
	}
	tracker := panel.SessionTracker()
	beforeRename := exchange(t, tracker, originalPort, oldName, original.Id, "aa")
	if err := saveClientEdit(t, original, func(payload map[string]any) { payload["name"] = newName }); err != nil {
		t.Fatal(err)
	}
	var renamed model.Client
	if err := db.First(&renamed, original.Id).Error; err != nil || renamed.Name != newName || renamed.UUID != originalUUID {
		t.Fatalf("rename did not preserve ID and UUID: name=%q err=%v", renamed.Name, err)
	}
	reused := saveVLESSClientNew(t, oldName, reusedUUID, []uint{inbound.Id})
	if reused.Id == original.Id || corePtr.GetInstance() != panel || corePtr.ClientIdentities()[oldName] != uint64(reused.Id) {
		t.Fatal("expected name reuse with a separate client ID in the same box")
	}
	afterRename := exchange(t, tracker, originalPort, newName, original.Id, "aaaaa")
	reusedPort := iv306aStartClientCore(t, panelPort, reusedUUID)
	afterReuse := exchange(t, tracker, reusedPort, oldName, reused.Id, "a")
	panelSample := tracker.DrainLegacyStats()

	// Reuse the actual rendered credential in a separate static config. The
	// config has the same tag and credential and its Core has the same name
	// registry, but none of the static config's users came from a DB row.
	var rendered struct {
		Users []json.RawMessage `json:"users"`
	}
	raw, err := (&InboundService{}).renderInboundConfig(db, inbound, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatal(err)
	}
	var staticUser json.RawMessage
	for _, row := range rendered.Users {
		var user struct{ Name, UUID string }
		if err := json.Unmarshal(row, &user); err != nil {
			t.Fatal(err)
		}
		if user.Name == oldName && user.UUID == reusedUUID {
			staticUser = row
		}
	}
	if len(staticUser) == 0 {
		t.Fatal("could not find the reused credential in the real panel render")
	}
	staticPort := iv2FreePort(t)
	staticConfig, err := json.Marshal(map[string]any{
		"log":       map[string]bool{"disabled": true},
		"inbounds":  []map[string]any{{"type": "vless", "tag": inbound.Tag, "listen": "127.0.0.1", "listen_port": staticPort, "users": []json.RawMessage{staticUser}}},
		"outbounds": []map[string]any{{"type": "direct", "tag": "direct"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	staticCore := core.NewCore()
	staticCore.SetClientIdentities(corePtr.ClientIdentities())
	if err := staticCore.Start(staticConfig); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = staticCore.Stop() })
	staticTracker := staticCore.GetInstance().SessionTracker()
	staticClient := iv306aStartClientCore(t, staticPort, reusedUUID)
	staticBytes := exchange(t, staticTracker, staticClient, oldName, reused.Id, "static")
	staticSample := staticTracker.DrainLegacyStats()

	type owner struct {
		ID   uint64
		Name string
	}
	index := func(rows []core.UserTrafficDelta) map[owner]bytes {
		out := make(map[owner]bytes, len(rows))
		for _, row := range rows {
			key := owner{row.ClientID, row.Name}
			if _, dup := out[key]; dup {
				t.Errorf("duplicate accounting fragment for %+v", key)
			}
			out[key] = bytes{row.Up, row.Down}
		}
		return out
	}
	t.Run("panel_rename_and_reuse", func(t *testing.T) {
		want := map[owner]bytes{{uint64(original.Id), oldName}: beforeRename, {uint64(original.Id), newName}: afterRename, {uint64(reused.Id), oldName}: afterReuse}
		if all := index(panelSample.Users); !maps.Equal(all, want) {
			t.Fatalf("stable accounting control: got %v; want %v", all, want)
		}
		if got := index(panelSample.ConfirmedUsers); !maps.Equal(got, want) || len(panelSample.UnverifiedUsers) != 0 {
			t.Errorf("panel credential origin lost: confirmed=%v unverified=%v want confirmed=%v", got, index(panelSample.UnverifiedUsers), want)
		}
	})
	t.Run("same_credential_static_instance", func(t *testing.T) {
		if len(staticSample.Users) != 0 || len(staticSample.ConfirmedUsers) != 0 || len(staticSample.UnverifiedUsers) != 0 {
			t.Errorf("static traffic entered client accounting: users=%v confirmed=%v unverified=%v", index(staticSample.Users), index(staticSample.ConfirmedUsers), index(staticSample.UnverifiedUsers))
		}
		sources := staticSample.UnmanagedSources
		if len(sources) != 1 || sources[0].Origin != core.TrafficOriginStatic || sources[0].Inbound != inbound.Tag || !sources[0].HasPrincipal || sources[0].Tag != oldName || (bytes{sources[0].Up, sources[0].Down}) != staticBytes {
			t.Errorf("static traffic should be retained as one unmanaged source: got %+v want tag=%q bytes=%v", sources, oldName, staticBytes)
		}
	})
}
