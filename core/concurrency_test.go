package core

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMoveDownloadsDoesNotHoldEngineOrManagerLockDuringCopy(t *testing.T) {
	dataDir := t.TempDir()
	downloadsDir := filepath.Join(dataDir, "downloads")
	engine, err := newNativeEngine(dataDir, downloadsDir)
	if err != nil {
		t.Fatalf("newNativeEngine: %v", err)
	}
	defer engine.downloads.close()

	// Seed a few local files so nativeCopyTree does real disk I/O.
	for i := 0; i < 6; i++ {
		sub := filepath.Join(downloadsDir, fmt.Sprintf("job-%d", i))
		if err := os.MkdirAll(sub, 0700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sub, "media.mp4"), bytes.Repeat([]byte("A"), 256<<10), 0600); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}

	targetParent := t.TempDir()
	stopReaders := make(chan struct{})
	var readerOps atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = engine.nativeCached(sourceHongguo)
					_, _ = engine.downloads.snapshot()
					readerOps.Add(1)
				}
			}
		}()
	}

	if err := engine.moveDownloads(context.Background(), targetParent); err != nil {
		close(stopReaders)
		wg.Wait()
		t.Fatalf("moveDownloads failed: %v", err)
	}
	close(stopReaders)
	wg.Wait()

	if readerOps.Load() == 0 {
		t.Fatalf("expected concurrent readers to make progress during moveDownloads")
	}
	engine.downloads.mu.Lock()
	moving := engine.downloads.moving
	root := engine.downloads.root
	engine.downloads.mu.Unlock()
	if moving {
		t.Fatalf("expected manager.moving to be false after moveDownloads")
	}
	if _, err := os.Stat(filepath.Join(root, "job-0", "media.mp4")); err != nil {
		t.Fatalf("expected migrated file in new root %s: %v", root, err)
	}
}

func TestNativeCoverCacheConcurrentDedupAndSlotLimit(t *testing.T) {
	// Minimal valid PNG header + payload (synthetic, served strictly over local httptest).
	syntheticPNG := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x00}, 64)...)

	var active atomic.Int32
	var peak atomic.Int32
	var sameHits atomic.Int32
	gate := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		if r.URL.Path == "/same.png" {
			sameHits.Add(1)
			<-gate
		} else {
			time.Sleep(20 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(syntheticPNG)
	}))
	defer srv.Close()

	d := &Downloader{
		cfg:           defaultConfig(),
		client:        srv.Client(),
		providerHosts: map[string]string{},
		diagnostics:   newDiagnosticLog(t.TempDir()),
	}
	cache := newNativeCoverCache(t.TempDir(), d)

	// 1. Same URL deduplication across 16 concurrent goroutines.
	const sameWorkers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, sameWorkers)
	drama := nativeDrama{ID: "hongguo:1", Source: sourceHongguo, Cover: srv.URL + "/same.png"}
	for i := 0; i < sameWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := cache.loadAddress(context.Background(), drama, false)
			if err != nil || p == "" {
				errCh <- fmt.Errorf("loadAddress failed: path=%q err=%v", p, err)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
	if hits := sameHits.Load(); hits != 1 {
		t.Fatalf("expected single upstream fetch for same cover, got %d", hits)
	}

	// 2. Concurrency slot limit (= 4) across 12 distinct local URLs.
	peak.Store(0)
	const distinctCount = 12
	var wg2 sync.WaitGroup
	errCh2 := make(chan error, distinctCount)
	for i := 0; i < distinctCount; i++ {
		wg2.Add(1)
		idx := i
		go func() {
			defer wg2.Done()
			dr := nativeDrama{
				ID:     fmt.Sprintf("hongguo:%d", idx+10),
				Source: sourceHongguo,
				Cover:  fmt.Sprintf("%s/cover-%d.png", srv.URL, idx),
			}
			if _, err := cache.loadAddress(context.Background(), dr, false); err != nil {
				errCh2 <- err
			}
		}()
	}
	wg2.Wait()
	close(errCh2)
	for e := range errCh2 {
		t.Fatal(e)
	}
	if p := peak.Load(); p > 4 {
		t.Fatalf("expected cover cache concurrency <= 4, observed %d", p)
	}
	if len(cache.slots) != 0 {
		t.Fatalf("expected 0 leaked cover slots, got %d", len(cache.slots))
	}
}

func TestNativeStreamServerCloseCancelsActiveSessions(t *testing.T) {
	d := &Downloader{
		cfg:         defaultConfig(),
		client:      &http.Client{},
		diagnostics: newDiagnosticLog(t.TempDir()),
	}
	stream, err := newNativeStreamServer(d)
	if err != nil {
		t.Fatalf("newNativeStreamServer: %v", err)
	}

	_, tok1 := stream.nativeOpen(providerMedia{URL: "http://127.0.0.1/a.mp4"})
	_, tok2 := stream.nativeOpen(providerMedia{URL: "http://127.0.0.1/b.mp4"})

	stream.mu.Lock()
	ctx1 := stream.sessions[tok1].ctx
	ctx2 := stream.sessions[tok2].ctx
	stream.mu.Unlock()

	stream.close()

	select {
	case <-ctx1.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected session 1 context to be cancelled on stream.close()")
	}
	select {
	case <-ctx2.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected session 2 context to be cancelled on stream.close()")
	}
	stream.mu.Lock()
	remaining := len(stream.sessions)
	stream.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining sessions after close, got %d", remaining)
	}
}
