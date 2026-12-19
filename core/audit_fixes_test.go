package core

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseHuangguoRankingNilRow(t *testing.T) {
	rows := []map[string]any{nil}
	if _, err := parseHuangguoRanking(rows, "https://huangguoai.com/"); err == nil {
		t.Fatalf("expected error for nil row in parseHuangguoRanking")
	}
}

func TestDecodeYeguoResponseNilAccessWithSignature(t *testing.T) {
	body := []byte(`{"sign":"deadbeef","data":"plain"}`)
	if _, err := decodeYeguoResponse(body, nil); err == nil {
		t.Fatalf("expected error when access is nil and sign is present")
	}
}

func TestCoverRepairDoesNotPoisonCacheOnCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	cfg := defaultConfig()
	cfg.HuangguoAIURL = server.URL
	dl := &Downloader{cfg: cfg, client: &http.Client{}, limiter: newRequestLimiter(3, 0), providerHosts: map[string]string{}}
	cache := &nativeCoverCache{
		downloader:  dl,
		repairs:     map[string]*nativeCoverRepair{},
		repairSlots: make(chan struct{}, 1),
	}
	drama := nativeDrama{
		ID:       sourceHuangguoAI + ":test-cancel",
		Source:   sourceHuangguoAI,
		SourceID: "test-cancel",
		Title:    "测试剧",
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.repair(canceledCtx, drama, false); err == nil {
		t.Fatalf("expected canceled error from repair")
	}

	cache.mu.Lock()
	_, poisoned := cache.repairs[drama.ID]
	cache.mu.Unlock()
	if poisoned {
		t.Fatalf("canceled repair must not remain cached in cache.repairs")
	}
}

func TestShutdownEngineCancelsReadsAndBlocksNewStreams(t *testing.T) {
	prevEngine := func() *nativeEngine {
		nativeState.Lock()
		defer nativeState.Unlock()
		return nativeState.engine
	}()
	defer func() {
		nativeState.Lock()
		nativeState.engine = prevEngine
		nativeState.Unlock()
	}()

	cfg := defaultConfig()
	dl := &Downloader{cfg: cfg, client: &http.Client{}, limiter: newRequestLimiter(3, 0), providerHosts: map[string]string{}}
	engine := &nativeEngine{
		downloader: dl,
		reads:      map[string]nativeReadRequest{},
		playbacks:  map[string]nativePlaybackChoice{},
	}
	nativeState.Lock()
	nativeState.engine = engine
	nativeState.Unlock()

	readCtx, finish, err := engine.beginRead(context.Background(), nativeInput{
		Session:  "probe:test",
		Sequence: 1,
	})
	if err != nil {
		t.Fatalf("beginRead failed: %v", err)
	}
	defer finish()

	ShutdownEngine()

	select {
	case <-readCtx.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected active read context to be cancelled by ShutdownEngine")
	}

	_, err = engine.nativeOpenPlayback(context.Background(), nativePlaybackChoice{
		media: []providerMedia{{URL: "http://127.0.0.1/test.mp4"}},
	})
	if err == nil {
		t.Fatalf("expected nativeOpenPlayback to fail after ShutdownEngine")
	}
	engine.mu.Lock()
	leakedStream := engine.stream
	engine.mu.Unlock()
	if leakedStream != nil {
		leakedStream.close()
		t.Fatalf("expected no nativeStreamServer to be created after ShutdownEngine")
	}
}
