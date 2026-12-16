package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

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

func decodeOutboundOptionsObject(raw []byte) (map[string]interface{}, error) {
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

func normalizeDecodedOutboundOptions(obj map[string]interface{}, outboundType string) map[string]interface{} {
	kind := strings.ToLower(strings.TrimSpace(outboundType))
	// Empty username/password are the existing "no auth" spelling only for
	// SOCKS/HTTP forms (ReplaceServers has this contract); other outbound
	// protocols keep empty string auth fields meaningful.
	if kind == "socks" || kind == "http" {
		for _, key := range []string{"username", "password"} {
			if value, ok := obj[key].(string); ok && value == "" {
				delete(obj, key)
			}
		}
	}
	// Mirror model.Outbound.MarshalJSON's TLS normalization exactly: an object
	// or JSON null tls value is dropped from the effective config unless
	// enabled is literally boolean true. Disabled/incomplete TLS metadata is
	// still preserved in the stored raw options, just not effective config.
	if tlsValue, ok := obj["tls"]; ok {
		switch tls := tlsValue.(type) {
		case nil:
			delete(obj, "tls")
		case map[string]interface{}:
			enabled, ok := tls["enabled"].(bool)
			if !ok || !enabled {
				delete(obj, "tls")
			}
		}
	}
	return obj
}

func outboundEffectiveChanged(existing, edited model.Outbound) (bool, error) {
	if existing.Type != edited.Type || existing.Tag != edited.Tag {
		return true, nil
	}
	existingObj, err := decodeOutboundOptionsObject(existing.Options)
	if err != nil {
		return false, err
	}
	editedObj, err := decodeOutboundOptionsObject(edited.Options)
	if err != nil {
		return false, err
	}
	normalizeDecodedOutboundOptions(existingObj, existing.Type)
	normalizeDecodedOutboundOptions(editedObj, edited.Type)
	return !reflect.DeepEqual(existingObj, editedObj), nil
}

func outboundOptionsChanged(existingRaw, candidateRaw []byte, outboundType string) (bool, error) {
	existingObj, err := decodeOutboundOptionsObject(existingRaw)
	if err != nil {
		return false, err
	}
	candidateObj, err := decodeOutboundOptionsObject(candidateRaw)
	if err != nil {
		return false, err
	}
	normalizeDecodedOutboundOptions(existingObj, outboundType)
	normalizeDecodedOutboundOptions(candidateObj, outboundType)
	return !reflect.DeepEqual(existingObj, candidateObj), nil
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
