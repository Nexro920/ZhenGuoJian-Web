package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestObserveDramaMetadataBatchPersistsOutsideLockAndSkipsUnchanged(t *testing.T) {
	dir := t.TempDir()
	ws, err := openWebStore(dir, newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	tok := "tok-admin-batch-0001"

	// Follow 5 dramas.
	for i := 1; i <= 5; i++ {
		_, err := ws.toggleFollow(tok, map[string]any{
			"id":       fmt.Sprintf("hongguo:%d", i),
			"source":   "hongguo",
			"title":    fmt.Sprintf("短剧%d", i),
			"episodes": 10,
		}, true)
		if err != nil {
			t.Fatalf("toggleFollow %d: %v", i, err)
		}
	}

	favFile := filepath.Join(dir, "store", "users", "default", "favorites.json")
	followFile := filepath.Join(dir, "store", "users", "default", "followStates.json")

	// Set older mtimes so we can detect whether unchanged batch avoids unnecessary writes.
	oldTime := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
	_ = os.Chtimes(favFile, oldTime, oldTime)
	_ = os.Chtimes(followFile, oldTime, oldTime)

	// Batch of 30 unchanged items -> 0 disk writes.
	unchangedBatch := make([]map[string]any, 0, 30)
	for i := 1; i <= 30; i++ {
		unchangedBatch = append(unchangedBatch, map[string]any{
			"id":       fmt.Sprintf("hongguo:%d", i),
			"source":   "hongguo",
			"title":    fmt.Sprintf("短剧%d", i),
			"episodes": 10,
		})
	}
	ws.observeDramaMetadataBatch(unchangedBatch, "")

	favInfo, _ := os.Stat(favFile)
	folInfo, _ := os.Stat(followFile)
	if !favInfo.ModTime().Equal(oldTime) || !folInfo.ModTime().Equal(oldTime) {
		t.Fatalf("expected unchanged batch not to rewrite disk files; fav=%v fol=%v want=%v", favInfo.ModTime(), folInfo.ModTime(), oldTime)
	}

	// Batch updating episodes on followed dramas + concurrent reads.
	updatedBatch := make([]map[string]any, 0, 30)
	for i := 1; i <= 30; i++ {
		updatedBatch = append(updatedBatch, map[string]any{
			"id":       fmt.Sprintf("hongguo:%d", i),
			"source":   "hongguo",
			"title":    fmt.Sprintf("短剧%d", i),
			"episodes": 25,
		})
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ws.observeDramaMetadataBatch(updatedBatch, "")
			_ = ws.authorizeAction(tok, "hongguo", false, false)
			_ = ws.stateSnapshot(tok)
		}()
	}
	wg.Wait()

	snap := ws.stateSnapshot(tok)
	favs := snap["favorites"].([]map[string]any)
	if len(favs) != 5 {
		t.Fatalf("expected 5 favorites, got %d", len(favs))
	}
	for _, f := range favs {
		if intFromAny(f["episodes"]) != 25 {
			t.Fatalf("expected updated episodes=25 for %v, got %v", f["id"], f["episodes"])
		}
	}
	favInfoAfter, _ := os.Stat(favFile)
	if !favInfoAfter.ModTime().After(oldTime) {
		t.Fatalf("expected updated batch to persist favorites.json")
	}
}

