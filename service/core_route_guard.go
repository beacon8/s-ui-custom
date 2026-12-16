package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"reflect"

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

func decodeJSONObjectNoPrecision(raw []byte) (map[string]interface{}, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]interface{}{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var value interface{}
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	var extra interface{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("trailing JSON value")
		}
		return nil, err
	}
	obj, ok := value.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("outbound options must be a JSON object")
	}
	return obj, nil
}

func canonicalJSONValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(typed))
		for k, v := range typed {
			out[k] = canonicalJSONValue(v)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(typed))
		for i, v := range typed {
			out[i] = canonicalJSONValue(v)
		}
		return out
	case json.Number:
		if rat, ok := new(big.Rat).SetString(typed.String()); ok {
			// Canonicalize exact numeric value (1, 1.0, 1e0) without routing
			// through float64 and losing large integer precision.
			return json.Number(rat.RatString())
		}
		return typed
	default:
		return value
	}
}

func normalizeCanonicalOutboundOptions(obj map[string]interface{}) map[string]interface{} {
	normalized := canonicalJSONValue(obj).(map[string]interface{})
	for _, key := range []string{"username", "password"} {
		if value, ok := normalized[key].(string); ok && value == "" {
			delete(normalized, key)
		}
	}
	// Match model.Outbound.MarshalJSON: disabled TLS is omitted from the
	// effective config/reference and is equivalent to absent TLS.
	if tls, ok := normalized["tls"].(map[string]interface{}); ok {
		if enabled, ok := tls["enabled"].(bool); ok && !enabled {
			delete(normalized, "tls")
		}
	}
	return normalized
}

func canonicalOutboundOptions(raw []byte) (map[string]interface{}, error) {
	obj, err := decodeJSONObjectNoPrecision(raw)
	if err != nil {
		return nil, err
	}
	return normalizeCanonicalOutboundOptions(obj), nil
}

func outboundEffectiveChanged(existing, edited model.Outbound, rawRequest json.RawMessage) (bool, error) {
	if existing.Type != edited.Type || existing.Tag != edited.Tag {
		return true, nil
	}
	existingOpts, err := canonicalOutboundOptions(existing.Options)
	if err != nil {
		return false, err
	}
	reqObj, err := decodeJSONObjectNoPrecision(rawRequest)
	if err != nil {
		return false, err
	}
	delete(reqObj, "id")
	delete(reqObj, "type")
	delete(reqObj, "tag")
	requestOpts := normalizeCanonicalOutboundOptions(reqObj)
	return !reflect.DeepEqual(existingOpts, requestOpts), nil
}

func outboundOptionsChanged(existingRaw, candidateRaw []byte) (bool, error) {
	existingOpts, err := canonicalOutboundOptions(existingRaw)
	if err != nil {
		return false, err
	}
	candidateOpts, err := canonicalOutboundOptions(candidateRaw)
	if err != nil {
		return false, err
	}
	return !reflect.DeepEqual(existingOpts, candidateOpts), nil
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
