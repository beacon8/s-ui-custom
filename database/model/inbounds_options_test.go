package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInboundMarshalProtectsTypeAndTag(t *testing.T) {
	for _, tc := range []struct {
		name, options, conflict string
	}{
		{name: "missing Options"},
		{name: "legacy null Options", options: `null`},
		{name: "fixed keys omitted", options: `{"sample":42}`},
		{name: "same type", options: `{"type":"socks","sample":42}`},
		{name: "same tag", options: `{"tag":"stored","sample":42}`},
		{name: "both match", options: `{"type":"socks","tag":"stored","sample":42}`},
		{name: "duplicate exact type", options: `{"type":"socks","type":"socks"}`},
		{name: "duplicate conflicting tag", options: `{"tag":"other","tag":"stored"}`, conflict: "tag"},
		{name: "other value before conflict", options: `{"opaque":"marker","type":"http"}`, conflict: "type"},
		{name: "different type", options: `{"type":"http"}`, conflict: "type"},
		{name: "different tag", options: `{"tag":"other"}`, conflict: "tag"},
		{name: "case difference", options: `{"tag":"Stored"}`, conflict: "tag"},
		{name: "null is not omitted", options: `{"tag":null}`, conflict: "tag"},
		{name: "non-string type", options: `{"type":3}`, conflict: "type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inbound := Inbound{Id: 17, Type: "socks", Tag: "stored", Enable: true}
			if tc.options != "" {
				inbound.Options = json.RawMessage(tc.options)
			}
			runtime, runtimeErr := inbound.MarshalJSON()
			detail, detailErr := inbound.MarshalFull()
			if tc.conflict != "" {
				for _, err := range []error{runtimeErr, detailErr} {
					if err == nil || !strings.Contains(err.Error(), `inbound 17: option "`+tc.conflict+`"`) || strings.Contains(err.Error(), "marker") {
						t.Fatalf("wrong conflict diagnostic: %v", err)
					}
				}
				if runtime != nil || detail != nil {
					t.Fatal("conflicting row produced output")
				}
				return
			}
			if runtimeErr != nil || detailErr != nil {
				t.Fatalf("compatible Options rejected: runtime=%v detail=%v", runtimeErr, detailErr)
			}
			var decoded map[string]interface{}
			if err := json.Unmarshal(runtime, &decoded); err != nil {
				t.Fatal(err)
			}
			for _, result := range []map[string]interface{}{decoded, *detail} {
				if result["type"] != inbound.Type || result["tag"] != inbound.Tag {
					t.Fatalf("fixed fields changed: %v", result)
				}
				if strings.Contains(tc.options, `"sample"`) && result["sample"] != float64(42) {
					t.Fatalf("dynamic field changed: %v", result)
				}
			}
			if decoded["enable"] != nil || (*detail)["enable"] != true || string(inbound.Options) != tc.options {
				t.Fatalf("runtime/detail separation or stored Options changed: %s / %v", runtime, detail)
			}
		})
	}
}

func TestInboundOptionsShapeAndDynamicTypes(t *testing.T) {
	for _, raw := range []string{``, `[]`, `"marker"`, `null {}`, `{"opaque":"marker"} {}`, `{"opaque":"marker",`} {
		inbound := Inbound{Id: 17, Type: "socks", Tag: "stored", Options: json.RawMessage(raw)}
		runtime, runtimeErr := inbound.MarshalJSON()
		detail, detailErr := inbound.MarshalFull()
		if runtime != nil || detail != nil {
			t.Fatal("invalid options produced partial output")
		}
		for _, err := range []error{runtimeErr, detailErr} {
			if err == nil || err.Error() != "inbound 17: invalid options object" {
				t.Fatalf("invalid options leaked input or lacked a diagnostic: %v", err)
			}
		}
	}
	inbound := Inbound{Type: "socks", Tag: "stored", Options: json.RawMessage(`{"large":9007199254740993,"nested":[7,true,null]}`)}
	runtime, err := inbound.MarshalJSON()
	if err != nil || !strings.Contains(string(runtime), `"large":9007199254740993`) {
		t.Fatalf("runtime dynamic number changed: %s, %v", runtime, err)
	}
	detail, err := inbound.MarshalFull()
	if err != nil {
		t.Fatal(err)
	}
	nested, ok := (*detail)["nested"].([]any)
	if !ok || len(nested) != 3 || nested[0] != float64(7) || nested[1] != true || nested[2] != nil {
		t.Fatalf("detail dynamic types changed: %#v", (*detail)["nested"])
	}
}
