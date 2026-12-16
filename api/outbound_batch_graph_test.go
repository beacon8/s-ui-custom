package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestOutboundBatchRejectsLegacyRenameCycleBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		resetDatabaseSwitchFenceForTest()
		t.Cleanup(resetDatabaseSwitchFenceForTest)
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		save := func(action, data string) {
			t.Helper()
			body := url.Values{"object": {"outbounds"}, "action": {action}, "data": {data}, "response": {"saved"}}
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/save", strings.NewReader(body.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Token", token)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var msg Msg
			if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil || resp.StatusCode != http.StatusOK || !msg.Success {
				t.Fatalf("legacy %s: status=%d result=%+v error=%v", action, resp.StatusCode, msg, err)
			}
		}
		save("new", `{"type":"direct","tag":"graph-api-original"}`)
		save("new", `{"type":"selector","tag":"graph-api-existing","outbounds":["graph-api-original"]}`)
		var original model.Outbound
		if err := db.Where("tag = ?", "graph-api-original").First(&original).Error; err != nil {
			t.Fatal(err)
		}
		save("edit", fmt.Sprintf(`{"id":%d,"type":"direct","tag":"graph-api-renamed"}`, original.Id))

		const items = `[{"type":"direct","tag":"graph-api-unrelated"},{"type":"socks","tag":"graph-api-original","server":"127.0.0.1","server_port":1,"detour":"graph-api-existing","password":"graph-api-secret"}]`
		for _, dry := range []bool{true, false} {
			body := fmt.Sprintf(`{"dryRun":%t,"outbounds":%s}`, dry, items)
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/outbounds/batch", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Token", token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "graph-api-confirm")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var msg Msg
			err = json.NewDecoder(resp.Body).Decode(&msg)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if dry && (resp.StatusCode != http.StatusOK || !msg.Success) || !dry && (resp.StatusCode != http.StatusUnprocessableEntity || msg.Success) {
				t.Fatalf("dry=%v: status=%d result=%+v", dry, resp.StatusCode, msg)
			}
			obj, _ := json.Marshal(msg.Obj)
			var result service.OutboundBatchResult
			if err := json.Unmarshal(obj, &result); err != nil || result.Valid || result.Saved || len(result.Issues) != 1 || result.Issues[0].Index == nil || *result.Issues[0].Index != 1 || result.Issues[0].Code != "OUTBOUND_REFERENCE_CYCLE" {
				t.Fatalf("dry=%v: unexpected cycle response %s, decode error=%v", dry, obj, err)
			}
			if strings.Contains(string(obj), "graph-api-") || strings.Contains(string(obj), "127.0.0.1") {
				t.Fatalf("dry=%v: leaked graph data: %s", dry, obj)
			}
			var count int64
			if err := db.Model(&model.Outbound{}).Where("tag IN ?", []string{"graph-api-unrelated", "graph-api-original"}).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("dry=%v: partial write count=%d error=%v", dry, count, err)
			}
		}
	})
}
