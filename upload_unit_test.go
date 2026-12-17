package wopan

import (
	"regexp"
	"sync"
	"testing"
	"time"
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
		if got := CalcTotalPart(c.size, part); got != c.want {
			t.Errorf("calcTotalPart(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

func TestNewUniqueID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9]{13}_[A-Za-z0-9]{6}$`)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewUniqueID()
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
	s := &Upload2CState{}
	if s.Reusable(100) {
		t.Error("empty state must not be reusable")
	}
	s.Init("123_ab12cd", "20261216120000", 100)
	s.MarkDone(1)
	if !s.Reusable(100) {
		t.Error("fresh complete state must be reusable")
	}
	if s.Reusable(200) {
		t.Error("state must not be reusable for a different size")
	}
	s.mu.Lock()
	s.updatedAt = time.Now().Add(-3 * time.Hour)
	s.mu.Unlock()
	if s.Reusable(100) {
		t.Error("stale state must not be reusable")
	}
}

// TestStateConcurrentAccess guards against the concurrent-map-write crash
// seen in production (fatal error: concurrent map writes at the Done map):
// many goroutines hammering one shared state must be race-free.
func TestStateConcurrentAccess(t *testing.T) {
	s := &Upload2CState{}
	s.Init("123_ab12cd", "20261216120000", 100)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				part := int64(i % 50)
				_ = s.Reusable(100)
				_ = s.IsDone(part)
				s.MarkDone(part)
				s.Identity()
				if i%100 == 0 {
					s.Touch()
				}
			}
		}(g)
	}
	wg.Wait()
	if !s.IsDone(49) {
		t.Error("expected parts to be marked done")
	}
}
