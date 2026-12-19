package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCENCSimultaneousRangeDecryption(t *testing.T) {
	key := []byte("0123456789abcdef")
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}

	const totalSize = 64 * 1024
	plaintext := make([]byte, totalSize)
	for i := range plaintext {
		plaintext[i] = byte((i*31 + 17) & 0xff)
	}

	// Build encrypted copy with multiple spans (full-sample and subsample) and a moov overlay.
	encrypted := make([]byte, totalSize)
	copy(encrypted, plaintext)

	moovOffset := int64(128)
	moovBytes := bytes.Repeat([]byte("MOOV"), 64) // 256 bytes
	copy(plaintext[moovOffset:moovOffset+int64(len(moovBytes))], moovBytes)
	// Put different bytes in encrypted file at moovOffset to ensure overlay works.
	copy(encrypted[moovOffset:moovOffset+int64(len(moovBytes))], bytes.Repeat([]byte("XXXX"), 64))

	var spans []cencSampleSpan
	for i := 0; i < 16; i++ {
		off := int64(2048 + i*2048)
		var iv [16]byte
		binary.BigEndian.PutUint64(iv[8:], uint64(i+1))
		span := cencSampleSpan{
			offset: off,
			size:   1536,
			iv:     iv,
		}
		if i%2 == 0 {
			span.subsamples = []cencSubsample{
				{clear: 16, protected: 500},
				{clear: 20, protected: 1000},
			}
			// Encrypt protected parts
			stream := cipher.NewCTR(block, iv[:])
			stream.XORKeyStream(encrypted[off+16:off+516], plaintext[off+16:off+516])
			stream.XORKeyStream(encrypted[off+536:off+1536], plaintext[off+536:off+1536])
		} else {
			cipher.NewCTR(block, iv[:]).XORKeyStream(encrypted[off:off+1536], plaintext[off:off+1536])
		}
		spans = append(spans, span)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(encrypted))
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()

	headPlain := append([]byte(nil), plaintext[:2048]...)
	mgr.metadata["tok/video.mp4"] = &cencStreamMetadata{
		upstreamURL: upstream.URL + "/video.mp4",
		key:         key,
		block:       block,
		totalSize:   totalSize,
		moovOffset:  moovOffset,
		moovBytes:   moovBytes,
		spans:       spans,
		headPlain:   headPlain,
		lastUsed:    time.Now(),
	}

	ranges := [][2]int64{
		{0, 511},            // inside headPlain + moov
		{100, 400},          // across moov overlay
		{1500, 3000},        // crosses headPlain -> first encrypted span
		{2060, 2600},        // starts mid-subsample
		{4096 + 100, 12000}, // spans multiple samples & gaps
		{10000, 25000},      // large multi-span slice
		{totalSize - 1024, totalSize - 1},
		{0, totalSize - 1}, // full stream
	}

	const workers = 32
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := ranges[id%len(ranges)]
			req := httptest.NewRequest(http.MethodGet, "/api/stream/tok/video.mp4", nil)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", rng[0], rng[1]))
			rec := httptest.NewRecorder()
			mgr.serveDecrypted(rec, req, "tok/video.mp4", upstream.URL+"/video.mp4", key)
			if rec.Code != http.StatusPartialContent {
				errCh <- fmt.Errorf("worker %d: expected 206, got %d", id, rec.Code)
				return
			}
			want := plaintext[rng[0] : rng[1]+1]
			if !bytes.Equal(rec.Body.Bytes(), want) {
				errCh <- fmt.Errorf("worker %d: range %d-%d decrypted bytes mismatch (got %d bytes, want %d)", id, rng[0], rng[1], rec.Body.Len(), len(want))
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}

