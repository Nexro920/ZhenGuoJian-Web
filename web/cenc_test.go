package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func buildSyntheticCENCMP4(t *testing.T, key []byte, moovAtEnd bool) (encrypted []byte, plainSamples [][]byte) {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}

	// Two samples: sample 0 uses subsamples (clear 8 + protected 32), sample 1 uses subsamples (clear 4 + protected 44).
	s0 := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 10) // 40 bytes
	s1 := bytes.Repeat([]byte{0xaa, 0xbb, 0xcc, 0xdd}, 12) // 48 bytes
	plainSamples = [][]byte{append([]byte(nil), s0...), append([]byte(nil), s1...)}

	iv0 := [8]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	iv1 := [8]byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}

	enc0 := append([]byte(nil), s0...)
	var iv16_0 [16]byte
	copy(iv16_0[:8], iv0[:])
	cipher.NewCTR(block, iv16_0[:]).XORKeyStream(enc0[8:40], s0[8:40])

	enc1 := append([]byte(nil), s1...)
	var iv16_1 [16]byte
	copy(iv16_1[:8], iv1[:])
	cipher.NewCTR(block, iv16_1[:]).XORKeyStream(enc1[4:48], s1[4:48])

	mdatPayload := append(append([]byte(nil), enc0...), enc1...)
	ftyp := makeMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdat := makeMP4Box("mdat", mdatPayload)

	buildMOOV := func(chunkOffset uint32) []byte {
		// tkhd v0: 4 bytes version/flags + 8 bytes times + 4 bytes trackID=1 + rest
		tkhdBody := make([]byte, 80)
		binary.BigEndian.PutUint32(tkhdBody[8:12], 1)
		tkhd := makeFullBox("tkhd", 0, 1, tkhdBody)

		// sinf -> frma("avc1") + schi(tenc(isProtected=1, perSampleIVSize=8, KID=16 zeros))
		frma := makeMP4Box("frma", []byte("avc1"))
		tencBody := make([]byte, 20) // version/flags(4) + reserved(2) + isProtected(1) + ivSize(1) + KID(16) -> body after fullbox header is 20 bytes
		tencBody[2] = 1              // isProtected
		tencBody[3] = 8              // perSampleIVSize
		tenc := makeFullBox("tenc", 0, 0, tencBody)
		schi := makeMP4Box("schi", tenc)
		sinf := makeMP4Box("sinf", append(frma, schi...))

		// encv: 78 fixed bytes + sinf
		encvPayload := append(make([]byte, 78), sinf...)
		encv := makeMP4Box("encv", encvPayload)
		stsdBody := make([]byte, 4)
		binary.BigEndian.PutUint32(stsdBody, 1)
		stsd := makeFullBox("stsd", 0, 0, append(stsdBody, encv...))

		// stsz: fixed=0, count=2, sizes=[40, 48]
		stszBody := make([]byte, 16)
		binary.BigEndian.PutUint32(stszBody[0:4], 0)
		binary.BigEndian.PutUint32(stszBody[4:8], 2)
		binary.BigEndian.PutUint32(stszBody[8:12], uint32(len(s0)))
		binary.BigEndian.PutUint32(stszBody[12:16], uint32(len(s1)))
		stsz := makeFullBox("stsz", 0, 0, stszBody)

		// stsc: 1 entry (firstChunk=1, samplesPerChunk=2, sdi=1)
		stscBody := make([]byte, 16)
		binary.BigEndian.PutUint32(stscBody[0:4], 1)
		binary.BigEndian.PutUint32(stscBody[4:8], 1)
		binary.BigEndian.PutUint32(stscBody[8:12], 2)
		binary.BigEndian.PutUint32(stscBody[12:16], 1)
		stsc := makeFullBox("stsc", 0, 0, stscBody)

		// stco: 1 entry -> chunkOffset
		stcoBody := make([]byte, 8)
		binary.BigEndian.PutUint32(stcoBody[0:4], 1)
		binary.BigEndian.PutUint32(stcoBody[4:8], chunkOffset)
		stco := makeFullBox("stco", 0, 0, stcoBody)

		// senc: flags=0x02 (useSubsamples), count=2
		var sencBuf bytes.Buffer
		_ = binary.Write(&sencBuf, binary.BigEndian, uint32(2))
		// sample 0: iv0 + 1 subsample (clear=8, protected=32)
		sencBuf.Write(iv0[:])
		_ = binary.Write(&sencBuf, binary.BigEndian, uint16(1))
		_ = binary.Write(&sencBuf, binary.BigEndian, uint16(8))
		_ = binary.Write(&sencBuf, binary.BigEndian, uint32(32))
		// sample 1: iv1 + 1 subsample (clear=4, protected=44)
		sencBuf.Write(iv1[:])
		_ = binary.Write(&sencBuf, binary.BigEndian, uint16(1))
		_ = binary.Write(&sencBuf, binary.BigEndian, uint16(4))
		_ = binary.Write(&sencBuf, binary.BigEndian, uint32(44))
		senc := makeFullBox("senc", 0, 0x02, sencBuf.Bytes())

		stblPayload := bytes.Join([][]byte{stsd, stsz, stsc, stco, senc}, nil)
		stbl := makeMP4Box("stbl", stblPayload)
		minf := makeMP4Box("minf", stbl)
		mdia := makeMP4Box("mdia", minf)
		trak := makeMP4Box("trak", append(tkhd, mdia...))
		return makeMP4Box("moov", trak)
	}

	if moovAtEnd {
		mdatDataOffset := uint32(len(ftyp) + 8)
		moov := buildMOOV(mdatDataOffset)
		encrypted = bytes.Join([][]byte{ftyp, mdat, moov}, nil)
		return encrypted, plainSamples
	}
	// First pass to measure moov length.
	moovDummy := buildMOOV(0)
	mdatDataOffset := uint32(len(ftyp) + len(moovDummy) + 8)
	moov := buildMOOV(mdatDataOffset)
	encrypted = bytes.Join([][]byte{ftyp, moov, mdat}, nil)
	return encrypted, plainSamples
}

