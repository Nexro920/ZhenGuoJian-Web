package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResourceSettingsValidationPersistenceAndProxyRouter(t *testing.T) {
	// Validation matrix.
	valid := defaultResourceSettings()
	if err := valid.validate(); err != nil {
		t.Fatalf("defaultResourceSettings should be valid: %v", err)
	}
	badCases := []nativeResourceSettings{
		{ProxyMode: "auto", CatalogConcurrency: 0, DownloadConcurrency: 2},
		{ProxyMode: "auto", CatalogConcurrency: 7, DownloadConcurrency: 2},
		{ProxyMode: "auto", CatalogConcurrency: 2, CatalogIntervalMS: 6000, DownloadConcurrency: 2},
		{ProxyMode: "auto", CatalogConcurrency: 2, DownloadConcurrency: 0},
		{ProxyMode: "bogus", CatalogConcurrency: 2, DownloadConcurrency: 2},
		{ProxyMode: "manual", ProxyURL: "ftp://127.0.0.1:8080", CatalogConcurrency: 2, DownloadConcurrency: 2},
		{ProxyMode: "manual", ProxyURL: "http://127.0.0.1:99999", CatalogConcurrency: 2, DownloadConcurrency: 2},
		{ProxyMode: "manual", ProxyURL: "http://proxy.local:8080/path", CatalogConcurrency: 2, DownloadConcurrency: 2},
		{ProxyMode: "manual", ProxyURL: "http://proxy.local:8080?x=1", CatalogConcurrency: 2, DownloadConcurrency: 2},
		{ProxyMode: "manual", ProxyURL: "http://" + strings.Repeat("a", 2050), CatalogConcurrency: 2, DownloadConcurrency: 2},
	}
	for i, cfg := range badCases {
		if err := cfg.validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, cfg)
		}
	}

	// Engine saveResourceSettings + loadResourceSettings + corrupt/oversized fallback.
	dir := t.TempDir()
	dlDir := t.TempDir()
	engine, err := newNativeEngine(dir, dlDir)
	if err != nil {
		t.Fatalf("newNativeEngine failed: %v", err)
	}
	defer engine.downloads.close()
	defer func() {
		if engine.stream != nil {
			engine.stream.close()
		}
	}()

	saved, err := engine.saveResourceSettings(nativeResourceSettings{
		ProxyMode:           "manual",
		ProxyURL:            "http://10.0.0.2:7890",
		CatalogConcurrency:  4,
		CatalogIntervalMS:   100,
		DownloadConcurrency: 3,
		DownloadBySource:    true,
	})
	if err != nil {
		t.Fatalf("saveResourceSettings failed: %v", err)
	}
	if saved.ProxyMode != "manual" || saved.DownloadConcurrency != 3 || !saved.DownloadBySource {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	// Verify proxyRouter behavior: loopback bypasses proxy, external uses manual proxy.
	localReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/test", nil)
	if u, err := engine.downloader.proxyRouter.proxy(localReq); err != nil || u != nil {
		t.Fatalf("loopback should bypass proxy, got u=%v err=%v", u, err)
	}
	extReq := httptest.NewRequest(http.MethodGet, "https://example.com/test", nil)
	if u, err := engine.downloader.proxyRouter.proxy(extReq); err != nil || u == nil || u.String() != "http://10.0.0.2:7890" {
		t.Fatalf("external should use manual proxy, got u=%v err=%v", u, err)
	}

	// Switch to direct mode.
	if _, err := engine.saveResourceSettings(nativeResourceSettings{
		ProxyMode:           "direct",
		CatalogConcurrency:  2,
		CatalogIntervalMS:   0,
		DownloadConcurrency: 1,
	}); err != nil {
		t.Fatalf("save direct mode failed: %v", err)
	}
	if u, err := engine.downloader.proxyRouter.proxy(extReq); err != nil || u != nil {
		t.Fatalf("direct mode should return nil proxy, got u=%v err=%v", u, err)
	}

	// Reload from disk.
	engine.loadResourceSettings()
	if got := engine.resourceSettings(); got.ProxyMode != "direct" || got.Warning != "" {
		t.Fatalf("expected reloaded direct settings without warning, got %+v", got)
	}

	// Corrupt settings file -> fallback to defaults with Warning.
	settingsFile := filepath.Join(dir, "resource-settings.json")
	if err := os.WriteFile(settingsFile, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	engine.loadResourceSettings()
	if got := engine.resourceSettings(); got.ProxyMode != "auto" || got.Warning == "" {
		t.Fatalf("expected fallback with warning on corrupt settings, got %+v", got)
	}

	// Oversized settings file -> fallback with Warning.
	if err := os.WriteFile(settingsFile, make([]byte, 20000), 0600); err != nil {
		t.Fatal(err)
	}
	engine.loadResourceSettings()
	if got := engine.resourceSettings(); got.ProxyMode != "auto" || got.Warning == "" {
		t.Fatalf("expected fallback with warning on oversized settings, got %+v", got)
	}
}

func TestDownloadCollectionsValidationAndControlBatch(t *testing.T) {
	root := t.TempDir()

	// 1. localFilesValidAt with Output file.
	outPath := filepath.Join(root, "shows", "ep1.mp4")
	if err := os.MkdirAll(filepath.Dir(outPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, []byte("mp4data"), 0600); err != nil {
		t.Fatal(err)
	}
	recOut := nativeDownloadRecord{
		nativeDownloadJob: nativeDownloadJob{ID: "j1", Bytes: 7},
		Output:            "shows/ep1.mp4",
	}
	if !localFilesValidAt(root, recOut) {
		t.Fatalf("expected valid output file")
	}
	recOutWrongSize := recOut
	recOutWrongSize.Bytes = 999
	if localFilesValidAt(root, recOutWrongSize) {
		t.Fatalf("expected byte size mismatch to fail validation")
	}

	// 2. rawFilesValidAt with HLS playlist + key + segment.
	hlsDir := filepath.Join(root, "j2")
	if err := os.MkdirAll(hlsDir, 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(hlsDir, "k.key"), []byte("0123456789abcdef"), 0600)
	_ = os.WriteFile(filepath.Join(hlsDir, "seg0.ts"), []byte("tsdata"), 0600)
	_ = os.WriteFile(filepath.Join(hlsDir, "index.m3u8"), []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"), 0600)

	recHLS := nativeDownloadRecord{
		nativeDownloadJob: nativeDownloadJob{ID: "j2"},
		File:              "index.m3u8",
	}
	if !rawFilesValidAt(root, recHLS) {
		t.Fatalf("expected valid HLS raw files")
	}
	// Missing segment invalidates playlist.
	_ = os.Remove(filepath.Join(hlsDir, "seg0.ts"))
	if rawFilesValidAt(root, recHLS) {
		t.Fatalf("expected missing segment to fail rawFilesValidAt")
	}
	// Path traversal in playlist rejected.
	_ = os.WriteFile(filepath.Join(hlsDir, "index.m3u8"), []byte("#EXTM3U\n../escape.ts\n"), 0600)
	if rawFilesValidAt(root, recHLS) {
		t.Fatalf("expected path traversal in playlist to fail rawFilesValidAt")
	}
	// Empty file name rejected.
	if rawFilesValidAt(root, nativeDownloadRecord{nativeDownloadJob: nativeDownloadJob{ID: "j2"}}) {
		t.Fatalf("expected empty File to fail rawFilesValidAt")
	}

	// 3. controlBatch validation, deduplication, partial failure, and cancelled context.
	engine, err := newNativeEngine(t.TempDir(), root)
	if err != nil {
		t.Fatalf("newNativeEngine failed: %v", err)
	}
	defer engine.downloads.close()
	defer func() {
		if engine.stream != nil {
			engine.stream.close()
		}
	}()

	dm := engine.downloads
	dm.mu.Lock()
	dm.jobs["job-a"] = &nativeDownloadRecord{
		nativeDownloadJob: nativeDownloadJob{ID: "job-a", State: "queued", Drama: nativeDrama{ID: "hongguo:1"}, Index: 1},
	}
	dm.mu.Unlock()

	if _, err := dm.controlBatch(context.Background(), nil, "pause"); err == nil {
		t.Fatalf("expected error for empty batch")
	}
	if _, err := dm.controlBatch(context.Background(), []string{"job-a"}, "bogus"); err == nil {
		t.Fatalf("expected error for invalid batch command")
	}

	// Deduplicates job-a and reports failure for missing job-missing.
	res, err := dm.controlBatch(context.Background(), []string{"job-a", "job-a", "job-missing"}, "pause")
	if err != nil {
		t.Fatalf("controlBatch failed: %v", err)
	}
	if len(res.Completed) != 1 || res.Completed[0] != "job-a" || res.Failures["job-missing"] == "" {
		t.Fatalf("unexpected controlBatch result: %+v", res)
	}

	// Cancelled context records failures without mutating remaining tasks.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	resCancel, err := dm.controlBatch(cancelCtx, []string{"job-a"}, "resume")
	if err != nil {
		t.Fatalf("controlBatch with cancelled ctx should return partial result without top-level error: %v", err)
	}
	if len(resCancel.Completed) != 0 || resCancel.Failures["job-a"] == "" {
		t.Fatalf("expected cancelled context failure for job-a, got %+v", resCancel)
	}
}

func TestNativeRequestDispatchAndEnvelope(t *testing.T) {
	nativeState.Lock()
	prevEngine := nativeState.engine
	nativeState.engine = nil
	nativeState.Unlock()
	t.Cleanup(func() {
		nativeState.Lock()
		cur := nativeState.engine
		nativeState.engine = prevEngine
		nativeState.Unlock()
		if cur != nil && cur != prevEngine {
			if cur.downloads != nil {
				cur.downloads.close()
			}
			if cur.stream != nil {
				cur.stream.close()
			}
		}
	})

	call := func(payload string) map[string]any {
		t.Helper()
		raw := NativeRequest(payload)
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal NativeRequest(%s) response %q: %v", payload, raw, err)
		}
		return out
	}

	// 1. Invalid JSON.
	if resp := call("{bad"); resp["ok"] != false {
		t.Fatalf("expected ok=false for bad json: %#v", resp)
	}

	// 2. Action before initialize.
	if resp := call(`{"action":"resourceSettings"}`); resp["ok"] != false {
		t.Fatalf("expected ok=false before initialize: %#v", resp)
	}

	// 3. Initialize with temp dirs.
	dir := t.TempDir()
	dlDir := t.TempDir()
	initReq, _ := json.Marshal(map[string]any{"action": "initialize", "directory": dir, "downloads": dlDir})
	if resp := call(string(initReq)); resp["ok"] != true {
		t.Fatalf("initialize failed: %#v", resp)
	}

	// 4. Core read/control actions routed via NativeRequest.
	for _, action := range []string{
		`{"action":"resourceSettings"}`,
		`{"action":"rankingBoards"}`,
		`{"action":"downloadDirectory"}`,
		`{"action":"downloads"}`,
		`{"action":"cachedRecommendations","category":"short_play"}`,
		`{"action":"cancelRead","session":"s1"}`,
		`{"action":"cancelPlayback","sequence":1}`,
		`{"action":"workLease","jobId":"storage","command":"start"}`,
		`{"action":"workLease","jobId":"storage","command":"end"}`,
		`{"action":"cached","source":"hongguo","category":""}`,
	} {
		if resp := call(action); resp["ok"] != true {
			t.Errorf("action %s failed: %#v", action, resp)
		}
	}

	// 5. Invalid category on cached & unknown action return ok=false.
	if resp := call(`{"action":"cached","source":"hongguo","category":"../bad"}`); resp["ok"] != false {
		t.Fatalf("expected ok=false for invalid category: %#v", resp)
	}
	if resp := call(`{"action":"noSuchAction"}`); resp["ok"] != false {
		t.Fatalf("expected ok=false for unknown action: %#v", resp)
	}
}
