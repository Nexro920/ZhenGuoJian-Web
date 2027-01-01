package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"duanjuapp/native/core"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed ui/*
var embeddedUIFS embed.FS

type cachedPlaybackPlan struct {
	rawURL      string
	keyHex      string
	streamToken string
	local       bool
	createdAt   time.Time
}

type webAppServer struct {
	version           string
	disableImages     bool
	uiOverrideDir     string
	tempDir           string
	store             *webStore
	diary             *webDiary
	cenc              *cencStreamManager
	vvc               *vvcTranscodeManager
	heicCompat        *heicCompatManager
	converter         *conversionWorker
	streamClient      *http.Client
	planMu            sync.Mutex
	plans             map[string]cachedPlaybackPlan
	encryptedHLS      map[string]time.Time
	streamCodecs      map[string]string
	coverMu           sync.Mutex
	knownCovers       map[string]string
	transcodeMu       sync.Mutex
	transcodeActive   map[string]transcodeSessionEntry
	transcodeSlots    chan struct{}
	transcodeExec     func(ctx context.Context, ffmpeg string, args []string, stdout io.Writer, stderr io.Writer) error
	mergeSlots        chan struct{}
	mergeExec         func(ctx context.Context, tempDir string, items []mergeInputEpisode) (string, string, error)
	completedFileFunc func(jobID string) (string, string, string, int, error)
	coverIPLookup     func(ctx context.Context, host string) ([]net.IP, error)
	sourceProbeFunc   func(ctx context.Context, sourceID string) sourceCheckResult
	streamOriginFunc  func() string
	rpcSeq            atomic.Int64
}

type transcodeSessionEntry struct {
	id     int64
	cancel context.CancelFunc
}

type sourceCheckResult struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latencyMs"`
	Count     int    `json:"count"`
	Error     string `json:"error,omitempty"`
}

func newWebAppServer(version string, disableImages bool, uiOverrideDir, tempDir string, store *webStore, diary *webDiary) *webAppServer {
	cenc := newCENCStreamManager()
	srv := &webAppServer{
		version:       version,
		disableImages: disableImages,
		uiOverrideDir: uiOverrideDir,
		tempDir:       tempDir,
		store:         store,
		diary:         diary,
		cenc:          cenc,
		vvc:           newVVCTranscodeManager(tempDir),
		heicCompat:    newHEICCompatManager(filepath.Dir(tempDir)),
		converter:     newConversionWorker(diary),
		streamClient: &http.Client{
			Timeout: 0,
			Transport: &http.Transport{
				Proxy:               nil,
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     60 * time.Second,
			},
		},
		plans:           map[string]cachedPlaybackPlan{},
		encryptedHLS:    map[string]time.Time{},
		streamCodecs:    map[string]string{},
		knownCovers:     map[string]string{},
		transcodeActive: map[string]transcodeSessionEntry{},
		transcodeSlots:  make(chan struct{}, 2),
		mergeSlots:      make(chan struct{}, 2),
	}
	srv.sourceProbeFunc = srv.defaultSourceProbe
	srv.rpcSeq.Store(time.Now().UnixMicro())
	return srv
}

func (srv *webAppServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/bootstrap", srv.handleBootstrap)
	mux.HandleFunc("/api/sources/check", srv.handleSourcesCheck)
	mux.HandleFunc("/api/rpc", srv.handleRPC)
	mux.HandleFunc("/api/cover", srv.handleCover)
	mux.HandleFunc("/api/cover-compatible", srv.handleCoverCompatible)
	mux.HandleFunc("/api/stream/", srv.handleStream)
	mux.HandleFunc("/api/local-media", srv.handleLocalMedia)
	mux.HandleFunc("/api/downloads/file/", srv.handleDownloadFile)
	mux.HandleFunc("/api/downloads/merge", srv.handleDownloadMerge)
	mux.HandleFunc("/api/store/state", srv.handleStoreState)
	mux.HandleFunc("/api/store/switch-profile", srv.handleSwitchProfile)
	mux.HandleFunc("/api/store/lock", srv.handleLockProfile)
	mux.HandleFunc("/api/store/profile", srv.handleManageProfile)
	mux.HandleFunc("/api/store/settings", srv.handleGlobalSettings)
	mux.HandleFunc("/api/store/user-settings", srv.handleUserSettings)
	mux.HandleFunc("/api/store/watch", srv.handleWatchProgress)
	mux.HandleFunc("/api/store/history-delete", srv.handleHistoryDelete)
	mux.HandleFunc("/api/store/follow", srv.handleFollow)
	mux.HandleFunc("/api/store/follow-check", srv.handleFollowCheck)
	mux.HandleFunc("/api/store/backup", srv.handleBackup)
	mux.HandleFunc("/api/logs", srv.handleLogs)
	mux.HandleFunc("/", srv.handleStaticUI)
	return mux
}

func (srv *webAppServer) browserToken(writer http.ResponseWriter, request *http.Request) string {
	if hdr := strings.TrimSpace(request.Header.Get("X-Session-Token")); len(hdr) >= 16 && len(hdr) <= 64 {
		return hdr
	}
	if cookie, err := request.Cookie("zgj_session"); err == nil && len(cookie.Value) >= 16 && len(cookie.Value) <= 64 {
		return cookie.Value
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	token := hex.EncodeToString(b[:])
	http.SetCookie(writer, &http.Cookie{
		Name:     "zgj_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
	return token
}

func writeJSONResponse(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

func writeAPIError(writer http.ResponseWriter, status int, err error) {
	msg := "请求失败，请重试"
	if err != nil && err.Error() != "" {
		msg = err.Error()
	}
	writeJSONResponse(writer, status, map[string]any{"ok": false, "error": msg})
}

func readJSONBody(request *http.Request, target any) error {
	defer request.Body.Close()
	data, err := io.ReadAll(io.LimitReader(request.Body, 8<<20+1024))
	if err != nil {
		return errors.New("无法读取请求内容")
	}
	if len(data) > 8<<20 {
		return errors.New("请求数据过大")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(target); err != nil {
		return errors.New("请求 JSON 格式无效")
	}
	return nil
}

func (srv *webAppServer) handleBootstrap(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	state := srv.store.stateSnapshot(token)

	hongguoReady := true
	var hgEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Ready bool `json:"ready"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(core.NativeRequest(`{"action":"hongguoDevices"}`)), &hgEnv) == nil && hgEnv.OK {
		hongguoReady = hgEnv.Data.Ready
	}

	writeJSONResponse(writer, http.StatusOK, map[string]any{
		"ok":            true,
		"version":       srv.version,
		"disableImages": srv.disableImages,
		"hongguoReady":  hongguoReady,
		"ffmpegReady":   findFFmpegBinary() != "",
		"state":         state,
	})
}

func sourceForRankingBoard(board string) string {
	switch board {
	case "hongguo-hot", "hongguo-real", "hongguo-comic", "hongguo-ai":
		return "hongguo"
	case "huangdou-all", "huangdou-mogai", "huangdou-search", "huangdou-favorite", "huangdou-finish":
		return "huangdou"
	case "huangguo-hot", "huangguo-recommend", "huangguo-potential":
		return "huangguoai"
	}
	return ""
}

func (srv *webAppServer) rememberPlan(session string, plan cachedPlaybackPlan) {
	if session == "" {
		return
	}
	srv.planMu.Lock()
	defer srv.planMu.Unlock()
	for k, old := range srv.plans {
		if time.Since(old.createdAt) > 12*time.Hour {
			delete(srv.plans, k)
		}
	}
	if len(srv.plans) >= 64 {
		var oldestKey string
		for k, old := range srv.plans {
			if oldestKey == "" || old.createdAt.Before(srv.plans[oldestKey].createdAt) {
				oldestKey = k
			}
		}
		delete(srv.plans, oldestKey)
	}
	plan.createdAt = time.Now()
	srv.plans[session] = plan
}

func (srv *webAppServer) markEncryptedHLS(streamToken string) {
	if streamToken == "" {
		return
	}
	srv.planMu.Lock()
	defer srv.planMu.Unlock()
	for k, ts := range srv.encryptedHLS {
		if time.Since(ts) > 12*time.Hour {
			delete(srv.encryptedHLS, k)
		}
	}
	srv.encryptedHLS[streamToken] = time.Now()
}

func (srv *webAppServer) isEncryptedHLS(streamToken string) bool {
	if streamToken == "" {
		return false
	}
	srv.planMu.Lock()
	_, ok := srv.encryptedHLS[streamToken]
	srv.planMu.Unlock()
	return ok
}

func (srv *webAppServer) markStreamCodec(streamToken, codec string) {
	if streamToken == "" || codec == "" {
		return
	}
	srv.planMu.Lock()
	if srv.streamCodecs == nil {
		srv.streamCodecs = map[string]string{}
	}
	if len(srv.streamCodecs) > 128 {
		srv.streamCodecs = map[string]string{}
	}
	srv.streamCodecs[streamToken] = strings.ToLower(strings.TrimSpace(codec))
	srv.planMu.Unlock()
}

func (srv *webAppServer) streamCodec(streamToken string) string {
	if streamToken == "" {
		return ""
	}
	srv.planMu.Lock()
	codec := srv.streamCodecs[streamToken]
	srv.planMu.Unlock()
	return codec
}

func (srv *webAppServer) dropCachedPlan(session string) cachedPlaybackPlan {
	if session == "" {
		return cachedPlaybackPlan{}
	}
	srv.planMu.Lock()
	plan, ok := srv.plans[session]
	delete(srv.plans, session)
	if ok && plan.streamToken != "" {
		delete(srv.encryptedHLS, plan.streamToken)
		delete(srv.streamCodecs, plan.streamToken)
	}
	srv.planMu.Unlock()
	if ok && plan.streamToken != "" {
		srv.cancelTranscodeSession(plan.streamToken)
		srv.cenc.releaseToken(plan.streamToken)
		srv.vvc.releaseToken(plan.streamToken)
	}
	return plan
}

func (srv *webAppServer) cancelTranscodeSession(streamToken string) {
	if streamToken == "" {
		return
	}
	srv.transcodeMu.Lock()
	prev, ok := srv.transcodeActive[streamToken]
	if ok {
		delete(srv.transcodeActive, streamToken)
	}
	srv.transcodeMu.Unlock()
	if ok && prev.cancel != nil {
		prev.cancel()
	}
}

func (srv *webAppServer) close() {
	srv.transcodeMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(srv.transcodeActive))
	for token, entry := range srv.transcodeActive {
		if entry.cancel != nil {
			cancels = append(cancels, entry.cancel)
		}
		delete(srv.transcodeActive, token)
	}
	srv.transcodeMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	if srv.heicCompat != nil {
		srv.heicCompat.close()
	}
	if srv.vvc != nil {
		srv.vvc.close()
	}
	if srv.cenc != nil {
		srv.cenc.close()
	}
	if srv.streamClient != nil {
		srv.streamClient.CloseIdleConnections()
	}
}

func (srv *webAppServer) rewritePlanForBrowser(planMap map[string]any, dramaID string, episodeIndex int) {
	rawURL, _ := planMap["url"].(string)
	isLocal, _ := planMap["local"].(bool)
	keyHex, _ := planMap["decryptionKey"].(string)
	session, _ := planMap["session"].(string)

	if isLocal {
		if session == "" {
			session = fmt.Sprintf("local:%s:%d", dramaID, episodeIndex)
			planMap["session"] = session
		}
		srv.rememberPlan(session, cachedPlaybackPlan{
			rawURL: rawURL,
			keyHex: keyHex,
			local:  true,
		})
		q := url.Values{}
		q.Set("id", dramaID)
		q.Set("index", strconv.Itoa(episodeIndex))
		planMap["url"] = "/api/local-media?" + q.Encode()
		planMap["decryptionKey"] = ""
		planMap["isHls"] = false
		return
	}

	origin := ""
	if srv.streamOriginFunc != nil {
		origin = srv.streamOriginFunc()
	} else {
		origin = core.StreamServerOrigin()
	}
	if origin != "" && strings.HasPrefix(rawURL, origin+"/") {
		rel := strings.TrimPrefix(rawURL, origin+"/")
		parts := strings.SplitN(rel, "/", 2)
		streamToken := parts[0]
		assetName := ""
		if len(parts) > 1 {
			assetName = parts[1]
		}
		isHLS := strings.HasSuffix(strings.ToLower(assetName), ".m3u8")
		codec, _ := planMap["codec"].(string)
		if codec != "" {
			srv.markStreamCodec(streamToken, codec)
		}
		if keyHex != "" {
			srv.cenc.registerKey(streamToken, keyHex)
			if !isHLS && assetName != "" && !strings.EqualFold(codec, "vvc") {
				srv.cenc.warmMetadata(streamToken+"/"+assetName, origin+"/"+rel)
			}
		}
		srv.rememberPlan(session, cachedPlaybackPlan{
			rawURL:      rawURL,
			keyHex:      keyHex,
			streamToken: streamToken,
			local:       false,
		})
		planMap["url"] = "/api/stream/" + rel
		planMap["decryptionKey"] = ""
		planMap["isHls"] = isHLS
	}
}

func (srv *webAppServer) handleRPC(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var input map[string]any
	if err := readJSONBody(request, &input); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	action, _ := input["action"].(string)
	if action == "" || action == "initialize" || action == "beginConversion" || action == "finishConversion" || action == "cover" || action == "prepareCover" {
		writeAPIError(writer, http.StatusBadRequest, errors.New("不支持的操作"))
		return
	}

	unrestricted := action == "release" || action == "cancelRead"
	if !unrestricted {
		needAdmin := action == "resourceSettings" || action == "saveResourceSettings" || action == "moveDownloads" || action == "updateSystemProxy"
		needDownload := action == "downloads" || action == "enqueueDownloads" || action == "controlDownloads" ||
			action == "controlDownloadBatch" || action == "localPlayback" || action == "storage" ||
			action == "downloadDirectory" || action == "moveDownloads" || action == "workLease"
		var targetSource string
		switch action {
		case "catalog", "cached", "categories":
			targetSource, _ = input["source"].(string)
		case "recommendations", "cachedRecommendations", "suggestions", "danmaku":
			targetSource = "hongguo"
		case "rankings":
			board, _ := input["board"].(string)
			targetSource = sourceForRankingBoard(board)
		case "detail", "metadata", "followCheck", "resolve", "preload", "enqueueDownloads", "localPlayback":
			if dm, ok := input["drama"].(map[string]any); ok {
				targetSource, _ = dm["source"].(string)
				if strings.TrimSpace(targetSource) == "" {
					if id, _ := dm["id"].(string); id != "" {
						if prefix, _, hasColon := strings.Cut(id, ":"); hasColon {
							targetSource = strings.TrimSpace(prefix)
						}
					}
				}
			}
		}
		if err := srv.store.authorizeAction(token, targetSource, needDownload, needAdmin); err != nil {
			writeAPIError(writer, http.StatusForbidden, err)
			return
		}
	}

	if action == "resolve" {
		snap := srv.store.stateSnapshot(token)
		if canDL, _ := snap["canDownload"].(bool); !canDL {
			input["force"] = true
		}
	}

	switch action {
	case "resolve", "fallback", "cancelPlayback":
		input["sequence"] = srv.rpcSeq.Add(1)
	case "danmaku", "preload", "cancelRead", "catalog", "categories", "suggestions", "recommendations", "metadata":
		sessRaw, _ := input["session"].(string)
		if sessRaw == "" && (action == "danmaku" || action == "preload") {
			sessRaw = action
		}
		if sessRaw != "" {
			sanitizeReadPart := func(s string) string {
				return strings.Map(func(r rune) rune {
					if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || strings.ContainsRune("-_:.", r) {
						return r
					}
					return '_'
				}, s)
			}
			prefix := sanitizeReadPart(token)
			if len(prefix) > 12 {
				prefix = prefix[:12]
			}
			cleanScope := sanitizeReadPart(sessRaw)
			if len(cleanScope) > 96 {
				cleanScope = cleanScope[:96]
			}
			input["session"] = prefix + ":" + cleanScope
			input["sequence"] = srv.rpcSeq.Add(1)
		}
	}

	prevFallbackSession := ""
	if action == "fallback" {
		prevFallbackSession, _ = input["session"].(string)
	}

	if action == "release" {
		if sess, _ := input["session"].(string); sess != "" {
			srv.dropCachedPlan(sess)
		}
	}

	rawReq, err := json.Marshal(input)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, errors.New("参数编码失败"))
		return
	}
	rawResp := core.NativeRequest(string(rawReq))

	var envelope map[string]any
	dec := json.NewDecoder(strings.NewReader(rawResp))
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		writeAPIError(writer, http.StatusInternalServerError, errors.New("核心返回数据解析失败"))
		return
	}
	if ok, _ := envelope["ok"].(bool); !ok {
		writeJSONResponse(writer, http.StatusOK, envelope)
		return
	}

	dataMap, _ := envelope["data"].(map[string]any)
	switch action {
	case "resolve", "fallback", "preload", "localPlayback":
		if dataMap != nil {
			dramaID := ""
			if dm, ok := input["drama"].(map[string]any); ok {
				dramaID, _ = dm["id"].(string)
			}
			idx := intFromAny(input["index"])
			srv.rewritePlanForBrowser(dataMap, dramaID, idx)
			if action == "fallback" && prevFallbackSession != "" {
				newSess, _ := dataMap["session"].(string)
				if newSess != "" && newSess != prevFallbackSession {
					srv.dropCachedPlan(prevFallbackSession)
					relBytes, _ := json.Marshal(map[string]any{"action": "release", "session": prevFallbackSession})
					_ = core.NativeRequest(string(relBytes))
				}
			}
		}
	case "detail":
		if dataMap != nil {
			if dm, ok := dataMap["drama"].(map[string]any); ok {
				srv.rememberDramaCover(dm)
				srv.store.observeDramaMetadata(dm, token)
			}
		}
	case "metadata":
		if dataMap != nil {
			if dm, ok := dataMap["drama"].(map[string]any); ok {
				srv.rememberDramaCover(dm)
				srv.store.observeDramaMetadata(dm, "")
			} else {
				srv.rememberDramaCover(dataMap)
				srv.store.observeDramaMetadata(dataMap, "")
			}
		}
	case "catalog", "recommendations", "cached", "cachedRecommendations":
		if dataMap != nil {
			if items, ok := dataMap["items"].([]any); ok {
				var observeBatch []map[string]any
				for _, item := range items {
					if dm, ok := item.(map[string]any); ok {
						srv.rememberDramaCover(dm)
						if action == "catalog" || action == "recommendations" {
							observeBatch = append(observeBatch, dm)
						}
					}
				}
				if len(observeBatch) > 0 {
					srv.store.observeDramaMetadataBatch(observeBatch, "")
				}
			}
		}
	case "rankings":
		if dataMap != nil {
			if items, ok := dataMap["items"].([]any); ok {
				for _, item := range items {
					if row, ok := item.(map[string]any); ok {
						if dm, ok := row["drama"].(map[string]any); ok {
							srv.rememberDramaCover(dm)
						}
					}
				}
			}
		}
	case "rankingBoards":
		if dataMap != nil {
			snap := srv.store.stateSnapshot(token)
			allowedSet := map[string]bool{}
			if srcs, ok := snap["sources"].([]sourceSiteInfo); ok {
				for _, s := range srcs {
					allowedSet[s.ID] = true
				}
			}
			if items, ok := dataMap["items"].([]any); ok {
				var filtered []any
				for _, row := range items {
					if m, ok := row.(map[string]any); ok {
						src, _ := m["source"].(string)
						if allowedSet[src] {
							filtered = append(filtered, m)
						}
					}
				}
				dataMap["items"] = filtered
			}
		}
	case "downloads":
		if dataMap != nil {
			snap := srv.store.stateSnapshot(token)
			allowedSet := map[string]bool{}
			if srcs, ok := snap["permittedSources"].([]sourceSiteInfo); ok {
				for _, s := range srcs {
					allowedSet[s.ID] = true
				}
			}
			if jobs, ok := dataMap["jobs"].([]any); ok {
				var filtered []any
				for _, row := range jobs {
					if m, ok := row.(map[string]any); ok {
						dm, _ := m["drama"].(map[string]any)
						src, _ := dm["source"].(string)
						if allowedSet[src] {
							filtered = append(filtered, m)
						}
					}
				}
				dataMap["jobs"] = filtered
			}
		}
	case "enqueueDownloads", "controlDownloads", "controlDownloadBatch":
		srv.converter.trigger()
	}

	writeJSONResponse(writer, http.StatusOK, envelope)
}

const syntheticPosterSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 360 480"><defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#2a3140"/><stop offset="100%" stop-color="#171b24"/></linearGradient></defs><rect width="360" height="480" fill="url(#g)"/><circle cx="180" cy="220" r="44" fill="#ffffff" fill-opacity="0.1"/><polygon points="168,198 168,242 204,220" fill="#ffffff" fill-opacity="0.4"/></svg>`

func (srv *webAppServer) rememberDramaCover(dm map[string]any) {
	if dm == nil {
		return
	}
	id, _ := dm["id"].(string)
	cov, _ := dm["cover"].(string)
	id = strings.TrimSpace(id)
	cov = strings.TrimSpace(cov)
	if id == "" || cov == "" {
		return
	}
	srv.coverMu.Lock()
	if len(srv.knownCovers) >= 4000 {
		for k := range srv.knownCovers {
			delete(srv.knownCovers, k)
			if len(srv.knownCovers) < 3500 {
				break
			}
		}
	}
	srv.knownCovers[id] = cov
	srv.coverMu.Unlock()
}

func (srv *webAppServer) lookupDramaCover(id string) string {
	if id == "" {
		return ""
	}
	srv.coverMu.Lock()
	cov := srv.knownCovers[id]
	srv.coverMu.Unlock()
	return cov
}

func serveImageFile(writer http.ResponseWriter, request *http.Request, filePath, contentType string) {
	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	writer.Header().Set("Content-Type", contentType)
	writer.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(writer, request, filepath.Base(filePath), info.ModTime(), f)
}

var fakeIPBenchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15") // RFC 2544; widely used by TUN proxies (Clash/Mihomo/sing-box) as Fake-IP

var blockedCoverPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // Carrier-Grade NAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	fakeIPBenchmarkPrefix,                    // Benchmarking / Fake-IP
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64
	netip.MustParsePrefix("2001:db8::/32"), // Documentation
}

func isFakeIPCoverAddr(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return fakeIPBenchmarkPrefix.Contains(addr.Unmap())
}

func isBlockedCoverIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast() {
		return true
	}
	for _, prefix := range blockedCoverPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (srv *webAppServer) validateCoverURL(ctx context.Context, rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
		return errors.New("海报地址无效")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(parsed.Hostname())), ".")
	if host == "" {
		return errors.New("海报地址无效")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".home.arpa") {
		return errors.New("不允许访问内网或本机海报地址")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedCoverIP(ip) {
			return errors.New("不允许访问内网或保留网段海报地址")
		}
		return nil
	}
	if !strings.Contains(host, ".") {
		return errors.New("不允许访问非公网域名海报地址")
	}

	lookup := srv.coverIPLookup
	if lookup == nil {
		lookup = func(lctx context.Context, h string) ([]net.IP, error) {
			addrs, lErr := net.DefaultResolver.LookupIPAddr(lctx, h)
			if lErr != nil {
				return nil, lErr
			}
			ips := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
			return ips, nil
		}
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if ips, lErr := lookup(lookupCtx, host); lErr == nil {
		for _, ip := range ips {
			if isFakeIPCoverAddr(ip) {
				continue
			}
			if isBlockedCoverIP(ip) {
				return errors.New("不允许访问内网或保留网段海报地址")
			}
		}
	}
	return nil
}

func (srv *webAppServer) handleCover(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if srv.disableImages || request.URL.Query().Get("placeholder") == "1" {
		writer.Header().Set("Content-Type", "image/svg+xml")
		writer.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = io.WriteString(writer, syntheticPosterSVG)
		return
	}
	token := srv.browserToken(writer, request)
	q := request.URL.Query()
	id := strings.TrimSpace(q.Get("id"))
	source := strings.TrimSpace(q.Get("source"))
	coverURL := strings.TrimSpace(q.Get("cover"))
	title := strings.TrimSpace(q.Get("title"))
	force := q.Get("force") == "1" || q.Get("force") == "true"
	reqFormat := strings.ToLower(strings.TrimSpace(q.Get("format")))
	isHydrator := request.Header.Get("X-Cover-Fetch") == "1" || reqFormat != ""

	if id == "" || source == "" {
		http.NotFound(writer, request)
		return
	}
	if err := srv.store.authorizeAction(token, source, false, false); err != nil {
		http.Error(writer, err.Error(), http.StatusForbidden)
		return
	}
	if coverURL == "" {
		coverURL = srv.lookupDramaCover(id)
	}
	if coverURL != "" {
		if err := srv.validateCoverURL(request.Context(), coverURL); err != nil {
			writeAPIError(writer, http.StatusForbidden, err)
			return
		}
	}

	rawDrama, _ := json.Marshal(map[string]any{
		"metadataSchema": 1,
		"id":             id,
		"source":         source,
		"title":          title,
		"cover":          coverURL,
	})
	ctx, cancel := context.WithTimeout(request.Context(), 28*time.Second)
	defer cancel()
	filePath, contentType, err := core.LoadCoverFile(ctx, rawDrama, force)
	if err != nil {
		if isHydrator {
			writeAPIError(writer, http.StatusBadGateway, err)
			return
		}
		writer.Header().Set("Content-Type", "image/svg+xml")
		writer.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(writer, syntheticPosterSVG)
		return
	}

	if contentType == "image/heic" {
		compatKey, _ := srv.heicCompat.compatKeyForFile(filePath)
		if !force && compatKey != "" {
			if jpgPath, ok := srv.heicCompat.lookup(compatKey); ok && reqFormat == "" {
				serveImageFile(writer, request, jpgPath, "image/jpeg")
				return
			}
		}
		if ffmpegBin := findFFmpegBinary(); ffmpegBin != "" && compatKey != "" && reqFormat == "" {
			if jpgPath, cErr := srv.heicCompat.convertWithFFmpeg(ctx, ffmpegBin, rawDrama, compatKey); cErr == nil && jpgPath != "" {
				serveImageFile(writer, request, jpgPath, "image/jpeg")
				return
			}
		}
		if reqFormat == "hevc-frame" {
			frame, fErr := core.ExtractHEICWebFrame(filePath)
			if fErr != nil {
				writeAPIError(writer, http.StatusUnprocessableEntity, fErr)
				return
			}
			writeJSONResponse(writer, http.StatusOK, map[string]any{
				"ok":          true,
				"width":       frame.Width,
				"height":      frame.Height,
				"transforms":  frame.Transforms,
				"codec":       frame.Codec,
				"hvcc":        base64.StdEncoding.EncodeToString(frame.HVCC),
				"sample":      base64.StdEncoding.EncodeToString(frame.Sample),
				"compatToken": srv.heicCompat.issueUploadToken(compatKey),
			})
			return
		}
		if reqFormat == "hevc-mp4" {
			frame, fErr := core.ExtractHEICWebFrame(filePath)
			if fErr != nil {
				writeAPIError(writer, http.StatusUnprocessableEntity, fErr)
				return
			}
			mp4Data := buildSingleFrameHEVCMP4(frame)
			if tok := srv.heicCompat.issueUploadToken(compatKey); tok != "" {
				writer.Header().Set("X-Cover-Compat-Token", tok)
			}
			if len(frame.Transforms) > 0 {
				writer.Header().Set("X-HEIC-Transforms", strings.Join(frame.Transforms, ","))
			}
			writer.Header().Set("Content-Type", "video/mp4")
			writer.Header().Set("Accept-Ranges", "bytes")
			writer.Header().Set("Cache-Control", "no-store")
			http.ServeContent(writer, request, "cover.mp4", time.Time{}, bytes.NewReader(mp4Data))
			return
		}
		if !isHydrator && !strings.Contains(strings.ToLower(request.Header.Get("Accept")), "image/heic") {
			writer.Header().Set("Content-Type", "image/svg+xml")
			writer.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(writer, syntheticPosterSVG)
			return
		}
		if tok := srv.heicCompat.issueUploadToken(compatKey); tok != "" {
			writer.Header().Set("X-Cover-Compat-Token", tok)
		}
		f, oErr := os.Open(filePath)
		if oErr != nil {
			http.NotFound(writer, request)
			return
		}
		defer f.Close()
		info, sErr := f.Stat()
		if sErr != nil {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "image/heic")
		writer.Header().Set("Cache-Control", "no-store")
		http.ServeContent(writer, request, filepath.Base(filePath), info.ModTime(), f)
		return
	}

	serveImageFile(writer, request, filePath, contentType)
}

func (srv *webAppServer) handleCoverCompatible(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	if err := srv.store.authorizeAction(token, "", false, false); err != nil {
		writeAPIError(writer, http.StatusForbidden, err)
		return
	}
	uploadToken := strings.TrimSpace(request.URL.Query().Get("token"))
	defer request.Body.Close()
	body, err := io.ReadAll(io.LimitReader(request.Body, 4<<20+1))
	if err != nil || len(body) > 4<<20 {
		writeAPIError(writer, http.StatusBadRequest, errors.New("海报图片过大或读取失败"))
		return
	}
	if _, err := srv.heicCompat.saveUploadedJPEG(uploadToken, body); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true})
}

func (srv *webAppServer) handleStream(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if srv.store != nil {
		token := srv.browserToken(writer, request)
		if err := srv.store.authorizeAction(token, "", false, false); err != nil {
			http.Error(writer, err.Error(), http.StatusForbidden)
			return
		}
	}
	origin := ""
	if srv.streamOriginFunc != nil {
		origin = srv.streamOriginFunc()
	} else {
		origin = core.StreamServerOrigin()
	}
	if origin == "" {
		http.Error(writer, "播放流尚未初始化", http.StatusGone)
		return
	}
	rel := strings.TrimPrefix(request.URL.Path, "/api/stream/")
	parts := strings.Split(rel, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.Contains(rel, "..") {
		http.NotFound(writer, request)
		return
	}
	streamToken, assetName := parts[0], parts[1]
	upstreamURL := origin + "/" + streamToken + "/" + assetName

	if request.URL.Query().Get("transcode") == "h264" {
		if srv.streamCodec(streamToken) == "vvc" && !strings.HasSuffix(strings.ToLower(assetName), ".m3u8") {
			srv.serveVVCTranscode(writer, request, streamToken, upstreamURL, srv.cenc.keyForToken(streamToken), request.URL.Query().Get("start"))
			return
		}
		srv.serveH264Transcode(writer, request, streamToken, upstreamURL, srv.cenc.keyForToken(streamToken), request.URL.Query().Get("start"), strings.HasSuffix(strings.ToLower(assetName), ".m3u8"))
		return
	}

	if key := srv.cenc.keyForToken(streamToken); len(key) == 16 && !strings.HasSuffix(strings.ToLower(assetName), ".m3u8") {
		srv.cenc.serveDecrypted(writer, request, streamToken+"/"+assetName, upstreamURL, key)
		return
	}

	upReq, err := http.NewRequestWithContext(request.Context(), request.Method, upstreamURL, nil)
	if err != nil {
		http.Error(writer, "无效的流请求", http.StatusBadGateway)
		return
	}
	for _, hdr := range []string{"Range", "If-Range"} {
		if v := request.Header.Get(hdr); v != "" {
			upReq.Header.Set(hdr, v)
		}
	}

	resp, err := srv.streamClient.Do(upReq)
	if err != nil {
		http.Error(writer, "连接本地播放代理失败", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isPlaylist := strings.Contains(ct, "mpegurl") || strings.HasSuffix(strings.ToLower(assetName), ".m3u8")
	if isPlaylist && resp.StatusCode == http.StatusOK && request.Method == http.MethodGet {
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if rErr != nil {
			http.Error(writer, "读取播放列表失败", http.StatusBadGateway)
			return
		}
		rewritten := strings.ReplaceAll(string(body), origin+"/", "/api/stream/")
		if playlistHasEncryptedKey(rewritten) {
			srv.markEncryptedHLS(streamToken)
		}
		writer.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if strings.Contains(rewritten, "#EXT-X-ENDLIST") {
			writer.Header().Set("Cache-Control", "private, max-age=300")
		} else {
			writer.Header().Set("Cache-Control", "no-store")
		}
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, rewritten)
		return
	}

	if strings.HasSuffix(strings.ToLower(assetName), ".ts") && resp.StatusCode == http.StatusOK && request.Method == http.MethodGet {
		rawSeg, sErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if sErr != nil {
			http.Error(writer, "读取媒体分片失败", http.StatusBadGateway)
			return
		}
		cleaned := rawSeg
		if !srv.isEncryptedHLS(streamToken) {
			cleaned = stripDisguisedTSPrefix(rawSeg)
		}
		writer.Header().Set("Content-Type", "video/mp2t")
		writer.Header().Set("Cache-Control", "private, max-age=600")
		writer.Header().Set("Content-Length", strconv.Itoa(len(cleaned)))
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(cleaned)
		return
	}

	writer.Header().Set("Cache-Control", "private, max-age=600")
	for _, hdr := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(hdr); v != "" {
			writer.Header().Set(hdr, v)
		}
	}
	writer.WriteHeader(resp.StatusCode)
	if request.Method == http.MethodGet {
		_, _ = io.Copy(writer, resp.Body)
	}
}

func buildH264TranscodeArgs(inputSource string, decryptionKey []byte, startRaw string, isHLS bool) []string {
	return buildH264TranscodeArgsWithCaps(inputSource, decryptionKey, startRaw, isHLS, true)
}

func buildH264TranscodeArgsForFFmpeg(ffmpegPath, inputSource string, decryptionKey []byte, startRaw string, isHLS bool) []string {
	allowExtensionPicky := isHLS && ffmpegSupportsExtensionPicky(ffmpegPath)
	return buildH264TranscodeArgsWithCaps(inputSource, decryptionKey, startRaw, isHLS, allowExtensionPicky)
}

func buildH264TranscodeArgsWithCaps(inputSource string, decryptionKey []byte, startRaw string, isHLS bool, extensionPicky bool) []string {
	args := []string{"-v", "error"}
	if len(decryptionKey) == 16 {
		args = append(args, "-decryption_key", hex.EncodeToString(decryptionKey))
	}
	if isHLS {
		args = append(args, "-allowed_extensions", "ALL")
		if extensionPicky {
			args = append(args, "-extension_picky", "0")
		}
	}
	if startSec, sErr := strconv.ParseFloat(startRaw, 64); sErr == nil && !math.IsNaN(startSec) && !math.IsInf(startSec, 0) && startSec > 0.5 && startSec < 86400 {
		args = append(args, "-ss", fmt.Sprintf("%.2f", startSec))
	}
	args = append(args,
		"-i", inputSource,
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-crf", "23",
		"-profile:v", "high",
		"-level:v", "4.1",
		"-pix_fmt", "yuv420p",
		"-g", "48",
		"-sc_threshold", "0",
		"-c:a", "aac",
		"-b:a", "128k",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		"pipe:1",
	)
	return args
}

func (srv *webAppServer) beginTranscodeSession(streamToken string, parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	if streamToken == "" {
		return ctx, cancel
	}
	entryID := srv.rpcSeq.Add(1)
	srv.transcodeMu.Lock()
	if prev, ok := srv.transcodeActive[streamToken]; ok && prev.cancel != nil {
		prev.cancel()
	}
	if srv.transcodeActive == nil {
		srv.transcodeActive = map[string]transcodeSessionEntry{}
	}
	srv.transcodeActive[streamToken] = transcodeSessionEntry{id: entryID, cancel: cancel}
	srv.transcodeMu.Unlock()

	return ctx, func() {
		cancel()
		srv.transcodeMu.Lock()
		if cur, ok := srv.transcodeActive[streamToken]; ok && cur.id == entryID {
			delete(srv.transcodeActive, streamToken)
		}
		srv.transcodeMu.Unlock()
	}
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if l.max > 0 {
		rem := l.max - l.buf.Len()
		if rem <= 0 {
			return origLen, nil
		}
		if len(p) > rem {
			p = p[:rem]
		}
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

func defaultTranscodeExec(ctx context.Context, ffmpeg string, args []string, stdout io.Writer, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.WaitDelay = 3 * time.Second
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

type trackingResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (tw *trackingResponseWriter) WriteHeader(code int) {
	tw.wroteHeader = true
	tw.ResponseWriter.WriteHeader(code)
}

func (tw *trackingResponseWriter) Write(p []byte) (int, error) {
	tw.wroteHeader = true
	return tw.ResponseWriter.Write(p)
}

func (tw *trackingResponseWriter) Flush() {
	if fl, ok := tw.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (srv *webAppServer) serveH264Transcode(writer http.ResponseWriter, request *http.Request, streamToken, inputSource string, decryptionKey []byte, startRaw string, isHLS bool) {
	ffmpeg := findFFmpegBinary()
	if ffmpeg == "" && srv.transcodeExec == nil {
		http.Error(writer, "当前环境未安装 FFmpeg，无法进行实时兼容转码", http.StatusNotImplemented)
		return
	}
	if request.Method == http.MethodHead {
		writer.Header().Set("Content-Type", "video/mp4")
		writer.Header().Set("Cache-Control", "no-store")
		writer.WriteHeader(http.StatusOK)
		return
	}

	txCtx, releaseTx := srv.beginTranscodeSession(streamToken, request.Context())
	defer releaseTx()

	if srv.transcodeSlots != nil {
		select {
		case srv.transcodeSlots <- struct{}{}:
			defer func() { <-srv.transcodeSlots }()
		case <-txCtx.Done():
			http.Error(writer, "转码请求已取消", http.StatusServiceUnavailable)
			return
		}
	}

	writer.Header().Set("Content-Type", "video/mp4")
	writer.Header().Set("Cache-Control", "no-store")
	tw := &trackingResponseWriter{ResponseWriter: writer}
	args := buildH264TranscodeArgsForFFmpeg(ffmpeg, inputSource, decryptionKey, startRaw, isHLS)
	errBuf := &limitedBuffer{max: 8 << 10}
	runner := srv.transcodeExec
	if runner == nil {
		runner = defaultTranscodeExec
	}
	if err := runner(txCtx, ffmpeg, args, tw, errBuf); err != nil {
		if txCtx.Err() == nil {
			msg := strings.TrimSpace(errBuf.String())
			if msg == "" {
				msg = err.Error()
			}
			if srv.diary != nil {
				srv.diary.add("[转码] FFmpeg H.264 转码失败：" + msg)
			}
			if !tw.wroteHeader {
				writer.Header().Del("Content-Type")
				http.Error(writer, "实时兼容转码失败", http.StatusBadGateway)
			}
		} else if !tw.wroteHeader {
			writer.Header().Del("Content-Type")
			http.Error(writer, "转码请求已取消", http.StatusServiceUnavailable)
		}
	}
}

func sourceProbePayload(sourceID, session string, seq int64) map[string]any {
	payload := map[string]any{
		"page":     1,
		"force":    true,
		"session":  session,
		"sequence": seq,
	}
	if sourceID == "hongguo" {
		payload["action"] = "recommendations"
		payload["category"] = "find_drama"
	} else {
		payload["action"] = "catalog"
		payload["source"] = sourceID
	}
	return payload
}

func (srv *webAppServer) defaultSourceProbe(ctx context.Context, sourceID string) sourceCheckResult {
	start := time.Now()
	session := "probe:" + sourceID
	seq := srv.rpcSeq.Add(1)
	payload := sourceProbePayload(sourceID, session, seq)
	rawReq, _ := json.Marshal(payload)

	type probeOut struct {
		raw string
	}
	ch := make(chan probeOut, 1)
	go func() {
		ch <- probeOut{raw: core.NativeRequest(string(rawReq))}
	}()

	var rawResp string
	select {
	case out := <-ch:
		rawResp = out.raw
	case <-ctx.Done():
		cancelBytes, _ := json.Marshal(map[string]any{
			"action":   "cancelRead",
			"session":  session,
			"sequence": srv.rpcSeq.Add(1),
		})
		_ = core.NativeRequest(string(cancelBytes))
		return sourceCheckResult{
			ID:        sourceID,
			OK:        false,
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     "检测超时",
		}
	}

	var env struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Data  struct {
			Items   []any  `json:"items"`
			Warning string `json:"warning"`
		} `json:"data"`
	}
	res := sourceCheckResult{
		ID:        sourceID,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if err := json.Unmarshal([]byte(rawResp), &env); err != nil {
		res.Error = "返回解析失败"
		return res
	}
	if !env.OK {
		res.Error = strings.TrimSpace(env.Error)
		if res.Error == "" {
			res.Error = "请求失败"
		}
		return res
	}
	res.Count = len(env.Data.Items)
	if res.Count == 0 {
		warn := strings.TrimSpace(env.Data.Warning)
		if warn != "" {
			res.Error = warn
		} else {
			res.Error = "未返回有效剧目"
		}
		return res
	}
	res.OK = true
	return res
}

func (srv *webAppServer) handleSourcesCheck(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	if err := srv.store.authorizeAction(token, "", false, false); err != nil {
		writeAPIError(writer, http.StatusForbidden, err)
		return
	}
	var body struct {
		Source string `json:"source"`
	}
	_ = readJSONBody(request, &body)

	known := availableSourceSites()
	var targets []sourceSiteInfo
	if reqID := strings.TrimSpace(body.Source); reqID != "" {
		for _, s := range known {
			if s.ID == reqID {
				targets = append(targets, s)
				break
			}
		}
		if len(targets) == 0 {
			writeAPIError(writer, http.StatusBadRequest, errors.New("未知站源"))
			return
		}
		if err := srv.store.authorizeAction(token, reqID, false, false); err != nil {
			writeAPIError(writer, http.StatusForbidden, err)
			return
		}
	} else {
		for _, s := range known {
			if srv.store.authorizeAction(token, s.ID, false, false) == nil {
				targets = append(targets, s)
			}
		}
	}

	probeFn := srv.sourceProbeFunc
	if probeFn == nil {
		probeFn = srv.defaultSourceProbe
	}

	results := make([]sourceCheckResult, len(targets))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, src := range targets {
		wg.Add(1)
		go func(i int, s sourceSiteInfo) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-request.Context().Done():
				results[i] = sourceCheckResult{ID: s.ID, Name: s.Name, OK: false, Error: "已取消"}
				return
			}
			probeCtx, cancel := context.WithTimeout(request.Context(), 12*time.Second)
			defer cancel()
			res := probeFn(probeCtx, s.ID)
			res.ID = s.ID
			res.Name = s.Name
			results[i] = res
		}(idx, src)
	}
	wg.Wait()

	writeJSONResponse(writer, http.StatusOK, map[string]any{
		"ok":      true,
		"results": results,
	})
}

func (srv *webAppServer) handleLocalMedia(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	dramaID := strings.TrimSpace(request.URL.Query().Get("id"))
	index, _ := strconv.Atoi(request.URL.Query().Get("index"))
	source := ""
	if idx := strings.IndexByte(dramaID, ':'); idx > 0 {
		source = dramaID[:idx]
	}
	if dramaID == "" || index < 1 || source == "" {
		http.NotFound(writer, request)
		return
	}
	if err := srv.store.authorizeAction(token, source, true, false); err != nil {
		http.Error(writer, err.Error(), http.StatusForbidden)
		return
	}
	filePath, _, _, found, err := core.LocalEpisodeFile(dramaID, index)
	if err != nil || !found || filePath == "" {
		http.NotFound(writer, request)
		return
	}
	if request.URL.Query().Get("transcode") == "h264" {
		localKey := fmt.Sprintf("local:%s:%d", dramaID, index)
		srv.serveH264Transcode(writer, request, localKey, filePath, nil, request.URL.Query().Get("start"), false)
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	writer.Header().Set("Content-Type", "video/mp4")
	writer.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(writer, request, filepath.Base(filePath), info.ModTime(), f)
}

func setAttachmentHeader(writer http.ResponseWriter, fileName string) {
	escaped := url.PathEscape(fileName)
	writer.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"video.mp4\"; filename*=UTF-8''%s", escaped))
}

func (srv *webAppServer) handleDownloadFile(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	jobID := strings.TrimPrefix(request.URL.Path, "/api/downloads/file/")
	if jobID == "" || strings.Contains(jobID, "/") {
		http.NotFound(writer, request)
		return
	}
	filePath, source, title, episode, err := core.CompletedDownloadFile(jobID)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusNotFound)
		return
	}
	if err := srv.store.authorizeAction(token, source, true, false); err != nil {
		http.Error(writer, err.Error(), http.StatusForbidden)
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	downloadName := fmt.Sprintf("%s-第%02d集.mp4", sanitizeAttachmentName(title), episode)
	writer.Header().Set("Content-Type", "video/mp4")
	setAttachmentHeader(writer, downloadName)
	http.ServeContent(writer, request, downloadName, info.ModTime(), f)
}

func (srv *webAppServer) handleDownloadMerge(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var body struct {
		JobIDs []string `json:"jobIds"`
	}
	if err := readJSONBody(request, &body); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if len(body.JobIDs) < 2 || len(body.JobIDs) > 200 {
		writeAPIError(writer, http.StatusBadRequest, errors.New("请选择 2 至 200 集已下载视频进行合并"))
		return
	}

	seen := map[string]bool{}
	var episodes []mergeInputEpisode
	lookupCompleted := srv.completedFileFunc
	if lookupCompleted == nil {
		lookupCompleted = core.CompletedDownloadFile
	}
	for _, id := range body.JobIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		filePath, source, title, epNum, err := lookupCompleted(id)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		if err := srv.store.authorizeAction(token, source, true, false); err != nil {
			writeAPIError(writer, http.StatusForbidden, err)
			return
		}
		episodes = append(episodes, mergeInputEpisode{
			episode: epNum,
			title:   title,
			source:  source,
			path:    filePath,
		})
	}

	if srv.mergeSlots != nil {
		select {
		case srv.mergeSlots <- struct{}{}:
			defer func() { <-srv.mergeSlots }()
		case <-request.Context().Done():
			writeAPIError(writer, http.StatusServiceUnavailable, errors.New("合并请求已取消"))
			return
		}
	}

	mergeFn := srv.mergeExec
	if mergeFn == nil {
		mergeFn = mergeEpisodesToTempMP4
	}
	mergedPath, fileName, err := mergeFn(request.Context(), filepath.Join(srv.tempDir, "merge"), episodes)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	defer os.Remove(mergedPath)

	f, err := os.Open(mergedPath)
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, errors.New("无法读取合并后的视频"))
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeAPIError(writer, http.StatusInternalServerError, errors.New("无法读取合并后的视频信息"))
		return
	}
	writer.Header().Set("Content-Type", "video/mp4")
	writer.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	setAttachmentHeader(writer, fileName)
	writer.WriteHeader(http.StatusOK)
	_, _ = io.Copy(writer, f)
}

func (srv *webAppServer) handleStoreState(writer http.ResponseWriter, request *http.Request) {
	token := srv.browserToken(writer, request)
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": srv.store.stateSnapshot(token)})
}

func (srv *webAppServer) handleSwitchProfile(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var body struct {
		ID  string `json:"id"`
		Pin string `json:"pin"`
	}
	if err := readJSONBody(request, &body); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	state, err := srv.store.switchProfile(token, body.ID, body.Pin)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleLockProfile(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": srv.store.lockProfile(token)})
}

func (srv *webAppServer) handleManageProfile(writer http.ResponseWriter, request *http.Request) {
	token := srv.browserToken(writer, request)
	switch request.Method {
	case http.MethodPost:
		var body struct {
			ID       string   `json:"id"`
			Name     string   `json:"name"`
			Sources  []string `json:"sources"`
			Download bool     `json:"download"`
			Pin      *string  `json:"pin"`
		}
		if err := readJSONBody(request, &body); err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		state, err := srv.store.saveProfile(token, body)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
	case http.MethodDelete:
		id := strings.TrimSpace(request.URL.Query().Get("id"))
		state, err := srv.store.deleteProfile(token, id)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
	default:
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (srv *webAppServer) handleGlobalSettings(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var patch map[string]any
	if err := readJSONBody(request, &patch); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	state, err := srv.store.updateGlobalSettings(token, patch)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleUserSettings(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var patch map[string]any
	if err := readJSONBody(request, &patch); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	state, err := srv.store.updateUserSettings(token, patch)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleWatchProgress(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var entry map[string]any
	if err := readJSONBody(request, &entry); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	state, err := srv.store.saveWatchProgress(token, entry)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleHistoryDelete(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := readJSONBody(request, &body); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	state, err := srv.store.deleteHistoryItems(token, body.IDs)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleFollow(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	var body struct {
		Drama    map[string]any `json:"drama"`
		Follow   bool           `json:"follow"`
		BatchIDs []string       `json:"ids"`
		MarkRead string         `json:"markRead"`
		Episodes int            `json:"episodes"`
	}
	if err := readJSONBody(request, &body); err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	if body.MarkRead != "" {
		srv.store.markFollowRead(token, body.MarkRead, body.Episodes)
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": srv.store.stateSnapshot(token)})
		return
	}
	if len(body.BatchIDs) > 0 {
		state, err := srv.store.unfollowBatch(token, body.BatchIDs)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
		return
	}
	state, err := srv.store.toggleFollow(token, body.Drama, body.Follow)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
}

func (srv *webAppServer) handleFollowCheck(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token := srv.browserToken(writer, request)
	ctx, cancel := context.WithTimeout(request.Context(), 90*time.Second)
	defer cancel()
	updated, err := srv.store.checkFollowUpdatesNow(ctx, token, 30)
	if err != nil {
		writeAPIError(writer, http.StatusBadRequest, err)
		return
	}
	writeJSONResponse(writer, http.StatusOK, map[string]any{
		"ok":      true,
		"updated": updated,
		"state":   srv.store.stateSnapshot(token),
	})
}

func (srv *webAppServer) handleBackup(writer http.ResponseWriter, request *http.Request) {
	token := srv.browserToken(writer, request)
	switch request.Method {
	case http.MethodGet:
		data, err := srv.store.exportBackup(token)
		if err != nil {
			writeAPIError(writer, http.StatusForbidden, err)
			return
		}
		fileName := fmt.Sprintf("zhenguojian-backup-%s.json", time.Now().Format("20060102-1504"))
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		writer.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", fileName))
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write(data)
	case http.MethodPost:
		defer request.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(request.Body, 8<<20+1024))
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, errors.New("无法读取备份文件"))
			return
		}
		state, err := srv.store.importBackup(token, raw)
		if err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true, "state": state})
	default:
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (srv *webAppServer) handleLogs(writer http.ResponseWriter, request *http.Request) {
	token := srv.browserToken(writer, request)
	if err := srv.store.authorizeAction(token, "", false, false); err != nil {
		writeAPIError(writer, http.StatusForbidden, err)
		return
	}
	switch request.Method {
	case http.MethodGet:
		writeJSONResponse(writer, http.StatusOK, map[string]any{
			"ok":    true,
			"lines": srv.diary.snapshot(),
		})
	case http.MethodPost:
		var body struct {
			Message string `json:"message"`
			Clear   bool   `json:"clear"`
		}
		if err := readJSONBody(request, &body); err != nil {
			writeAPIError(writer, http.StatusBadRequest, err)
			return
		}
		if body.Clear {
			srv.diary.clearMemory()
		} else if strings.TrimSpace(body.Message) != "" {
			srv.diary.add(body.Message)
		}
		writeJSONResponse(writer, http.StatusOK, map[string]any{"ok": true})
	default:
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (srv *webAppServer) handleStaticUI(writer http.ResponseWriter, request *http.Request) {
	if strings.HasPrefix(request.URL.Path, "/api/") {
		http.NotFound(writer, request)
		return
	}
	cleanPath := path.Clean(strings.TrimPrefix(request.URL.Path, "/"))
	if cleanPath == "." || cleanPath == "" {
		cleanPath = "index.html"
	}

	var fileSystem fs.FS
	if srv.uiOverrideDir != "" {
		fileSystem = os.DirFS(srv.uiOverrideDir)
	} else {
		sub, err := fs.Sub(embeddedUIFS, "ui")
		if err != nil {
			http.Error(writer, "UI 资源加载失败", http.StatusInternalServerError)
			return
		}
		fileSystem = sub
	}

	data, err := fs.ReadFile(fileSystem, cleanPath)
	if err != nil {
		data, err = fs.ReadFile(fileSystem, "index.html")
		if err != nil {
			http.NotFound(writer, request)
			return
		}
		cleanPath = "index.html"
	}

	ext := strings.ToLower(path.Ext(cleanPath))
	ct := mime.TypeByExtension(ext)
	switch ext {
	case ".html":
		ct = "text/html; charset=utf-8"
		writer.Header().Set("Cache-Control", "no-cache")
	case ".css":
		ct = "text/css; charset=utf-8"
		writer.Header().Set("Cache-Control", "no-cache")
	case ".js":
		ct = "application/javascript; charset=utf-8"
		writer.Header().Set("Cache-Control", "no-cache")
		if cleanPath == "sw.js" {
			writer.Header().Set("Service-Worker-Allowed", "/")
		}
	case ".svg":
		ct = "image/svg+xml"
		writer.Header().Set("Cache-Control", "public, max-age=86400")
	case ".png":
		ct = "image/png"
		writer.Header().Set("Cache-Control", "public, max-age=86400")
	case ".json":
		ct = "application/manifest+json; charset=utf-8"
		writer.Header().Set("Cache-Control", "no-cache")
		if cleanPath == "manifest.json" && !core.AllSourcesEnabled() {
			data = bytes.ReplaceAll(data, []byte("真果鉴"), []byte("红果鉴"))
		}
	}
	if ct != "" {
		writer.Header().Set("Content-Type", ct)
	}
	writer.WriteHeader(http.StatusOK)
	if request.Method != http.MethodHead {
		_, _ = writer.Write(data)
	}
}