func buildSyntheticFragmentedCENCMP4(t *testing.T, key []byte) (encrypted []byte, plainSample []byte) {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}

	plainSample = bytes.Repeat([]byte("FRAGMENT"), 8) // 64 bytes
	iv := [8]byte{0xaa, 0xbb, 0xcc, 0xdd, 0x01, 0x02, 0x03, 0x04}
	var iv16 [16]byte
	copy(iv16[:8], iv[:])
	encSample := make([]byte, len(plainSample))
	cipher.NewCTR(block, iv16[:]).XORKeyStream(encSample, plainSample)

	ftyp := makeMP4Box("ftyp", []byte("iso5\x00\x00\x00\x01iso5"))

	// moov with trak(tkhd + encv/sinf/tenc) + mvex(trex)
	tkhdBody := make([]byte, 80)
	binary.BigEndian.PutUint32(tkhdBody[8:12], 1)
	tkhd := makeFullBox("tkhd", 0, 1, tkhdBody)

	frma := makeMP4Box("frma", []byte("avc1"))
	tencBody := make([]byte, 20)
	tencBody[2] = 1 // isProtected
	tencBody[3] = 8 // perSampleIVSize
	tenc := makeFullBox("tenc", 0, 0, tencBody)
	sinf := makeMP4Box("sinf", append(frma, makeMP4Box("schi", tenc)...))
	encv := makeMP4Box("encv", append(make([]byte, 78), sinf...))
	stsdCount := make([]byte, 4)
	binary.BigEndian.PutUint32(stsdCount, 1)
	stsd := makeFullBox("stsd", 0, 0, append(stsdCount, encv...))
	stbl := makeMP4Box("stbl", stsd)
	trak := makeMP4Box("trak", append(tkhd, makeMP4Box("mdia", makeMP4Box("minf", stbl))...))

	trexBody := make([]byte, 20)
	binary.BigEndian.PutUint32(trexBody[0:4], 1) // trackID=1
	binary.BigEndian.PutUint32(trexBody[12:16], uint32(len(plainSample)))
	trex := makeFullBox("trex", 0, 0, trexBody)
	mvex := makeMP4Box("mvex", trex)
	moov := makeMP4Box("moov", append(trak, mvex...))

	// Build moof with tfhd(trackID=1) + trun(data_offset + sample_size) + senc
	buildMOOF := func(dataOffset int32) []byte {
		tfhdBody := make([]byte, 4)
		binary.BigEndian.PutUint32(tfhdBody, 1)
		tfhd := makeFullBox("tfhd", 0, 0, tfhdBody)

		var trunBuf bytes.Buffer
		_ = binary.Write(&trunBuf, binary.BigEndian, uint32(1)) // sample count
		_ = binary.Write(&trunBuf, binary.BigEndian, dataOffset)
		_ = binary.Write(&trunBuf, binary.BigEndian, uint32(len(plainSample)))
		trun := makeFullBox("trun", 0, 0x000201, trunBuf.Bytes())

		var sencBuf bytes.Buffer
		_ = binary.Write(&sencBuf, binary.BigEndian, uint32(1))
		sencBuf.Write(iv[:])
		senc := makeFullBox("senc", 0, 0, sencBuf.Bytes())

		traf := makeMP4Box("traf", bytes.Join([][]byte{tfhd, trun, senc}, nil))
		return makeMP4Box("moof", traf)
	}

	moofDummy := buildMOOF(0)
	moof := buildMOOF(int32(len(moofDummy) + 8))
	mdat := makeMP4Box("mdat", encSample)
	encrypted = bytes.Join([][]byte{ftyp, moov, moof, mdat}, nil)
	return encrypted, plainSample
}

