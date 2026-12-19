package main

import (
	"bytes"
	"context"
	"duanjuapp/native/core"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCENCParserMalformedBoundsSafety(t *testing.T) {
	// 1. 64-bit box size overflow must not wrap around or append an invalid box.
	malformed := make([]byte, 24)
	copy(malformed[0:8], []byte{0, 0, 0, 8, 'f', 't', 'y', 'p'})
	binary.BigEndian.PutUint32(malformed[8:12], 1)
	copy(malformed[12:16], "moov")
	binary.BigEndian.PutUint64(malformed[16:24], ^uint64(3)) // wraps uint64(8) + size64 to 4
	boxes := parseMP4Boxes(malformed, 0, len(malformed))
	if len(boxes) != 1 || boxes[0].boxType != "ftyp" {
		t.Fatalf("expected only ftyp box on overflowing size64, got %+v", boxes)
	}

	// 2. expandSampleIV must not panic if rawIV exceeds 16 bytes.
	iv := expandSampleIV(cencTrackConfig{perSampleIVSize: 16}, bytes.Repeat([]byte{0xab}, 40))
	if iv[0] != 0xab || iv[15] != 0xab {
		t.Fatalf("unexpected clamped IV: %x", iv)
	}

	// 3. parseAndUnwrapSTSD must ignore perSampleIVSize > 16 instead of causing panic later.
	tencPayload := make([]byte, 24)
	tencPayload[6] = 1   // isProtected
	tencPayload[7] = 200 // invalid > 16
	schi := mp4MakeBox("schi", mp4MakeBox("tenc", tencPayload))
	frma := mp4MakeBox("frma", []byte("avc1"))
	sinf := mp4MakeBox("sinf", frma, schi)
	encvBody := append(make([]byte, 78), sinf...)
	encv := mp4MakeBox("encv", encvBody)
	var cnt [4]byte
	binary.BigEndian.PutUint32(cnt[:], 1)
	stsdBytes := mp4MakeFullBox("stsd", 0, 0, cnt[:], encv)
	stsdBoxes := parseMP4Boxes(stsdBytes, 0, len(stsdBytes))
	cfg, found := parseAndUnwrapSTSD(stsdBytes, stsdBoxes[0])
	if found || cfg.perSampleIVSize > 16 {
		t.Fatalf("expected perSampleIVSize>16 tenc to be ignored, got found=%v cfg=%+v", found, cfg)
	}

	// 4. parseSAIZAndSAIO must reject huge entryCount without OOM and out-of-range chunkSamples index.
	var saizBody bytes.Buffer
	saizBody.Write([]byte{0, 0, 0, 0}) // version+flags
	saizBody.WriteByte(8)              // defaultInfoSize
	_ = binary.Write(&saizBody, binary.BigEndian, uint32(1))
	saizBoxBytes := mp4MakeBox("saiz", saizBody.Bytes())

	var saioHuge bytes.Buffer
	saioHuge.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&saioHuge, binary.BigEndian, uint32(0x7fffffff))
	saioHugeBytes := mp4MakeBox("saio", saioHuge.Bytes())

	combined := append(append([]byte(nil), saizBoxBytes...), saioHugeBytes...)
	cBoxes := parseMP4Boxes(combined, 0, len(combined))
	if _, ok := parseSAIZAndSAIO(nil, combined, 0, cBoxes[0], cBoxes[1], cencTrackConfig{perSampleIVSize: 8}, [][]int{{0}}, 0); ok {
		t.Fatalf("expected huge saio entryCount to fail safely")
	}

	// Out-of-bounds chunk sample index against infoSizes.
	var saioTwo bytes.Buffer
	saioTwo.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&saioTwo, binary.BigEndian, uint32(2))
	_ = binary.Write(&saioTwo, binary.BigEndian, uint32(0))
	_ = binary.Write(&saioTwo, binary.BigEndian, uint32(8))
	saioTwoBytes := mp4MakeBox("saio", saioTwo.Bytes())
	combined2 := append(append([]byte(nil), saizBoxBytes...), saioTwoBytes...)
	cBoxes2 := parseMP4Boxes(combined2, 0, len(combined2))
	if _, ok := parseSAIZAndSAIO(nil, combined2, 0, cBoxes2[0], cBoxes2[1], cencTrackConfig{perSampleIVSize: 8}, [][]int{{0}, {5}}, 0); ok {
		t.Fatalf("expected chunk index >= len(infoSizes) to fail safely")
	}
}

