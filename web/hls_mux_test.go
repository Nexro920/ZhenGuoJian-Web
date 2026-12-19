package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func encryptAES128CBCWithPKCS7(t *testing.T, plain, key, iv []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

func makeTSPacket(pid int, pusi bool, payload []byte) []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	pkt[1] = byte((pid >> 8) & 0x1f)
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid & 0xff)
	pkt[3] = 0x10 // payload only
	if len(payload) > 184 {
		payload = payload[:184]
	}
	copy(pkt[4:], payload)
	return pkt
}

func encodePTS(pts int64) []byte {
	return []byte{
		byte(0x21 | ((pts >> 29) & 0x0e)),
		byte((pts >> 22) & 0xff),
		byte(0x01 | ((pts >> 14) & 0xfe)),
		byte((pts >> 7) & 0xff),
		byte(0x01 | ((pts << 1) & 0xfe)),
	}
}

func buildSyntheticMPEGTS(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer

	// 1. PAT (PID 0): pointer_field=0, table_id=0x00, secLen=13, program=1 -> PMT PID 0x100
	pat := []byte{
		0x00,             // pointer field
		0x00, 0xb0, 0x0d, // table_id, section_syntax_indicator + section_length=13
		0x00, 0x01, 0xc1, 0x00, 0x00,
		0x00, 0x01, 0xe1, 0x00, // program 1 -> PID 0x0100
		0x00, 0x00, 0x00, 0x00, // CRC32 placeholder
	}
	buf.Write(makeTSPacket(0, true, pat))

	// 2. PMT (PID 0x100): H.264 (0x1b) PID 0x101, AAC (0x0f) PID 0x102
	pmt := []byte{
		0x00,             // pointer field
		0x02, 0xb0, 0x17, // table_id=0x02, section_length=23
		0x00, 0x01, 0xc1, 0x00, 0x00,
		0xe1, 0x01, // PCR PID
		0xf0, 0x00, // program_info_length = 0
		0x1b, 0xe1, 0x01, 0xf0, 0x00, // H.264 video PID 0x101
		0x0f, 0xe1, 0x02, 0xf0, 0x00, // AAC audio PID 0x102
		0x00, 0x00, 0x00, 0x00, // CRC32 placeholder
	}
	buf.Write(makeTSPacket(0x100, true, pmt))

	// 3. Video PES (PID 0x101) frame 1: SPS (type 7) + PPS (type 8) + IDR (type 5)
	sps := []byte{0x67, 0x42, 0xe0, 0x1e, 0xda, 0x02}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x00, 0x11, 0x22, 0x33, 0x44}
	var es1 bytes.Buffer
	es1.Write([]byte{0, 0, 0, 1})
	es1.Write(sps)
	es1.Write([]byte{0, 0, 0, 1})
	es1.Write(pps)
	es1.Write([]byte{0, 0, 1})
	es1.Write(idr)
	pes1 := append([]byte{0x00, 0x00, 0x01, 0xe0, 0x00, 0x00, 0x80, 0x80, 0x05}, encodePTS(90000)...)
	pes1 = append(pes1, es1.Bytes()...)
	buf.Write(makeTSPacket(0x101, true, pes1))

	// 4. Video PES frame 2 (non-IDR slice, type 1)
	slice := []byte{0x41, 0x9a, 0x01, 0x02, 0x03}
	pes2 := append([]byte{0x00, 0x00, 0x01, 0xe0, 0x00, 0x00, 0x80, 0x80, 0x05}, encodePTS(93000)...)
	pes2 = append(pes2, []byte{0, 0, 0, 1}...)
	pes2 = append(pes2, slice...)
	buf.Write(makeTSPacket(0x101, true, pes2))

	// 5. Audio PES (PID 0x102): ADTS AAC frame (LC profile=1, freqIdx=4 (44100Hz), chan=2)
	aacPayload := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}
	frameLen := 7 + len(aacPayload)
	adts := []byte{
		0xff, 0xf1, // sync + MPEG-4 + no CRC
		byte((1 << 6) | (4 << 2) | (2 >> 2)),
		byte(((2 & 0x03) << 6) | ((frameLen >> 11) & 0x03)),
		byte((frameLen >> 3) & 0xff),
		byte(((frameLen & 0x07) << 5) | 0x1f),
		0xfc,
	}
	adts = append(adts, aacPayload...)
	apes := append([]byte{0x00, 0x00, 0x01, 0xc0, 0x00, 0x00, 0x80, 0x80, 0x05}, encodePTS(90000)...)
	apes = append(apes, adts...)
	buf.Write(makeTSPacket(0x102, true, apes))

	return buf.Bytes()
}