func TestParseSingleHTTPRangeBoundaries(t *testing.T) {
	cases := []struct {
		header      string
		total       int64
		wantStart   int64
		wantEnd     int64
		wantPartial bool
		wantErr     bool
	}{
		{"", 1000, 0, 999, false, false},
		{"bytes=0-99", 1000, 0, 99, true, false},
		{"bytes=500-", 1000, 500, 999, true, false},
		{"bytes=-200", 1000, 800, 999, true, false},
		{"bytes=-5000", 1000, 0, 999, true, false},
		{"bytes=10-20, 30-40", 1000, 10, 20, true, false},
		{"bytes=900-5000", 1000, 900, 999, true, false},
		{"items=0-10", 1000, 0, 0, false, true},
		{"bytes=1000-1005", 1000, 0, 0, false, true},
		{"bytes=500-400", 1000, 0, 0, false, true},
		{"bytes=-0", 1000, 0, 0, false, true},
		{"bytes=abc-def", 1000, 0, 0, false, true},
	}

	for _, tc := range cases {
		start, end, partial, err := parseSingleHTTPRange(tc.header, tc.total)
		if tc.wantErr {
			if err == nil {
				t.Errorf("header %q: expected error, got %d-%d", tc.header, start, end)
			}
			continue
		}
		if err != nil || start != tc.wantStart || end != tc.wantEnd || partial != tc.wantPartial {
			t.Errorf("header %q: got (%d, %d, %v, %v), want (%d, %d, %v, nil)",
				tc.header, start, end, partial, err, tc.wantStart, tc.wantEnd, tc.wantPartial)
		}
	}
}

func TestDecryptCENCBytesAndFile(t *testing.T) {
	key := []byte("0123456789abcdef")

	for _, moovAtEnd := range []bool{false, true} {
		name := "moov_head"
		if moovAtEnd {
			name = "moov_tail"
		}
		t.Run(name, func(t *testing.T) {
			enc, plainSamples := buildSyntheticCENCMP4(t, key, moovAtEnd)
			dir := t.TempDir()
			inPath := filepath.Join(dir, "in.mp4")
			outPath := filepath.Join(dir, "out.mp4")
			if err := os.WriteFile(inPath, enc, 0600); err != nil {
				t.Fatalf("write in.mp4: %v", err)
			}
			if err := decryptCENCFile(inPath, hex.EncodeToString(key), outPath); err != nil {
				t.Fatalf("decryptCENCFile failed: %v", err)
			}
			dec, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatalf("read out.mp4: %v", err)
			}
			if bytes.Contains(dec, []byte("encv")) || bytes.Contains(dec, []byte("sinf")) || bytes.Contains(dec, []byte("senc")) {
				t.Fatalf("expected encv/sinf/senc to be unwrapped/freed")
			}
			if !bytes.Contains(dec, []byte("avc1")) {
				t.Fatalf("expected encv to be rewritten to avc1")
			}
			wantMdat := append(append([]byte(nil), plainSamples[0]...), plainSamples[1]...)
			if !bytes.Contains(dec, wantMdat) {
				t.Fatalf("decrypted MP4 does not contain expected plaintext samples")
			}
		})
	}

	// Invalid key & missing moov errors.
	if err := decryptCENCFile("ignored", "bad-hex", "ignored"); err == nil {
		t.Fatalf("expected error for invalid key hex")
	}
	if err := decryptCENCBytes([]byte("not an mp4"), key); err == nil {
		t.Fatalf("expected error for missing moov")
	}
}