func TestCENCParseSAIZAndSAIOValid(t *testing.T) {
	// Build aux records with 8-byte IV + 1 subsample (6 bytes) = 14 bytes each, 2 samples.
	rec1 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 0, 1, 0, 4, 0, 0, 0, 16}
	rec2 := []byte{9, 10, 11, 12, 13, 14, 15, 16, 0, 1, 0, 2, 0, 0, 0, 32}
	rawAux := append(append([]byte(nil), rec1...), rec2...)

	var saizBody bytes.Buffer
	saizBody.Write([]byte{0, 0, 0, 0})
	saizBody.WriteByte(byte(len(rec1)))
	_ = binary.Write(&saizBody, binary.BigEndian, uint32(2))
	saizBytes := mp4MakeBox("saiz", saizBody.Bytes())

	var saioBody bytes.Buffer
	saioBody.Write([]byte{0, 0, 0, 0})
	_ = binary.Write(&saioBody, binary.BigEndian, uint32(1))
	_ = binary.Write(&saioBody, binary.BigEndian, uint32(0))
	saioBytes := mp4MakeBox("saio", saioBody.Bytes())

	moovData := append(append([]byte(nil), saizBytes...), saioBytes...)
	boxes := parseMP4Boxes(moovData, 0, len(moovData))

	aux, ok := parseSAIZAndSAIO(rawAux, moovData, 1000, boxes[0], boxes[1], cencTrackConfig{perSampleIVSize: 8}, [][]int{{0, 1}}, 0)
	if !ok || len(aux) != 2 {
		t.Fatalf("expected valid parseSAIZAndSAIO result, ok=%v len=%d", ok, len(aux))
	}
	if !bytes.Equal(aux[0].iv[:8], rec1[:8]) || len(aux[0].subsamples) != 1 || aux[0].subsamples[0].protected != 16 {
		t.Fatalf("unexpected aux[0]: %+v", aux[0])
	}
	if !bytes.Equal(aux[1].iv[:8], rec2[:8]) || len(aux[1].subsamples) != 1 || aux[1].subsamples[0].protected != 32 {
		t.Fatalf("unexpected aux[1]: %+v", aux[1])
	}
}

func TestCENCFetchRangeBytesUpstream200WithNonZeroStart(t *testing.T) {
	payload := make([]byte, 4096)
	for i := range payload {
		payload[i] = byte((i * 7) & 0xff)
	}
	// Upstream ignores Range header and always responds 200 OK with full payload.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()

	got, total, err := mgr.fetchRangeBytes(context.Background(), upstream.URL+"/v.mp4", 1000, 1063)
	if err != nil {
		t.Fatalf("fetchRangeBytes failed: %v", err)
	}
	if total != int64(len(payload)) {
		t.Fatalf("expected total %d, got %d", len(payload), total)
	}
	if !bytes.Equal(got, payload[1000:1064]) {
		t.Fatalf("range slice mismatch for 200 OK upstream: got %x want %x", got[:8], payload[1000:1008])
	}

	// Start beyond EOF must return error instead of returning offset 0 bytes.
	if _, _, err := mgr.fetchRangeBytes(context.Background(), upstream.URL+"/v.mp4", 5000, 5063); err == nil {
		t.Fatalf("expected error when start exceeds 200 OK body length")
	}
}

func TestCENCLoadMetadataSoleTokenReleaseNoZombie(t *testing.T) {
	gate := make(chan struct{})
	ftyp := mp4MakeBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	moov := mp4MakeBox("moov", mp4MakeBox("mvhd", make([]byte, 100)))
	mp4 := append(ftyp, moov...)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(mp4))
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()
	key := []byte("0123456789abcdef")
	// Register ONLY this single token so releasing it leaves len(mgr.keys) == 0.
	mgr.registerKey("sole", hex.EncodeToString(key))

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mgr.loadMetadata(context.Background(), "sole/video.mp4", upstream.URL+"/video.mp4", key)
	}()
	time.Sleep(30 * time.Millisecond)
	mgr.releaseToken("sole")
	close(gate)
	<-done

	mgr.mu.Lock()
	_, zombie := mgr.metadata["sole/video.mp4"]
	mgr.mu.Unlock()
	if zombie {
		t.Fatalf("sole released token must not leave zombie metadata cached")
	}
}

