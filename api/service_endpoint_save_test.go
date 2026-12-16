package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func TestServiceAndEndpointSavedResponses(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		service.NewConfigService(nil) // Validate and persist without a runtime or network listener.
		srv, token, _ := clientResourceServer(t)
		cookie, tokenAuth := fenceAuthPair(srv, loginClientResource(t, srv), token)
		db := database.GetDB()
		rec := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previous }()
		for _, auth := range []fenceAuth{cookie, tokenAuth} {
			for _, tc := range []struct{ table, mode, wrongMode string }{
				{"services", "serviceSaved", "endpointSaved"},
				{"endpoints", "endpointSaved", "serviceSaved"},
			} {
				t.Run(auth.name+"/"+tc.table, func(t *testing.T) {
					marker := "synthetic-credential"
					options := `"type":"api","listen":"127.0.0.1","secret":` + fmt.Sprintf("%q", marker)
					if tc.table == "endpoints" {
						marker = "yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="
						options = `"type":"wireguard","address":["10.66.0.2/32"],"private_key":` + fmt.Sprintf("%q", marker)
					}
					data := func(id uint, tag string) string {
						return fmt.Sprintf(`{"id":%d,"tag":%q,%s}`, id, tag, options)
					}
					form := func(action, response, payload string) url.Values {
						return url.Values{"object": {tc.table}, "action": {action}, "response": {response}, "data": {payload}}
					}
					post := func(values url.Values) Msg {
						t.Helper()
						status, msg := postConfigSaveForm(t, srv, auth, values)
						if status != http.StatusOK {
							t.Fatalf("save status=%d", status)
						}
						return msg
					}
					for _, name := range []string{"wrong-object", "wrong-action", "with-initUsers", "with-clientSelection"} {
						invalid := form("new", tc.mode, data(0, "invalid"))
						switch name {
						case "wrong-object":
							invalid.Set("response", tc.wrongMode)
						case "wrong-action":
							invalid.Set("action", "set")
						case "with-initUsers":
							invalid.Set("initUsers", "1")
						case "with-clientSelection":
							invalid.Set("clientSelection", `{"mode":"all"}`)
						}
						rec.reset()
						if msg := post(invalid); msg.Success || len(rec.all()) != 0 {
							t.Fatalf("invalid %s save reached DB: %+v statements=%d", name, msg, len(rec.all()))
						}
					}
					compact := func(action, payload string) {
						t.Helper()
						rec.reset()
						msg := post(form(action, tc.mode, payload))
						var obj map[string]json.RawMessage
						if !msg.Success {
							t.Fatalf("compact %s failed: %s", action, msg.Msg)
						}
						iv5DecodeObj(t, msg, &obj)
						if len(obj) != 1 || string(obj["saved"]) != "true" {
							t.Fatalf("compact %s response was not a save acknowledgement: %v", action, obj)
						}
						for _, sql := range rec.all() {
							q := strings.ToLower(strings.NewReplacer(`"`, "", "`", "").Replace(sql))
							if strings.HasPrefix(q, "select") && (strings.Contains(q, " from services") || strings.Contains(q, " from endpoints")) && !strings.Contains(q, " where ") && !strings.Contains(q, " limit ") {
								t.Fatalf("compact %s read back a full list: %s", action, sql)
							}
						}
					}
					tag := "compact-" + auth.name + "-" + tc.table
					compact("new", data(0, tag))
					var id uint
					if err := db.Table(tc.table).Select("id").Where("tag = ?", tag).Scan(&id).Error; err != nil || id == 0 {
						t.Fatalf("compact create not persisted: id=%d err=%v", id, err)
					}
					tag += "-edited"
					compact("edit", data(id, tag))
					var storedTag string
					if err := db.Table(tc.table).Select("tag").Where("id = ?", id).Scan(&storedTag).Error; err != nil || storedTag != tag {
						t.Fatalf("compact edit not persisted: tag=%q err=%v", storedTag, err)
					}
					compact("del", fmt.Sprintf("%q", tag))
					var count int64
					if err := db.Table(tc.table).Where("id = ?", id).Count(&count).Error; err != nil || count != 0 {
						t.Fatalf("compact delete not persisted: count=%d err=%v", count, err)
					}
					legacyTag := "legacy-" + auth.name + "-" + tc.table
					msg := post(form("new", "", data(0, legacyTag)))
					if !msg.Success {
						t.Fatalf("legacy save failed: %+v", msg)
					}
					var legacy map[string]json.RawMessage
					iv5DecodeObj(t, msg, &legacy)
					if !strings.Contains(string(legacy[tc.table]), legacyTag) || !strings.Contains(string(legacy[tc.table]), marker) {
						t.Fatalf("legacy save did not return complete resource data: %v", legacy)
					}
				})
			}
		}
	})
}
