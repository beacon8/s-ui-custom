package migration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

const legacyTLSID = 17
const legacyTLSMarker = "legacy-tls.fixture.invalid"
const inlineTLSMarker = "inline-tls.fixture.invalid"

func legacyTLSConfig(t *testing.T, tags ...string) string {
	t.Helper()
	var inbounds []map[string]any
	for _, tag := range tags {
		inbounds = append(inbounds, map[string]any{
			"type": "mixed", "tag": tag,
			"tls": map[string]any{"enabled": true, "server_name": inlineTLSMarker},
		})
	}
	raw, err := json.Marshal(map[string]any{"inbounds": inbounds, "outbounds": []any{}, "experimental": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func seedLegacyTLS(t *testing.T, db *gorm.DB, id int, associations any) {
	t.Helper()
	if err := db.Exec(`INSERT INTO tls(id,name,server,client,inbounds) VALUES (?, 'legacy-fixture', ?, ?, ?)`, id,
		[]byte(`{"enabled":true,"server_name":"`+legacyTLSMarker+`"}`), []byte(`{}`), associations).Error; err != nil {
		t.Fatal(err)
	}
}

func legacyTLSJSON(t *testing.T, tags ...string) []byte {
	t.Helper()
	raw, err := json.Marshal(tags)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertLegacyTLS(t *testing.T, db *gorm.DB, tag string, reuse bool) {
	t.Helper()
	var row model.Inbound
	if err := db.Preload("Tls").Where("tag = ?", tag).First(&row).Error; err != nil || row.Tls == nil || row.TlsId == 0 || row.Tls.Id != row.TlsId {
		t.Fatalf("unable to read the migrated TLS association: TLS ID=%d error=%v", row.TlsId, err)
	}
	var server struct {
		ServerName string `json:"server_name"`
	}
	if json.Unmarshal(row.Tls.Server, &server) != nil {
		t.Fatal("unable to read the synthetic TLS marker")
	}
	if reuse {
		if row.TlsId != legacyTLSID || server.ServerName != legacyTLSMarker {
			t.Fatalf("expected the old TLS row for an exact hit, got ID=%d marker=%q", row.TlsId, server.ServerName)
		}
	} else if row.TlsId == legacyTLSID || server.ServerName != inlineTLSMarker {
		t.Fatalf("expected a new TLS row from inline configuration, got ID=%d marker=%q", row.TlsId, server.ServerName)
	}
}

func TestUpgradeLegacyTLSExactAssociation(t *testing.T) {
	for _, storage := range []string{"text", "blob"} {
		for _, quoted := range []bool{false, true} {
			for _, tc := range []struct {
				name, tag, stored string
				reuse             bool
			}{
				{"exact", "edge-01", "edge-01", true},
				{"underscore is literal", "edge_01", "edge-01", false},
				{"literal underscore matches", "edge_01", "edge_01", true},
				{"percent is literal", "edge%01", "edge-prefix-01", false},
				{"literal percent matches", "edge%01", "edge%01", true},
				{"case differs", "Edge-Cases", "edge-cases", false},
				{"prefix differs", "edge-01", "edge-012", false},
				{"suffix differs", "edge-01", "prefix-edge-01", false},
				{"escaped characters match", `edge"01\x`, `edge"01\x`, true},
				{"escaped replacement rune matches", "edge\uFFFD", "edge\uFFFD", true},
			} {
				t.Run(fmt.Sprintf("%s/quoted=%t/%s", storage, quoted, tc.name), func(t *testing.T) {
					path, db := legacyInboundFixture(t, legacyTLSConfig(t, tc.tag))
					seedLegacyInboundTable(t, db, false)
					if quoted {
						if err := db.Exec(`ALTER TABLE tls DROP COLUMN inbounds`).Error; err != nil {
							t.Fatal(err)
						}
						if err := db.Exec(`ALTER TABLE tls ADD COLUMN "inbounds" BLOB`).Error; err != nil {
							t.Fatal(err)
						}
					}
					list := bytes.ReplaceAll(legacyTLSJSON(t, "unrelated", tc.stored, tc.stored), []byte("\uFFFD"), []byte(`\uFFFD`))
					var association any = list
					if storage == "text" {
						association = string(list)
					}
					seedLegacyTLS(t, db, legacyTLSID, association)
					var actualStorage string
					if err := db.Raw(`SELECT typeof(inbounds) FROM tls WHERE id = ?`, legacyTLSID).Scan(&actualStorage).Error; err != nil || actualStorage != storage {
						t.Fatalf("fixture storage=%q want=%q error=%v", actualStorage, storage, err)
					}
					closeDB(t, db)

					if err := UpgradeSQLitePath(path); err != nil {
						t.Fatal(err)
					}
					db = openLegacyInboundFixture(t, path)
					defer closeDB(t, db)
					assertLegacyTLS(t, db, tc.tag, tc.reuse)
					var count int64
					wantCount := int64(2)
					if tc.reuse {
						wantCount = 1
					}
					if err := db.Model(&model.Tls{}).Count(&count).Error; err != nil || count != wantCount {
						t.Fatalf("TLS rows=%d want=%d error=%v", count, wantCount, err)
					}
					if version, _, err := readSetting(db, "version"); err != nil || version != config.GetVersion() {
						t.Fatalf("version=%q error=%v", version, err)
					}
				})
			}
		}
	}
}

func TestUpgradeLegacyTLSWithoutAssociation(t *testing.T) {
	path, db := legacyInboundFixture(t, legacyTLSConfig(t, "new-first", "new-second"))
	seedLegacyInboundTable(t, db, false)
	seedLegacyTLS(t, db, legacyTLSID, nil)
	seedLegacyTLS(t, db, legacyTLSID+1, "null")
	seedLegacyTLS(t, db, legacyTLSID+2, []byte("[]"))
	closeDB(t, db)
	if err := UpgradeSQLitePath(path); err != nil {
		t.Fatal(err)
	}
	db = openLegacyInboundFixture(t, path)
	defer closeDB(t, db)
	assertLegacyTLS(t, db, "new-first", false)
	assertLegacyTLS(t, db, "new-second", false)
}

func TestUpgradeLegacyTLSWithoutInlineTLS(t *testing.T) {
	path, db := legacyInboundFixture(t, `{"inbounds":[{"tag":"plain","type":"mixed"}],"outbounds":[],"experimental":{}}`)
	seedLegacyInboundTable(t, db, false)
	if err := db.Exec(`ALTER TABLE tls DROP COLUMN inbounds`).Error; err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)
	if err := UpgradeSQLitePath(path); err != nil {
		t.Fatal(err)
	}
	db = openLegacyInboundFixture(t, path)
	defer closeDB(t, db)
	var migrated model.Inbound
	if err := db.Where("tag = ?", "plain").First(&migrated).Error; err != nil || migrated.TlsId != 0 {
		t.Fatalf("inbound without TLS failed to migrate: TLS ID=%d error=%v", migrated.TlsId, err)
	}
}

func TestUpgradeLegacyTLSAssociationErrorsRollBack(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		oldRows       []any
	}{
		{"ambiguous ownership", "multiple legacy TLS rows", []any{`["config-secret-label"]`, []byte(`["config-secret-label"]`)}},
		{"malformed array", "invalid legacy TLS associations", []any{[]byte(`["config-secret-label",`)}},
		{"wrong shape", "invalid legacy TLS associations", []any{`{"tag":"config-secret-label"}`}},
		{"null array entry", "invalid legacy TLS associations", []any{`["config-secret-label",null]`}},
		{"non-string entry", "invalid legacy TLS associations", []any{`["config-secret-label",7]`}},
		{"non-UTF-8 array", "invalid legacy TLS associations", []any{[]byte{'[', '"', 0xff, '"', ']'}}},
		{"unpaired surrogate", "invalid legacy TLS associations", []any{`["config-secret-label\uFFFD\uD800"]`}},
		{"unsupported storage", "invalid legacy TLS associations", []any{123}},
		{"missing column", "querying legacy TLS associations failed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := legacyInboundFixture(t, legacyTLSConfig(t, "config-secret-label"))
			seedLegacyInboundTable(t, db, true)
			for index, associations := range tc.oldRows {
				seedLegacyTLS(t, db, legacyTLSID+index, associations)
			}
			if tc.oldRows == nil {
				if err := db.Exec(`ALTER TABLE tls DROP COLUMN inbounds`).Error; err != nil {
					t.Fatal(err)
				}
			}
			closeDB(t, db)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			err = UpgradeSQLitePath(path)
			if err == nil || !strings.Contains(err.Error(), tc.message) || strings.Contains(err.Error(), "config-secret-label") || strings.Contains(err.Error(), legacyTLSMarker) {
				t.Errorf("upgrade error=%v, want safe %q error", err, tc.message)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("failed migration changed the original database: %v", err)
			}
		})
	}
}