func TestDecryptFragmentedCENCMP4AndStreamServe(t *testing.T) {
	key := []byte("fedcba9876543210")
	enc, plainSample := buildSyntheticFragmentedCENCMP4(t, key)

	// Direct bytes decryption.
	decCopy := append([]byte(nil), enc...)
	if err := decryptCENCBytes(decCopy, key); err != nil {
		t.Fatalf("decryptCENCBytes fragmented failed: %v", err)
	}
	if !bytes.Contains(decCopy, plainSample) {
		t.Fatalf("expected fragmented sample plaintext after decryptCENCBytes")
	}

	// Stream serving over httptest (exercises probeUpstreamMP4 fragmented fallback + Range serve).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "frag.mp4", time.Time{}, bytes.NewReader(enc))
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()
	mgr.registerKey("fragtok", hex.EncodeToString(key))

	req := httptest.NewRequest(http.MethodGet, "/api/stream/fragtok/frag.mp4", nil)
	rec := httptest.NewRecorder()
	mgr.serveDecrypted(rec, req, "fragtok/frag.mp4", upstream.URL+"/frag.mp4", key)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for fragmented stream, got %d", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), plainSample) {
		t.Fatalf("streamed fragmented MP4 missing decrypted sample")
	}
}

func TestCENCServeDecryptedRangesHeadAndUpstream200Fallback(t *testing.T) {
	key := []byte("0011223344556677")
	enc, _ := buildSyntheticCENCMP4(t, key, true)
	expectedPlain := append([]byte(nil), enc...)
	if err := decryptCENCBytes(expectedPlain, key); err != nil {
		t.Fatalf("reference decrypt failed: %v", err)
	}

	// Upstream that supports Range normally.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(enc))
	}))
	defer upstream.Close()

	mgr := newCENCStreamManager()
	defer mgr.close()
	mgr.registerKey("tokA", hex.EncodeToString(key))

	// 1. HEAD request returns headers with empty body.
	headReq := httptest.NewRequest(http.MethodHead, "/api/stream/tokA/video.mp4", nil)
	headRec := httptest.NewRecorder()
	mgr.serveDecrypted(headRec, headReq, "tokA/video.mp4", upstream.URL+"/video.mp4", key)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD expected 200 with empty body, got %d len=%d", headRec.Code, headRec.Body.Len())
	}

	// 2. Invalid Range returns 416.
	badReq := httptest.NewRequest(http.MethodGet, "/api/stream/tokA/video.mp4", nil)
	badReq.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", len(enc)+10, len(enc)+20))
	badRec := httptest.NewRecorder()
	mgr.serveDecrypted(badRec, badReq, "tokA/video.mp4", upstream.URL+"/video.mp4", key)
	if badRec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416 for out-of-range, got %d", badRec.Code)
	}

	// 3. Suffix range & partial range across mdat and moov match full decrypted reference.
	for _, rng := range []string{"bytes=0-31", "bytes=-40", "bytes=16-95"} {
		req := httptest.NewRequest(http.MethodGet, "/api/stream/tokA/video.mp4", nil)
		req.Header.Set("Range", rng)
		rec := httptest.NewRecorder()
		mgr.serveDecrypted(rec, req, "tokA/video.mp4", upstream.URL+"/video.mp4", key)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("range %s expected 206, got %d", rng, rec.Code)
		}
		start, end, _, _ := parseSingleHTTPRange(rng, int64(len(expectedPlain)))
		if !bytes.Equal(rec.Body.Bytes(), expectedPlain[start:end+1]) {
			t.Fatalf("range %s mismatch: got %x want %x", rng, rec.Body.Bytes(), expectedPlain[start:end+1])
		}
	}

	// 4. Upstream ignoring Range (always returning 200 OK) with headPlain cleared to force streaming path.
	upstream200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(enc)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(enc)
	}))
	defer upstream200.Close()

	mgr2 := newCENCStreamManager()
	defer mgr2.close()
	meta, err := mgr2.loadMetadata(t.Context(), "tokB/video.mp4", upstream200.URL+"/video.mp4", key)
	if err != nil {
		t.Fatalf("loadMetadata on 200-only upstream failed: %v", err)
	}
	// Clear headPlain to force the streaming decryption loop on a 200-only upstream.
	meta.headPlain = nil
	req2 := httptest.NewRequest(http.MethodGet, "/api/stream/tokB/video.mp4", nil)
	req2.Header.Set("Range", "bytes=20-80")
	rec2 := httptest.NewRecorder()
	mgr2.serveDecrypted(rec2, req2, "tokB/video.mp4", upstream200.URL+"/video.mp4", key)
	if rec2.Code != http.StatusPartialContent {
		t.Fatalf("200-only upstream range expected 206, got %d", rec2.Code)
	}
	if !bytes.Equal(rec2.Body.Bytes(), expectedPlain[20:81]) {
		t.Fatalf("200-only upstream decrypted slice mismatch")
	}
}
