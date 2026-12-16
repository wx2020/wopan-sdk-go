//go:build live

// Live-server test for chunk retry + resume semantics. Disabled by default;
// run against a real account:
//
//	WOPAN_LIVE_TOKEN=<accessToken> WOPAN_LIVE_DIR=<dirId> \
//	  go test -tags live -run TestLiveUploadResume -v .
package wopan_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/wopan-sdk-go"
)

func TestLiveUploadResume(t *testing.T) {
	token := os.Getenv("WOPAN_LIVE_TOKEN")
	if token == "" {
		t.Skip("WOPAN_LIVE_TOKEN not set")
	}
	dirID := os.Getenv("WOPAN_LIVE_DIR")
	if dirID == "" {
		dirID = "0"
	}

	// floor semantics (flow.js/flow style): totalPart = floor(size/8MB),
	// last part absorbs the tail. 17MiB → 2 parts: 8MiB + 9MiB.
	const partSize = int64(8 * 1024 * 1024)
	part1 := bytes.Repeat([]byte{0xAB}, int(partSize))
	part2 := bytes.Repeat([]byte("PROBE-TAIL-"), 1024*858) // ~8.8MiB
	payload := append(append([]byte{}, part1...), part2...)
	size := int64(len(payload))
	name := fmt.Sprintf("wopan-go-probe-%d.mp4", time.Now().UnixMilli())

	w := wopan.DefaultWithAccessToken(token)
	w.SetUserAgent(wopan.DefaultUA)

	// The ranged reader the OpenList driver will provide.
	mkChunkReadAt := func(failAfterFirst bool, counter *atomic.Int64) func(int64, int64) (io.Reader, error) {
		return func(offset, length int64) (io.Reader, error) {
			counter.Add(1)
			if failAfterFirst && offset != 0 {
				return nil, fmt.Errorf("simulated interruption at offset %d", offset)
			}
			return bytes.NewReader(payload[offset : offset+length]), nil
		}
	}

	// ---- Phase 1: upload part 1, then "die" on part 2 -------------------
	state := &wopan.Upload2CState{}
	var p1reads atomic.Int64
	_, err := w.Upload2C(wopan.SpaceTypePersonal, wopan.Upload2CFile{
		Name: name, Size: size, ContentType: "video/mp4",
	}, dirID, "", wopan.Upload2COption{
		Ctx:             context.Background(),
		State:           state,
		MaxChunkRetries: 1,
		ChunkReadAt:     mkChunkReadAt(true, &p1reads),
	})
	if err == nil {
		t.Fatal("phase 1 must fail with the simulated interruption")
	}
	t.Logf("phase1 err = %v", err)
	if !state.Done[1] {
		t.Fatalf("state must record part 1 as done, Done=%v", state.Done)
	}
	if state.UniqueID == "" {
		t.Fatal("state must carry the uniqueId for resume")
	}
	t.Logf("phase1 state: uniqueId=%s done=%v", state.UniqueID, state.Done)

	// ---- Phase 2: resume with a healthy reader --------------------------
	// part 1 must be skipped (no re-read at offset 0), part 2 uploaded,
	// merge triggered, fid returned.
	var p2reads atomic.Int64
	fid, err := w.Upload2C(wopan.SpaceTypePersonal, wopan.Upload2CFile{
		Name: name, Size: size, ContentType: "video/mp4",
	}, dirID, "", wopan.Upload2COption{
		Ctx:             context.Background(),
		State:           state,
		MaxChunkRetries: 1,
		ChunkReadAt:     mkChunkReadAt(false, &p2reads),
	})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if fid == "" {
		t.Fatal("resume must return the fid of the merged file")
	}
	if p2reads.Load() != 1 {
		t.Errorf("resume must only read part 2 (1 ranged read), got %d", p2reads.Load())
	}
	t.Logf("PASS: resumed upload completed, fid=%s", fid)
	t.Logf("cleanup: delete %s in dir %s via web UI", name, dirID)
}