func TestSwitchProfileIsolationAndForceLoginMultiUser(t *testing.T) {
	ws, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	adminTok := "tok-lan-admin-0001"
	guestTok := "tok-lan-guest-0002"

	// Set admin PIN & disable forceLogin in single-user mode -> new single-user browser auto-unlocks.
	if _, err := ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("admin123")}); err != nil {
		t.Fatalf("set admin pin: %v", err)
	}
	if _, err := ws.updateGlobalSettings(adminTok, map[string]any{"forceLogin": false}); err != nil {
		t.Fatalf("disable forceLogin: %v", err)
	}
	singleUserFresh := ws.stateSnapshot("tok-single-fresh-001")
	if singleUserFresh["locked"].(bool) {
		t.Fatalf("expected single-user mode with forceLogin=false to auto-unlock")
	}

	// Add a second profile (entering multi-user mode).
	snap, err := ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{Name: "访客", Sources: []string{"hongguo"}, Download: false, Pin: strPtr("guest123")})
	if err != nil {
		t.Fatalf("create guest: %v", err)
	}
	var guestID string
	for _, p := range snap["profiles"].([]map[string]any) {
		if p["id"] != "default" {
			guestID = p["id"].(string)
		}
	}

	// Browser A logs in as Guest -> global defaultID must NOT be overwritten.
	if _, err := ws.switchProfile(guestTok, guestID, "guest123"); err != nil {
		t.Fatalf("switchProfile guest: %v", err)
	}
	ws.mu.Lock()
	defID := ws.defaultID
	ws.mu.Unlock()
	if defID != "default" {
		t.Fatalf("switchProfile must not overwrite global defaultID in multi-user mode, got %q", defID)
	}

	// Even with forceLogin=false, a brand-new LAN browser in multi-user mode must start locked!
	lanNewSnap := ws.stateSnapshot("tok-lan-newcomer-003")
	if !lanNewSnap["locked"].(bool) {
		t.Fatalf("brand-new LAN browser must start locked in multi-user mode even when forceLogin=false")
	}
	if err := ws.authorizeAction("tok-lan-newcomer-003", "hongguo", false, false); err == nil {
		t.Fatalf("locked brand-new LAN browser must be rejected")
	}
}

func TestHandleStreamRequiresUnlockedSession(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()
	handler := srv.routes()

	adminTok := "tok-stream-admin-01"
	if _, err := srv.store.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("stream123")}); err != nil {
		t.Fatalf("set pin: %v", err)
	}
	srv.store.lockProfile(adminTok)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer upstream.Close()
	srv.streamOriginFunc = func() string { return upstream.URL }

	// Locked session is rejected for both raw stream and transcode stream.
	for _, target := range []string{"/api/stream/tok/v.mp4", "/api/stream/tok/v.mp4?transcode=h264"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-Session-Token", adminTok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for locked session on %s, got %d", target, rec.Code)
		}
	}

	// Unlock -> allowed.
	if _, err := srv.store.switchProfile(adminTok, "default", "stream123"); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	reqOK := httptest.NewRequest(http.MethodGet, "/api/stream/tok/v.mp4", nil)
	reqOK.Header.Set("X-Session-Token", adminTok)
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK || recOK.Body.String() != "video-bytes" {
		t.Fatalf("expected 200 after unlock, got %d body=%q", recOK.Code, recOK.Body.String())
	}
}

func TestValidateCoverURLAndHandleCoverSSRFProtection(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()
	srv.disableImages = false
	srv.coverIPLookup = func(ctx context.Context, host string) ([]net.IP, error) {
		switch host {
		case "internal-dns.example.com":
			return []net.IP{net.ParseIP("192.168.1.50")}, nil
		case "metadata-dns.example.com":
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		case "cdn.example.com":
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		case "fakeip-cdn.example.com":
			return []net.IP{net.ParseIP("198.18.0.47")}, nil
		default:
			return nil, errors.New("offline resolver")
		}
	}

	blockedURLs := []string{
		"http://127.0.0.1/a.jpg",
		"http://localhost:7080/api/bootstrap",
		"http://sub.localhost/a.jpg",
		"http://10.0.0.1/secret.jpg",
		"http://172.16.0.5/secret.jpg",
		"http://192.168.1.1/secret.jpg",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/cgnat.jpg",
		"http://198.18.0.47/fakeip-literal.jpg",
		"http://0.0.0.0/zero.jpg",
		"http://[::1]/v6loop.jpg",
		"http://[::ffff:127.0.0.1]/mapped.jpg",
		"http://[fc00::1]/ula.jpg",
		"http://[fe80::1]/linklocal.jpg",
		"http://intranet/a.jpg",
		"http://printer.local/a.jpg",
		"http://service.internal/a.jpg",
		"http://internal-dns.example.com/a.jpg",
		"http://metadata-dns.example.com/a.jpg",
		"file:///etc/passwd",
		"http://user:pass@cdn.example.com/a.jpg",
	}

	handler := srv.routes()
	for _, bad := range blockedURLs {
		if err := srv.validateCoverURL(context.Background(), bad); err == nil {
			t.Fatalf("expected validateCoverURL to block %q", bad)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/cover?id=hongguo:1&source=hongguo&cover="+bad, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected HTTP 403 for SSRF cover URL %q, got %d", bad, rec.Code)
		}
	}

	if err := srv.validateCoverURL(context.Background(), "https://cdn.example.com/poster.jpg"); err != nil {
		t.Fatalf("expected public cover URL to be allowed, got %v", err)
	}
	if err := srv.validateCoverURL(context.Background(), "https://fakeip-cdn.example.com/poster.jpg"); err != nil {
		t.Fatalf("expected public domain resolved to TUN Fake-IP (198.18.0.0/15) to be allowed, got %v", err)
	}
}

