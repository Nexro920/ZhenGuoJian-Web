package core

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestNativeContentRangeParsing(t *testing.T) {
	cases := []struct {
		header          string
		start, end, tot int64
		valid           bool
	}{
		{"bytes 0-99/1000", 0, 99, 1000, true},
		{"bytes 50-50/51", 50, 50, 51, true},
		{"bytes 100-50/1000", 0, 0, 0, false},
		{"bytes 0-100/100", 0, 0, 0, false},
		{"bytes */1000", 0, 0, 0, false},
		{"invalid", 0, 0, 0, false},
	}
	for _, tc := range cases {
		s, e, tot, ok := nativeContentRange(tc.header)
		if ok != tc.valid {
			t.Errorf("nativeContentRange(%q): ok=%v want=%v", tc.header, ok, tc.valid)
			continue
		}
		if ok && (s != tc.start || e != tc.end || tot != tc.tot) {
			t.Errorf("nativeContentRange(%q): got (%d,%d,%d) want (%d,%d,%d)", tc.header, s, e, tot, tc.start, tc.end, tc.tot)
		}
	}
}

func TestNativePrefetchHLSAndDirectAndServePrefix(t *testing.T) {
	fullMP4 := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1024 bytes
	const prefixLen = 256
	seg0 := bytes.Repeat([]byte("SEG0"), 32)
	seg1 := bytes.Repeat([]byte("SEG1"), 32)
	seg2 := bytes.Repeat([]byte("SEG2"), 32)
	keyBytes := []byte("0123456789abcdef")

	etag := `"v1-strong"`
	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("ETag", etag)
			if r.Header.Get("Range") == fmt.Sprintf("bytes=0-%d", nativePreloadLimit-1) {
				// Return only the first 256 bytes as 206 Partial Content.
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", prefixLen-1, len(fullMP4)))
				w.Header().Set("Content-Length", strconv.Itoa(prefixLen))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(fullMP4[:prefixLen])
				return
			}
			if r.Header.Get("Range") == fmt.Sprintf("bytes=%d-%d", prefixLen, len(fullMP4)-1) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", prefixLen, len(fullMP4)-1, len(fullMP4)))
				w.Header().Set("Content-Length", strconv.Itoa(len(fullMP4)-prefixLen))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(fullMP4[prefixLen:])
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fullMP4)
		case "/no-validator.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", prefixLen-1, len(fullMP4)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(fullMP4[:prefixLen])
		case "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n" + upstreamURL + "/variant.m3u8\n"))
		case "/variant.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"" + upstreamURL + "/k.key\"\n#EXTINF:3.0,\n" + upstreamURL + "/seg0.ts\n#EXTINF:3.0,\n" + upstreamURL + "/seg1.ts\n#EXTINF:3.0,\n" + upstreamURL + "/seg2.ts\n#EXT-X-ENDLIST\n"))
		case "/k.key":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(keyBytes)
		case "/seg0.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(seg0)
		case "/seg1.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(seg1)
		case "/seg2.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(seg2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL

	engine, err := newNativeEngine(t.TempDir(), "")
	if err != nil {
		t.Fatalf("newNativeEngine failed: %v", err)
	}
	defer engine.downloads.close()
	engine.downloader.client = upstream.Client()
	stream, err := newNativeStreamServer(engine.downloader)
	if err != nil {
		t.Fatalf("newNativeStreamServer failed: %v", err)
	}
	defer stream.close()

	// 1. Direct partial MP4 prefetch + nativeServePrefix splice.
	localMP4, token := stream.nativeOpen(providerMedia{URL: upstream.URL + "/video.mp4"})
	prefetched := stream.nativePrefetch(context.Background(), token, localMP4, 0)
	if prefetched != prefixLen {
		t.Fatalf("expected prefetched=%d bytes, got %d", prefixLen, prefetched)
	}

	stream.mu.Lock()
	sess := stream.sessions[token]
	stream.mu.Unlock()
	sess.mu.Lock()
	var mp4Asset nativeStreamAsset
	for _, a := range sess.assets {
		mp4Asset = a
		break
	}
	sess.mu.Unlock()

	// 1a. Range completely inside cached prefix.
	reqIn := httptest.NewRequest(http.MethodGet, localMP4, nil)
	reqIn.Header.Set("Range", "bytes=10-99")
	recIn := httptest.NewRecorder()
	if !stream.nativeServePrefix(context.Background(), recIn, reqIn, sess, mp4Asset) {
		t.Fatalf("expected nativeServePrefix to handle in-prefix range")
	}
	if recIn.Code != http.StatusPartialContent || !bytes.Equal(recIn.Body.Bytes(), fullMP4[10:100]) {
		t.Fatalf("in-prefix range mismatch: code=%d len=%d", recIn.Code, recIn.Body.Len())
	}

	// 1b. HEAD request inside cached prefix.
	reqHead := httptest.NewRequest(http.MethodHead, localMP4, nil)
	recHead := httptest.NewRecorder()
	if !stream.nativeServePrefix(context.Background(), recHead, reqHead, sess, mp4Asset) {
		t.Fatalf("expected nativeServePrefix to handle HEAD")
	}
	if recHead.Body.Len() != 0 || recHead.Header().Get("Content-Length") != strconv.Itoa(len(fullMP4)) {
		t.Fatalf("unexpected HEAD response: len=%d cl=%s", recHead.Body.Len(), recHead.Header().Get("Content-Length"))
	}

	// 1c. If-Range mismatch returns false.
	reqBadIf := httptest.NewRequest(http.MethodGet, localMP4, nil)
	reqBadIf.Header.Set("If-Range", `"wrong-etag"`)
	if stream.nativeServePrefix(context.Background(), httptest.NewRecorder(), reqBadIf, sess, mp4Asset) {
		t.Fatalf("expected If-Range mismatch to return false")
	}

	// 1d. Full GET spanning cached prefix + upstream tail splice.
	reqFull := httptest.NewRequest(http.MethodGet, localMP4, nil)
	recFull := httptest.NewRecorder()
	if !stream.nativeServePrefix(context.Background(), recFull, reqFull, sess, mp4Asset) {
		t.Fatalf("expected nativeServePrefix to splice prefix+tail")
	}
	if !bytes.Equal(recFull.Body.Bytes(), fullMP4) {
		t.Fatalf("spliced full MP4 mismatch: got %d bytes want %d", recFull.Body.Len(), len(fullMP4))
	}

	// 1e. Upstream ETag change on tail invalidates cached asset.
	etag = `"v2-changed"`
	reqStale := httptest.NewRequest(http.MethodGet, localMP4, nil)
	if stream.nativeServePrefix(context.Background(), httptest.NewRecorder(), reqStale, sess, mp4Asset) {
		t.Fatalf("expected changed upstream ETag to fail splice and invalidate")
	}
	sess.mu.Lock()
	for _, a := range sess.assets {
		if len(a.data) != 0 {
			t.Fatalf("expected invalidated asset to clear cached data")
		}
	}
	sess.mu.Unlock()

	// 2. Partial MP4 without ETag/Last-Modified must NOT be cached.
	localNoVal, tokNoVal := stream.nativeOpen(providerMedia{URL: upstream.URL + "/no-validator.mp4"})
	if got := stream.nativePrefetch(context.Background(), tokNoVal, localNoVal, 0); got != 0 {
		t.Fatalf("expected 0 prefetched bytes when partial response lacks validator, got %d", got)
	}

	// 3. HLS Master -> Variant -> key + first 2 segments prefetched (seg2 NOT prefetched due to 2-segment cap).
	localHLS, tokHLS := stream.nativeOpen(providerMedia{URL: upstream.URL + "/master.m3u8"})
	hlsBytes := stream.nativePrefetch(context.Background(), tokHLS, localHLS, 0)
	if hlsBytes < int64(len(keyBytes)+len(seg0)+len(seg1)) {
		t.Fatalf("expected HLS prefetch to warm master+variant+key+2 segments, got %d bytes", hlsBytes)
	}
	stream.mu.Lock()
	hlsSess := stream.sessions[tokHLS]
	stream.mu.Unlock()
	hlsSess.mu.Lock()
	for _, a := range hlsSess.assets {
		if a.address == upstream.URL+"/seg2.ts" && len(a.data) > 0 {
			t.Fatalf("expected seg2.ts not to be prefetched beyond 2-segment cap")
		}
	}
	hlsSess.mu.Unlock()

	// 4. Unknown token returns 0.
	if got := stream.nativePrefetch(context.Background(), "missing-token", localHLS, 0); got != 0 {
		t.Fatalf("expected 0 for unknown token, got %d", got)
	}
}
