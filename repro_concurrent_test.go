package wopan_test

// 新代码回归：同样的并发共享 State 场景（加锁后）不得崩溃。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/OpenListTeam/wopan-sdk-go"
)

func TestReproConcurrentSameState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
		w.Write([]byte(`{"code":"0000","data":{"fid":"x"},"msg":"ok"}`))
	}))
	defer srv.Close()

	w := wopan.DefaultWithAccessToken("0123456789abcdef")
	w.SetUserAgent(wopan.DefaultUA)
	w.ZoneURL = srv.URL

	const part = int64(8 * 1024 * 1024)
	size := int64(8*part + 1024) // floor → 8 parts

	st := &wopan.Upload2CState{} // NEW API: Init/MarkDone
	st.Init("1797469770726_DYEFRA", "20261216120000", size)

	mk := func() wopan.Upload2CFile {
		return wopan.Upload2CFile{Name: "dup.mp4", Size: size, ContentType: "video/mp4",
			Content: bytes.NewReader(make([]byte, size))}
	}
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = w.Upload2C(wopan.SpaceTypePersonal, mk(), "0", "", wopan.Upload2COption{State: st})
		}()
	}
	wg.Wait()
}