func TestHandleDownloadMergeConcurrencySlotLimit(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()

	dir := t.TempDir()
	ep1 := filepath.Join(dir, "ep1.mp4")
	ep2 := filepath.Join(dir, "ep2.mp4")
	_ = os.WriteFile(ep1, []byte("mp4-1"), 0600)
	_ = os.WriteFile(ep2, []byte("mp4-2"), 0600)

	srv.completedFileFunc = func(jobID string) (string, string, string, int, error) {
		switch jobID {
		case "j1":
			return ep1, "hongguo", "测试剧", 1, nil
		case "j2":
			return ep2, "hongguo", "测试剧", 2, nil
		default:
			return "", "", "", 0, errors.New("not found")
		}
	}

	var curActive atomic.Int32
	var maxActive atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 8)

	srv.mergeExec = func(ctx context.Context, tempDir string, items []mergeInputEpisode) (string, string, error) {
		cur := curActive.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer curActive.Add(-1)
		started <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		out := filepath.Join(dir, fmt.Sprintf("merged-%d.mp4", time.Now().UnixNano()))
		_ = os.WriteFile(out, []byte("merged-mp4-data"), 0600)
		return out, "merged.mp4", nil
	}

	handler := srv.routes()
	const totalReq = 4
	var wg sync.WaitGroup
	codes := make([]int, totalReq)
	for i := 0; i < totalReq; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/downloads/merge", strings.NewReader(`{"jobIds":["j1","j2"]}`))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}(i)
	}

	// Wait for 2 slots to fill, then ensure 3rd does NOT enter while gate is closed.
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for merge slot %d", i+1)
		}
	}
	time.Sleep(40 * time.Millisecond)
	if got := maxActive.Load(); got != 2 {
		t.Fatalf("expected max concurrent merges capped at 2, got %d", got)
	}

	// A 5th request with already-canceled context while slots are full must return 503.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	reqCancel := httptest.NewRequest(http.MethodPost, "/api/downloads/merge", strings.NewReader(`{"jobIds":["j1","j2"]}`)).WithContext(canceledCtx)
	recCancel := httptest.NewRecorder()
	handler.ServeHTTP(recCancel, reqCancel)
	if recCancel.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when canceled waiting for merge slot, got %d", recCancel.Code)
	}

	close(gate)
	wg.Wait()

	if got := maxActive.Load(); got > 2 {
		t.Fatalf("merge concurrency exceeded cap 2: %d", got)
	}
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d expected 200, got %d", i, code)
		}
	}
}

