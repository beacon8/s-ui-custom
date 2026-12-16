package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

type v77BatchResult struct {
	Matched int          `json:"matched"`
	Changed int          `json:"changed"`
	Apply   v76CRUDApply `json:"apply"`
}

type v77BatchDBState struct {
	Clients     int64
	Relations   int64
	Usage       int64
	Bindings    int64
	Outbounds   int64
	Changes     int64
	Idempotency int64
	Pending     int
	Version     uint64
	Applied     uint64
}

func v77BatchState(t *testing.T, db *gorm.DB) v77BatchDBState {
	t.Helper()
	var s v77BatchDBState
	for _, item := range []struct {
		dst any
		val *int64
	}{
		{&model.Client{}, &s.Clients},
		{&model.ClientInbound{}, &s.Relations},
		{&model.ClientUsage{}, &s.Usage},
		{&model.ClientEgressBinding{}, &s.Bindings},
		{&model.Outbound{}, &s.Outbounds},
		{&model.Changes{}, &s.Changes},
		{&model.ClientIdempotency{}, &s.Idempotency},
	} {
		if err := db.Model(item.dst).Count(item.val).Error; err != nil {
			t.Fatalf("snapshot count %T: %v", item.dst, err)
		}
	}
	pending, version, applied, err := service.CoreApplyPending()
	if err != nil {
		t.Fatalf("CoreApplyPending: %v", err)
	}
	s.Pending, s.Version, s.Applied = pending, version, applied
	return s
}

func v77BatchAssertNoCredentialEcho(t *testing.T, label string, raw []byte, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s response echoed credential %q: %s", label, secret, raw)
		}
	}
	for _, key := range []string{`"config":`, `"uuid":`} {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatalf("%s response echoed sensitive key %s: %s", label, key, raw)
		}
	}
}

