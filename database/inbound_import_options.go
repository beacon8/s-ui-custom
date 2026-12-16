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
	versioned, err := sqliteImportHasStoredVersion(candidate)
	if err != nil {
		return err
	}
	for _, column := range []string{"type", "tag", "options"} {
		if !found[column] {
			// Only the no-version path can rebuild the early inbound layout.
			if !versioned {
				return nil
			}
			return errors.New("versioned SQLite import is missing required inbound column " + column)
		}
	}
	readError := errors.New("unable to read inbound identities from SQLite import")
	rows, err := candidate.Raw(`SELECT type, tag, typeof(options), options FROM inbounds`).Rows()
	if err != nil {
		return readError
	}
	defer rows.Close()
	for rows.Next() {
		var inboundType, tag any
		var storage string
		// GORM scans the RawMessage model field through the same pointer
		// type. Read the storage class first so a TEXT scan can be diagnosed.
		var raw *json.RawMessage
		scanErr := rows.Scan(&inboundType, &tag, &storage, &raw)
		switch storage {
		case "text":
			return errors.New("inbound options in SQLite TEXT require offline conversion to a valid JSON BLOB")
		case "blob", "null":
			if scanErr != nil {
				return readError
			}
		case "integer", "real":
			return errors.New("inbound options column must contain JSON or NULL")
		default:
			return readError
		}
		var options []byte
		if raw != nil {
			options = *raw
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

// With no version row or an empty version the existing migration attempts
// the early inbound rebuild. Every nonempty recorded version skips it.
func sqliteImportHasStoredVersion(candidate *gorm.DB) (bool, error) {
	invalid := errors.New("unable to read version metadata in SQLite import")
	rows, err := candidate.Raw(`SELECT settings.value FROM settings WHERE settings.key = ? LIMIT 2`, "version").Rows()
	if err != nil {
		return false, invalid
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return false, invalid
		}
		return false, nil
	}
	var value any
	if err := rows.Scan(&value); err != nil {
		return false, invalid
	}
	version, ok := value.(string)
	if !ok || rows.Next() || rows.Err() != nil {
		return false, invalid
	}
	return version != "", nil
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