func TestFFmpegCapabilitiesProbeCacheAndTranscodeArgs(t *testing.T) {
	origProbe := ffmpegCapProbeFn
	ffmpegCapMu.Lock()
	origCache := ffmpegCapCache
	ffmpegCapCache = map[string]ffmpegCapabilities{}
	ffmpegCapProbeFn = nil
	ffmpegCapMu.Unlock()
	t.Cleanup(func() {
		ffmpegCapMu.Lock()
		ffmpegCapCache = origCache
		ffmpegCapProbeFn = origProbe
		ffmpegCapMu.Unlock()
	})

	var modernProbes atomic.Int32
	var legacyProbes atomic.Int32
	ffmpegCapMu.Lock()
	ffmpegCapProbeFn = func(path string) ffmpegCapabilities {
		if strings.Contains(path, "legacy") {
			legacyProbes.Add(1)
			return ffmpegCapabilities{extensionPicky: false}
		}
		modernProbes.Add(1)
		return ffmpegCapabilities{extensionPicky: true}
	}
	ffmpegCapMu.Unlock()

	// Modern FFmpeg (>= 7.1.1): includes -extension_picky 0 and caches result.
	argsModern1 := buildH264TranscodeArgsForFFmpeg("/opt/ffmpeg-modern", "http://127.0.0.1/a.m3u8", nil, "", true)
	argsModern2 := buildH264TranscodeArgsForFFmpeg("/opt/ffmpeg-modern", "http://127.0.0.1/b.m3u8", nil, "", true)
	if !slices.Contains(argsModern1, "-extension_picky") || !slices.Contains(argsModern2, "-extension_picky") {
		t.Fatalf("expected -extension_picky for modern ffmpeg, got %v / %v", argsModern1, argsModern2)
	}
	if modernProbes.Load() != 1 {
		t.Fatalf("expected modern ffmpeg capability probe to be cached (1 call), got %d", modernProbes.Load())
	}

	// Legacy FFmpeg (< 7.1.1): includes -allowed_extensions ALL but omits -extension_picky.
	argsLegacy := buildH264TranscodeArgsForFFmpeg("/opt/ffmpeg-legacy", "http://127.0.0.1/a.m3u8", nil, "", true)
	if !slices.Contains(argsLegacy, "-allowed_extensions") {
		t.Fatalf("expected -allowed_extensions for legacy ffmpeg HLS, got %v", argsLegacy)
	}
	if slices.Contains(argsLegacy, "-extension_picky") {
		t.Fatalf("did not expect -extension_picky for legacy ffmpeg, got %v", argsLegacy)
	}
	_ = buildH264TranscodeArgsForFFmpeg("/opt/ffmpeg-legacy", "http://127.0.0.1/c.m3u8", nil, "", true)
	if legacyProbes.Load() != 1 {
		t.Fatalf("expected legacy ffmpeg capability probe to be cached (1 call), got %d", legacyProbes.Load())
	}
}

func TestAcquireDataDirLockActiveAndStaleRecovery(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/bootstrap" {
			writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true, "version": "1.0.13+113"})
			return
		}
		http.NotFound(w, r)
	}))
	livePort := ts.Listener.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "instance.lock")

	// Seed active instance lock pointing to live test server.
	raw, _ := json.Marshal(instanceLockInfo{PID: os.Getpid(), Port: livePort})
	if err := os.WriteFile(lockPath, raw, 0600); err != nil {
		t.Fatalf("write lock: %v", err)
	}

	existingURL, release, err := acquireDataDirLock(dir, 19999)
	if err != nil {
		t.Fatalf("acquireDataDirLock active failed: %v", err)
	}
	if existingURL != ts.URL || release != nil {
		t.Fatalf("expected existingURL=%q release=nil, got url=%q release=%v", ts.URL, existingURL, release != nil)
	}

	// Close server so existing lock becomes stale -> acquireDataDirLock must recover and claim lock.
	ts.Close()
	existingURL2, release2, err := acquireDataDirLock(dir, 19999)
	if err != nil {
		t.Fatalf("acquireDataDirLock stale recovery failed: %v", err)
	}
	if existingURL2 != "" || release2 == nil {
		t.Fatalf("expected fresh lock acquisition, got existingURL=%q release=%v", existingURL2, release2 != nil)
	}

	gotBytes, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read claimed lock: %v", err)
	}
	var claimed instanceLockInfo
	if json.Unmarshal(gotBytes, &claimed) != nil || claimed.Port != 19999 {
		t.Fatalf("unexpected claimed lock contents: %s", string(gotBytes))
	}

	release2()
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected release() to remove instance.lock")
	}
}