func TestIntegrationV77HTTPBatchRouterCookieTokenReplayAndMixedReject(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`).Error; err != nil {
			t.Fatalf("write stored route config: %v", err)
		}
		direct := &model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(direct).Error; err != nil {
			t.Fatalf("seed direct outbound: %v", err)
		}
		in1 := &model.Inbound{Type: "mixed", Tag: "v77-mixed-a", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":18081}`)}
		in2 := &model.Inbound{Type: "mixed", Tag: "v77-mixed-b", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":18082}`)}
		out1 := &model.Outbound{Type: "socks", Tag: "v77-socks-a", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":18080}`)}
		out2 := &model.Outbound{Type: "socks", Tag: "v77-socks-b", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":18083}`)}
		for _, row := range []any{in1, in2, out1, out2} {
			if err := db.Create(row).Error; err != nil {
				t.Fatalf("seed fixture row: %v", err)
			}
		}
		panel := loginClientResource(t, srv)

		const secretA = "v77-http-secret-a"
		const secretB = "v77-http-secret-b"
		passBody := fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"v77-http-a","enable":true,"group":"v77-http","inbounds":[%d],"outboundId":%d,"config":{"mixed":{"username":"v77-http-a","password":%q}}},{"name":"v77-http-b","enable":true,"group":"v77-http","inbounds":[%d],"config":{"mixed":{"username":"v77-http-b","password":%q}}}]}}`,
			in1.Id, out1.Id, secretA, in2.Id, secretB)
		const key = "v77-http-batch-key"
		status, _, msg, raw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/batch", "", key, passBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("HTTP cookie batch create status=%d body=%s", status, raw)
		}
		var created v77BatchResult
		iv5DecodeObj(t, msg, &created)
		version := v76CRUDParsedVersion(t, created.Apply, "pending")
		if created.Matched != 2 || created.Changed != 2 {
			t.Fatalf("HTTP batch create result = %+v, want matched/changed 2/2", created)
		}
		if res := service.CoreApplyResultOf(version); res.Version != version || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(http batch %d) = %+v, want persisted pending", version, res)
		}
		v77BatchAssertNoCredentialEcho(t, "cookie batch create", raw, secretA, secretB)

		var clients []model.Client
		if err := db.Where("name IN ?", []string{"v77-http-a", "v77-http-b"}).Order("id ASC").Find(&clients).Error; err != nil || len(clients) != 2 {
			t.Fatalf("HTTP batch created clients=%d err=%v", len(clients), err)
		}
		for _, client := range clients {
			if client.Id == 0 || client.UUID == "" {
				t.Fatalf("HTTP batch client missing id/uuid: %+v", client)
			}
			var rels, usage int64
			db.Model(&model.ClientInbound{}).Where("client_id = ?", client.Id).Count(&rels)
			db.Model(&model.ClientUsage{}).Where("client_id = ?", client.Id).Count(&usage)
			if rels != 1 || usage != 1 {
				t.Fatalf("HTTP batch client %s relations/usage = %d/%d, want 1/1", client.Name, rels, usage)
			}
		}
		var binding model.ClientEgressBinding
		if err := db.Where("client_id = ?", clients[0].Id).First(&binding).Error; err != nil || binding.OutboundId != out1.Id {
			t.Fatalf("HTTP batch binding = %+v err=%v, want client %d outbound %d", binding, err, clients[0].Id, out1.Id)
		}
		var idemRows int64
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key).Count(&idemRows)
		if idemRows != 1 {
			t.Fatalf("HTTP batch idempotency rows=%d, want 1", idemRows)
		}
		beforeReplay := v77BatchState(t, db)

		// Same key/body through the database-token route must replay the
		// persisted batch result without repeating business or moving version.
		status, _, replayMsg, replayRaw := iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, key, passBody, false)
		if status != http.StatusOK || !replayMsg.Success {
			t.Fatalf("HTTP token batch replay status=%d body=%s", status, replayRaw)
		}
		var replay v77BatchResult
		iv5DecodeObj(t, replayMsg, &replay)
		replayVersion := v76CRUDParsedVersion(t, replay.Apply, "pending")
		if replay.Matched != created.Matched || replay.Changed != created.Changed || replayVersion != version {
			t.Fatalf("HTTP token replay = %+v ver=%d, want original %+v ver=%d", replay, replayVersion, created, version)
		}
		v77BatchAssertNoCredentialEcho(t, "token batch replay", replayRaw, secretA, secretB)
		afterReplay := v77BatchState(t, db)
		if afterReplay != beforeReplay {
			t.Fatalf("HTTP token replay changed persisted state: before=%+v after=%+v", beforeReplay, afterReplay)
		}

		// Missing config.mixed for an inbound item must reject the whole batch
		// with no business/audit/idempotency/version residue or secret echo.
		missingBody := fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"v77-missing-a","enable":true,"group":"v77-http","inbounds":[%d],"outboundId":%d,"config":{"mixed":{"username":"v77-missing-a","password":"v77-missing-secret-a"}}},{"name":"v77-missing-b","enable":true,"group":"v77-http","inbounds":[%d,%d]}]}}`,
			in1.Id, out2.Id, in2.Id, in1.Id)
		beforeMissing := v77BatchState(t, db)
		status, _, missingMsg, missingRaw := iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, "v77-http-missing-mixed", missingBody, false)
		if status != http.StatusOK || missingMsg.Success || iv6ErrorCode(t, missingMsg) != "CONFIG_INVALID" {
			t.Fatalf("missing-mixed HTTP batch status=%d success=%v code=%q body=%s", status, missingMsg.Success, iv6ErrorCode(t, missingMsg), missingRaw)
		}
		v77BatchAssertNoCredentialEcho(t, "missing-mixed batch", missingRaw, "v77-missing-secret-a", secretA, secretB)
		afterMissing := v77BatchState(t, db)
		if afterMissing != beforeMissing {
			t.Fatalf("missing-mixed batch left residue/version change: before=%+v after=%+v", beforeMissing, afterMissing)
		}
		var missingClients, missingIdem int64
		db.Model(&model.Client{}).Where("name IN ?", []string{"v77-missing-a", "v77-missing-b"}).Count(&missingClients)
		db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "v77-http-missing-mixed").Count(&missingIdem)
		if missingClients != 0 || missingIdem != 0 {
			t.Fatalf("missing-mixed batch residue clients=%d idempotency=%d", missingClients, missingIdem)
		}
	})
}
