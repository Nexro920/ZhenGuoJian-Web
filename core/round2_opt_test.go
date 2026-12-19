package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPIEndpointSingleflightAndContextCancel(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var hits atomic.Int32

	d := sourceFixtureDownloader(t, func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
			return sourceFixtureResponse(req, http.StatusOK, `{"code":200}`), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	d.cfg.APIBase = defaultAPIBase

	type res struct {
		base string
		err  error
	}
	chA := make(chan res, 1)
	go func() {
		b, err := d.apiEndpoint(context.Background())
		chA <- res{b, err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for probeAPIHost to start")
	}

	// Verify apiMu is NOT held while network probe is in flight.
	muOK := make(chan struct{})
	go func() {
		d.apiMu.Lock()
		d.apiMu.Unlock()
		close(muOK)
	}()
	select {
	case <-muOK:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("apiMu must not be held during blocking network I/O")
	}

	// Concurrent waiter with short canceled context must return immediately.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelWait()
	if _, err := d.apiEndpoint(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for canceled waiter, got %v", err)
	}

	// Second live waiter shares the same singleflight call.
	chC := make(chan res, 1)
	go func() {
		b, err := d.apiEndpoint(context.Background())
		chC <- res{b, err}
	}()
	time.Sleep(25 * time.Millisecond)

	close(gate)

	rA := <-chA
	rC := <-chC
	if rA.err != nil || rA.base != defaultAPIBase {
		t.Fatalf("caller A unexpected: %+v", rA)
	}
	if rC.err != nil || rC.base != defaultAPIBase {
		t.Fatalf("caller C unexpected: %+v", rC)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected singleflight probe count 1, got %d", got)
	}
}

func TestEnsureHongguoDeviceSingleflightAndContextCancel(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var hits atomic.Int32

	d := &Downloader{
		cfg: Config{dataDir: t.TempDir(), Retries: 1, PageSize: 30, MaxPagesPerSort: 1},
		client: &http.Client{Transport: sourceFixtureTransport(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-gate:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"device_id_str":"7311111111111111111","install_id_str":"7322222222222222222"}`)),
					Request:    req,
				}, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})},
		limiter:       newRequestLimiter(3, 0),
		providerHosts: map[string]string{},
	}

	errA := make(chan error, 1)
	go func() {
		errA <- d.ensureHongguoDevice(context.Background(), false, "")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for registerHongguoDevice")
	}

	// Verify deviceMu is NOT held during HTTP device registration.
	client := d.hongguoClient()
	muOK := make(chan struct{})
	go func() {
		client.deviceMu.Lock()
		client.deviceMu.Unlock()
		close(muOK)
	}()
	select {
	case <-muOK:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("deviceMu must not be held during blocking device registration")
	}

	// Waiter with short timeout cancels promptly.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelWait()
	if err := d.ensureHongguoDevice(waitCtx, false, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded for waiting caller, got %v", err)
	}

	// Second live waiter joins singleflight.
	errB := make(chan error, 1)
	go func() {
		errB <- d.ensureHongguoDevice(context.Background(), false, "")
	}()
	time.Sleep(25 * time.Millisecond)

	close(gate)

	if err := <-errA; err != nil {
		t.Fatalf("caller A failed: %v", err)
	}
	if err := <-errB; err != nil {
		t.Fatalf("caller B failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 device registration HTTP call, got %d", got)
	}
	devID, instID, reg := client.device(false)
	if !reg || devID != "7311111111111111111" || instID != "7322222222222222222" {
		t.Fatalf("unexpected registered device: id=%q iid=%q reg=%v", devID, instID, reg)
	}
}

func TestHongguoCatalogGateHonorsContextCancel(t *testing.T) {
	d := sourceFixtureDownloader(t, func(req *http.Request) (*http.Response, error) {
		return sourceFixtureResponse(req, http.StatusOK, `{}`), nil
	})
	client := d.hongguoClient()
	// Occupy the catalog gate to simulate another active catalog fetch.
	client.catalogGate <- struct{}{}
	defer func() { <-client.catalogGate }()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := d.fetchHongguoAppCatalogCategory(ctx, "short_play")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded while catalogGate occupied, got %v", err)
	}
}

func TestPrecompiledHotPathRegexParsers(t *testing.T) {
	// guipianUnescape + guipianPageCount + hanxiaoquanPageCount
	if got := guipianUnescape("A&amp;B &#x4e2d; &#25991; &quot;ok&quot;"); got != `A&B 中 文 "ok"` {
		t.Fatalf("guipianUnescape unexpected: %q", got)
	}
	if got := guipianPageCount(`<a href="/list/1_2.html">2</a><a href="/list/1_9.html">9</a><a href="/list/2_50.html">50</a>`, "1", 1, 10); got != 9 {
		t.Fatalf("guipianPageCount expected 9, got %d", got)
	}
	if got := hanxiaoquanPageCount(`<a href="/hxq/hanju-3.html">3</a><a href="/hxq/hanju-12.html">12</a><a href="/hxq/other-99.html">99</a>`, "hanju", 1, 10); got != 12 {
		t.Fatalf("hanxiaoquanPageCount expected 12, got %d", got)
	}

	// provider_huangguo helpers + concurrent sync.Map regex cache access
	htmlDoc := `<html><head><meta property="og:title" content="测试标题 &amp; 剧"><style>.a{}</style><script>var x=1;</script></head><body><span class="hg-tag">甜宠</span><span class="hg-tag">古装</span><div class="meta-info" data-id="9988"><b>简介</b></div></body></html>`
	if got := extractPageTitle(htmlDoc); got != "测试标题 & 剧" {
		t.Fatalf("extractPageTitle unexpected: %q", got)
	}
	if got := cleanText(`<script>alert(1)</script><style>body{}</style><p>你好 &amp; 世界</p>`); got != "你好 & 世界" {
		t.Fatalf("cleanText unexpected: %q", got)
	}
	tags := extractTags(htmlDoc)
	if len(tags) != 2 || tags[0] != "甜宠" || tags[1] != "古装" {
		t.Fatalf("extractTags unexpected: %v", tags)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v := extractAttr(htmlDoc, "data-id"); v != "9988" {
				t.Errorf("extractAttr unexpected: %q", v)
			}
			if v := extractByClassText(htmlDoc, "meta-info"); v != "简介" {
				t.Errorf("extractByClassText unexpected: %q", v)
			}
		}()
	}
	wg.Wait()

	// parseRouterData + parseLegacyProtocol
	router := parseRouterData(`window._ROUTER_DATA = {"loaderData":{"ok":true}};`)
	if router == nil || router["loaderData"] == nil {
		t.Fatalf("parseRouterData failed: %+v", router)
	}
	proto, err := parseLegacyProtocol(`const cfg = {"interfaceKey":"key123456","parameterKey":"0123456789abcdef","parameterIv":"fedcba9876543210"};`)
	if err != nil || proto.InterfaceKey != "key123456" || proto.ParamKey != "0123456789abcdef" || proto.ParamIV != "fedcba9876543210" {
		t.Fatalf("parseLegacyProtocol unexpected: proto=%+v err=%v", proto, err)
	}
}