func TestCENCLoadMetadataSingleFlightAndRelease(t *testing.T) {
	var probeHits atomic.Int32
	gate := make(chan struct{})
	// Build a minimal valid unencrypted MP4 (ftyp + moov) so probeUpstreamMP4 succeeds quickly.
	ftyp := mp4MakeBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	moov := mp4MakeBox("moov", mp4MakeBox("mvhd", make([]byte, 100)))
	mp4 := append(ftyp, moov...)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeHits.Add(1)
		<-gate
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(mp4))
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()
	key := []byte("0123456789abcdef")
	mgr.registerKey("tok1", hex.EncodeToString(key))

	const callers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			meta, err := mgr.loadMetadata(context.Background(), "tok1/video.mp4", upstream.URL+"/video.mp4", key)
			if err != nil || meta == nil {
				errCh <- fmt.Errorf("loadMetadata failed: meta=%v err=%v", meta, err)
			}
		}()
	}
	time.Sleep(40 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
	if hits := probeHits.Load(); hits != 1 {
		t.Fatalf("expected single-flight upstream probe count 1, got %d", hits)
	}

	// Verify releaseToken during in-flight probe does not leave zombie cache entry.
	gate2 := make(chan struct{})
	upstream2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate2
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(mp4))
	}))
	defer upstream2.Close()

	mgr.registerKey("tok2", hex.EncodeToString(key))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mgr.loadMetadata(context.Background(), "tok2/video.mp4", upstream2.URL+"/video.mp4", key)
	}()
	time.Sleep(30 * time.Millisecond)
	mgr.releaseToken("tok2")
	close(gate2)
	<-done

	mgr.mu.Lock()
	_, zombie := mgr.metadata["tok2/video.mp4"]
	mgr.mu.Unlock()
	if zombie {
		t.Fatalf("expected released token metadata not to be cached after in-flight probe")
	}
}

func TestServeH264TranscodeSlotsPreemptionAndClose(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()

	var current atomic.Int32
	var maxActive atomic.Int32
	started := make(chan string, 16)

	srv.transcodeExec = func(ctx context.Context, ffmpeg string, args []string, stdout io.Writer, stderr io.Writer) error {
		cur := current.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer current.Add(-1)

		// Write oversized stderr to verify limitedBuffer caps memory.
		_, _ = stderr.Write(bytes.Repeat([]byte("E"), 32<<10))
		started <- args[len(args)-1]
		<-ctx.Done()
		return ctx.Err()
	}

	// Launch 4 concurrent transcodes with distinct tokens; only 2 may run concurrently.
	ctxAll, cancelAll := context.WithCancel(context.Background())
	defer cancelAll()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		tok := fmt.Sprintf("stream-%d", i)
		go func(token string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/stream/"+token+"/v.mp4?transcode=h264", nil).WithContext(ctxAll)
			rec := httptest.NewRecorder()
			srv.serveH264Transcode(rec, req, token, "http://127.0.0.1/v.mp4", nil, "", false)
		}(tok)
	}

	// Wait for 2 slots to become active.
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for transcode slot %d", i+1)
		}
	}
	time.Sleep(40 * time.Millisecond)
	if peak := maxActive.Load(); peak > 2 {
		t.Fatalf("expected max 2 concurrent transcodes, observed %d", peak)
	}

	// Verify srv.close() cancels all active and waiting transcodes promptly.
	srv.close()
	cancelAll()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("transcode goroutines did not exit promptly after close")
	}

	if active := current.Load(); active != 0 {
		t.Fatalf("expected 0 active transcodes after shutdown, got %d", active)
	}
	if len(srv.transcodeSlots) != 0 {
		t.Fatalf("expected 0 leaked transcode slots, got %d", len(srv.transcodeSlots))
	}
}

func TestDropCachedPlanCancelsActiveTranscode(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()

	srv.rememberPlan("sess-1", cachedPlaybackPlan{streamToken: "tok-drop"})
	txCtx, release := srv.beginTranscodeSession("tok-drop", context.Background())
	defer release()

	srv.dropCachedPlan("sess-1")

	select {
	case <-txCtx.Done():
	case <-time.After(time.Second):
		t.Fatalf("expected dropCachedPlan to cancel active transcode for streamToken")
	}
}

