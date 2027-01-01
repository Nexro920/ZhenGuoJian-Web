package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// VVC（字节私有封装 bytevc2 / bvc2）实时转 H.264 支撑模块。
//
// 字节的 bytevc2 MP4 在 moov 中使用私有 FourCC（bvc2 / bvcC），FFmpeg 无法直接识别。
// 流程：
//  1. 拉取单集源文件至临时目录并修补 moov 中的 bvc2->vvc1 / bvcC->vvcC；
//  2. 使用 FFmpeg（带可选 -decryption_key）解封装抽出原始 VVC 码流与可选 AAC 音频；
//  3. 将长度前缀 VVC 裸流转为 Annex-B（00 00 00 01 起始码），保留 mdhd/stts 计算的原始帧率；
//  4. 缓存预处理结果（按 streamToken 复用，支持拖动续播免重复下载），流式转码为 H.264 fMP4 输出。

const vvcMaxSourceBytes = 256 << 20 // 单集 VVC 源文件保护上限 256 MiB

type vvcPreparedAsset struct {
	dir       string
	videoPath string
	audioPath string
	hasAudio  bool
	frameRate string
}

type vvcPrepareCall struct {
	done  chan struct{}
	asset *vvcPreparedAsset
	err   error
}

type vvcTranscodeManager struct {
	mu       sync.Mutex
	rootDir  string
	prepared map[string]*vvcPreparedAsset
	pending  map[string]*vvcPrepareCall
}

func newVVCTranscodeManager(tempDir string) *vvcTranscodeManager {
	root := filepath.Join(tempDir, "vvc")
	return &vvcTranscodeManager{
		rootDir:  root,
		prepared: map[string]*vvcPreparedAsset{},
		pending:  map[string]*vvcPrepareCall{},
	}
}

func (m *vvcTranscodeManager) releaseToken(token string) {
	if m == nil || token == "" {
		return
	}
	m.mu.Lock()
	asset := m.prepared[token]
	delete(m.prepared, token)
	m.mu.Unlock()
	if asset != nil && asset.dir != "" {
		_ = os.RemoveAll(asset.dir)
	}
}

func (m *vvcTranscodeManager) close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	assets := make([]*vvcPreparedAsset, 0, len(m.prepared))
	for token, asset := range m.prepared {
		assets = append(assets, asset)
		delete(m.prepared, token)
	}
	m.mu.Unlock()
	for _, asset := range assets {
		if asset != nil && asset.dir != "" {
			_ = os.RemoveAll(asset.dir)
		}
	}
	if m.rootDir != "" {
		_ = os.RemoveAll(m.rootDir)
	}
}

// patchByteVC2MP4 将 MP4 moov 中的字节私有 VVC FourCC（bvc2 / bvcC）原地修补为标准 vvc1 / vvcC。
func patchByteVC2MP4(src []byte) ([]byte, bool) {
	moovStart, moovEnd, ok := findMP4TopBox(src, "moov")
	if !ok {
		return nil, false
	}
	out := make([]byte, len(src))
	copy(out, src)
	changed := false
	for i := moovStart; i+4 <= moovEnd; i++ {
		if out[i] == 'b' && out[i+1] == 'v' && out[i+2] == 'c' {
			if out[i+3] == '2' {
				out[i] = 'v'
				out[i+3] = '1'
				changed = true
			} else if out[i+3] == 'C' {
				out[i] = 'v'
				changed = true
			}
		}
	}
	if !changed {
		return nil, false
	}
	return out, true
}

// vvcLengthPrefixedToAnnexB 将 4 字节大端长度前缀的 VVC 裸流转换为 Annex-B 起始码格式。
func vvcLengthPrefixedToAnnexB(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("VVC 裸流为空")
	}
	// 如果本身已是 Annex-B 起始码则直接返回。
	if (len(raw) >= 4 && raw[0] == 0 && raw[1] == 0 && raw[2] == 0 && raw[3] == 1) ||
		(len(raw) >= 3 && raw[0] == 0 && raw[1] == 0 && raw[2] == 1) {
		return raw, nil
	}
	out := make([]byte, 0, len(raw))
	offset := 0
	count := 0
	for offset+4 <= len(raw) {
		size := int(binary.BigEndian.Uint32(raw[offset : offset+4]))
		if size <= 0 || offset+4+size > len(raw) {
			return nil, errors.New("VVC 裸流 NALU 长度异常")
		}
		out = append(out, 0x00, 0x00, 0x00, 0x01)
		out = append(out, raw[offset+4:offset+4+size]...)
		offset += 4 + size
		count++
	}
	if offset != len(raw) || count == 0 {
		return nil, errors.New("VVC 裸流截断或为空")
	}
	return out, nil
}

func findMP4TopBox(data []byte, want string) (payloadStart, boxEnd int, ok bool) {
	for _, box := range parseMP4Boxes(data, 0, len(data)) {
		if box.boxType == want {
			return box.payloadStart(), box.end, true
		}
	}
	return 0, 0, false
}

