package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/alireza0/s-ui/service"
)

type onlineSummaryTestGroup struct {
	Count int      `json:"count"`
	Items []string `json:"items"`
}

type onlineSummaryTestObj struct {
	User     onlineSummaryTestGroup `json:"user"`
	Inbound  onlineSummaryTestGroup `json:"inbound"`
	Outbound onlineSummaryTestGroup `json:"outbound"`
}

func onlineSummaryTestDo(t *testing.T, client *http.Client, target, token string, panel bool) (int, Msg, onlineSummaryTestObj, []byte) {
	t.Helper()
	resp, msg := doClientResourceReq(t, client, http.MethodGet, target, token, "", panel)
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	var obj onlineSummaryTestObj
	if msg.Success {
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("decode onlineSummary obj: %v", err)
		}
	}
	return resp.StatusCode, msg, obj, raw
}

func TestOnlineSummaryDualAuthShapeAndSwitchFence(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		type authCase struct {
			name   string
			client *http.Client
			base   string
			token  string
			panel  bool
		}
		auths := []authCase{
			{"panel", panel, "/api", "", true},
			{"token", srv.Client(), "/apiv2", token, false},
		}
		for _, auth := range auths {
			status, msg, obj, raw := onlineSummaryTestDo(t, auth.client, srv.URL+auth.base+"/onlineSummary", auth.token, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s onlineSummary status=%d success=%v msg=%q", auth.name, status, msg.Success, msg.Msg)
			}
			var shape map[string]json.RawMessage
			if err := json.Unmarshal(raw, &shape); err != nil {
				t.Fatalf("%s onlineSummary obj not JSON: %v", auth.name, err)
			}
			if len(shape) != 3 || shape["user"] == nil || shape["inbound"] == nil || shape["outbound"] == nil {
				t.Fatalf("%s onlineSummary top-level fields changed: %s", auth.name, raw)
			}
			for name, group := range map[string]onlineSummaryTestGroup{"user": obj.User, "inbound": obj.Inbound, "outbound": obj.Outbound} {
				if group.Count < 0 || group.Items == nil || len(group.Items) > 20 {
					t.Fatalf("%s onlineSummary %s shape invalid count=%d itemsNil=%v items=%d", auth.name, name, group.Count, group.Items == nil, len(group.Items))
				}
			}
			if len(raw) > 2048 {
				t.Fatalf("%s onlineSummary response unexpectedly large bytes=%d", auth.name, len(raw))
			}
			// The old onlines entry stays functional and unchanged on both auth paths.
			oldResp, oldMsg := doClientResourceReq(t, auth.client, http.MethodGet, srv.URL+auth.base+"/onlines", auth.token, "", auth.panel)
			if oldResp.StatusCode != http.StatusOK || !oldMsg.Success {
				t.Fatalf("%s old onlines regressed status=%d success=%v", auth.name, oldResp.StatusCode, oldMsg.Success)
			}
		}

		// Both new routes follow the exact same auth failures as the existing onlines route.
		for _, auth := range []authCase{
			{"panel anonymous", srv.Client(), "/api", "", true},
			{"token invalid", srv.Client(), "/apiv2", "not-a-valid-token", false},
		} {
			newResp, newMsg := doClientResourceReq(t, auth.client, http.MethodGet, srv.URL+auth.base+"/onlineSummary", auth.token, "", auth.panel)
			oldResp, oldMsg := doClientResourceReq(t, auth.client, http.MethodGet, srv.URL+auth.base+"/onlines", auth.token, "", auth.panel)
			if newResp.StatusCode != http.StatusUnauthorized || newMsg.Success || oldResp.StatusCode != newResp.StatusCode || oldMsg.Success {
				t.Fatalf("%s auth mismatch new=%d/%v old=%d/%v", auth.name, newResp.StatusCode, newMsg.Success, oldResp.StatusCode, oldMsg.Success)
			}
		}

		// While a database switch owns the exclusive fence, both auth routes are
		// rejected before reading data, exactly like the shared middleware.
		entered, _ := service.DatabaseSwitchFence.TryEnterSwitch()
		if !entered {
			t.Fatal("could not acquire switch fence for test")
		}
		for _, auth := range auths {
			status, msg, _, _ := onlineSummaryTestDo(t, auth.client, srv.URL+auth.base+"/onlineSummary", auth.token, auth.panel)
			if status != http.StatusOK || msg.Success || msg.Msg != service.DatabaseSwitchBusyMessage {
				t.Fatalf("%s onlineSummary fence status=%d success=%v msg=%q", auth.name, status, msg.Success, msg.Msg)
			}
		}
		service.DatabaseSwitchFence.EndSwitch()
		for _, auth := range auths {
			status, msg, _, _ := onlineSummaryTestDo(t, auth.client, srv.URL+auth.base+"/onlineSummary", auth.token, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s onlineSummary after fence release status=%d success=%v", auth.name, status, msg.Success)
			}
		}
	})
}
