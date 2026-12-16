package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestOutboundPageRoutesPanelAndTokenBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		seed := []model.Outbound{
			{Type: "socks", Tag: "us-1", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1081,"username":"u1","password":"page-secret"}`)},
			{Type: "http", Tag: "hk-1", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":8080,"password":"http-secret","tls":{"enabled":true}}`)},
			{Type: "block", Tag: "block-1", Options: json.RawMessage(`{"server":"198.51.100.3","server_port":9}`)},
			{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)},
		}
		for i := range seed {
			if err := db.Create(&seed[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		socksID := seed[0].Id

		anon := &http.Client{}
		for _, path := range []string{"/api/outbounds/page", "/api/outbounds/1", "/apiv2/outbounds/page", "/apiv2/outbounds/1"} {
			resp, msg := doClientResourceReq(t, anon, http.MethodGet, srv.URL+path, "", "", true)
			if resp.StatusCode != http.StatusUnauthorized || msg.Success {
				t.Fatalf("anonymous GET %s status=%d msg=%+v", path, resp.StatusCode, msg)
			}
		}
		for _, path := range []string{"/api/outbounds/selection", "/apiv2/outbounds/selection"} {
			resp, msg := doClientResourceReq(t, anon, http.MethodPost, srv.URL+path, "", `{"scope":"selectable"}`, true)
			if resp.StatusCode != http.StatusUnauthorized || msg.Success {
				t.Fatalf("anonymous POST %s status=%d msg=%+v", path, resp.StatusCode, msg)
			}
		}

		panel := loginClientResource(t, srv)
		resp, msg := doClientResourceReq(t, panel, http.MethodGet, srv.URL+"/api/outbounds/page?limit=2&page=1", "", "", true)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("panel outbounds page status=%d msg=%+v", resp.StatusCode, msg)
		}
		var page struct {
			Items []struct {
				ID         uint   `json:"id"`
				Type       string `json:"type"`
				Tag        string `json:"tag"`
				Server     string `json:"server"`
				ServerPort any    `json:"server_port"`
				TLS        *bool  `json:"tls"`
			} `json:"items"`
			Total      int64  `json:"total"`
			NextCursor string `json:"nextCursor"`
			Revision   string `json:"revision"`
			Counts     struct {
				Total              int64 `json:"total"`
				Testable           int64 `json:"testable"`
				Selectable         int64 `json:"selectable"`
				FilteredTestable   int64 `json:"filteredTestable"`
				FilteredSelectable int64 `json:"filteredSelectable"`
			} `json:"counts"`
		}
		rawObj, _ := json.Marshal(msg.Obj)
		if err := json.Unmarshal(rawObj, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 2 || page.Total != 4 || page.NextCursor == "" || page.Revision == "" {
			t.Fatalf("panel page one unexpected: %s", rawObj)
		}
		if page.Items[0].Tag != "us-1" || page.Items[0].Server != "198.51.100.1" || page.Items[0].ServerPort != float64(1081) {
			t.Fatalf("panel row projection wrong: %+v", page.Items[0])
		}
		if strings.Contains(string(rawObj), "page-secret") || strings.Contains(string(rawObj), "http-secret") || strings.Contains(string(rawObj), "password") {
			t.Fatalf("panel page leaked options: %s", rawObj)
		}
		if page.Counts.Total != 4 || page.Counts.Testable != 3 || page.Counts.Selectable != 2 {
			t.Fatalf("panel counts wrong: %+v", page.Counts)
		}

		// Token front door shares the same contract: fetch page 2 with the cursor
		// returned by the panel session, then filter and select.
		resp, msg = doClientResourceReq(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/outbounds/page?limit=2&cursor="+page.NextCursor, token, "", false)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("token cursor page status=%d msg=%+v", resp.StatusCode, msg)
		}
		var page2 struct {
			Items []struct {
				Tag string `json:"tag"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
		}
		rawObj, _ = json.Marshal(msg.Obj)
		_ = json.Unmarshal(rawObj, &page2)
		if len(page2.Items) != 2 || page2.Items[0].Tag != "block-1" || page2.Items[1].Tag != "direct" || page2.NextCursor != "" {
			t.Fatalf("token page 2 wrong: %s", rawObj)
		}
		resp, msg = doClientResourceReq(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/outbounds/page?limit=10&q=198.51.100.2", token, "", false)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("token filtered page status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		var filtered struct {
			Items []struct {
				Tag string `json:"tag"`
			} `json:"items"`
			Total  int64 `json:"total"`
			Counts struct {
				FilteredTestable   int64 `json:"filteredTestable"`
				FilteredSelectable int64 `json:"filteredSelectable"`
			} `json:"counts"`
		}
		_ = json.Unmarshal(rawObj, &filtered)
		if filtered.Total != 1 || len(filtered.Items) != 1 || filtered.Items[0].Tag != "hk-1" || filtered.Counts.FilteredSelectable != 1 {
			t.Fatalf("token filtered page wrong: %s", rawObj)
		}

		// Selection route on both auth front doors.
		resp, msg = doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/outbounds/selection", "", `{"scope":"selectable","q":"198.51.100"}`, true)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("panel selection status=%d msg=%+v", resp.StatusCode, msg)
		}
		var selection struct {
			Scope string `json:"scope"`
			Items []struct {
				ID  uint   `json:"id"`
				Tag string `json:"tag"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		rawObj, _ = json.Marshal(msg.Obj)
		_ = json.Unmarshal(rawObj, &selection)
		if selection.Scope != "selectable" || selection.Total != 2 || len(selection.Items) != 2 {
			t.Fatalf("panel selection wrong: %s", rawObj)
		}
		if strings.Contains(string(rawObj), "secret") {
			t.Fatalf("selection leaked credentials: %s", rawObj)
		}
		resp, msg = doClientResourceReq(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/outbounds/selection", token, `{"scope":"testable","batch":"us-1\nblock-1"}`, false)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("token selection status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		_ = json.Unmarshal(rawObj, &selection)
		if selection.Total != 1 || len(selection.Items) != 1 || selection.Items[0].Tag != "us-1" {
			t.Fatalf("token selection should exclude block row: %s", rawObj)
		}

		// Envelope errors stay HTTP 200 with the shared error object.
		resp, msg = doClientResourceReq(t, panel, http.MethodGet, srv.URL+"/api/outbounds/page?limit=abc", "", "", true)
		if resp.StatusCode != http.StatusOK || msg.Success {
			t.Fatalf("bad limit envelope status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		if !strings.Contains(string(rawObj), "INVALID_PAGINATION") {
			t.Fatalf("bad limit error code missing: %s", rawObj)
		}
		resp, msg = doClientResourceReq(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/outbounds/selection", token, `{"scope":"selectable","limit":10}`, false)
		if resp.StatusCode != http.StatusOK || msg.Success {
			t.Fatalf("unknown selection field should fail: %+v", msg)
		}

		// Detail fetches full options on demand via both front doors.
		resp, msg = doClientResourceReq(t, panel, http.MethodGet, srv.URL+"/api/outbounds/"+itoa(socksID), "", "", true)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("panel detail status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		if !strings.Contains(string(rawObj), "page-secret") || !strings.Contains(string(rawObj), `"tag":"us-1"`) {
			t.Fatalf("panel detail missing full options: %s", rawObj)
		}
		resp, msg = doClientResourceReq(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/outbounds/"+itoa(socksID), token, "", false)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("token detail status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		if !strings.Contains(string(rawObj), "page-secret") {
			t.Fatalf("token detail missing full options: %s", rawObj)
		}
		resp, msg = doClientResourceReq(t, panel, http.MethodGet, srv.URL+"/api/outbounds/999999", "", "", true)
		if resp.StatusCode != http.StatusOK || msg.Success {
			t.Fatalf("missing detail status=%d msg=%+v", resp.StatusCode, msg)
		}
		rawObj, _ = json.Marshal(msg.Obj)
		if !strings.Contains(string(rawObj), "NOT_FOUND") {
			t.Fatalf("missing detail error code absent: %s", rawObj)
		}
	})
}

func itoa(v uint) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