func TestConvertLocalHLSToMP4SubdirVariantAndPathTraversal(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	initSeg := append(mp4MakeBox("ftyp", []byte("isom\x00\x00\x02\x00isom")), mp4MakeBox("moov", make([]byte, 16))...)
	fragSeg := mp4MakeBox("moof", make([]byte, 16))
	if err := os.WriteFile(filepath.Join(sub, "init.mp4"), initSeg, 0600); err != nil {
		t.Fatalf("write init.mp4: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "seg0.m4s"), fragSeg, 0600); err != nil {
		t.Fatalf("write seg0.m4s: %v", err)
	}
	childM3U8 := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.0,\nseg0.m4s\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(filepath.Join(sub, "media.m3u8"), []byte(childM3U8), 0600); err != nil {
		t.Fatalf("write media.m3u8: %v", err)
	}
	masterM3U8 := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nsub/media.m3u8\n"
	masterPath := filepath.Join(dir, "master.m3u8")
	if err := os.WriteFile(masterPath, []byte(masterM3U8), 0600); err != nil {
		t.Fatalf("write master.m3u8: %v", err)
	}

	outPath := filepath.Join(dir, "out.mp4")
	if err := convertLocalHLSToMP4(masterPath, outPath); err != nil {
		t.Fatalf("convertLocalHLSToMP4 subdir variant failed: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil || !bytes.Equal(got, append(initSeg, fragSeg...)) {
		t.Fatalf("unexpected subdir variant output: err=%v len=%d", err, len(got))
	}

	// Path traversal in playlist must be rejected.
	evilPath := filepath.Join(sub, "evil.m3u8")
	_ = os.WriteFile(evilPath, []byte("#EXTM3U\n#EXTINF:1.0,\n../master.m3u8\n"), 0600)
	if err := convertLocalHLSToMP4(evilPath, filepath.Join(dir, "evil.mp4")); err == nil {
		t.Fatalf("expected path traversal in HLS playlist to fail")
	}
}

func TestSplitAnnexBNALUsExtraLeadingZerosAndCopyPlainFile(t *testing.T) {
	// 5 zero bytes before 0x01 should not leave trailing 0x00 on the preceding NALU.
	stream := []byte{
		0, 0, 0, 1, 0x67, 0x42, 0x00, 0x00,
		0, 0, 0, 0, 1, 0x68, 0xce,
	}
	nalus := splitAnnexBNALUs(stream)
	if len(nalus) != 2 {
		t.Fatalf("expected 2 nalus, got %d", len(nalus))
	}
	if !bytes.Equal(nalus[0], []byte{0x67, 0x42}) {
		t.Fatalf("expected extra zeros stripped from NALU 0, got %x", nalus[0])
	}
	if !bytes.Equal(nalus[1], []byte{0x68, 0xce}) {
		t.Fatalf("unexpected NALU 1: %x", nalus[1])
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	_ = os.WriteFile(src, []byte("hello-plain-copy"), 0600)
	if err := copyPlainFile(src, dst); err != nil {
		t.Fatalf("copyPlainFile failed: %v", err)
	}
	copied, err := os.ReadFile(dst)
	if err != nil || string(copied) != "hello-plain-copy" {
		t.Fatalf("unexpected copied content: %q err=%v", string(copied), err)
	}
}

func TestWebStorePinChangeLocksOtherSessionsAndSessionCapEviction(t *testing.T) {
	ws, err := openWebStore(t.TempDir(), newWebDiary())
	if err != nil {
		t.Fatalf("openWebStore failed: %v", err)
	}
	adminTok := "tok-admin-primary-0001"
	otherAdminTok := "tok-admin-second-0002"

	// Both sessions initially unlocked (no PIN yet).
	if err := ws.authorizeAction(otherAdminTok, "hongguo", false, true); err != nil {
		t.Fatalf("expected otherAdminTok initially unlocked: %v", err)
	}

	// Admin sets a PIN -> otherAdminTok must be locked while adminTok remains unlocked.
	_, err = ws.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("pin1234")})
	if err != nil {
		t.Fatalf("saveProfile set PIN failed: %v", err)
	}
	if err := ws.authorizeAction(adminTok, "hongguo", false, true); err != nil {
		t.Fatalf("expected adminTok to remain unlocked: %v", err)
	}
	if err := ws.authorizeAction(otherAdminTok, "hongguo", false, true); err == nil {
		t.Fatalf("expected otherAdminTok to be locked after PIN change")
	}

	// Fill > 512 sessions and ensure cap is enforced and lockProfile still works on new session.
	for i := 0; i < 530; i++ {
		tok := fmt.Sprintf("bulk-session-token-%04d", i)
		_ = ws.stateSnapshot(tok)
	}
	ws.mu.Lock()
	sessCount := len(ws.sessions)
	ws.mu.Unlock()
	if sessCount > 512 {
		t.Fatalf("expected ws.sessions capped at 512, got %d", sessCount)
	}

	newTok := "tok-session-531-unlock"
	if _, err := ws.switchProfile(newTok, "default", "pin1234"); err != nil {
		t.Fatalf("switchProfile on 531st session failed: %v", err)
	}
	lockedSnap := ws.lockProfile(newTok)
	if !lockedSnap["locked"].(bool) {
		t.Fatalf("expected lockProfile to lock 531st session")
	}
	if err := ws.authorizeAction(newTok, "hongguo", false, false); err == nil {
		t.Fatalf("expected locked 531st session to be rejected")
	}
}

func TestHandleRPCAuthorizationAndSourceBypassProtection(t *testing.T) {
	srv := newTestWebServer(t)
	defer srv.close()
	handler := srv.routes()

	adminTok := "tok-admin-auth-test01"
	guestTok := "tok-guest-auth-test01"

	// Configure admin PIN + guest with only hongguo and no download.
	if _, err := srv.store.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{ID: "default", Name: "管理员", Pin: strPtr("admin999")}); err != nil {
		t.Fatalf("set admin pin: %v", err)
	}
	snap, err := srv.store.saveProfile(adminTok, struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Sources  []string `json:"sources"`
		Download bool     `json:"download"`
		Pin      *string  `json:"pin"`
	}{Name: "访客", Sources: []string{"hongguo"}, Download: false, Pin: strPtr("guest999")})
	if err != nil {
		t.Fatalf("create guest: %v", err)
	}
	var guestID string
	for _, p := range snap["profiles"].([]map[string]any) {
		if p["id"] != "default" {
			guestID = p["id"].(string)
		}
	}
	if _, err := srv.store.switchProfile(guestTok, guestID, "guest999"); err != nil {
		t.Fatalf("switch guest: %v", err)
	}

	postRPC := func(tok string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/rpc", strings.NewReader(body))
		req.Header.Set("X-Session-Token", tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Blocked internal actions (cover / prepareCover) return 400.
	for _, act := range []string{"cover", "prepareCover"} {
		rec := postRPC(adminTok, fmt.Sprintf(`{"action":%q}`, act))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", act, rec.Code)
		}
	}

	// 2. Non-admin cannot call updateSystemProxy.
	if rec := postRPC(guestTok, `{"action":"updateSystemProxy","systemProxy":{"mode":"manual"}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for guest updateSystemProxy, got %d", rec.Code)
	}

	// 3. Guest cannot bypass source check by omitting drama.source and using drama.id prefix.
	if rec := postRPC(guestTok, `{"action":"detail","drama":{"id":"yeguo:12345"}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for guest omitting drama.source on yeguo:12345, got %d", rec.Code)
	}

	// 4. Guest cannot probe forbidden source via /api/sources/check, and empty body only probes permitted sources.
	srv.sourceProbeFunc = func(ctx context.Context, sourceID string) sourceCheckResult {
		return sourceCheckResult{ID: sourceID, OK: true, Count: 1}
	}
	forbidCheckReq := httptest.NewRequest(http.MethodPost, "/api/sources/check", strings.NewReader(`{"source":"yeguo"}`))
	forbidCheckReq.Header.Set("X-Session-Token", guestTok)
	forbidCheckRec := httptest.NewRecorder()
	handler.ServeHTTP(forbidCheckRec, forbidCheckReq)
	if forbidCheckRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for guest probing forbidden source, got %d", forbidCheckRec.Code)
	}

	allCheckReq := httptest.NewRequest(http.MethodPost, "/api/sources/check", strings.NewReader(`{}`))
	allCheckReq.Header.Set("X-Session-Token", guestTok)
	allCheckRec := httptest.NewRecorder()
	handler.ServeHTTP(allCheckRec, allCheckReq)
	if allCheckRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for guest permitted source check, got %d", allCheckRec.Code)
	}
	var checkOut struct {
		Results []sourceCheckResult `json:"results"`
	}
	_ = json.Unmarshal(allCheckRec.Body.Bytes(), &checkOut)
	if len(checkOut.Results) != 1 || checkOut.Results[0].ID != "hongguo" {
		t.Fatalf("expected guest source check to only include hongguo, got %+v", checkOut.Results)
	}

	// 5. Locked session cannot invoke hongguoDevices or cancelPlayback.
	srv.store.lockProfile(guestTok)
	for _, act := range []string{"hongguoDevices", "cancelPlayback"} {
		rec := postRPC(guestTok, fmt.Sprintf(`{"action":%q}`, act))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for locked %s, got %d", act, rec.Code)
		}
	}
}

