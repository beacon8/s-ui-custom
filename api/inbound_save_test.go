package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func postConfigSaveForm(t *testing.T, srv *httptest.Server, auth fenceAuth, form url.Values) (int, Msg) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+auth.base+"/save", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if auth.panel {
		req.Header.Set("Origin", srv.URL)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	req.Header.Set("Token", auth.token)
	resp, err := auth.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var msg Msg
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, msg
}

func TestInboundSavedAndClientSelection(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		srv, token, _ := clientResourceServer(t)
		cookie, tokenAuth := fenceAuthPair(srv, loginClientResource(t, srv), token)
		db := database.GetDB()
		clients := []model.Client{
			{Name: "selection-ungrouped", Enable: false, Config: json.RawMessage(`{"socks":{"password":"fixture-secret"}}`)},
			{Name: "selection-comma", Group: "a,b", Enable: true},
			{Name: "selection-other", Group: "other", Enable: true},
		}
		if err := db.Create(&clients).Error; err != nil {
			t.Fatal(err)
		}
		rec := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previous }()
		makeForm := func(action, tag string) url.Values {
			return url.Values{"object": {"inbounds"}, "action": {action}, "response": {"inboundSaved"}, "data": {fmt.Sprintf(`{"type":"mixed","tag":%q,"enable":false,"listen":"127.0.0.1","listen_port":1080,"addrs":[],"out_json":{},"password":"fixture-secret"}`, tag)}}
		}
		for _, auth := range []fenceAuth{cookie, tokenAuth} {
			t.Run(auth.name, func(t *testing.T) {
				post := func(form url.Values) Msg {
					t.Helper()
					status, msg := postConfigSaveForm(t, srv, auth, form)
					if status != http.StatusOK {
						t.Fatalf("save status=%d", status)
					}
					return msg
				}
				assertSaved := func(msg Msg) {
					t.Helper()
					if !msg.Success {
						t.Fatalf("inbound save failed: %s", msg.Msg)
					}
					var obj map[string]json.RawMessage
					iv5DecodeObj(t, msg, &obj)
					var apply service.ConfigSectionApply
					if err := json.Unmarshal(obj["apply"], &apply); err != nil || len(obj) != 2 || string(obj["saved"]) != "true" || strings.Contains(string(obj["apply"]), "fixture-secret") || !slices.Contains([]string{"pending", "applied", "failed", "notRequired"}, apply.State) {
						t.Fatalf("unexpected compact response: %+v err=%v", obj, err)
					}
					for _, sql := range rec.all() {
						s := strings.ToLower(strings.TrimSpace(strings.NewReplacer(`"`, "", "`", "").Replace(sql)))
						if strings.HasPrefix(s, "select * from clients") || (strings.HasPrefix(s, "select * from inbounds") && !strings.Contains(s, " where ") && !strings.Contains(s, " limit ")) {
							t.Fatalf("compact response read all client or inbound fields: %s", sql)
						}
					}
				}
				for _, raw := range []string{`null`, `{"mode":"all","groups":[]}`, `{"mode":"group","groups":[null]}`, `{"mode":"client","ids":[0]}`, `{"mode":"client","ids":[1],"groups":[]}`, `{"mode":"group","groups":null}`} {
					form := makeForm("new", "invalid-selection")
					form.Set("clientSelection", raw)
					rec.reset()
					if msg := post(form); msg.Success || len(rec.all()) != 0 {
						t.Fatalf("invalid selection reached DB: %s %+v queries=%d", raw, msg, len(rec.all()))
					}
				}
				for _, where := range []string{"mixed-field", "wrong-action", "wrong-object", "wrong-response", "repeated-field"} {
					form := makeForm("new", where)
					form.Set("clientSelection", `{"mode":"all"}`)
					switch where {
					case "mixed-field":
						form.Set("initUsers", "1")
					case "wrong-action":
						form.Set("action", "edit")
					case "wrong-object":
						form.Set("object", "tls")
					case "wrong-response":
						form.Set("response", "tlsSaved")
					case "repeated-field":
						form.Add("clientSelection", `{"mode":"all"}`)
					}
					rec.reset()
					if msg := post(form); msg.Success || len(rec.all()) != 0 {
						t.Fatalf("invalid save reached DB: %s %+v queries=%d", where, msg, len(rec.all()))
					}
				}
				missing := makeForm("new", auth.name+"-missing-id")
				missing.Set("clientSelection", fmt.Sprintf(`{"mode":"client","ids":[%d,%d,2147483647]}`, clients[2].Id, clients[2].Id))
				if msg := post(missing); msg.Success || !strings.Contains(msg.Msg, "reselect clients") {
					t.Fatalf("explicit selection with a missing ID: %+v", msg)
				}
				for _, tc := range []struct {
					name string
					raw  string
					want []uint
				}{
					{"all", `{"mode":"all"}`, []uint{clients[0].Id, clients[1].Id, clients[2].Id}},
					{"group", `{"mode":"group","groups":["a,b","","a,b","absent"]}`, []uint{clients[0].Id, clients[1].Id}},
					{"shadowtls", `{"mode":"group","groups":["a,b"]}`, []uint{clients[1].Id}},
					{"id", fmt.Sprintf(`{"mode":"client","ids":[%d,%d]}`, clients[2].Id, clients[2].Id), []uint{clients[2].Id}},
					{"empty", `{"mode":"group","groups":[]}`, nil},
					{"empty-ids", `{"mode":"client","ids":[]}`, nil},
				} {
					tag := auth.name + "-" + tc.name
					form := makeForm("new", tag)
					if tc.name == "shadowtls" {
						form.Set("data", strings.Replace(form.Get("data"), `"type":"mixed"`, `"type":"shadowtls","version":3`, 1))
					}
					form.Set("clientSelection", tc.raw)
					rec.reset()
					assertSaved(post(form))
					if tc.name == "all" || tc.name == "group" {
						selects, inserts := 0, 0
						for _, query := range rec.all() {
							q := strings.ToLower(strings.NewReplacer(`"`, "", "`", "").Replace(query))
							if strings.HasPrefix(q, "select id from clients") {
								selects++
							}
							if strings.HasPrefix(q, "insert into client_inbounds") {
								inserts++
							}
						}
						if selects != 1 || inserts != 1 {
							t.Fatalf("selection SQL: selects=%d inserts=%d", selects, inserts)
						}
						t.Logf("%s: %d client ID query, %d relationship insert", tc.name, selects, inserts)
					}
					var inbound model.Inbound
					if err := db.Where("tag = ?", tag).First(&inbound).Error; err != nil {
						t.Fatal(err)
					}
					var ids []uint
					if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ?", inbound.Id).Order("client_id").Pluck("client_id", &ids).Error; err != nil || !slices.Equal(ids, tc.want) {
						t.Fatalf("relationships=%v want=%v err=%v", ids, tc.want, err)
					}
					edit := makeForm("edit", tag)
					edit.Set("data", strings.Replace(form.Get("data"), "{", fmt.Sprintf(`{"id":%d,`, inbound.Id), 1))
					rec.reset()
					assertSaved(post(edit))
					del := makeForm("del", tag)
					del.Set("data", fmt.Sprintf("%q", tag))
					rec.reset()
					assertSaved(post(del))
				}
				for _, protocol := range []string{`"type":"direct"`, `"type":"shadowtls","version":2`} {
					form := makeForm("new", "non-user-inbound")
					form.Set("data", strings.Replace(form.Get("data"), `"type":"mixed"`, protocol, 1))
					form.Set("clientSelection", `{"mode":"all"}`)
					rec.reset()
					if msg := post(form); msg.Success || len(rec.all()) != 0 {
						t.Fatalf("incompatible protocol reached storage: %s %+v", protocol, msg)
					}
				}
				trigger := `CREATE TRIGGER inbound_selection_skip BEFORE INSERT ON client_inbounds FOR EACH ROW WHEN (NEW.client_id = ` + fmt.Sprint(clients[1].Id) + `) `
				drop := `DROP TRIGGER inbound_selection_skip`
				if db.Dialector.Name() == "postgres" {
					if err := db.Exec(`CREATE OR REPLACE FUNCTION inbound_selection_skip() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END; $$`).Error; err != nil {
						t.Fatal(err)
					}
					trigger += `EXECUTE FUNCTION inbound_selection_skip()`
					drop += ` ON client_inbounds`
				} else {
					trigger += `BEGIN SELECT RAISE(IGNORE); END`
				}
				if err := db.Exec(trigger).Error; err != nil {
					t.Fatal(err)
				}
				var auditBefore, auditAfter, relationsBefore, relationsAfter, stored int64
				db.Model(&model.Changes{}).Count(&auditBefore)
				db.Model(&model.ClientInbound{}).Count(&relationsBefore)
				failedTag := auth.name + "-rollback"
				failed := makeForm("new", failedTag)
				failed.Set("clientSelection", `{"mode":"all"}`)
				if msg := post(failed); msg.Success || !strings.Contains(msg.Msg, "relationships changed") {
					t.Fatalf("short relationship insert: %+v", msg)
				}
				db.Model(&model.Changes{}).Count(&auditAfter)
				db.Model(&model.ClientInbound{}).Count(&relationsAfter)
				db.Model(&model.Inbound{}).Where("tag = ?", failedTag).Count(&stored)
				if auditBefore != auditAfter || relationsBefore != relationsAfter || stored != 0 {
					t.Fatalf("failed save left data: audits=%d→%d relations=%d→%d inbound=%d", auditBefore, auditAfter, relationsBefore, relationsAfter, stored)
				}
				if err := db.Exec(drop).Error; err != nil {
					t.Fatal(err)
				}
				legacy := makeForm("new", auth.name+"-legacy")
				legacy.Del("response")
				legacy.Set("initUsers", fmt.Sprintf("%d,2147483647", clients[0].Id))
				msg := post(legacy)
				var legacyObj map[string]json.RawMessage
				if !msg.Success {
					t.Fatalf("legacy save failed: %s", msg.Msg)
				}
				iv5DecodeObj(t, msg, &legacyObj)
				if legacyObj["inbounds"] == nil || legacyObj["clients"] == nil {
					t.Fatalf("legacy response changed: %v", legacyObj)
				}
				var legacyCount int64
				if err := db.Model(&model.ClientInbound{}).Where("client_id = ? AND inbound_id IN (SELECT id FROM inbounds WHERE tag = ?)", clients[0].Id, auth.name+"-legacy").Count(&legacyCount).Error; err != nil || legacyCount != 1 {
					t.Fatalf("legacy CSV binding count=%d err=%v", legacyCount, err)
				}
				independent := makeForm("new", auth.name+"-structured-legacy-response")
				independent.Del("response")
				independent.Set("clientSelection", `{"mode":"group","groups":[]}`)
				if msg := post(independent); !msg.Success {
					t.Fatalf("structured selection required a small response: %s", msg.Msg)
				}
			})
			anonymous := fenceAuth{base: auth.base, panel: auth.panel, client: srv.Client()}
			if status, _ := postConfigSaveForm(t, srv, anonymous, makeForm("new", "anonymous")); status != http.StatusUnauthorized {
				t.Fatalf("unauthorized status=%d", status)
			}
		}
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatal(reason)
		}
		defer service.DatabaseSwitchFence.EndSwitch()
		for _, auth := range []fenceAuth{cookie, tokenAuth} {
			rec.reset()
			status, msg := postConfigSaveForm(t, srv, auth, makeForm("new", "switching"))
			if status != http.StatusOK || msg.Success || msg.Msg != service.DatabaseSwitchBusyMessage || len(rec.all()) != 0 {
				t.Fatalf("save bypassed switch fence: %d %+v", status, msg)
			}
		}
	})
}

