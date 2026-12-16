package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func routeIncompleteSnapshotSafeEqual(a, b routeGuardSnapshot) bool {
	return a.ClientCount == b.ClientCount &&
		reflect.DeepEqual(a.ClientDigests, b.ClientDigests) &&
		reflect.DeepEqual(a.ClientInbounds, b.ClientInbounds) &&
		reflect.DeepEqual(a.Bindings, b.Bindings) &&
		a.BindingCount == b.BindingCount &&
		reflect.DeepEqual(a.OutboundTags, b.OutboundTags) &&
		reflect.DeepEqual(a.OutboundDigests, b.OutboundDigests) &&
		a.SubscriptionGroups == b.SubscriptionGroups &&
		reflect.DeepEqual(a.SubscriptionMember, b.SubscriptionMember) &&
		reflect.DeepEqual(a.Usage, b.Usage) &&
		a.AuditCount == b.AuditCount &&
		a.LastUpdate == b.LastUpdate &&
		a.ApplyVersion == b.ApplyVersion &&
		a.ApplyPending == b.ApplyPending &&
		a.ApplyApplied == b.ApplyApplied &&
		a.ApplyStateHash == b.ApplyStateHash
}

func routeIncompleteErrorSummary(err error) string {
	if err == nil {
		return "error=nil"
	}
	var readErr *storageReadError
	msg := err.Error()
	return fmt.Sprintf("error{len=%d storageRead=%t hasSelect=%t hasJSON=%t hasScheme=%t}",
		len(msg), errors.As(err, &readErr), strings.Contains(strings.ToLower(msg), "select"), strings.Contains(msg, "{") || strings.Contains(msg, "}"), strings.Contains(msg, "://"))
}

func routeIncompleteFatal(t *testing.T, stage string, err error) {
	t.Helper()
	t.Fatalf("stage=%s %s", stage, routeIncompleteErrorSummary(err))
}