func TestServeH264TranscodeErrorAndCancelStatusCodes(t *testing.T) {
	// buildH264TranscodeArgs ignores +Inf / NaN / out-of-range start.
	for _, badStart := range []string{"+Inf", "-Inf", "NaN", "999999"} {
		args := buildH264TranscodeArgs("http://127.0.0.1/v.mp4", nil, badStart, false)
		if slices.Contains(args, "-ss") {
			t.Fatalf("expected no -ss for start=%q, got %v", badStart, args)
		}
	}

	srv := newTestWebServer(t)
	defer srv.close()
	srv.transcodeExec = func(ctx context.Context, ffmpeg string, args []string, stdout io.Writer, stderr io.Writer) error {
		_, _ = stderr.Write([]byte("ffmpeg error"))
		return errors.New("exit status 1")
	}

	// Immediate failure before any bytes written -> 502 Bad Gateway (not 200 OK).
	req := httptest.NewRequest(http.MethodGet, "/api/stream/t/v.mp4?transcode=h264", nil)
	rec := httptest.NewRecorder()
	srv.serveH264Transcode(rec, req, "tok-fail", "http://127.0.0.1/v.mp4", nil, "", false)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on immediate transcode failure, got %d", rec.Code)
	}

	// Slot wait cancelled -> 503 Service Unavailable (not 200 OK).
	srv.transcodeSlots <- struct{}{}
	srv.transcodeSlots <- struct{}{}
	defer func() {
		<-srv.transcodeSlots
		<-srv.transcodeSlots
	}()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req2 := httptest.NewRequest(http.MethodGet, "/api/stream/t/v.mp4?transcode=h264", nil).WithContext(canceledCtx)
	rec2 := httptest.NewRecorder()
	srv.serveH264Transcode(rec2, req2, "tok-cancel", "http://127.0.0.1/v.mp4", nil, "", false)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when transcode slot wait is cancelled, got %d", rec2.Code)
	}
}