// extractMP4VideoFrameRate 从 MP4 首个视频轨的 mdhd 与 stts 提取约分帧率（如 "30/1"）。
func extractMP4VideoFrameRate(data []byte) string {
	moovStart, moovEnd, ok := findMP4TopBox(data, "moov")
	if !ok {
		return "30/1"
	}
	for _, trak := range parseMP4Boxes(data, moovStart, moovEnd) {
		if trak.boxType != "trak" {
			continue
		}
		var timescale, delta uint32
		isVideo := false
		var walk func(start, end int)
		walk = func(start, end int) {
			for _, box := range parseMP4Boxes(data, start, end) {
				pStart := box.payloadStart()
				switch box.boxType {
				case "mdia", "minf", "stbl":
					walk(pStart, box.end)
				case "hdlr":
					if pStart+12 <= box.end && string(data[pStart+8:pStart+12]) == "vide" {
						isVideo = true
					}
				case "mdhd":
					if pStart >= box.end {
						continue
					}
					version := data[pStart]
					off := pStart + 12
					if version == 1 {
						off = pStart + 20
					}
					if off+4 <= box.end && timescale == 0 {
						timescale = binary.BigEndian.Uint32(data[off : off+4])
					}
				case "stts":
					if pStart+8 > box.end {
						continue
					}
					entryCount := int(binary.BigEndian.Uint32(data[pStart+4 : pStart+8]))
					var bestCount, bestDelta uint32
					for i := 0; i < entryCount; i++ {
						pos := pStart + 8 + i*8
						if pos+8 > box.end {
							break
						}
						n := binary.BigEndian.Uint32(data[pos : pos+4])
						d := binary.BigEndian.Uint32(data[pos+4 : pos+8])
						if n > bestCount && d > 0 {
							bestCount = n
							bestDelta = d
						}
					}
					if bestDelta > 0 {
						delta = bestDelta
					}
				}
			}
		}
		walk(trak.payloadStart(), trak.end)
		if !isVideo || timescale == 0 || delta == 0 {
			continue
		}
		fps := float64(timescale) / float64(delta)
		if fps < 10 || fps > 120 {
			continue
		}
		g := gcdUint32(timescale, delta)
		return fmt.Sprintf("%d/%d", timescale/g, delta/g)
	}
	return "30/1"
}

func gcdUint32(a, b uint32) uint32 {
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return 1
	}
	return a
}

func sanitizeVVCToken(token string) string {
	cleaned := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, token)
	if cleaned == "" {
		return "vvc"
	}
	if len(cleaned) > 64 {
		cleaned = cleaned[:64]
	}
	return cleaned
}

func (srv *webAppServer) prepareVVCAsset(ctx context.Context, ffmpegPath, streamToken, upstreamURL string, decryptionKey []byte) (*vvcPreparedAsset, error) {
	mgr := srv.vvc
	if mgr == nil {
		return nil, errors.New("VVC 转码管理器未初始化")
	}

	for {
		mgr.mu.Lock()
		if asset := mgr.prepared[streamToken]; asset != nil {
			mgr.mu.Unlock()
			return asset, nil
		}
		if pending := mgr.pending[streamToken]; pending != nil {
			mgr.mu.Unlock()
			select {
			case <-pending.done:
				if pending.err != nil && ctx.Err() == nil && (errors.Is(pending.err, context.Canceled) || errors.Is(pending.err, context.DeadlineExceeded)) {
					continue
				}
				return pending.asset, pending.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		call := &vvcPrepareCall{done: make(chan struct{})}
		mgr.pending[streamToken] = call
		mgr.mu.Unlock()

		asset, err := srv.buildVVCAsset(ctx, ffmpegPath, streamToken, upstreamURL, decryptionKey)
		mgr.mu.Lock()
		delete(mgr.pending, streamToken)
		if err == nil && asset != nil {
			mgr.prepared[streamToken] = asset
		}
		call.asset, call.err = asset, err
		close(call.done)
		mgr.mu.Unlock()
		return asset, err
	}
}

func (srv *webAppServer) buildVVCAsset(ctx context.Context, ffmpegPath, streamToken, upstreamURL string, decryptionKey []byte) (*vvcPreparedAsset, error) {
	workDir := filepath.Join(srv.vvc.rootDir, sanitizeVVCToken(streamToken))
	_ = os.RemoveAll(workDir)
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return nil, fmt.Errorf("创建 VVC 临时目录失败: %w", err)
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = os.RemoveAll(workDir)
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := srv.streamClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取 VVC 源流失败: %w", err)
	}
	rawSource, readErr := io.ReadAll(io.LimitReader(resp.Body, vvcMaxSourceBytes+1))
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("读取 VVC 源流失败: %w", readErr)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || len(rawSource) == 0 {
		return nil, fmt.Errorf("VVC 源流响应异常: HTTP %d", resp.StatusCode)
	}
	if len(rawSource) > vvcMaxSourceBytes {
		return nil, errors.New("VVC 单集体积超出转码上限")
	}

	patched, wasPatched := patchByteVC2MP4(rawSource)
	if !wasPatched {
		patched = rawSource
	}
	patchedPath := filepath.Join(workDir, "source.vvc1.mp4")
	if err := os.WriteFile(patchedPath, patched, 0600); err != nil {
		return nil, err
	}
	frameRate := extractMP4VideoFrameRate(rawSource)

	keyArgs := []string{}
	if len(decryptionKey) == 16 {
		keyArgs = append(keyArgs, "-decryption_key", hex.EncodeToString(decryptionKey))
	}

	rawVideoPath := filepath.Join(workDir, "video.raw")
	videoArgs := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, keyArgs...)
	videoArgs = append(videoArgs, "-i", patchedPath, "-map", "0:v:0", "-c:v", "copy", "-f", "vvc", rawVideoPath)
	if err := runFFmpegSimple(ctx, ffmpegPath, videoArgs); err != nil {
		return nil, fmt.Errorf("提取 VVC 视频裸流失败: %w", err)
	}

	rawVideoBytes, err := os.ReadFile(rawVideoPath)
	_ = os.Remove(rawVideoPath)
	if err != nil {
		return nil, err
	}
	annexB, err := vvcLengthPrefixedToAnnexB(rawVideoBytes)
	if err != nil {
		return nil, err
	}
	videoPath := filepath.Join(workDir, "video.vvc")
	if err := os.WriteFile(videoPath, annexB, 0600); err != nil {
		return nil, err
	}

	audioPath := filepath.Join(workDir, "audio.aac")
	audioArgs := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, keyArgs...)
	audioArgs = append(audioArgs, "-i", patchedPath, "-map", "0:a:0?", "-c:a", "copy", "-f", "adts", audioPath)
	audioErr := runFFmpegSimple(ctx, ffmpegPath, audioArgs)
	hasAudio := false
	if audioErr == nil {
		if info, statErr := os.Stat(audioPath); statErr == nil && info.Size() > 0 {
			hasAudio = true
		}
	}
	_ = os.Remove(patchedPath)

	cleanupOnErr = false
	return &vvcPreparedAsset{
		dir:       workDir,
		videoPath: videoPath,
		audioPath: audioPath,
		hasAudio:  hasAudio,
		frameRate: frameRate,
	}, nil
}

