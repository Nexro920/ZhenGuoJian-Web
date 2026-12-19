package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const legacyFrontendURL = "https://d2pypzndaqisk.cloudfront.net"

var apiFallbackHosts = []string{
	defaultAPIBase,
	"https://d18ka9rqpfd3lo.cloudfront.net",
	"https://d37n0wjehmw08f.cloudfront.net",
}

var (
	reLegacyScriptSrc = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc=["']([^"']+)["']`)
	reCloudfrontHost  = regexp.MustCompile(`https://[a-z0-9]+\.cloudfront\.net`)
)

type apiDiscoveryCall struct {
	done chan struct{}
	base string
	err  error
}

func (d *Downloader) apiEndpoint(ctx context.Context) (string, error) {
	configured := strings.TrimRight(firstNonEmpty(d.cfg.APIBase, defaultAPIBase), "/")
	parsed, err := url.Parse(configured)
	if err != nil || !isProviderHTTPMediaURL(configured) {
		return "", errors.New("API 地址无效")
	}

	for {
		d.apiMu.Lock()
		if d.apiBase != "" {
			base := d.apiBase
			d.apiMu.Unlock()
			return base, nil
		}
		if !strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".cloudfront.net") {
			d.apiBase = configured
			d.apiMu.Unlock()
			return configured, nil
		}
		if pending := d.apiPending; pending != nil {
			d.apiMu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-pending.done:
				if (errors.Is(pending.err, context.Canceled) || errors.Is(pending.err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return pending.base, pending.err
			}
		}
		pending := &apiDiscoveryCall{done: make(chan struct{})}
		d.apiPending = pending
		failures := make(map[string]time.Time, len(d.apiFailures))
		for k, v := range d.apiFailures {
			failures[k] = v
		}
		d.apiMu.Unlock()

		var resolved string
		var resolveErr error
		panicked := true
		func() {
			defer func() {
				if panicked {
					d.apiMu.Lock()
					if d.apiPending == pending {
						d.apiPending = nil
					}
					pending.err = errors.New("API 地址探测异常")
					close(pending.done)
					d.apiMu.Unlock()
				}
			}()
			resolved, resolveErr = d.probeAPIEndpointCandidates(ctx, configured, failures)
			panicked = false
		}()

		d.apiMu.Lock()
		if resolveErr == nil && resolved != "" {
			d.apiBase = resolved
		}
		pending.base, pending.err = resolved, resolveErr
		if d.apiPending == pending {
			d.apiPending = nil
		}
		close(pending.done)
		d.apiMu.Unlock()
		return resolved, resolveErr
	}
}

func (d *Downloader) probeAPIEndpointCandidates(ctx context.Context, configured string, failures map[string]time.Time) (string, error) {
	candidates := append([]string{configured}, apiFallbackHosts...)
	seen := map[string]bool{}
	var lastErr error
	for pass := 0; pass < 2; pass++ {
		if pass == 1 {
			discovered, discErr := d.discoverAPIHosts(ctx)
			if discErr != nil {
				lastErr = discErr
				break
			}
			candidates = discovered
		}
		for _, candidate := range candidates {
			if seen[candidate] || time.Now().Before(failures[candidate]) {
				continue
			}
			seen[candidate] = true
			if cErr := ctx.Err(); cErr != nil {
				return "", cErr
			}
			if pErr := d.probeAPIHost(ctx, candidate); pErr != nil {
				lastErr = pErr
				continue
			}
			return candidate, nil
		}
	}
	return "", fmt.Errorf("黄果原 API 的候选域名均不可用: %w", publicError(lastErr))
}

func (d *Downloader) resetAPIEndpoint(failed string) {
	d.apiMu.Lock()
	if d.apiFailures == nil {
		d.apiFailures = map[string]time.Time{}
	}
	d.apiFailures[failed] = time.Now().Add(time.Minute)
	if d.apiBase == failed {
		d.apiBase = ""
	}
	d.apiMu.Unlock()
}

func (d *Downloader) probeAPIHost(ctx context.Context, host string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/api/app/ping/check", nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := d.doCatalogRequestWithTimeout(request, 4*time.Second)
	if err != nil {
		return publicError(err)
	}
	defer response.Body.Close()
	var envelope struct {
		Code int `json:"code"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&envelope) != nil || envelope.Code != 200 {
		return fmt.Errorf("%s API 健康检查失败 (HTTP %d)", request.URL.Hostname(), response.StatusCode)
	}
	return nil
}

func (d *Downloader) discoverAPIHosts(ctx context.Context) ([]string, error) {
	body, err := d.fetchLegacyFrontendScript(ctx)
	if err != nil {
		return nil, err
	}
	if hosts := parseAPIHosts(body); len(hosts) > 0 {
		return hosts, nil
	}
	return nil, errors.New("官网前端未提供可识别的 API 地址，请稍后重试或更新应用")
}

func (d *Downloader) fetchLegacyFrontendScript(ctx context.Context) (string, error) {
	page, err := d.fetchProviderText(ctx, legacyFrontendURL+"/", legacyFrontendURL+"/")
	if err != nil {
		return "", err
	}
	scripts := reLegacyScriptSrc.FindAllStringSubmatch(page, -1)
	for _, script := range scripts {
		if !strings.Contains(script[1], "/main-") || !strings.HasSuffix(script[1], ".js") {
			continue
		}
		assetURL := resolveProviderURL(legacyFrontendURL+"/", script[1])
		asset, err := url.Parse(assetURL)
		if err != nil || asset.Hostname() != "d2pypzndaqisk.cloudfront.net" {
			continue
		}
		body, err := d.fetchProviderText(ctx, assetURL, legacyFrontendURL+"/")
		if err != nil {
			return "", err
		}
		return body, nil
	}
	return "", errors.New("黄果官网未提供可识别的接口脚本")
}

func parseAPIHosts(script string) []string {
	matches := reCloudfrontHost.FindAllString(script, -1)
	seen := map[string]bool{}
	var hosts []string
	for _, host := range matches {
		if host != legacyFrontendURL && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
			if len(hosts) == 8 {
				break
			}
		}
	}
	return hosts
}