func TestHLSAttrsAndEncryptedKeyDetection(t *testing.T) {
	attrs := parseHLSAttrs(`#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x00000000000000000000000000000001`)
	if attrs["METHOD"] != "AES-128" || attrs["URI"] != "key.bin" || !strings.HasPrefix(attrs["IV"], "0x") {
		t.Fatalf("unexpected attrs: %#v", attrs)
	}
	if playlistHasEncryptedKey("#EXTM3U\n#EXT-X-KEY:METHOD=NONE\nseg0.ts\n") {
		t.Fatalf("METHOD=NONE should not be detected as encrypted")
	}
	if !playlistHasEncryptedKey("#EXTM3U\r\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\r\nseg0.ts\r\n") {
		t.Fatalf("METHOD=AES-128 should be detected as encrypted")
	}
}

func TestDecryptHLSSegmentAndPKCS7(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := []byte("hello HLS encrypted segment payload!")

	// Explicit hex IV (including odd-length hex).
	var iv1 [16]byte
	iv1[15] = 0x0a
	enc1 := encryptAES128CBCWithPKCS7(t, plain, key, iv1[:])
	dec1, err := decryptHLSSegment(enc1, key, "0xa", 0)
	if err != nil || !bytes.Equal(dec1, plain) {
		t.Fatalf("explicit IV decrypt failed: err=%v got=%q", err, dec1)
	}

	// Sequence-number fallback IV.
	var iv2 [16]byte
	binary.BigEndian.PutUint64(iv2[8:], 42)
	enc2 := encryptAES128CBCWithPKCS7(t, plain, key, iv2[:])
	dec2, err := decryptHLSSegment(enc2, key, "", 42)
	if err != nil || !bytes.Equal(dec2, plain) {
		t.Fatalf("seq IV decrypt failed: err=%v got=%q", err, dec2)
	}

	// Passthrough when key len != 16.
	pass, err := decryptHLSSegment(plain, nil, "", 0)
	if err != nil || !bytes.Equal(pass, plain) {
		t.Fatalf("expected passthrough without key")
	}

	// Error cases.
	if _, err := decryptHLSSegment([]byte("short"), key, "", 0); err == nil {
		t.Fatalf("expected error for non-block-aligned ciphertext")
	}
	if _, err := decryptHLSSegment(enc1, key, "0xzzzz", 0); err == nil {
		t.Fatalf("expected error for invalid hex IV")
	}

	// pkcs7Strip leaves invalid padding untouched.
	badPad := make([]byte, 16)
	badPad[15] = 4
	badPad[14] = 1
	if len(pkcs7Strip(badPad)) != 16 {
		t.Fatalf("expected invalid pkcs7 padding to remain unchanged")
	}
}

func TestStripDisguisedTSPrefix(t *testing.T) {
	// 4 valid TS packets (4 * 188 = 752 bytes).
	ts4 := bytes.Join([][]byte{
		makeTSPacket(0, true, []byte{1, 2, 3}),
		makeTSPacket(0x100, true, []byte{4, 5, 6}),
		makeTSPacket(0x101, true, []byte{7, 8, 9}),
		makeTSPacket(0x101, false, []byte{10, 11, 12}),
	}, nil)

	// Already clean TS -> unchanged.
	if !bytes.Equal(stripDisguisedTSPrefix(ts4), ts4) {
		t.Fatalf("clean TS should remain unchanged")
	}

	// Disguised with PNG, JPEG, GIF, BMP, ID3 headers.
	headers := [][]byte{
		{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00},
		{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10},
		[]byte("GIF89a\x01\x00\x01\x00"),
		[]byte("BM\x00\x00\x00\x00\x00\x00"),
		[]byte("ID3\x03\x00\x00\x00"),
	}
	for _, hdr := range headers {
		// 4-packet TS
		disguised := append(append([]byte(nil), hdr...), ts4...)
		if got := stripDisguisedTSPrefix(disguised); !bytes.Equal(got, ts4) {
			t.Fatalf("failed to strip disguised header %x on 4-packet TS", hdr[:4])
		}
		// Short 2-packet TS (exercises hasDisguisedMediaHeader fallback)
		ts2 := ts4[:376]
		disguised2 := append(append([]byte(nil), hdr...), ts2...)
		if got := stripDisguisedTSPrefix(disguised2); !bytes.Equal(got, ts2) {
			t.Fatalf("failed to strip disguised header %x on 2-packet TS", hdr[:4])
		}
	}

	// Unknown garbage prefix with 4 sync bytes still stripped.
	garbage := append([]byte("XXXX-RANDOM-PREFIX-"), ts4...)
	if got := stripDisguisedTSPrefix(garbage); !bytes.Equal(got, ts4) {
		t.Fatalf("failed to strip unknown prefix before 4 TS packets")
	}

	// Non-TS payload left untouched.
	plain := []byte("not a transport stream at all")
	if got := stripDisguisedTSPrefix(plain); !bytes.Equal(got, plain) {
		t.Fatalf("non-TS payload should remain unchanged")
	}
}

