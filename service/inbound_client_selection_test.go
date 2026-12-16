package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestInboundSelectionPostgresWaitsForClientChanges(t *testing.T) {
	for _, mode := range []string{"group", "client"} {
		t.Run(mode, func(t *testing.T) {
			withClientTxnPGDB(t, func(t *testing.T, db *gorm.DB) {
				clients := []model.Client{{Name: "keep", Group: "z"}, {Name: "moving", Group: "a"}, {Name: "deleting", Group: "a"}}
				if err := db.Create(&clients).Error; err != nil {
					t.Fatal(err)
				}
				inbounds := []model.Inbound{{Tag: "old-inbound"}, {Tag: "new-inbound"}}
				if err := db.Create(&inbounds).Error; err != nil {
					t.Fatal(err)
				}
				ids := []uint{clients[0].Id, clients[1].Id, clients[2].Id}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				holder := db.WithContext(ctx).Begin()
				defer holder.Rollback()
				if err := lockClientResourceRows(holder, ids); err != nil {
					t.Fatal(err)
				}
				holderPID, err := clientTxnCapturePGPID(holder)
				if err != nil {
					t.Fatal(err)
				}
				if err := holder.Model(&clients[1]).Update("group", "outside").Error; err != nil {
					t.Fatal(err)
				}
				if err := holder.Delete(&clients[2]).Error; err != nil {
					t.Fatal(err)
				}
				if err := holder.Create(&model.ClientInbound{ClientId: ids[0], InboundId: inbounds[0].Id, Position: 9}).Error; err != nil {
					t.Fatal(err)
				}
				selection := &InboundClientSelection{Mode: mode, IDs: ids}
				if mode == "group" {
					selection.Groups = []string{"a", "z"}
					for i := range dataQueryChunk + 1 {
						selection.Groups = append(selection.Groups, fmt.Sprintf("group-%d", i))
					}
				}
				result := make(chan error, 1)
				go func() {
					result <- db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						return bindInboundClientSelection(tx, inbounds[1].Id, selection)
					})
				}()
				watch := time.NewTicker(10 * time.Millisecond)
				defer watch.Stop()
				var waiting bool
				for !waiting {
					select {
					case err := <-result:
						t.Fatalf("selection finished without waiting on client lock: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case <-watch.C:
						if err := db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&waiting).Error; err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := holder.Commit().Error; err != nil {
					t.Fatal(err)
				}
				bindErr := <-result
				if mode == "client" {
					if bindErr == nil || !strings.Contains(bindErr.Error(), "reselect clients") {
						t.Fatalf("explicit selection accepted a client deleted while waiting: %v", bindErr)
					}
				} else if bindErr != nil {
					t.Fatal(bindErr)
				}
				var rows []model.ClientInbound
				if err := db.Where("inbound_id = ?", inbounds[1].Id).Order("client_id").Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				want := []uint{ids[0]}
				if mode == "client" {
					want = nil
				}
				var got []uint
				for _, row := range rows {
					got = append(got, row.ClientId)
					if row.ClientId == ids[0] && row.Position != 10 {
						t.Fatalf("position=%d, want 10 from predecessor committed during wait", row.Position)
					}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("selected ids=%v, want %v", got, want)
				}
			})
		})
	}
}
