package service

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// coreRouteWriteGuard serializes a managed route-shaping legacy write against
// core lifecycle transitions. The caller must hold lifecycleMu from before
// commit through commit or rollback, and must release it before PublishCoreApply
// or StartCore. It is deliberately narrow and package-internal so the online
// API route-write guard can share the same primitive after branch integration.
type coreRouteWriteGuard struct {
	held bool
}

func (g *coreRouteWriteGuard) release() {
	if g == nil || !g.held {
		return
	}
	g.held = false
	lifecycleMu.Unlock()
}

// tryAcquireCoreRouteWriteGuard non-blockingly acquires lifecycleMu and only
// permits a route-shaping write when the actual core instance is not running.
// Maintenance alone is not used as the signal: a stopped core with
// maintenance off (or an uninitialized core) is also stable under this lock,
// while a running core is rejected even if the maintenance flag was toggled.
func tryAcquireCoreRouteWriteGuard() (*coreRouteWriteGuard, error) {
	if !lifecycleMu.TryLock() {
		return nil, common.NewError("managed route change requires core maintenance: core lifecycle is busy; stop the core for maintenance and retry")
	}
	guard := &coreRouteWriteGuard{held: true}
	if corePtr != nil && corePtr.IsRunning() {
		guard.release()
		return nil, common.NewError("managed route change requires core maintenance: stop the core for maintenance before changing managed routing")
	}
	return guard, nil
}

// managedRenamedClientHasBinding reports whether any client whose actual
// stored name changed in this transaction has an exclusive egress binding.
// It uses the already-locked before/after fingerprint maps and only queries
// bindings for real rename candidates, in bounded chunks.
func managedRenamedClientHasBinding(tx *gorm.DB, oldFP, newFP map[uint]clientCoreFingerprint) (bool, error) {
	candidates := make([]uint, 0)
	for id, oldRow := range oldFP {
		newRow, ok := newFP[id]
		if !ok {
			continue
		}
		if oldRow.Name != newRow.Name {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	bindings, err := GetBindingByClientIDs(tx, normalizeUintList(candidates))
	if err != nil {
		return false, err
	}
	return len(bindings) > 0, nil
}

func outboundOptionRawMap(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]json.RawMessage{}, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	return obj, nil
}

func outboundRequestExactOptionsJSON(raw []byte) (json.RawMessage, error) {
	obj, err := outboundOptionRawMap(raw)
	if err != nil {
		return nil, err
	}
	delete(obj, "id")
	delete(obj, "type")
	delete(obj, "tag")
	encoded, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func rawJSONStringEquals(raw json.RawMessage, want string) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil && value == want
}

func rawJSONBool(raw json.RawMessage) (bool, bool) {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

func normalizeOutboundOptionRawMap(obj map[string]json.RawMessage) map[string]json.RawMessage {
	normalized := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		normalized[k] = v
	}
	for _, key := range []string{"username", "password"} {
		if raw, ok := normalized[key]; ok && rawJSONStringEquals(raw, "") {
			delete(normalized, key)
		}
	}
	// Match model.Outbound.MarshalJSON: disabled TLS is omitted from the
	// effective config/reference and is equivalent to absent TLS.
	if tlsRaw, ok := normalized["tls"]; ok {
		if tlsObj, err := outboundOptionRawMap(tlsRaw); err == nil {
			if enabled, ok := rawJSONBool(tlsObj["enabled"]); ok && !enabled {
				delete(normalized, "tls")
			}
		}
	}
	return normalized
}

func rawJSONSemanticEqual(a, b json.RawMessage) (bool, error) {
	at := bytes.TrimSpace(a)
	bt := bytes.TrimSpace(b)
	if len(at) == 0 || len(bt) == 0 {
		return false, fmt.Errorf("empty JSON value")
	}
	if at[0] == '{' || bt[0] == '{' {
		if at[0] != '{' || bt[0] != '{' {
			return false, nil
		}
		am, err := outboundOptionRawMap(at)
		if err != nil {
			return false, err
		}
		bm, err := outboundOptionRawMap(bt)
		if err != nil {
			return false, err
		}
		if len(am) != len(bm) {
			return false, nil
		}
		for k, av := range am {
			bv, ok := bm[k]
			if !ok {
				return false, nil
			}
			eq, err := rawJSONSemanticEqual(av, bv)
			if err != nil || !eq {
				return false, err
			}
		}
		return true, nil
	}
	if at[0] == '[' || bt[0] == '[' {
		if at[0] != '[' || bt[0] != '[' {
			return false, nil
		}
		var as, bs []json.RawMessage
		if err := json.Unmarshal(at, &as); err != nil {
			return false, err
		}
		if err := json.Unmarshal(bt, &bs); err != nil {
			return false, err
		}
		if len(as) != len(bs) {
			return false, nil
		}
		for i := range as {
			eq, err := rawJSONSemanticEqual(as[i], bs[i])
			if err != nil || !eq {
				return false, err
			}
		}
		return true, nil
	}
	parseScalar := func(raw []byte) (interface{}, error) {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var value interface{}
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		return value, nil
	}
	av, err := parseScalar(at)
	if err != nil {
		return false, err
	}
	bv, err := parseScalar(bt)
	if err != nil {
		return false, err
	}
	switch x := av.(type) {
	case nil:
		return bv == nil, nil
	case bool:
		y, ok := bv.(bool)
		return ok && x == y, nil
	case string:
		y, ok := bv.(string)
		return ok && x == y, nil
	case json.Number:
		y, ok := bv.(json.Number)
		return ok && x.String() == y.String(), nil
	default:
		return false, nil
	}
}

func outboundOptionMapsEqual(a, b map[string]json.RawMessage) (bool, error) {
	if len(a) != len(b) {
		return false, nil
	}
	for key, av := range a {
		bv, ok := b[key]
		if !ok {
			return false, nil
		}
		eq, err := rawJSONSemanticEqual(av, bv)
		if err != nil || !eq {
			return false, err
		}
	}
	return true, nil
}

func outboundEffectiveChanged(existing, edited model.Outbound) (bool, error) {
	if existing.Type != edited.Type || existing.Tag != edited.Tag {
		return true, nil
	}
	existingRaw, err := outboundOptionRawMap(existing.Options)
	if err != nil {
		return false, err
	}
	editedRaw, err := outboundOptionRawMap(edited.Options)
	if err != nil {
		return false, err
	}
	equal, err := outboundOptionMapsEqual(
		normalizeOutboundOptionRawMap(existingRaw),
		normalizeOutboundOptionRawMap(editedRaw),
	)
	return !equal, err
}

func outboundOptionsChanged(existingRaw, candidateRaw []byte) (bool, error) {
	existingObj, err := outboundOptionRawMap(existingRaw)
	if err != nil {
		return false, err
	}
	candidateObj, err := outboundOptionRawMap(candidateRaw)
	if err != nil {
		return false, err
	}
	equal, err := outboundOptionMapsEqual(
		normalizeOutboundOptionRawMap(existingObj),
		normalizeOutboundOptionRawMap(candidateObj),
	)
	return !equal, err
}

func boundOutboundIDs(tx *gorm.DB, ids []uint) (map[uint]bool, error) {
	out := make(map[uint]bool)
	if tx == nil || len(ids) == 0 {
		return out, nil
	}
	for _, chunk := range chunkUintIDs(normalizeUintList(ids)) {
		var found []uint
		if err := tx.Model(&model.ClientEgressBinding{}).
			Where("outbound_id IN ?", chunk).
			Pluck("outbound_id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	return out, nil
}