func TestConvertLocalHLSToMP4RemuxAndFMP4(t *testing.T) {
	t.Run("disguised_encrypted_mpegts_remux", func(t *testing.T) {
		dir := t.TempDir()
		key := []byte("1234567890abcdef")
		tsRaw := buildSyntheticMPEGTS(t)
		// Wrap TS in a PNG disguised header, then AES-128-CBC encrypt it.
		disguisedTS := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, tsRaw...)
		var iv [16]byte
		binary.BigEndian.PutUint64(iv[8:], 7)
		encTS := encryptAES128CBCWithPKCS7(t, disguisedTS, key, iv[:])

		if err := os.WriteFile(filepath.Join(dir, "enc.key"), key, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "seg0.ts"), encTS, 0600); err != nil {
			t.Fatal(err)
		}
		variant := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-KEY:METHOD=AES-128,URI=\"enc.key\"\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
		if err := os.WriteFile(filepath.Join(dir, "variant.m3u8"), []byte(variant), 0600); err != nil {
			t.Fatal(err)
		}
		master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nvariant.m3u8\n"
		masterPath := filepath.Join(dir, "master.m3u8")
		if err := os.WriteFile(masterPath, []byte(master), 0600); err != nil {
			t.Fatal(err)
		}

		outMP4 := filepath.Join(dir, "out.mp4")
		if err := convertLocalHLSToMP4(masterPath, outMP4); err != nil {
			t.Fatalf("convertLocalHLSToMP4 MPEG-TS remux failed: %v", err)
		}
		data, err := os.ReadFile(outMP4)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("ftyp")) || !bytes.Contains(data, []byte("moov")) || !bytes.Contains(data, []byte("avcC")) || !bytes.Contains(data, []byte("mdat")) {
			t.Fatalf("remuxed MP4 missing required boxes")
		}
	})

	t.Run("fmp4_with_ext_x_map", func(t *testing.T) {
		dir := t.TempDir()
		initBox := makeMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isom"))
		segBox := makeMP4Box("moof", []byte{1, 2, 3, 4})
		_ = os.WriteFile(filepath.Join(dir, "init.mp4"), initBox, 0600)
		_ = os.WriteFile(filepath.Join(dir, "seg0.m4s"), segBox, 0600)
		pl := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg0.m4s\n#EXT-X-ENDLIST\n"
		plPath := filepath.Join(dir, "index.m3u8")
		_ = os.WriteFile(plPath, []byte(pl), 0600)

		outMP4 := filepath.Join(dir, "fmp4.mp4")
		if err := convertLocalHLSToMP4(plPath, outMP4); err != nil {
			t.Fatalf("fMP4 convertLocalHLSToMP4 failed: %v", err)
		}
		got, err := os.ReadFile(outMP4)
		if err != nil {
			t.Fatal(err)
		}
		want := append(append([]byte(nil), initBox...), segBox...)
		if !bytes.Equal(got, want) {
			t.Fatalf("fMP4 concatenated output mismatch")
		}
	})

	t.Run("error_cases", func(t *testing.T) {
		dir := t.TempDir()
		badMethod := filepath.Join(dir, "badmethod.m3u8")
		_ = os.WriteFile(badMethod, []byte("#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\nseg.ts\n"), 0600)
		if err := convertLocalHLSToMP4(badMethod, filepath.Join(dir, "o1.mp4")); err == nil {
			t.Fatalf("expected unsupported method error")
		}

		emptyPL := filepath.Join(dir, "empty.m3u8")
		_ = os.WriteFile(emptyPL, []byte("#EXTM3U\n#EXT-X-ENDLIST\n"), 0600)
		if err := convertLocalHLSToMP4(emptyPL, filepath.Join(dir, "o2.mp4")); err == nil {
			t.Fatalf("expected empty playlist error")
		}
	})
}

