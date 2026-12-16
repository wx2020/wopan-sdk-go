package wopan_test

import (
	"regexp"
	"testing"
	"time"

	"github.com/OpenListTeam/wopan-sdk-go"
)

func TestCalcTotalPart(t *testing.T) {
	const part = int64(8 * 1024 * 1024) // 8388608
	cases := []struct {
		size int64
		want int64
	}{
		{0, 1},
		{1, 1},
		{100, 1},
		{part, 1},
		{part + 1, 1}, // floor semantics: single part absorbs the tail (like the web)
		{2 * part, 2},
		{2*part + 1, 2}, // tail absorbed into the last part
		{393543607, 46}, // the file from the capture: web declares totalPart=46
	}
	for _, c := range cases {
		if got := wopan.CalcTotalPart(c.size, part); got != c.want {
			t.Errorf("calcTotalPart(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

func TestNewUniqueID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9]{13}_[A-Za-z0-9]{6}$`)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := wopan.NewUniqueID()
		if !re.MatchString(id) {
			t.Fatalf("uniqueId %q does not match web format ts_6rand", id)
		}
		seen[id] = true
	}
	if len(seen) != 100 {
		t.Errorf("uniqueId collisions: %d unique out of 100", len(seen))
	}
}

func TestStateReuse(t *testing.T) {
	s := &wopan.Upload2CState{}
	if s.Reusable(100) {
		t.Error("empty state must not be reusable")
	}
	s.UniqueID = "123_ab12cd"
	s.BatchNo = "20261216120000"
	s.Done = map[int64]bool{1: true}
	s.FileSize = 100
	s.UpdatedAt = time.Now()
	if !s.Reusable(100) {
		t.Error("fresh complete state must be reusable")
	}
	if s.Reusable(200) {
		t.Error("state must not be reusable for a different size")
	}
	s.UpdatedAt = time.Now().Add(-3 * time.Hour)
	if s.Reusable(100) {
		t.Error("stale state must not be reusable")
	}
}