func runFFmpegSimple(ctx context.Context, ffmpegPath string, args []string) error {
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.WaitDelay = 3 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func buildVVCTranscodeArgs(asset *vvcPreparedAsset, startRaw string) []string {
	args := []string{
		"-hide_banner",
		"-v", "error",
		"-nostdin",
		"-framerate", asset.frameRate,
		"-f", "vvc",
		"-i", asset.videoPath,
	}
	if asset.hasAudio {
		args = append(args, "-i", asset.audioPath)
	}
	if startSec, sErr := strconv.ParseFloat(startRaw, 64); sErr == nil && !math.IsNaN(startSec) && !math.IsInf(startSec, 0) && startSec > 0.5 && startSec < 86400 {
		args = append(args, "-ss", fmt.Sprintf("%.2f", startSec))
	}
	args = append(args, "-map", "0:v:0")
	if asset.hasAudio {
		args = append(args, "-map", "1:a:0", "-c:a", "aac", "-b:a", "128k")
	}
	args = append(args,
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-crf", "24",
		"-profile:v", "high",
		"-level:v", "4.1",
		"-pix_fmt", "yuv420p",
		"-g", "48",
		"-sc_threshold", "0",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4",
		"pipe:1",
	)
	return args
}

func (srv *webAppServer) serveVVCTranscode(writer http.ResponseWriter, request *http.Request, streamToken, upstreamURL string, decryptionKey []byte, startRaw string) {
	ffmpeg := findFFmpegBinary()
	if ffmpeg == "" && srv.transcodeExec == nil {
		http.Error(writer, "当前环境未安装支持 VVC 的 FFmpeg，无法进行实时兼容转码", http.StatusNotImplemented)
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

	asset, err := srv.prepareVVCAsset(txCtx, ffmpeg, streamToken, upstreamURL, decryptionKey)
	if err != nil {
		if txCtx.Err() != nil {
			http.Error(writer, "转码请求已取消", http.StatusServiceUnavailable)
			return
		}
		if srv.diary != nil {
			srv.diary.add("[VVC转码] 预处理失败：" + err.Error())
		}
		http.Error(writer, "VVC 预处理失败", http.StatusBadGateway)
		return
	}

	writer.Header().Set("Content-Type", "video/mp4")
	writer.Header().Set("Cache-Control", "no-store")
	tw := &trackingResponseWriter{ResponseWriter: writer}
	args := buildVVCTranscodeArgs(asset, startRaw)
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
				srv.diary.add("[VVC转码] FFmpeg 转码失败：" + msg)
			}
			if !tw.wroteHeader {
				writer.Header().Del("Content-Type")
				http.Error(writer, "VVC 实时兼容转码失败", http.StatusBadGateway)
			}
		} else if !tw.wroteHeader {
			writer.Header().Del("Content-Type")
			http.Error(writer, "转码请求已取消", http.StatusServiceUnavailable)
		}
	}
}
