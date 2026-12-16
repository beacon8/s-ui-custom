package api

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"

	"github.com/alireza0/s-ui/service"
)

func decodeInboundClientSelection(raw string) (*service.InboundClientSelection, error) {
	invalid := errors.New("invalid clientSelection for inbound creation")
	var wire struct {
		Mode   string          `json:"mode"`
		Groups json.RawMessage `json:"groups"`
		IDs    json.RawMessage `json:"ids"`
	}
	if len(raw) > 2<<20 {
		return nil, invalid
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&wire) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	selection := &service.InboundClientSelection{Mode: wire.Mode}
	switch wire.Mode {
	case "all":
		if wire.Groups != nil || wire.IDs != nil {
			return nil, invalid
		}
	case "group":
		var groups []*string
		if wire.IDs != nil || json.Unmarshal(wire.Groups, &groups) != nil || groups == nil {
			return nil, invalid
		}
		for _, group := range groups {
			if group == nil || strings.ContainsRune(*group, 0) {
				return nil, invalid
			}
			selection.Groups = append(selection.Groups, *group)
		}
	case "client":
		var ids []*uint
		if wire.Groups != nil || json.Unmarshal(wire.IDs, &ids) != nil || ids == nil {
			return nil, invalid
		}
		for _, id := range ids {
			if id == nil || *id == 0 || uint64(*id) > math.MaxInt64 {
				return nil, invalid
			}
			selection.IDs = append(selection.IDs, *id)
		}
	default:
		return nil, invalid
	}
	return selection, nil
}