func TestHEICCompatManagerConcurrencyDedupAndSlotLimit(t *testing.T) {
	dir := t.TempDir()
	mgr := newHEICCompatManager(dir)
	defer mgr.close()

	// Create a valid minimal JPEG file to return from mock convertFunc.
	validJPEG := filepath.Join(dir, "valid.jpg")
	if err := os.WriteFile(validJPEG, append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{0x01}, 32)...), 0600); err != nil {
		t.Fatalf("write valid jpeg: %v", err)
	}

	// 1. Same-key deduplication: 20 concurrent callers -> 1 execution.
	var dedupCalls atomic.Int32
	gate := make(chan struct{})
	mgr.convertFunc = func(ctx context.Context, ffmpegBin string, rawDrama []byte, compatKey string) (string, error) {
		dedupCalls.Add(1)
		select {
		case <-gate:
			return validJPEG, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	const sameKeyCallers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, sameKeyCallers)
	for i := 0; i < sameKeyCallers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := mgr.convertWithFFmpeg(context.Background(), "ffmpeg", []byte(`{}`), "same-key")
			if err != nil || p != validJPEG {
				errCh <- fmt.Errorf("unexpected convert result: path=%q err=%v", p, err)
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
	if calls := dedupCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 deduplicated convert call, got %d", calls)
	}

	// 2. Slot limit (= 3) across 12 distinct keys.
	var active atomic.Int32
	var peak atomic.Int32
	mgr.convertFunc = func(ctx context.Context, ffmpegBin string, rawDrama []byte, compatKey string) (string, error) {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)
		time.Sleep(25 * time.Millisecond)
		return validJPEG, nil
	}

	const distinctKeys = 12
	var wg2 sync.WaitGroup
	errCh2 := make(chan error, distinctKeys)
	for i := 0; i < distinctKeys; i++ {
		wg2.Add(1)
		key := fmt.Sprintf("distinct-key-%d", i)
		go func(k string) {
			defer wg2.Done()
			p, err := mgr.convertWithFFmpeg(context.Background(), "ffmpeg", []byte(`{}`), k)
			if err != nil || p != validJPEG {
				errCh2 <- fmt.Errorf("key %s failed: path=%q err=%v", k, p, err)
			}
		}(key)
	}
	wg2.Wait()
	close(errCh2)
	for e := range errCh2 {
		t.Fatal(e)
	}
	if p := peak.Load(); p > 3 {
		t.Fatalf("expected HEIC convert concurrency <= 3, got %d", p)
	}
	if len(mgr.slots) != 0 {
		t.Fatalf("expected 0 leaked HEIC slots, got %d", len(mgr.slots))
	}
}

func TestBackgroundWorkersCtxExit(t *testing.T) {
	diary := newWebDiary()
	store, err := openWebStore(t.TempDir(), diary)
	if err != nil {
		t.Fatalf("openWebStore: %v", err)
	}
	worker := newConversionWorker(diary)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		worker.run(ctx)
	}()
	go func() {
		defer wg.Done()
		store.runBackgroundFollowChecker(ctx)
	}()

	worker.trigger()
	time.Sleep(20 * time.Millisecond)
	cancel()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("background workers did not exit promptly after context cancel")
	}

	// Already-cancelled context must return immediately even if wake channel is buffered.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	worker.trigger()
	done2 := make(chan struct{})
	go func() {
		worker.run(cancelledCtx)
		close(done2)
	}()
	select {
	case <-done2:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("conversionWorker.run did not exit immediately on pre-cancelled ctx")
	}
}

func TestWebStoreHighConcurrencyAndNonBlockingPin(t *testing.T) {
	diary := newWebDiary()
	store, err := openWebStore(t.TempDir(), diary)
	if err != nil {
		t.Fatalf("openWebStore: %v", err)
	}
	adminTok := "0123456789abcdef"
	pin := "123456"
	if _, err := store.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{
		ID:       "default",
		Name:     "管理员",
		Sources:  []string{"hongguo"},
		Download: true,
		Pin:      &pin,
	}); err != nil {
		t.Fatalf("saveProfile: %v", err)
	}

	const goroutines = 12
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*2)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tok := fmt.Sprintf("token-%010d", id)
			if id%3 == 0 {
				if _, err := store.switchProfile(tok, "default", "123456"); err != nil {
					errCh <- fmt.Errorf("switchProfile: %w", err)
					return
				}
			}
			_ = store.stateSnapshot(adminTok)
			if err := store.authorizeAction(adminTok, "hongguo", false, false); err != nil {
				errCh <- fmt.Errorf("authorizeAction: %w", err)
				return
			}
			drama := map[string]any{
				"id":       fmt.Sprintf("hongguo:%d", id),
				"source":   "hongguo",
				"title":    fmt.Sprintf("测试短剧%d", id),
				"episodes": 20,
			}
			if _, err := store.toggleFollow(adminTok, drama, true); err != nil {
				errCh <- fmt.Errorf("toggleFollow: %w", err)
				return
			}
			if _, err := store.saveWatchProgress(adminTok, map[string]any{
				"drama": drama,
				"index": 1,
			}); err != nil {
				errCh <- fmt.Errorf("saveWatchProgress: %w", err)
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}
