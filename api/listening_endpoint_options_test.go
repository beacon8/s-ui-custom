package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestListeningEndpointOptionsBothAuthAndBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		rows := []model.Endpoint{
			{Type: "wireguard", Tag: "ep-missing", Options: json.RawMessage(`{}`)},
			{Type: "wireguard", Tag: "ep-zero", Options: json.RawMessage(`{"listen_port":0}`)},
			{Type: "wireguard", Tag: "ep-null", Options: json.RawMessage(`{"listen_port":null}`)},
			{Type: "wireguard", Tag: "ep-negative", Options: json.RawMessage(`{"listen_port":-1}`)},
			{Type: "wireguard", Tag: "ep-listen-a", Options: json.RawMessage(`{"listen_port":51820,"private_key":"options-secret"}`)},
			{Type: "wireguard", Tag: "ep-listen-b", Options: json.RawMessage(`{"listen_port":"0443"}`)},
		}
		if err := db.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		trace := &outboundSaveSQLLogger{}
		oldLogger := db.Logger
		db.Logger = trace
		t.Cleanup(func() { db.Logger = oldLogger })
		for _, auth := range []struct {
			path, token string
			client      *http.Client
		}{
			{"/api", "", panel}, {"/apiv2", token, srv.Client()},
		} {
			t.Run(auth.path, func(t *testing.T) {
				post := func(body string) (int, Msg, []byte) {
					t.Helper()
					status, _, msg, raw := iv6Req(t, auth.client, http.MethodPost, srv.URL+auth.path+"/outbounds/options", auth.token, "", body, auth.token == "")
					return status, msg, raw
				}
				page := func(body, want string) string {
					t.Helper()
					trace.reset()
					status, msg, raw := post(body)
					var got service.OutboundOptionsResponse
					if status != http.StatusOK || !msg.Success {
						t.Fatalf("options status=%d body=%s", status, raw)
					}
					iv5DecodeObj(t, msg, &got)
					if len(got.Items) != 1 || got.Items[0].Tag != want || strings.Contains(string(raw), "options-secret") || strings.Contains(string(raw), "listen_port") {
						t.Fatalf("wanted one projected %s: %s", want, raw)
					}
					for _, sql := range trace.all() {
						if strings.Contains(strings.ToLower(sql), "from \"endpoints\"") && !strings.HasPrefix(strings.ToLower(sql), "select id, type, tag ") {
							t.Errorf("endpoint read is not projected: %s", sql)
						}
					}
					return got.NextCursor
				}
				plain := page(`{"kind":"endpoint","limit":1}`, "ep-missing")
				listener := page(`{"kind":"endpoint","listening":true,"limit":1}`, "ep-listen-a")
				if plain == "" || listener == "" {
					t.Fatal("expected cursor for both modes")
				}
				page(fmt.Sprintf(`{"kind":"endpoint","limit":1,"cursor":%q}`, plain), "ep-zero")
				page(fmt.Sprintf(`{"kind":"endpoint","listening":true,"limit":1,"cursor":%q}`, listener), "ep-listen-b")
				page(`{"kind":"endpoint","listening":true,"q":"listen-b","limit":1}`, "ep-listen-b")
				page(fmt.Sprintf(`{"kind":"endpoint","listening":true,"ids":[%d,%d],"tags":["ep-zero","ep-listen-a"]}`, rows[0].Id, rows[4].Id), "ep-listen-a")

				for _, body := range []string{
					fmt.Sprintf(`{"kind":"endpoint","listening":true,"cursor":%q}`, plain),
					fmt.Sprintf(`{"kind":"endpoint","cursor":%q}`, listener),
					`{"kind":"all","listening":true}`,
				} {
					trace.reset()
					_, msg, raw := post(body)
					if msg.Success || len(trace.all()) != 0 {
						t.Fatalf("invalid filter reached storage: %s", raw)
					}
				}

				func() {
					if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					defer service.DatabaseSwitchFence.EndSwitch()
					trace.reset()
					_, msg, raw := post(`{"kind":"endpoint","listening":true}`)
					if msg.Success || msg.Msg == "" || len(trace.all()) != 0 {
						t.Fatalf("request reached storage during database switch: %s", raw)
					}
				}()
				page(`{"kind":"endpoint","listening":true,"limit":1}`, "ep-listen-a")
			})
		}
	})
}
