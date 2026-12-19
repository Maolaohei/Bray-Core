package netmon

import "testing"

func TestNotifyAndUnsubscribe(t *testing.T) {
	calls := 0
	cancel := Subscribe(func() { calls++ })

	Notify()
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
	before := Epoch()
	Notify()
	if calls != 2 || Epoch() != before+1 {
		t.Fatalf("calls=%d epoch=%d", calls, Epoch())
	}

	cancel()
	cancel()
	Notify()
	if calls != 2 {
		t.Fatalf("cancelled callback called: %d", calls)
	}
}
