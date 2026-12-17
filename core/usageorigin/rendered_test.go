package usageorigin

import (
	"errors"
	"testing"

	"github.com/sagernet/sing-box/option"
)

func TestUsageBinding260FailedUpdate(t *testing.T) {
	const raw = `{"type":"trojan","users":[{"password":"synthetic"}]}`
	inbound := option.Inbound{Type: "trojan", Options: &option.TrojanInboundOptions{Users: []option.TrojanUser{{Password: "synthetic"}}}}
	initial := Capture(1, []byte(raw), []uint64{11}).Bind([]byte(raw), inbound)
	next := Capture(1, []byte(raw), []uint64{22}).Bind([]byte(raw), inbound)
	binding := initial.NewBinding()
	previous := binding.Snapshot()
	failure := errors.New("update failed")
	handled, err := binding.Update(next, func(rows Rows) (bool, error) {
		if state, id := rows.At(0); state != Panel || id != 22 {
			t.Fatalf("update callback saw state=%d id=%d", state, id)
		}
		if state, _ := binding.Snapshot().At(0); state != Unknown {
			t.Fatalf("published old proof during an update, state=%d", state)
		}
		return true, failure
	})
	if !handled || !errors.Is(err, failure) {
		t.Fatalf("update result handled=%v err=%v", handled, err)
	}
	if state, _ := binding.Snapshot().At(0); state != Unknown {
		t.Fatalf("published proof after a failed update, state=%d", state)
	}
	if _, err := binding.Update(next, func(Rows) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if state, id := binding.Snapshot().At(0); state != Panel || id != 22 {
		t.Fatalf("retry did not publish new proof, state=%d id=%d", state, id)
	}
	if state, id := previous.At(0); state != Panel || id != 11 {
		t.Fatalf("update changed the captured snapshot, state=%d id=%d", state, id)
	}
}
