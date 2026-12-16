package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"gorm.io/gorm"
)

func TestDNSOptionsBothAuthAndBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		secret := json.RawMessage(`{"private_key":"dns-option-test-secret"}`)
		if err := db.Create(&[]model.Endpoint{
			{Type: "wireguard", Tag: "wrong-endpoint", Options: secret},
			{Type: "tailscale", Tag: "Tail-first", Options: secret},
			{Type: "tailscale", Tag: "tail-second_", Options: secret},
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&[]model.Service{
			{Type: "other", Tag: "wrong-service", Options: secret},
			{Type: "resolved", Tag: "resolver-first", Options: secret},
			{Type: "resolved", Tag: "resolver-second", Options: secret},
		}).Error; err != nil {
			t.Fatal(err)
		}
		trace := &outboundSaveSQLLogger{}
		old := db.Logger
		db.Logger = trace
		t.Cleanup(func() { db.Logger = old })
		for _, auth := range []struct {
			path, token string
			client      *http.Client
		}{
			{"/api", "", panel}, {"/apiv2", token, srv.Client()},
		} {
			t.Run(auth.path, func(t *testing.T) {
				post := func(body string) (Msg, []byte) {
					t.Helper()
					_, _, msg, raw := iv6Req(t, auth.client, http.MethodPost, srv.URL+auth.path+"/dns/options", auth.token, "", body, auth.token == "")
					return msg, raw
				}
				check := func(body, tag string) string {
					t.Helper()
					trace.reset()
					msg, raw := post(body)
					var page dnsOptionPage
					if !msg.Success {
						t.Fatalf("DNS options failed: %s", raw)
					}
					iv5DecodeObj(t, msg, &page)
					if len(page.Items) != 1 || page.Items[0].ID == 0 || page.Items[0].Tag != tag || strings.Contains(string(raw), "dns-option-test-secret") || strings.Contains(string(raw), "private_key") {
						t.Fatalf("expected only projected option %q: %s", tag, raw)
					}
					projected := false
					for _, sql := range trace.all() {
						sql = strings.NewReplacer("`", "", `"`, "").Replace(strings.ToLower(sql))
						if strings.Contains(sql, "from endpoints") || strings.Contains(sql, "from services") {
							projected = strings.HasPrefix(sql, "select id,tag ") || strings.HasPrefix(sql, "select id, tag ")
							if !projected {
								t.Fatalf("unbounded projection: %s", sql)
							}
						}
					}
					if !projected {
						t.Fatal("expected option query")
					}
					return page.NextCursor
				}
				cursor := check(`{"kind":"tailscale","q":"TAIL","limit":1}`, "Tail-first")
				if cursor == "" || check(fmt.Sprintf(`{"kind":"tailscale","q":"TAIL","limit":1,"cursor":%q}`, cursor), "tail-second_") != "" {
					t.Fatal("incorrect page continuation")
				}
				check(`{"kind":"tailscale","q":"_"}`, "tail-second_")
				check(`{"kind":"resolved","limit":1}`, "resolver-first")
				check(`{"kind":"resolved","tags":["wrong-service","resolver-second"]}`, "resolver-second")
				for _, body := range []string{`{"kind":"all"}`, `{"kind":"resolved","limit":101}`, `{"kind":"resolved","cursor":"abc"}`} {
					msg, raw := post(body)
					if msg.Success {
						t.Fatalf("invalid options accepted: %s", raw)
					}
				}
				if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
					t.Fatal(reason)
				}
				func() {
					defer service.DatabaseSwitchFence.EndSwitch()
					trace.reset()
					msg, raw := post(`{"kind":"resolved"}`)
					if msg.Success || len(trace.all()) != 0 {
						t.Fatalf("DNS options reached storage during database switch: %s", raw)
					}
				}()
				check(`{"kind":"resolved","limit":1}`, "resolver-first")
				// Keep a real options query in flight. An exclusive database switch
				// must not start while this request still owns its shared slot.
				entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				const callback = "test:dns_option_switch"
				if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
					if _, ok := tx.Statement.Model.(*model.Service); ok {
						close(entered)
						<-release
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer func() {
					close(release)
					<-done
					if err := db.Callback().Query().Remove(callback); err != nil {
						t.Error(err)
					}
				}()
				go func() {
					defer close(done)
					msg, raw := post(`{"kind":"resolved"}`)
					if !msg.Success {
						t.Errorf("in-flight DNS options failed: %s", raw)
					}
				}()
				select {
				case <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("DNS options did not reach its projected query")
				}
				if ok, _ := service.DatabaseSwitchFence.TryEnterSwitch(); ok {
					service.DatabaseSwitchFence.EndSwitch()
					t.Fatal("database switch was admitted during an in-flight DNS query")
				}
			})
		}
		for _, route := range []string{"/api", "/apiv2"} {
			_, _, msg, raw := iv6Req(t, srv.Client(), http.MethodPost, srv.URL+route+"/dns/options", "", "", `{"kind":"resolved"}`, false)
			if msg.Success {
				t.Fatalf("unauthenticated options exposed: %s", raw)
			}
		}
	})
}
