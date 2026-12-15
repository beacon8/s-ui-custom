package database

import (
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestCopyClientInboundsPagesCompositeKey(t *testing.T) {
	src, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.AutoMigrate(&model.ClientInbound{}); err != nil {
		t.Fatal(err)
	}
	if err := dst.AutoMigrate(&model.ClientInbound{}); err != nil {
		t.Fatal(err)
	}
	const n = 650
	rows := make([]model.ClientInbound, 0, n)
	for i := 0; i < n; i++ {
		// All rows share one client id: paging by client_id alone would stop
		// after the first page.
		rows = append(rows, model.ClientInbound{ClientId: 7, InboundId: uint(1000 + i), Position: i})
	}
	if err := src.CreateInBatches(&rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := copyClientInbounds(src, dst); err != nil {
		t.Fatalf("copyClientInbounds: %v", err)
	}
	var got []model.ClientInbound
	if err := dst.Order("position ASC").Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("copied rows = %d, want %d", len(got), n)
	}
	for i, row := range got {
		if row.InboundId != uint(1000+i) || row.Position != i {
			t.Fatalf("row %d = %+v", i, row)
		}
	}
	var maxPos int
	if err := dst.Model(&model.ClientInbound{}).Select("COALESCE(MAX(position), -1)").Scan(&maxPos).Error; err != nil || maxPos != n-1 {
		t.Fatalf("max position = %d, %v", maxPos, err)
	}
	_ = fmt.Sprint
}
