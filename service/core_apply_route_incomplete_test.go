package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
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

func routeIncompleteFixture(t *testing.T, db *gorm.DB, clientName, outboundTag string, createBinding bool) (*model.Client, *model.Outbound, *model.ClientEgressBinding) {
	t.Helper()
	client := &model.Client{Name: clientName, Enable: true, Config: json.RawMessage(`{"mixed":{"username":"route-user","password":"pw"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	outbound := &model.Outbound{Type: "socks", Tag: outboundTag, Options: json.RawMessage(`{"server":"203.0.113.20","server_port":1080}`)}
	if err := db.Create(outbound).Error; err != nil {
		t.Fatal(err)
	}
	var binding *model.ClientEgressBinding
	if createBinding {
		binding = &model.ClientEgressBinding{ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: 1}
		if err := db.Create(binding).Error; err != nil {
			t.Fatal(err)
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

		// Fault fixture attempt: delete only the target outbound row directly in
		// the isolated DB. Production schema has SQLite delete triggers and PG
		// foreign-key cascades for client_egress_bindings, so this must remove the
		// binding too; no orphan authoritative binding can be produced without
		// bypassing production constraints.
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
		t.Logf("ROUTE_MISSING_RELATION_DB_DEFENSE backend=%s outboundMissing=%t bindingCascadeRemoved=%t orphanInsertRejected=%t identitiesUnchanged=%t",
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
			t.Fatal(err)
		}
		return stripManagedRouteRules(db, config)
	}

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound)
	}{
		{"empty-client-name", func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound) {
			if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Update("name", "").Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"empty-outbound-tag", func(t *testing.T, db *gorm.DB, c *model.Client, o *model.Outbound) {
			if err := db.Model(&model.Outbound{}).Where("id = ?", o.Id).Update("tag", "").Error; err != nil {
				t.Fatal(err)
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
					t.Fatal(err)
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
					t.Fatal(err)
				}
				if bindingCountAfter != bindingCountBefore {
					t.Errorf("%s changed binding count %d->%d", tc.name, bindingCountBefore, bindingCountAfter)
				}
			})
		})
	}

	t.Run("missing-relations-blocked-by-production-constraints", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db := clientPageSetup(t)
			// Missing outbound: direct parent delete must cascade/remove binding,
			// and orphan insert must be rejected by production triggers/FK.
			client, outbound, binding := routeIncompleteFixture(t, db, "missing-outbound-user", "missing-outbound-tag", true)
			if binding == nil {
				t.Fatal("missing-outbound fixture missing binding")
			}
			if err := db.Where("id = ?", outbound.Id).Delete(&model.Outbound{}).Error; err != nil {
				t.Fatal("delete outbound fixture")
			}
			var bindCount int64
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client.Id).Count(&bindCount).Error; err != nil {
				t.Fatal(err)
			}
			if bindCount != 0 {
				t.Fatalf("missing outbound left orphan binding count=%d", bindCount)
			}
			orphanOutErr := db.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: 1}).Error
			var bindCountAfterOut int64
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client.Id).Count(&bindCountAfterOut).Error; err != nil {
				t.Fatal(err)
			}
			if orphanOutErr == nil || bindCountAfterOut != 0 {
				t.Fatalf("orphan binding missing outbound accepted: errNil=%t count=%d", orphanOutErr == nil, bindCountAfterOut)
			}

			// Missing client: direct client delete must cascade/remove binding,
			// and orphan insert must be rejected by production triggers/FK.
			client2, outbound2, binding2 := routeIncompleteFixture(t, db, "missing-client-user", "missing-client-outbound-tag", true)
			if binding2 == nil {
				t.Fatal("missing-client fixture missing binding")
			}
			if err := db.Where("id = ?", client2.Id).Delete(&model.Client{}).Error; err != nil {
				t.Fatal("delete client fixture")
			}
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client2.Id).Count(&bindCount).Error; err != nil {
				t.Fatal(err)
			}
			if bindCount != 0 {
				t.Fatalf("missing client left orphan binding count=%d", bindCount)
			}
			orphanClientErr := db.Create(&model.ClientEgressBinding{ClientId: client2.Id, OutboundId: outbound2.Id, CreatedAt: 1}).Error
			if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", client2.Id).Count(&bindCount).Error; err != nil {
				t.Fatal(err)
			}
			if orphanClientErr == nil || bindCount != 0 {
				t.Fatalf("orphan binding missing client accepted: errNil=%t count=%d", orphanClientErr == nil, bindCount)
			}
			t.Logf("ROUTE_MISSING_RELATION_DEFENSE backend=%s missingOutboundCascade=%t missingOutboundInsertRejected=%t missingClientCascade=%t missingClientInsertRejected=%t",
				db.Dialector.Name(), true, orphanOutErr != nil, true, orphanClientErr != nil)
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
				t.Fatal(err)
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
				t.Fatal(err)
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
				t.Fatal(err)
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
				t.Fatal(err)
			}
			if err := db.Create(&model.Setting{Key: "config", Value: storedBefore}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Outbound{}).Where("id = ?", outbound.Id).Update("tag", "").Error; err != nil {
				t.Fatal(err)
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