func routeIncompleteFixture(t *testing.T, db *gorm.DB, clientName, outboundTag string, createBinding bool) (*model.Client, *model.Outbound, *model.ClientEgressBinding) {
	t.Helper()
	client := &model.Client{Name: clientName, Enable: true, Config: json.RawMessage(`{"mixed":{"username":"route-user","password":"pw"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(client).Error; err != nil {
		routeIncompleteFatal(t, "fixture-create-client", err)
	}
	outbound := &model.Outbound{Type: "socks", Tag: outboundTag, Options: json.RawMessage(`{"server":"203.0.113.20","server_port":1080}`)}
	if err := db.Create(outbound).Error; err != nil {
		routeIncompleteFatal(t, "fixture-create-outbound", err)
	}
	var binding *model.ClientEgressBinding
	if createBinding {
		binding = &model.ClientEgressBinding{ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: 1}
		if err := db.Create(binding).Error; err != nil {
			routeIncompleteFatal(t, "fixture-create-binding", err)
		}
	}
	return client, outbound, binding
}

func TestCoreApplyRouteBindingMissingOutboundFaultBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		db := env.db

		// Normal stopped managed VLESS + Bob cold start uses each exit as authored.
		if err := env.cfg.StopCore(); err != nil {
			t.Fatal("StopCore before normal cold start")
		}
		if corePtr.IsRunning() {
			t.Fatal("core running after StopCore")
		}
		if err := env.cfg.StartCore(); err != nil {
			t.Fatalf("normal cold StartCore failed: %s", routeIncompleteErrorSummary(err))
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		if err := env.cfg.StopCore(); err != nil {
			t.Fatal("StopCore before fault fixture")
		}

		var bindingA model.ClientEgressBinding
		if err := db.Where("client_id = ?", env.clientA.Id).Limit(1).Find(&bindingA).Error; err != nil || bindingA.OutboundId == 0 {
			t.Fatal("client A authoritative binding missing before fixture")
		}
		var outboundA model.Outbound
		if err := db.Where("id = ?", bindingA.OutboundId).Limit(1).Find(&outboundA).Error; err != nil || outboundA.Id == 0 {
			t.Fatal("client A bound outbound missing before fixture")
		}
		identitiesBefore, err := loadClientIdentitiesTx(db)
		if err != nil {
			t.Fatal("load identities before fixture")
		}
		beforeFault := routeGuardSnapshotNow(t)

		// DELETE/INSERT defense evidence only: deleting the outbound row via the
		// production DB cascades away the binding (SQLite delete triggers / PG FK),
		// and orphan INSERT is rejected. This does NOT claim UPDATE re-keying is
		// blocked: direct SQLite UPDATE of binding.outbound_id can create an orphan
		// under the current schema (verified separately in ignored archive logs);
		// that is direct SQL fault injection, not a normal API path.
		if err := db.Where("id = ?", bindingA.OutboundId).Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal("delete fault outbound row")
		}
		bindingCountAfter := int64(0)
		if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", env.clientA.Id).Count(&bindingCountAfter).Error; err != nil {
			t.Fatal("count binding after outbound delete")
		}
		outboundCountAfter := int64(0)
		if err := db.Model(&model.Outbound{}).Where("id = ?", bindingA.OutboundId).Count(&outboundCountAfter).Error; err != nil {
			t.Fatal("count outbound after delete")
		}
		identitiesAfter, err := loadClientIdentitiesTx(db)
		if err != nil {
			t.Fatal("load identities after delete")
		}
		if bindingCountAfter != 0 || outboundCountAfter != 0 {
			t.Fatalf("database constraints failed to prevent orphan binding: bindingCount=%d outboundCount=%d", bindingCountAfter, outboundCountAfter)
		}
		// Direct insertion of an orphan binding must also be rejected by the
		// production triggers/FK; production constraints are not bypassed.
		orphanInsertErr := db.Create(&model.ClientEgressBinding{ClientId: env.clientA.Id, OutboundId: bindingA.OutboundId, CreatedAt: bindingA.CreatedAt}).Error
		bindingCountAfterInsertAttempt := int64(0)
		if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", env.clientA.Id).Count(&bindingCountAfterInsertAttempt).Error; err != nil {
			t.Fatal("count binding after orphan insert attempt")
		}
		if orphanInsertErr == nil || bindingCountAfterInsertAttempt != 0 {
			t.Fatalf("database constraints failed to reject orphan binding insert: errNil=%t bindingCount=%d", orphanInsertErr == nil, bindingCountAfterInsertAttempt)
		}
		t.Logf("ROUTE_MISSING_RELATION_DELETE_INSERT_DEFENSE backend=%s outboundMissing=%t bindingCascadeRemoved=%t orphanInsertRejected=%t identitiesUnchanged=%t",
			db.Dialector.Name(), outboundCountAfter == 0, bindingCountAfter == 0, orphanInsertErr != nil && bindingCountAfterInsertAttempt == 0, reflect.DeepEqual(identitiesBefore, identitiesAfter))

		// Restore exact outbound and binding rows, then normal cold start works.
		if err := db.Create(&outboundA).Error; err != nil {
			t.Fatal("restore fault outbound row")
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: bindingA.ClientId, OutboundId: bindingA.OutboundId, CreatedAt: bindingA.CreatedAt}).Error; err != nil {
			t.Fatal("restore authoritative binding row")
		}
		restoredSnapshot := routeGuardSnapshotNow(t)
		if !routeIncompleteSnapshotSafeEqual(beforeFault, restoredSnapshot) {
			t.Fatalf("restoring fault outbound/binding did not restore exact persisted state: %s", routeIncompleteSnapshotSummary(beforeFault, restoredSnapshot))
		}
		if err := env.cfg.StartCore(); err != nil {
			t.Fatalf("recovery StartCore failed: %s", routeIncompleteErrorSummary(err))
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
	})
}

func routeIncompleteSnapshotSummary(a, b routeGuardSnapshot) string {
	return fmt.Sprintf("clientsEqual=%t bindingsEqual=%t outboundsEqual=%t usageEqual=%t auditEqual=%t stateEqual=%t lastUpdateEqual=%t",
		a.ClientCount == b.ClientCount && reflect.DeepEqual(a.ClientDigests, b.ClientDigests) && reflect.DeepEqual(a.ClientInbounds, b.ClientInbounds),
		reflect.DeepEqual(a.Bindings, b.Bindings) && a.BindingCount == b.BindingCount,
		reflect.DeepEqual(a.OutboundTags, b.OutboundTags) && reflect.DeepEqual(a.OutboundDigests, b.OutboundDigests),
		reflect.DeepEqual(a.Usage, b.Usage),
		a.AuditCount == b.AuditCount,
		a.ApplyVersion == b.ApplyVersion && a.ApplyPending == b.ApplyPending && a.ApplyApplied == b.ApplyApplied && a.ApplyStateHash == b.ApplyStateHash,
		a.LastUpdate == b.LastUpdate)
}

func TestManagedRouteBindingIncompleteAndLiteralRulesBothBackends(t *testing.T) {
	baseRoute := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"domain":["untouched.invalid"],"outbound":"direct"}]}`)
	inject := func(t *testing.T, db *gorm.DB, route json.RawMessage) (json.RawMessage, error) {
		t.Helper()
		return injectManagedRouteRules(db, route)
	}
	strip := func(t *testing.T, db *gorm.DB, route json.RawMessage) (json.RawMessage, error) {
		t.Helper()
		config, err := json.Marshal(map[string]json.RawMessage{"route": route, "log": json.RawMessage(`{"level":"warn"}`)})
		if err != nil {
			routeIncompleteFatal(t, "strip-config-encode", err)
		}
		return stripManagedRouteRules(db, config)
	}

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound)
	}{
		{"empty-client-name", func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound) {
			if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Update("name", "").Error; err != nil {
				routeIncompleteFatal(t, "empty-client-name-update", err)
			}
		}},
		{"empty-outbound-tag", func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound) {
			if err := db.Model(&model.Outbound{}).Where("id = ?", o.Id).Update("tag", "").Error; err != nil {
				routeIncompleteFatal(t, "empty-outbound-tag-update", err)
			}
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := clientPageSetup(t)
				client, outbound, binding := routeIncompleteFixture(t, db, "incomplete-client-name-sentinel", "incomplete-outbound-tag-sentinel", true)
				if binding == nil || binding.ClientId == 0 {
					t.Fatal("binding fixture missing")
				}
				tc.mutate(t, db, client, outbound)
				bindingCountBefore := int64(0)
				if err := db.Model(&model.ClientEgressBinding{}).Count(&bindingCountBefore).Error; err != nil {
					routeIncompleteFatal(t, "binding-count-before", err)
				}
				injected, injectErr := inject(t, db, baseRoute)
				if injectErr == nil {
					t.Errorf("%s injectManagedRouteRules succeeded: bytes=%d", tc.name, len(injected))
				}
				stripped, stripErr := strip(t, db, baseRoute)
				if stripErr == nil {
					t.Errorf("%s stripManagedRouteRules succeeded: bytes=%d", tc.name, len(stripped))
				}
				for label, err := range map[string]error{"inject": injectErr, "strip": stripErr} {
					if err == nil {
						continue
					}
					var readErr *storageReadError
					if errors.As(err, &readErr) {
						t.Errorf("%s %s relationship/content error misreported as storage read error", tc.name, label)
					}
					msg := err.Error()
					if strings.Contains(msg, "incomplete-client-name-sentinel") || strings.Contains(msg, "incomplete-outbound-tag-sentinel") || strings.Contains(msg, "SELECT") || strings.Contains(msg, "{") || strings.Contains(msg, "://") {
						t.Errorf("%s %s error leaked raw detail: %s", tc.name, label, routeIncompleteErrorSummary(err))
					}
					t.Logf("ROUTE_INCOMPLETE_REJECT backend=%s case=%s op=%s storageRead=%t", db.Dialector.Name(), tc.name, label, errors.As(err, &readErr))
				}
				bindingCountAfter := int64(0)
				if err := db.Model(&model.ClientEgressBinding{}).Count(&bindingCountAfter).Error; err != nil {
					routeIncompleteFatal(t, "binding-count-after", err)
				}
				if bindingCountAfter != bindingCountBefore {
					t.Errorf("%s changed binding count %d->%d", tc.name, bindingCountBefore, bindingCountAfter)
				}
			})
		})
	}

	t.Run("missing-relations-delete-insert-blocked", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db := clientPageSetup(t)
			// DELETE/INSERT defense only: direct parent delete cascades the binding
			// and orphan insert is rejected by production triggers/FK; UPDATE
			// re-keying is a separate direct-SQL gap covered by archive evidence.
			client, outbound, binding := routeIncompleteFixture(t, db, "missing-outbound-user", "missing-outbound-tag", true)
			if binding == nil {
				t.Fatal("missing-outbound fixture missing binding")
			}
			if err := db.Where("id = ?", outbound.Id).Delete(&model.Outbound{}).Error; err != nil {
				t.Fatal("delete outbound fixture")
			}
			var bindCount int64
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client.Id).Count(&bindCount).Error; err != nil {
				routeIncompleteFatal(t, "missing-outbound-bind-count", err)
			}
			if bindCount != 0 {
				t.Fatalf("missing outbound left orphan binding count=%d", bindCount)
			}
			orphanOutErr := db.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: 1}).Error
			var bindCountAfterOut int64
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client.Id).Count(&bindCountAfterOut).Error; err != nil {
				routeIncompleteFatal(t, "missing-outbound-bind-count-after", err)
			}
			if orphanOutErr == nil || bindCountAfterOut != 0 {
				t.Fatalf("orphan binding missing outbound accepted: errNil=%t count=%d", orphanOutErr == nil, bindCountAfterOut)
			}

			// Missing client: direct client delete cascades the binding and orphan
			// insert is rejected; this does not assert UPDATE re-keying is blocked.
			client2, outbound2, binding2 := routeIncompleteFixture(t, db, "missing-client-user", "missing-client-outbound-tag", true)
			if binding2 == nil {
				t.Fatal("missing-client fixture missing binding")
			}
			if err := db.Where("id = ?", client2.Id).Delete(&model.Client{}).Error; err != nil {
				t.Fatal("delete client fixture")
			}
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client2.Id).Count(&bindCount).Error; err != nil {
				routeIncompleteFatal(t, "missing-client-bind-count", err)
			}
			if bindCount != 0 {
				t.Fatalf("missing client left orphan binding count=%d", bindCount)
			}
			orphanClientErr := db.Create(&model.ClientEgressBinding{ClientId: client2.Id, OutboundId: outbound2.Id, CreatedAt: 1}).Error
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client2.Id).Count(&bindCount).Error; err != nil {
				routeIncompleteFatal(t, "missing-client-bind-count-after", err)
			}
			if orphanClientErr == nil || bindCount != 0 {
				t.Fatalf("orphan binding missing client accepted: errNil=%t count=%d", orphanClientErr == nil, bindCount)
			}
			pgFkChecked := db.Dialector.Name() == "postgres"
			fkUpdateRejected := false
			if pgFkChecked {
				client3, _, binding3 := routeIncompleteFixture(t, db, "missing-update-pg-user", "missing-update-pg-tag", true)
				if binding3 == nil {
					t.Fatal("pg update fixture missing binding")
				}
				var maxOut, maxClient uint
				if err := db.Model(&model.Outbound{}).Select("COALESCE(MAX(id),0)").Scan(&maxOut).Error; err != nil {
					routeIncompleteFatal(t, "pg-max-outbound", err)
				}
				if err := db.Model(&model.Client{}).Select("COALESCE(MAX(id),0)").Scan(&maxClient).Error; err != nil {
					routeIncompleteFatal(t, "pg-max-client", err)
				}
				outErr := db.Exec("UPDATE client_egress_bindings SET outbound_id = ? WHERE client_id = ?", maxOut+1000, client3.Id).Error
				clientErr := db.Exec("UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", maxClient+1000, client3.Id).Error
				var after model.ClientEgressBinding
				_ = db.Where("client_id = ?", client3.Id).Limit(1).Find(&after).Error
				unchanged := after.ClientId == binding3.ClientId && after.OutboundId == binding3.OutboundId
				fkUpdateRejected = outErr != nil && clientErr != nil && unchanged
				if !fkUpdateRejected {
					t.Errorf("PG FK accepted orphan UPDATE: outRejected=%t clientRejected=%t unchanged=%t", outErr != nil, clientErr != nil, unchanged)
				}
			}
			t.Logf("ROUTE_MISSING_RELATION_DELETE_INSERT_DEFENSE backend=%s missingOutboundCascade=%t missingOutboundInsertRejected=%t missingClientCascade=%t missingClientInsertRejected=%t pgFkChecked=%t pgFkUpdateRejected=%t",
				db.Dialector.Name(), true, orphanOutErr != nil, true, orphanClientErr != nil, pgFkChecked, fkUpdateRejected)
		})
	})

	t.Run("valid-whitespace-literal-and-adjacent-manual-rules", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db := clientPageSetup(t)
			_, _, binding := routeIncompleteFixture(t, db, "pad-literal-user", " exit-pad ", true)
			if binding == nil {
				t.Fatal("whitespace binding fixture missing")
			}
			route := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"action":"hijack-dns"},{"domain":["adjacent.invalid"],"outbound":"direct"},{"auth_user":["manual-user"],"action":"route","outbound":"direct"}]}`)
			injected, err := inject(t, db, route)
			if err != nil {
				t.Fatalf("valid whitespace literal inject failed: %s", routeIncompleteErrorSummary(err))
			}
			var injectedObj struct {
				Rules []map[string]interface{} `json:"rules"`
			}
			if err := json.Unmarshal(injected, &injectedObj); err != nil {
				routeIncompleteFatal(t, "literal-json-decode-in", err)
			}
			if len(injectedObj.Rules) != 5 {
				t.Fatalf("injected rules count=%d want 5 (2 leading + 1 managed + 2 manual)", len(injectedObj.Rules))
			}
			managed := injectedObj.Rules[2]
			users, _ := managed["auth_user"].([]interface{})
			if len(users) != 1 || users[0] != "pad-literal-user" || managed["action"] != "route" || managed["outbound"] != " exit-pad " {
				t.Fatal("whitespace literal managed rule not generated literally at adjacent position")
			}
			if injectedObj.Rules[3]["domain"] == nil || injectedObj.Rules[4]["auth_user"] == nil {
				t.Fatal("adjacent manual rules were not preserved after generated rule")
			}
			stripped, err := strip(t, db, injected)
			if err != nil {
				t.Fatalf("valid whitespace literal strip failed: %s", routeIncompleteErrorSummary(err))
			}
			var strippedObj struct {
				Route struct {
					Rules []map[string]interface{} `json:"rules"`
				} `json:"route"`
				Log json.RawMessage `json:"log"`
			}
			if err := json.Unmarshal(stripped, &strippedObj); err != nil {
				routeIncompleteFatal(t, "literal-json-decode-out", err)
			}
			if len(strippedObj.Route.Rules) != 4 {
				t.Fatalf("stripped rules count=%d want 4", len(strippedObj.Route.Rules))
			}
			for _, rule := range strippedObj.Route.Rules {
				if rule["outbound"] == " exit-pad " {
					t.Fatal("stripped route still contains managed whitespace literal rule")
				}
			}
			if strippedObj.Route.Rules[2]["domain"] == nil || strippedObj.Route.Rules[3]["auth_user"] == nil {
				t.Fatal("strip did not preserve adjacent manual rules")
			}
			if len(strippedObj.Log) == 0 {
				t.Fatal("strip dropped unrelated top-level config content")
			}
			t.Logf("ROUTE_LITERAL_CONTROL backend=%s generatedLiteral=%t adjacentManualPreserved=true", db.Dialector.Name(), true)
		})
	})

	t.Run("query-failure-stays-storage-read-error", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db := clientPageSetup(t)
			_, _, binding := routeIncompleteFixture(t, db, "query-fault-user", "query-fault-out", true)
			if binding == nil {
				t.Fatal("query fault binding missing")
			}
			sentinel := errors.New("route-binding-query-sentinel")
			name := fmt.Sprintf("test:route_incomplete_query_fault_%d", time.Now().UnixNano())
			if err := db.Callback().Row().Before("gorm:row").Register(name, func(tx *gorm.DB) {
				if tx.Statement == nil {
					return
				}
				table := tx.Statement.Table
				if table == "" && tx.Statement.Schema != nil {
					table = tx.Statement.Schema.Table
				}
				if table == "client_egress_bindings" {
					_ = tx.AddError(sentinel)
				}
			}); err != nil {
				routeIncompleteFatal(t, "row-fault-register", err)
			}
			t.Cleanup(func() { _ = db.Callback().Row().Remove(name) })
			_, injectErr := inject(t, db, baseRoute)
			var readErr *storageReadError
			if injectErr == nil || !errors.As(injectErr, &readErr) || !errors.Is(injectErr, sentinel) {
				_ = db.Callback().Row().Remove(name)
				t.Fatalf("query failure did not stay storage read error: %s", routeIncompleteErrorSummary(injectErr))
			}
			_, stripErr := strip(t, db, baseRoute)
			var stripReadErr *storageReadError
			if stripErr == nil || !errors.As(stripErr, &stripReadErr) || !errors.Is(stripErr, sentinel) {
				_ = db.Callback().Row().Remove(name)
				t.Fatalf("strip query failure did not stay storage read error: %s", routeIncompleteErrorSummary(stripErr))
			}
			t.Logf("ROUTE_QUERY_FAILURE_STORAGE backend=%s injectStorage=%t stripStorage=%t", db.Dialector.Name(), errors.As(injectErr, &readErr), errors.As(stripErr, &stripReadErr))
		})
	})

	t.Run("config-save-incomplete-binding-keeps-manual-rules", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db := clientPageSetup(t)
			_, outbound, binding := routeIncompleteFixture(t, db, "config-save-client", "config-save-out", true)
			if binding == nil {
				t.Fatal("config save binding fixture missing")
			}
			storedBefore := `{"log":{"level":"warn"},"route":{"final":"direct","rules":[{"action":"sniff"},{"domain":["manual.invalid"],"outbound":"direct"}]}}`
			if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
				routeIncompleteFatal(t, "config-fixture-delete", err)
			}
			if err := db.Create(&model.Setting{Key: "config", Value: storedBefore}).Error; err != nil {
				routeIncompleteFatal(t, "config-fixture-create", err)
			}
			if err := db.Model(&model.Outbound{}).Where("id = ?", outbound.Id).Update("tag", "").Error; err != nil {
				routeIncompleteFatal(t, "config-fixture-tag", err)
			}
			payload := json.RawMessage(`{"log":{"level":"warn"},"route":{"final":"direct","rules":[{"action":"sniff"},{"domain":["manual.invalid"],"outbound":"direct"}]}}`)
			_, saveErr := (&ConfigService{}).Save("config", "edit", payload, "", "admin", "panel.example")
			if saveErr == nil {
				t.Fatal("ConfigService.Save accepted incomplete managed binding")
			}
			var readErr *storageReadError
			if errors.As(saveErr, &readErr) {
				t.Errorf("ConfigService.Save incomplete binding misreported as storage read error")
			}
			msg := saveErr.Error()
			if strings.Contains(msg, "config-save-client") || strings.Contains(msg, "config-save-out") || strings.Contains(msg, "SELECT") || strings.Contains(msg, "{") {
				t.Errorf("ConfigService.Save incomplete binding error leaked raw detail: %s", routeIncompleteErrorSummary(saveErr))
			}
			var stored model.Setting
			if err := db.Where("key = ?", "config").Limit(1).Find(&stored).Error; err != nil || stored.Value != storedBefore {
				t.Fatal("ConfigService.Save changed stored manual route content on incomplete binding")
			}
			var bindingCount int64
			if err := db.Model(&model.ClientEgressBinding{}).Count(&bindingCount).Error; err != nil || bindingCount != 1 {
				t.Fatalf("ConfigService.Save changed authoritative binding count=%d errPresent=%t", bindingCount, err != nil)
			}
			t.Logf("ROUTE_CONFIG_SAVE_REJECT backend=%s storedConfigUnchanged=true bindingCount=%d", db.Dialector.Name(), bindingCount)
		})
	})
}

func TestCoreApplyRouteIncompleteNullAndEmptyFieldsRealStartBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		env := routeGuardSetup(t)
		db := env.db
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		if err := env.cfg.StopCore(); err != nil {
			t.Fatal("stop core before null/empty field regression")
		}
		// Baseline real cold start with intact managed A/B + Bob data plane.
		if err := env.cfg.StartCore(); err != nil {
			t.Fatalf("baseline cold StartCore failed: %s", routeIncompleteErrorSummary(err))
		}
		routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
		if err := env.cfg.StopCore(); err != nil {
			t.Fatal("stop core before null/empty field cases")
		}
		var bindingA model.ClientEgressBinding
		if err := db.Where("client_id = ?", env.clientA.Id).Limit(1).Find(&bindingA).Error; err != nil || bindingA.OutboundId == 0 {
			t.Fatal("binding A missing for null/empty field cases")
		}
		var outboundA model.Outbound
		if err := db.Where("id = ?", bindingA.OutboundId).Limit(1).Find(&outboundA).Error; err != nil || outboundA.Id == 0 {
			t.Fatal("outbound A missing for null/empty field cases")
		}
		readClientName := func() sql.NullString {
			t.Helper()
			var val sql.NullString
			if err := db.Table("clients").Select("name").Where("id = ?", env.clientA.Id).Row().Scan(&val); err != nil {
				routeIncompleteFatal(t, "read-client-name", err)
			}
			return val
		}
		readOutboundTag := func() sql.NullString {
			t.Helper()
			var val sql.NullString
			if err := db.Table("outbounds").Select("tag").Where("id = ?", bindingA.OutboundId).Row().Scan(&val); err != nil {
				routeIncompleteFatal(t, "read-outbound-tag", err)
			}
			return val
		}
		readConfig := func() string {
			t.Helper()
			var row model.Setting
			if err := db.Where("key = ?", "config").Limit(1).Find(&row).Error; err != nil {
				routeIncompleteFatal(t, "read-config", err)
			}
			return row.Value
		}
		readBinding := func() model.ClientEgressBinding {
			t.Helper()
			var row model.ClientEgressBinding
			if err := db.Where("client_id = ?", env.clientA.Id).Limit(1).Find(&row).Error; err != nil {
				routeIncompleteFatal(t, "read-binding", err)
			}
			return row
		}
		sameBinding := func(a, b model.ClientEgressBinding) bool {
			return a.ClientId == b.ClientId && a.OutboundId == b.OutboundId && a.CreatedAt == b.CreatedAt
		}
		cases := []struct {
			name       string
			mutate     func() error
			restore    func() error
			wantNull   bool
			wantEmpty  bool
			checkValue func() sql.NullString
		}{
			{
				name: "null-client-name",
				mutate: func() error {
					return db.Exec("UPDATE clients SET name = NULL WHERE id = ?", env.clientA.Id).Error
				},
				restore: func() error {
					return db.Exec("UPDATE clients SET name = ? WHERE id = ?", env.clientA.Name, env.clientA.Id).Error
				},
				wantNull: true, checkValue: readClientName,
			},
			{
				name: "empty-client-name",
				mutate: func() error {
					return db.Exec("UPDATE clients SET name = ? WHERE id = ?", "", env.clientA.Id).Error
				},
				restore: func() error {
					return db.Exec("UPDATE clients SET name = ? WHERE id = ?", env.clientA.Name, env.clientA.Id).Error
				},
				wantEmpty: true, checkValue: readClientName,
			},
			{
				name: "null-outbound-tag",
				mutate: func() error {
					return db.Exec("UPDATE outbounds SET tag = NULL WHERE id = ?", bindingA.OutboundId).Error
				},
				restore: func() error {
					return db.Exec("UPDATE outbounds SET tag = ? WHERE id = ?", outboundA.Tag, bindingA.OutboundId).Error
				},
				wantNull: true, checkValue: readOutboundTag,
			},
			{
				name: "empty-outbound-tag",
				mutate: func() error {
					return db.Exec("UPDATE outbounds SET tag = ? WHERE id = ?", "", bindingA.OutboundId).Error
				},
				restore: func() error {
					return db.Exec("UPDATE outbounds SET tag = ? WHERE id = ?", outboundA.Tag, bindingA.OutboundId).Error
				},
				wantEmpty: true, checkValue: readOutboundTag,
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				if corePtr.IsRunning() {
					t.Fatal("core running before field mutation")
				}
				boxBefore := corePtr.GetInstance()
				beforeSnap := routeGuardSnapshotNow(t)
				beforeIdentities, err := loadClientIdentitiesTx(db)
				if err != nil {
					routeIncompleteFatal(t, "load-identities-before", err)
				}
				beforeConfig := readConfig()
				beforeBinding := readBinding()
				if err := tc.mutate(); err != nil {
					routeIncompleteFatal(t, tc.name+"-mutate", err)
				}
				val := tc.checkValue()
				valueStateOK := (!tc.wantNull || !val.Valid) && (!tc.wantEmpty || (val.Valid && val.String == ""))
				bindingAfterMutation := readBinding()
				if !sameBinding(beforeBinding, bindingAfterMutation) {
					t.Fatalf("%s changed binding identity/outbound row relationship", tc.name)
				}
				faultSnap := routeGuardSnapshotNow(t)
				faultIdentities, err := loadClientIdentitiesTx(db)
				if err != nil {
					routeIncompleteFatal(t, tc.name+"-load-identities", err)
				}
				_, getErr := (&ConfigService{}).GetConfig("")
				startErr := env.cfg.StartCore()
				runningAfter := corePtr.IsRunning()
				boxAfter := corePtr.GetInstance()
				afterOpsSnap := routeGuardSnapshotNow(t)
				afterOpsIdentities, err := loadClientIdentitiesTx(db)
				if err != nil {
					routeIncompleteFatal(t, tc.name+"-load-identities-after", err)
				}
				configAfterOps := readConfig()
				bindingAfterOps := readBinding()
				getMsg := ""
				if getErr != nil {
					getMsg = strings.TrimSpace(getErr.Error())
				}
				startMsg := ""
				if startErr != nil {
					startMsg = strings.TrimSpace(startErr.Error())
				}
				const fixedContent = "managed route bindings reference incomplete client or outbound data"
				getSafe := getErr != nil && !errors.As(getErr, new(*storageReadError)) && getMsg == fixedContent && !strings.Contains(getMsg, env.clientA.Name) && !strings.Contains(getMsg, env.clientA.UUID) && !strings.Contains(getMsg, outboundA.Tag)
				startSafe := startErr != nil && !errors.As(startErr, new(*storageReadError)) && startMsg == fixedContent && !strings.Contains(startMsg, env.clientA.Name) && !strings.Contains(startMsg, env.clientA.UUID) && !strings.Contains(startMsg, outboundA.Tag)
				noStateAdvance := beforeSnap.ApplyVersion == faultSnap.ApplyVersion && beforeSnap.ApplyApplied == faultSnap.ApplyApplied && beforeSnap.ApplyPending == faultSnap.ApplyPending &&
					faultSnap.ApplyVersion == afterOpsSnap.ApplyVersion && faultSnap.ApplyApplied == afterOpsSnap.ApplyApplied && faultSnap.ApplyPending == afterOpsSnap.ApplyPending &&
					faultSnap.ApplyStateHash == afterOpsSnap.ApplyStateHash
				dbStableAfterFailure := routeIncompleteSnapshotSafeEqual(faultSnap, afterOpsSnap) &&
					reflect.DeepEqual(faultIdentities, afterOpsIdentities) && readConfig() == configAfterOps && sameBinding(bindingAfterMutation, bindingAfterOps)
				t.Logf("ROUTE_REAL_FIELD_REJECT backend=%s case=%s valueStateOK=%t bindingPreserved=%t getConfigRejected=%t startRejected=%t getSafe=%t startSafe=%t coreStopped=%t boxUnchanged=%t noStateAdvance=%t dbStable=%t configUnchanged=%t identitiesStable=%t",
					db.Dialector.Name(), tc.name, valueStateOK, sameBinding(beforeBinding, bindingAfterMutation), getErr != nil, startErr != nil, getSafe, startSafe,
					!runningAfter, boxAfter == boxBefore, noStateAdvance, dbStableAfterFailure, readConfig() == beforeConfig, reflect.DeepEqual(faultIdentities, afterOpsIdentities))
				if !valueStateOK {
					t.Errorf("%s mutation did not establish expected NULL/empty field", tc.name)
				}
				if getErr == nil || startErr == nil || runningAfter || boxAfter != boxBefore {
					t.Errorf("%s real GetConfig/StartCore accepted incomplete binding: getOk=%t startOk=%t running=%t boxChanged=%t", tc.name, getErr == nil, startErr == nil, runningAfter, boxAfter != boxBefore)
				}
				if !getSafe || !startSafe {
					t.Errorf("%s error classification/safety mismatch: getSafe=%t startSafe=%t", tc.name, getSafe, startSafe)
				}
				if !noStateAdvance || !dbStableAfterFailure || readConfig() != beforeConfig || !reflect.DeepEqual(faultIdentities, afterOpsIdentities) {
					t.Errorf("%s failure mutated persisted config/binding/identity/state", tc.name)
				}
				if err := tc.restore(); err != nil {
					routeIncompleteFatal(t, tc.name+"-restore", err)
				}
				restoredVal := tc.checkValue()
				if !restoredVal.Valid || restoredVal.String == "" {
					t.Fatalf("%s restore did not restore non-empty literal field", tc.name)
				}
				restoredBinding := readBinding()
				restoredSnap := routeGuardSnapshotNow(t)
				restoredIdentities, err := loadClientIdentitiesTx(db)
				if err != nil {
					routeIncompleteFatal(t, tc.name+"-load-identities-restored", err)
				}
				restoreExact := routeIncompleteSnapshotSafeEqual(beforeSnap, restoredSnap) && reflect.DeepEqual(beforeIdentities, restoredIdentities) && sameBinding(beforeBinding, restoredBinding) && readConfig() == beforeConfig
				if !restoreExact {
					t.Errorf("%s restore did not recover exact config/binding/identity/state snapshot", tc.name)
				}
				if err := env.cfg.StartCore(); err != nil {
					t.Fatalf("%s recovery StartCore failed: %s", tc.name, routeIncompleteErrorSummary(err))
				}
				routeGuardAssertExits(t, env, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
				t.Logf("ROUTE_REAL_FIELD_RECOVERY backend=%s case=%s restoreExact=%t recoveredExits=true", db.Dialector.Name(), tc.name, restoreExact)
				if err := env.cfg.StopCore(); err != nil {
					t.Fatal("stop core after recovery case")
				}
			})
		}
	})
}

func TestManagedRouteBindingHistoricalFixtureMissingSides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "historical-route-bindings.db")
	db, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=10000"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		routeIncompleteFatal(t, "historical-open", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	} else {
		routeIncompleteFatal(t, "historical-pool", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		routeIncompleteFatal(t, "historical-chmod", err)
	}
	for _, stmt := range []string{
		"CREATE TABLE clients (id integer primary key, name text)",
		"CREATE TABLE outbounds (id integer primary key, tag text)",
		"CREATE TABLE client_egress_bindings (client_id integer primary key, outbound_id integer not null, created_at integer default 0)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			routeIncompleteFatal(t, "historical-schema", err)
		}
	}
	if err := db.Exec("INSERT INTO clients (id, name) VALUES (1, 'left-client'), (2, 'right-client')").Error; err != nil {
		routeIncompleteFatal(t, "historical-clients", err)
	}
	if err := db.Exec("INSERT INTO outbounds (id, tag) VALUES (1, 'left-out'), (2, ' right-out ')").Error; err != nil {
		routeIncompleteFatal(t, "historical-outbounds", err)
	}
	baseRoute := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"}]}`)
	configRaw, err := json.Marshal(map[string]json.RawMessage{"route": baseRoute})
	if err != nil {
		routeIncompleteFatal(t, "historical-config-marshal", err)
	}
	const fixedContent = "managed route bindings reference incomplete client or outbound data"
	for _, tc := range []struct {
		name       string
		bindingSQL string
	}{
		{"missing-right-outbound", "INSERT INTO client_egress_bindings (client_id, outbound_id) VALUES (2, 999)"},
		{"missing-left-client", "INSERT INTO client_egress_bindings (client_id, outbound_id) VALUES (999, 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Exec("DELETE FROM client_egress_bindings").Error; err != nil {
				routeIncompleteFatal(t, "historical-clear-binding", err)
			}
			if err := db.Exec(tc.bindingSQL).Error; err != nil {
				routeIncompleteFatal(t, "historical-insert-binding", err)
			}
			rows, loadErr := loadBindingRules(db)
			injected, injectErr := injectManagedRouteRules(db, baseRoute)
			stripped, stripErr := stripManagedRouteRules(db, configRaw)
			checkErr := func(label string, err error) bool {
				if err == nil {
					return false
				}
				var readErr *storageReadError
				if errors.As(err, &readErr) {
					return false
				}
				msg := strings.TrimSpace(err.Error())
				return msg == fixedContent && !strings.Contains(msg, "left-client") && !strings.Contains(msg, "right-client") && !strings.Contains(msg, "left-out") && !strings.Contains(msg, " right-out ") && !strings.Contains(msg, "SELECT") && !strings.Contains(msg, "{")
			}
			loadSafe := loadErr != nil && len(rows) == 0 && checkErr("load", loadErr)
			injectSafe := injectErr != nil && len(injected) == 0 && checkErr("inject", injectErr)
			stripSafe := stripErr != nil && len(stripped) == 0 && checkErr("strip", stripErr)
			t.Logf("ROUTE_HISTORICAL_MISSING_SIDE case=%s loadSafe=%t injectSafe=%t stripSafe=%t", tc.name, loadSafe, injectSafe, stripSafe)
			if !loadSafe || !injectSafe || !stripSafe {
				t.Errorf("%s historical fixture did not fail closed as fixed safe content error: load=%t inject=%t strip=%t", tc.name, loadSafe, injectSafe, stripSafe)
			}
		})
	}
	t.Run("valid-literal-preserved", func(t *testing.T) {
		if err := db.Exec("DELETE FROM client_egress_bindings").Error; err != nil {
			routeIncompleteFatal(t, "historical-clear-valid", err)
		}
		if err := db.Exec("INSERT INTO client_egress_bindings (client_id, outbound_id) VALUES (2, 2), (1, 1)").Error; err != nil {
			routeIncompleteFatal(t, "historical-insert-valid", err)
		}
		rows, err := loadBindingRules(db)
		if err != nil {
			routeIncompleteFatal(t, "historical-load-valid", err)
		}
		if len(rows) != 2 || rows[0].ClientName != "left-client" || rows[0].OutboundTag != "left-out" || rows[1].ClientName != "right-client" || rows[1].OutboundTag != " right-out " {
			t.Fatalf("historical valid literal/order mismatch rows=%d", len(rows))
		}
		t.Logf("ROUTE_HISTORICAL_VALID_ROWS rows=%d orderPreserved=true literalWhitespacePreserved=true", len(rows))
	})
}