func TestInboundMissingExplicitClientRollsBackEarlierChunks(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		srv, token, _ := clientResourceServer(t)
		_, auth := fenceAuthPair(srv, nil, token)
		db := database.GetDB()
		clients := make([]model.Client, 401)
		for i := range clients {
			clients[i].Name = fmt.Sprintf("explicit-%04d", i)
		}
		if err := db.CreateInBatches(&clients, 100).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]uint, 0, len(clients)+1)
		for _, client := range clients {
			ids = append(ids, client.Id)
		}
		ids = append(ids, 2147483647)
		selection, err := json.Marshal(map[string]any{"mode": "client", "ids": ids})
		if err != nil {
			t.Fatal(err)
		}
		count := func(model any) int64 {
			t.Helper()
			var n int64
			if err := db.Model(model).Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			return n
		}
		previousPending, previousVersion, previousApplied, err := service.CoreApplyPending()
		if err != nil {
			t.Fatal(err)
		}
		auditBefore := count(&model.Changes{})
		rec := &outboundSaveSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()
		status, msg := postConfigSaveForm(t, srv, auth, url.Values{
			"object": {"inbounds"}, "action": {"new"}, "response": {"inboundSaved"},
			"data":            {`{"type":"mixed","tag":"missing-late-client","enable":false,"addrs":[],"out_json":{}}`},
			"clientSelection": {string(selection)},
		})
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "reselect clients") {
			t.Errorf("late missing explicit client was accepted: status=%d msg=%+v", status, msg)
		}
		writes := 0
		for _, query := range rec.all() {
			if strings.HasPrefix(strings.ToLower(query), "insert into client_inbounds") {
				writes++
			}
		}
		if writes != 1 {
			t.Errorf("expected the first relationship chunk to reach SQL, got %d inserts", writes)
		}
		pending, version, applied, err := service.CoreApplyPending()
		if err != nil || pending != previousPending || version != previousVersion || applied != previousApplied {
			t.Errorf("failed selection changed core apply: pending=%d version=%d applied=%d err=%v", pending, version, applied, err)
		}
		if inbounds, relations, audit := count(&model.Inbound{}), count(&model.ClientInbound{}), count(&model.Changes{}); inbounds != 0 || relations != 0 || audit != auditBefore {
			t.Fatalf("failed selection left inbounds=%d relations=%d audit=%d→%d", inbounds, relations, auditBefore, audit)
		}
	})
}