func TestDefaultSourceProbeUsesValidReadSequence(t *testing.T) {
	dir := t.TempDir()
	initReq, _ := json.Marshal(map[string]any{
		"action":    "initialize",
		"directory": dir,
		"downloads": filepath.Join(dir, "downloads"),
	})
	_ = core.NativeRequest(string(initReq))

	srv := newTestWebServer(t)
	defer srv.close()

	// Already-cancelled context exercises cancelRead path with sequence; must return timeout without invalid marker.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	res := srv.defaultSourceProbe(canceledCtx, "hongguo")
	if res.Error == "请求标记无效" {
		t.Fatalf("defaultSourceProbe failed with invalid request marker: %+v", res)
	}
}

func TestProbeExistingInstanceIgnoresProxyAndListenFallback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/bootstrap" {
			writeJSONResponse(w, http.StatusOK, map[string]any{"ok": true, "version": "1.0.13+113"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	// Point HTTP_PROXY to a dead address to verify probeExistingInstance ignores proxy for loopback.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	addr := strings.TrimPrefix(ts.URL, "http://")
	gotURL, ok := probeExistingInstance(addr)
	if !ok || gotURL != ts.URL {
		t.Fatalf("expected probeExistingInstance to detect %s despite HTTP_PROXY, got ok=%v url=%q", ts.URL, ok, gotURL)
	}

	// Verify listenWithFallback falls back when requested port is occupied.
	ln, actualAddr, err := listenWithFallback(addr, true)
	if err != nil {
		t.Fatalf("listenWithFallback failed: %v", err)
	}
	defer ln.Close()
	if actualAddr == addr {
		t.Fatalf("expected fallback to a different port than occupied %s", addr)
	}
}
