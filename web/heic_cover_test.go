package main

import (
	"bytes"
	"duanjuapp/native/core"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHEICCompatManagerKeyLookup304AndUploadToken(t *testing.T) {
	dir := t.TempDir()
	mgr := newHEICCompatManager(dir)
	defer mgr.close()

	origPath := filepath.Join(dir, "sample.heic")
	if err := os.WriteFile(origPath, []byte("fake-heic-payload"), 0600); err != nil {
		t.Fatalf("write orig: %v", err)
	}

	key1, err := mgr.compatKeyForFile(origPath)
	if err != nil || len(key1) != 32 {
		t.Fatalf("compatKeyForFile unexpected: key=%q err=%v", key1, err)
	}
	if _, err := mgr.compatKeyForFile(filepath.Join(dir, "missing.heic")); err == nil {
		t.Fatalf("expected error for missing file")
	}

	// Valid minimal JPEG payload encoded with image/jpeg.
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	validJPEG := jpegBuf.Bytes()

	// Invalid token must fail.
	if _, err := mgr.saveUploadedJPEG("nonexistent-token", validJPEG); err == nil {
		t.Fatalf("expected error for unknown upload token")
	}

	tok := mgr.issueUploadToken(key1)
	if tok == "" {
		t.Fatalf("expected non-empty upload token")
	}

	// Non-JPEG bytes must fail (token stays single-use / consumed or rejected).
	badTok := mgr.issueUploadToken(key1)
	if _, err := mgr.saveUploadedJPEG(badTok, []byte("not-a-jpeg-at-all-123456")); err == nil {
		t.Fatalf("expected invalid JPEG error")
	}

	// Valid JPEG upload succeeds.
	if _, err := mgr.saveUploadedJPEG(tok, validJPEG); err != nil {
		t.Fatalf("saveUploadedJPEG failed: %v", err)
	}
	// Reusing the same token must fail.
	if _, err := mgr.saveUploadedJPEG(tok, validJPEG); err == nil {
		t.Fatalf("expected error when reusing consumed upload token")
	}

	// Lookup returns saved path and preserves recent ModTime (so 304 Not Modified works).
	cachedPath, ok := mgr.lookup(key1)
	if !ok {
		t.Fatalf("expected lookup hit")
	}
	infoBefore, err := os.Stat(cachedPath)
	if err != nil {
		t.Fatalf("stat cachedPath: %v", err)
	}
	fixedPast := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(cachedPath, fixedPast, fixedPast); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if _, ok := mgr.lookup(key1); !ok {
		t.Fatalf("expected second lookup hit")
	}
	infoAfter, err := os.Stat(cachedPath)
	if err != nil {
		t.Fatalf("stat after lookup: %v", err)
	}
	if !infoAfter.ModTime().Equal(fixedPast) {
		t.Fatalf("lookup should preserve recent ModTime for 304 caching: got %v want %v", infoAfter.ModTime(), fixedPast)
	}
	_ = infoBefore

	// Old ModTime (>12h) should refresh ModTime on lookup.
	veryOld := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(cachedPath, veryOld, veryOld); err != nil {
		t.Fatalf("chtimes old: %v", err)
	}
	if _, ok := mgr.lookup(key1); !ok {
		t.Fatalf("expected old lookup hit")
	}
	infoRefreshed, err := os.Stat(cachedPath)
	if err != nil {
		t.Fatalf("stat refreshed: %v", err)
	}
	if !infoRefreshed.ModTime().After(veryOld.Add(time.Hour)) {
		t.Fatalf("expected stale ModTime to be refreshed on lookup, got %v", infoRefreshed.ModTime())
	}

	// Stale .part file should be cleaned up by schedulePrune.
	stalePart := filepath.Join(mgr.dir, "abandoned.part")
	if err := os.WriteFile(stalePart, []byte("partial"), 0600); err != nil {
		t.Fatalf("write stale part: %v", err)
	}
	oldPartTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePart, oldPartTime, oldPartTime)
	mgr.mu.Lock()
	mgr.lastPrune = time.Time{}
	mgr.mu.Unlock()
	mgr.schedulePrune(cachedPath)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stalePart); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(stalePart); !os.IsNotExist(err) {
		t.Fatalf("expected stale .part file to be removed by schedulePrune")
	}
}

func TestBuildSingleFrameHEVCMP4(t *testing.T) {
	frame := &core.HEICWebFrame{
		Width:  720,
		Height: 1280,
		HVCC:   []byte{1, 1, 0x60, 0, 0, 0, 0, 0, 0, 0, 0, 0, 90, 0xf0, 0, 0xfc, 0xfd, 0xf8, 0xf8, 0, 0, 0x0f, 0},
		Sample: []byte{0, 0, 0, 4, 0x26, 0x01, 0xaa, 0xbb},
	}
	mp4 := buildSingleFrameHEVCMP4(frame)
	boxes := parseMP4Boxes(mp4, 0, len(mp4))
	if len(boxes) != 3 || boxes[0].boxType != "ftyp" || boxes[1].boxType != "moov" || boxes[2].boxType != "mdat" {
		t.Fatalf("unexpected top-level MP4 boxes: %+v", boxes)
	}

	// Verify inspectMP4Signature can read the synthesized HEVC MP4 dimensions and codec.
	p := filepath.Join(t.TempDir(), "frame.mp4")
	if err := os.WriteFile(p, mp4, 0600); err != nil {
		t.Fatalf("write mp4: %v", err)
	}
	sig, err := inspectMP4Signature(p)
	if err != nil {
		t.Fatalf("inspectMP4Signature failed: %v", err)
	}
	if sig.codec != "hvc1" || sig.width != 720 || sig.height != 1280 {
		t.Fatalf("unexpected signature: %+v", sig)
	}
}
