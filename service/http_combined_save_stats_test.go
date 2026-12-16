package service

import (
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type httpHistoryKey255 struct{ resource, tag string }

type httpAccountingRows255 struct {
	usage   map[uint]httpPipeBytes248
	history map[httpHistoryKey255]httpPipeBytes248
	rows    int
}

func readHTTPAccounting255(t *testing.T, db *gorm.DB) httpAccountingRows255 {
	t.Helper()
	var usage []model.ClientUsage
	if err := db.Find(&usage).Error; err != nil {
		t.Fatal(err)
	}
	var history []model.Stats
	if err := db.Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	out := httpAccountingRows255{usage: make(map[uint]httpPipeBytes248), history: make(map[httpHistoryKey255]httpPipeBytes248), rows: len(history)}
	for _, row := range usage {
		out.usage[row.ClientId] = httpPipeBytes248{row.TotalUp, row.TotalDown}
	}
	for _, row := range history {
		key := httpHistoryKey255{row.Resource, row.Tag}
		value := out.history[key]
		if row.Direction {
			value[0] += row.Traffic
		} else {
			value[1] += row.Traffic
		}
		out.history[key] = value
	}
	return out
}

func sumHTTPBytes255(pairs ...httpPipeBytes248) httpPipeBytes248 {
	var sum httpPipeBytes248
	for _, pair := range pairs {
		sum[0] += pair[0]
		sum[1] += pair[1]
	}
	return sum
}

func TestHTTPCombinedSaveStats255(t *testing.T) {
	for _, protocol := range []string{"http", "mixed"} {
		t.Run(protocol, func(t *testing.T) {
			for _, fault := range []bool{false, true} {
				phase := "normal"
				if fault {
					phase = "rollback_retry"
				}
				t.Run(phase, func(t *testing.T) {
					forEachBackend(t, func(t *testing.T) {
						t.Setenv("SUI_DB_FOLDER", t.TempDir())
						// This fixture never consumes the tracker. The real default
						// SaveStats below is the first accounting drain.
						fixture := prepareHTTPPipe248(t, protocol)
						if len(fixture.tracker.Sessions()) != 0 {
							t.Fatal("expected all routed requests closed before settlement")
						}
						db := fixture.db
						stats := &StatsService{}
						alice := sumHTTPBytes255(fixture.pre, fixture.post, fixture.connect)
						c := fixture.newOwner
						if alice != (httpPipeBytes248{212, 161}) || c != (httpPipeBytes248{98, 78}) || fixture.static != (httpPipeBytes248{98, 73}) {
							t.Fatalf("HTTP fixture changed: A=%v C=%v static=%v", alice, c, fixture.static)
						}
						panel := sumHTTPBytes255(alice, c)
						total := sumHTTPBytes255(panel, fixture.static)
						wantHistory := map[httpHistoryKey255]httpPipeBytes248{
							{"user", fixture.oldName}:         sumHTTPBytes255(fixture.pre, c, fixture.static),
							{"user", fixture.newName}:         sumHTTPBytes255(fixture.post, fixture.connect),
							{"inbound", fixture.panelInbound}: panel,
							{"inbound", "local-static-248"}:   fixture.static,
							{"outbound", "direct"}:            total,
						}
						if fault {
							confirmed := errors.New("255 test confirmed database rollback")
							saved := statsCommit
							defer func() { statsCommit = saved }()
							statsCommit = func(tx *gorm.DB) error {
								var rows int64
								if err := tx.Model(&model.Stats{}).Count(&rows).Error; err != nil || rows != int64(2*len(wantHistory)) {
									return fmt.Errorf("history not visible before rollback: rows=%d err=%v", rows, err)
								}
								var usage struct{ Up, Down int64 }
								if err := tx.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_up),0) AS up, COALESCE(SUM(total_down),0) AS down").Scan(&usage).Error; err != nil || (httpPipeBytes248{usage.Up, usage.Down}) != panel {
									return fmt.Errorf("usage not visible before rollback: usage=%+v err=%v", usage, err)
								}
								if err := tx.Rollback().Error; err != nil {
									return err
								}
								return confirmed
							}
							err := stats.SaveStats(true, 60)
							statsCommit = saved
							if !errors.Is(err, confirmed) || statsCommitBarrier() != nil {
								t.Fatalf("expected retryable confirmed rollback: %v", err)
							}
							rolledBack := readHTTPAccounting255(t, db)
							if rolledBack.rows != 0 {
								t.Fatalf("rolled back history leaked: %+v", rolledBack)
							}
							for _, usage := range rolledBack.usage {
								if usage != (httpPipeBytes248{}) {
									t.Fatalf("rolled back usage leaked: %+v", rolledBack.usage)
								}
							}
							t.Log("database confirmed rollback of usage and history; zero persisted bytes before retry")
						}
						if err := stats.SaveStats(true, 60); err != nil {
							t.Fatal(err)
						}
						actual := readHTTPAccounting255(t, db)
						wantUsage := map[uint]httpPipeBytes248{fixture.alice.Id: alice, fixture.reuse.Id: c}
						if !maps.Equal(actual.usage, wantUsage) || !maps.Equal(actual.history, wantHistory) || actual.rows != 2*len(wantHistory) {
							t.Fatalf("actual=%+v want usage=%v history=%v", actual, wantUsage, wantHistory)
						}
						t.Logf("committed A=%v C=%v static history only=%v total=%v history=%v", actual.usage[fixture.alice.Id], actual.usage[fixture.reuse.Id], fixture.static, total, actual.history)
						for round := 1; round <= 2; round++ {
							if err := stats.SaveStats(true, 60); err != nil {
								t.Fatal(err)
							}
							after := readHTTPAccounting255(t, db)
							if !maps.Equal(after.usage, actual.usage) || !maps.Equal(after.history, actual.history) || after.rows != actual.rows {
								t.Fatalf("empty round %d changed usage or history: %+v", round, after)
							}
						}
						if paths := audit252RecordPaths(t); len(paths) != 0 {
							t.Fatalf("confirmed credentials and static HTTP filled the retention queue: %v", paths)
						}
						t.Log("two empty samples preserved usage, history and row count")
					})
				})
			}
		})
	}
}
