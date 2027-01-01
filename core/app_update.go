package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var nativeUpdateServer = ""

const (
	nativeRepoURL       = "https://github.com/Nexro920/ZhenGuoJian-Web"
	nativeReleasePrefix = "https://github.com/Nexro920/ZhenGuoJian-Web/releases/"
)

// nativeGitHubVersionURLs 为未配置自定义更新服务器时的默认更新源（直接读取仓库 main 分支 VERSION 文件）。
// 优先国内直连镜像，回退 GitHub Raw 与 jsDelivr CDN，无需自建服务器，push 更新 VERSION 即生效。
var nativeGitHubVersionURLs = []string{
	"https://gh-proxy.org/https://raw.githubusercontent.com/Nexro920/ZhenGuoJian-Web/main/VERSION",
	"https://raw.githubusercontent.com/Nexro920/ZhenGuoJian-Web/main/VERSION",
	"https://fastly.jsdelivr.net/gh/Nexro920/ZhenGuoJian-Web@main/VERSION",
}

var nativeAppVersionPattern = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)\+(\d+)$`)
var nativeInstallIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type nativeUpdate struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	URL       string `json:"url,omitempty"`
}

func nativeUpdateServers() []string {
	servers := []string{}
	for _, server := range strings.Split(nativeUpdateServer, ",") {
		if server = strings.TrimRight(strings.TrimSpace(server), "/"); server != "" {
			servers = append(servers, server)
		}
	}
	return servers
}

func nativeAppBuildSlug() string {
	if buildAllSources == "true" {
		return "zhenguojian"
	}
	return "hongguojian"
}

func parseNativeAppVersion(version string) (major, minor, patch, build int, ok bool) {
	match := nativeAppVersionPattern.FindStringSubmatch(strings.TrimSpace(version))
	if match == nil {
		return 0, 0, 0, 0, false
	}
	var err error
	if major, err = strconv.Atoi(match[1]); err != nil {
		return 0, 0, 0, 0, false
	}
	if minor, err = strconv.Atoi(match[2]); err != nil {
		return 0, 0, 0, 0, false
	}
	if patch, err = strconv.Atoi(match[3]); err != nil {
		return 0, 0, 0, 0, false
	}
	if build, err = strconv.Atoi(match[4]); err != nil {
		return 0, 0, 0, 0, false
	}
	return major, minor, patch, build, true
}

func nativeAppBuildNumber(version string) (int, bool) {
	_, _, _, build, ok := parseNativeAppVersion(version)
	return build, ok
}

func nativeVersionNewer(latest, current string) bool {
	lMaj, lMin, lPat, lBuild, lOK := parseNativeAppVersion(latest)
	cMaj, cMin, cPat, cBuild, cOK := parseNativeAppVersion(current)
	if !lOK || !cOK {
		return false
	}
	if lBuild != cBuild {
		return lBuild > cBuild
	}
	if lMaj != cMaj {
		return lMaj > cMaj
	}
	if lMin != cMin {
		return lMin > cMin
	}
	return lPat > cPat
}

func validNativeUpdateURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw == nativeRepoURL || strings.HasPrefix(raw, nativeRepoURL+"/")
}

func (engine *nativeEngine) installID() (string, error) {
	path := filepath.Join(engine.directory, "install-id")
	if data, err := os.ReadFile(path); err == nil && nativeInstallIDPattern.Match(data) {
		return string(data), nil
	}
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buffer)
	return id, os.WriteFile(path, []byte(id), 0600)
}

func (engine *nativeEngine) reportUsage(ctx context.Context, version string) error {
	if _, valid := nativeAppBuildNumber(version); !valid {
		return errors.New("应用版本号无效")
	}
	servers := nativeUpdateServers()
	if len(servers) == 0 {
		return nil
	}
	id, err := engine.installID()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"id": id, "version": version, "platform": runtime.GOOS, "build": nativeAppBuildSlug()})
	if err != nil {
		return err
	}
	for _, server := range servers {
		if err = engine.postUsage(ctx, server, payload); err == nil || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (engine *nativeEngine) postUsage(ctx context.Context, server string, payload []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/v1/ping", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := engine.downloader.client.Do(request)
	if err != nil {
		return err
	}
	response.Body.Close()
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("使用统计失败：HTTP %d", response.StatusCode)
	}
	return nil
}

func (engine *nativeEngine) checkUpdate(ctx context.Context, version string) (nativeUpdate, error) {
	if _, valid := nativeAppBuildNumber(version); !valid {
		return nativeUpdate{}, errors.New("应用版本号无效")
	}
	servers := nativeUpdateServers()
	var latest nativeUpdate
	var err error
	if len(servers) > 0 {
		for _, server := range servers {
			if latest, err = engine.fetchLatest(ctx, server); err == nil || ctx.Err() != nil {
				break
			}
		}
	} else {
		if len(nativeGitHubVersionURLs) == 0 {
			return nativeUpdate{}, nil
		}
		latest, err = engine.fetchLatestFromGitHub(ctx)
	}
	if err != nil {
		return nativeUpdate{}, err
	}
	if !nativeVersionNewer(latest.Version, version) || !validNativeUpdateURL(latest.URL) {
		return nativeUpdate{}, nil
	}
	return nativeUpdate{Available: true, Version: strings.TrimSpace(latest.Version), URL: strings.TrimSpace(latest.URL)}, nil
}

func (engine *nativeEngine) fetchLatest(ctx context.Context, server string) (nativeUpdate, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/v1/latest", nil)
	if err != nil {
		return nativeUpdate{}, err
	}
	response, err := engine.downloader.client.Do(request)
	if err != nil {
		return nativeUpdate{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nativeUpdate{}, fmt.Errorf("检查更新失败：HTTP %d", response.StatusCode)
	}
	var latest nativeUpdate
	return latest, json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&latest)
}

func (engine *nativeEngine) fetchLatestFromGitHub(ctx context.Context) (nativeUpdate, error) {
	type probeTask struct {
		url    string
		direct bool
	}
	var tasks []probeTask
	for _, rawURL := range nativeGitHubVersionURLs {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		tasks = append(tasks, probeTask{url: rawURL, direct: false})
		if engine.downloader != nil && engine.downloader.proxyRouter != nil {
			if probeReq, err := http.NewRequest(http.MethodGet, rawURL, nil); err == nil {
				if proxy, proxyErr := engine.downloader.proxyRouter.proxy(probeReq); proxyErr == nil && proxy != nil {
					tasks = append(tasks, probeTask{url: rawURL, direct: true})
				}
			}
		}
	}
	if len(tasks) == 0 {
		return nativeUpdate{}, errors.New("检查更新失败：暂无可用更新源")
	}

	raceCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	type probeResult struct {
		update nativeUpdate
		err    error
	}
	results := make(chan probeResult, len(tasks))

	for _, task := range tasks {
		go func(t probeTask) {
			reqCtx := raceCtx
			if t.direct {
				reqCtx = context.WithValue(reqCtx, forceDirectKey{}, true)
			}
			request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, t.url, nil)
			if err != nil {
				results <- probeResult{err: err}
				return
			}
			request.Header.Set("Accept", "text/plain")
			request.Header.Set("Cache-Control", "no-cache")
			response, err := engine.downloader.client.Do(request)
			if err != nil {
				results <- probeResult{err: err}
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 128))
			response.Body.Close()
			if readErr != nil {
				results <- probeResult{err: readErr}
				return
			}
			if response.StatusCode != http.StatusOK {
				results <- probeResult{err: fmt.Errorf("检查更新失败：HTTP %d", response.StatusCode)}
				return
			}
			version := strings.TrimSpace(string(body))
			if _, valid := nativeAppBuildNumber(version); !valid {
				results <- probeResult{err: errors.New("检查更新失败：远端版本号格式无效")}
				return
			}
			results <- probeResult{
				update: nativeUpdate{
					Available: true,
					Version:   version,
					URL:       nativeRepoURL,
				},
			}
		}(task)
	}

	var lastErr error
	for range tasks {
		res := <-results
		if res.err == nil {
			cancel()
			return res.update, nil
		}
		lastErr = res.err
	}
	if ctx.Err() != nil {
		return nativeUpdate{}, ctx.Err()
	}
	if lastErr == nil {
		lastErr = errors.New("检查更新失败：暂无可用更新源")
	}
	return nativeUpdate{}, lastErr
}
