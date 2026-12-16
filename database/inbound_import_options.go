package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func validateStoredInboundOptions(typeValue, tagValue, optionsValue any) error {
	fixedText := func(value any) (*string, bool) {
		if value == nil {
			return nil, true
		}
		text, ok := value.(string)
		return &text, ok
	}
	inboundType, ok := fixedText(typeValue)
	if !ok {
		return errors.New("inbound type column must be text or NULL")
	}
	tag, ok := fixedText(tagValue)
	if !ok {
		return errors.New("inbound tag column must be text or NULL")
	}
	var options []byte
	switch value := optionsValue.(type) {
	case nil:
	case []byte:
		options = value
	case string:
		options = []byte(value)
	default:
		return errors.New("inbound options column must contain JSON or NULL")
	}
	return model.ValidateInboundOptions(inboundType, tag, options)
}

func checkSQLiteImportInboundIdentities(candidate *gorm.DB) error {
	var columns []string
	if err := candidate.Raw(`SELECT name FROM pragma_table_xinfo('inbounds')`).Scan(&columns).Error; err != nil || len(columns) == 0 {
		return errors.New("unable to inspect inbound columns in SQLite import")
	}
	found := make(map[string]bool, len(columns))
	for _, name := range columns {
		found[strings.ToLower(name)] = true
	}
	// Keep preflight compatible for historical uploads that gain a column
	// during migration. No schema lookup error is treated as a missing column.
	if !found["type"] || !found["tag"] || !found["options"] {
		return nil
	}
	readError := errors.New("unable to read inbound identities from SQLite import")
	rows, err := candidate.Raw(`SELECT type, tag, options FROM inbounds`).Rows()
	if err != nil {
		return readError
	}
	defer rows.Close()
	for rows.Next() {
		var inboundType, tag, options any
		if err := rows.Scan(&inboundType, &tag, &options); err != nil {
			return readError
		}
		if err := validateStoredInboundOptions(inboundType, tag, options); err != nil {
			return err
		}
	}
	if rows.Err() != nil {
		return readError
	}
	return nil
}

// Walk the row envelope so repeated columns cannot hide a conflicting value
// before the model receives the Options object. The same decoder is used for
// preview and for the transactional payload reread.
func decodeInboundBackupFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	invalid := errors.New("inbound backup row must be a JSON object")
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, invalid
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, errors.New("inbound backup row contains a duplicate column")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, invalid
		}
		fields[name] = value
	}
	if close, err := dec.Token(); err != nil || close != json.Delim('}') {
		return nil, invalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid
	}
	return fields, nil
}