func TestHandleStreamProxyHLSRewriteAndDisguisedTSStripping(t *testing.T) {
	tsClean := bytes.Join([][]byte{
		makeTSPacket(0, true, []byte{1, 2, 3}),
		makeTSPacket(0x100, true, []byte{4, 5, 6}),
		makeTSPacket(0x101, true, []byte{7, 8, 9}),
		makeTSPacket(0x101, false, []byte{10, 11, 12}),
	}, nil)
	tsDisguised := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, tsClean...)
	encSegment := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 64) // fake ciphertext that happens to start with PNG bytes

	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokPlain/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n" + upstreamURL + "/tokPlain/seg0.ts\n#EXT-X-ENDLIST\n"))
		case "/tokPlain/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(tsDisguised)
		case "/tokEnc/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"" + upstreamURL + "/tokEnc/k.key\"\n#EXTINF:4.0,\n" + upstreamURL + "/tokEnc/seg0.ts\n"))
		case "/tokEnc/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(encSegment)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL

	srv := &webAppServer{
		streamOriginFunc: func() string { return upstream.URL },
		streamClient:     upstream.Client(),
		cenc:             newCENCStreamManager(),
		encryptedHLS:     map[string]time.Time{},
	}
	defer srv.cenc.close()

	// 1. Plain HLS playlist -> same-origin rewrite + cacheable (has #EXT-X-ENDLIST).
	req := httptest.NewRequest(http.MethodGet, "/api/stream/tokPlain/index.m3u8", nil)
	rec := httptest.NewRecorder()
	srv.handleStream(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for plain playlist, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "/api/stream/tokPlain/seg0.ts") || strings.Contains(rec.Body.String(), upstream.URL) {
		t.Fatalf("playlist was not rewritten to same-origin: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "max-age=300") {
		t.Fatalf("expected VOD playlist max-age=300, got %q", rec.Header().Get("Cache-Control"))
	}

	// 2. Unencrypted disguised .ts -> PNG prefix stripped.
	tsReq := httptest.NewRequest(http.MethodGet, "/api/stream/tokPlain/seg0.ts", nil)
	tsRec := httptest.NewRecorder()
	srv.handleStream(tsRec, tsReq)
	if tsRec.Code != http.StatusOK || !bytes.Equal(tsRec.Body.Bytes(), tsClean) {
		t.Fatalf("expected disguised PNG header stripped from unencrypted .ts (status=%d len=%d want=%d)", tsRec.Code, tsRec.Body.Len(), len(tsClean))
	}

	// 3. Encrypted HLS playlist -> marks token as encrypted & live (no ENDLIST -> no-store).
	encPlReq := httptest.NewRequest(http.MethodGet, "/api/stream/tokEnc/index.m3u8", nil)
	encPlRec := httptest.NewRecorder()
	srv.handleStream(encPlRec, encPlReq)
	if encPlRec.Code != http.StatusOK || !strings.Contains(encPlRec.Body.String(), `URI="/api/stream/tokEnc/k.key"`) {
		t.Fatalf("encrypted playlist rewrite failed: %d %s", encPlRec.Code, encPlRec.Body.String())
	}
	if encPlRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store for playlist without ENDLIST, got %q", encPlRec.Header().Get("Cache-Control"))
	}

	// 4. Encrypted .ts must NOT be stripped so ciphertext stays intact.
	encTSReq := httptest.NewRequest(http.MethodGet, "/api/stream/tokEnc/seg0.ts", nil)
	encTSRec := httptest.NewRecorder()
	srv.handleStream(encTSRec, encTSReq)
	if encTSRec.Code != http.StatusOK || !bytes.Equal(encTSRec.Body.Bytes(), encSegment) {
		t.Fatalf("encrypted .ts segment should not be modified by disguise stripper")
	}

	// 5. Path traversal rejected.
	badReq := httptest.NewRequest(http.MethodGet, "/api/stream/tokPlain/..seg.ts", nil)
	badRec := httptest.NewRecorder()
	srv.handleStream(badRec, badReq)
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for path traversal, got %d", badRec.Code)
	}
}
