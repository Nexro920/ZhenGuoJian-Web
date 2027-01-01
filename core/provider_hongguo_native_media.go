package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// resolveHongguoAppMedia 取某集的 App 直链（优先 V5 签名，按组合矩阵与官方兜底通道降级）。
func (downloader *Downloader) resolveHongguoAppMedia(ctx context.Context, videoID string) (providerMedia, error) {
	if !hongguoNumericID.MatchString(videoID) {
		return providerMedia{}, errors.New("红果视频 ID 无效")
	}
	if cached, hit := hongguoMediaCacheGet(videoID); hit {
		return cached, nil
	}
	model, modelErr := downloader.hongguoPlaybackModel(ctx, videoID)
	if modelErr == nil {
		if media, err := downloader.hongguoMediaFromModel(ctx, model); err == nil {
			hongguoMediaCachePut(videoID, media)
			return media, nil
		} else {
			modelErr = err
		}
	}
	hongguoMediaCacheDrop(videoID)
	return providerMedia{}, fmt.Errorf("红果取流失败：%w", modelErr)
}

// hongguoMediaFromModel 从 video_model 选流；缺直链时依次跟随 fallback_api 与官方 fplay 通道。
func (downloader *Downloader) hongguoMediaFromModel(ctx context.Context, model map[string]any) (providerMedia, error) {
	if len(model) == 0 {
		return providerMedia{}, errors.New("红果未返回片源模型")
	}
	if media, err := selectHongguoAppMedia(model); err == nil {
		return media, nil
	} else if media, ok := downloader.hongguoFallbackMedia(ctx, model); ok {
		return media, nil
	} else if media, ok := downloader.hongguoFplayMedia(ctx, model, hongguoModelVideoID(model)); ok {
		return media, nil
	} else {
		return providerMedia{}, err
	}
}

func hongguoModelVideoID(model map[string]any) string {
	if value := mapString(model, "video_id", "vid", "videoId"); hongguoNumericID.MatchString(value) {
		return value
	}
	for _, row := range anyList(model["video_list"]) {
		variant, _ := row.(map[string]any)
		if value := mapString(variant, "video_id", "vid", "videoId"); hongguoNumericID.MatchString(value) {
			return value
		}
	}
	return ""
}

// hongguoSignedPlaybackModel 走旧签名路径取 video_model（保留兜底）。
func (downloader *Downloader) hongguoSignedPlaybackModel(ctx context.Context, videoID string) (map[string]any, error) {
	payload := map[string]any{
		"biz_param": map[string]any{
			"detail_page_version":       0,
			"device_level":              3,
			"disable_digg_stat":         false,
			"need_all_video_definition": true,
			"need_mp4_align":            false,
			"use_os_player":             false,
			"use_server_dns":            false,
			"video_platform":            1024,
		},
		"mixed_video_id_map": map[string]any{"1004": []string{videoID}},
	}
	extra := url.Values{
		"host_abi":                {"arm64-v8a"},
		"dragon_device_type":      {"phone"},
		"pv_player":               {"73532"},
		"compliance_status":       {"0"},
		"need_personal_recommend": {"1"},
		"player_so_load":          {"1"},
		"is_android_pad_screen":   {"0"},
	}
	result, err := downloader.hongguoAppRequest(ctx, http.MethodPost, "/novel/player/multi_video_model/v1/", extra, payload)
	if err != nil {
		return nil, err
	}
	entry := nestedMap(nestedMap(result, "data"), videoID)
	model := hongguoVideoModel(entry["video_model"])
	if len(model) == 0 {
		return nil, errors.New("红果 App 未返回该集播放信息")
	}
	return model, nil
}

// hongguoVideoModel 把 video_model（可能是 JSON 字符串、Base64 字符串或对象）转成 map。
func hongguoVideoModel(value any) map[string]any {
	switch typed := value.(type) {
	case string:
		raw := strings.TrimSpace(typed)
		if raw == "" {
			return map[string]any{}
		}
		if !strings.HasPrefix(raw, "{") {
			if decoded, err := decodeHongguoBase64(raw); err == nil && len(decoded) > 0 {
				raw = string(decoded)
			}
		}
		var parsed map[string]any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&parsed) != nil {
			return map[string]any{}
		}
		return parsed
	case map[string]any:
		return typed
	}
	return map[string]any{}
}

// hongguoFallbackMedia 跟随 fallback_api 二次取片源（仅允许 fqnovel.com / snssdk.com 防 SSRF）。
func (downloader *Downloader) hongguoFallbackMedia(ctx context.Context, model map[string]any) (providerMedia, bool) {
	address := hongguoFallbackAddress(model["fallback_api"])
	if address == "" {
		return providerMedia{}, false
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || (!strings.HasSuffix(parsed.Hostname(), "fqnovel.com") && !strings.HasSuffix(parsed.Hostname(), "snssdk.com")) {
		return providerMedia{}, false
	}
	text, err := downloader.fetchProviderText(ctx, address, hongguoBaseURL+"/")
	if err != nil {
		return providerMedia{}, false
	}
	var outer map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&outer) != nil {
		return providerMedia{}, false
	}
	info := nestedMap(outer, "video_info", "data")
	if len(info) == 0 {
		return providerMedia{}, false
	}
	if media, err := selectHongguoAppMedia(info); err == nil {
		return media, true
	}
	return providerMedia{}, false
}

func hongguoFallbackAddress(value any) string {
	switch typed := value.(type) {
	case string:
		var parsed map[string]any
		decoder := json.NewDecoder(strings.NewReader(typed))
		if decoder.Decode(&parsed) == nil {
			if address, ok := parsed["fallback_api"].(string); ok {
				return address
			}
		}
		return typed
	case []any:
		if len(typed) == 0 {
			return ""
		}
		address, _ := typed[0].(string)
		return address
	case map[string]any:
		address, _ := typed["fallback_api"].(string)
		return address
	}
	return ""
}

func selectHongguoAppMedia(model map[string]any) (providerMedia, error) {
	variants := anyList(model["video_list"])
	if rows, ok := model["video_list"].(map[string]any); ok && len(variants) == 0 {
		keys := make([]string, 0, len(rows))
		for key := range rows {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			variants = append(variants, rows[key])
		}
	}
	duration, _ := strconv.ParseFloat(mapString(model, "video_duration", "duration"), 64)
	var keyErr error
	type scoredMedia struct {
		media providerMedia
		score int
	}
	var choices []scoredMedia
	var vvcChoices []scoredMedia
	for _, row := range variants {
		variant, _ := row.(map[string]any)
		meta := nestedMap(variant, "video_meta")
		codec := strings.ToLower(mapString(meta, "codec_type"))
		isVVC := codec == "bytevc2" || codec == "vvc" || codec == "vvc1" ||
			strings.Contains(strings.ToLower(mapString(variant, "gear_des_key")), "bytevc2")
		addresses := hongguoMediaAddresses(variant)
		if len(addresses) == 0 {
			continue
		}
		media := providerMedia{Referer: "https://novel.snssdk.com/", Duration: time.Duration(duration * float64(time.Second))}
		encryption := nestedMap(variant, "encrypt_info")
		spade := mapString(encryption, "spade_a")
		if spade != "" || encryption["encrypt"] == true || mapString(encryption, "encryption_method") == "cenc-aes-ctr" {
			var err error
			media.CENCKey, err = hongguoContentKey(spade)
			if err != nil {
				keyErr = err
				continue
			}
		}
		height, _ := strconv.Atoi(mapString(meta, "vheight"))
		if definition, err := strconv.Atoi(hongguoQualityNumber.FindString(mapString(meta, "definition"))); err == nil && definition > 0 {
			height = definition
		} else if width, _ := strconv.Atoi(mapString(meta, "vwidth")); width > 0 && (height == 0 || width < height) {
			height = width
		}
		media.Quality = height
		switch {
		case isVVC:
			media.Codec = "vvc"
		case codec == "h264" || codec == "avc1" || codec == "avc3":
			media.Codec = "h264"
		case codec == "bytevc1" || codec == "hevc" || codec == "h265" || codec == "hvc1" || codec == "hev1":
			media.Codec = "hevc"
		}
		quality := height * 10
		if codec == "h264" || codec == "avc1" {
			quality++
		}
		for _, address := range addresses {
			media.URL = address
			if isVVC {
				vvcChoices = append(vvcChoices, scoredMedia{media: media, score: quality})
			} else {
				choices = append(choices, scoredMedia{media: media, score: quality})
			}
		}
	}
	if len(choices) > 0 {
		sort.SliceStable(choices, func(i, j int) bool { return choices[i].score > choices[j].score })
		selected := choices[0].media
		for _, choice := range choices {
			selected.Variants = append(selected.Variants, choice.media)
		}
		return selected, nil
	}
	if len(vvcChoices) > 0 {
		sort.SliceStable(vvcChoices, func(i, j int) bool { return vvcChoices[i].score > vvcChoices[j].score })
		selected := vvcChoices[0].media
		// 仅返回 VVC 编码时优先选择 <= 720p 的档位以降低实时转码耗时。
		for _, choice := range vvcChoices {
			if choice.media.Quality > 0 && choice.media.Quality <= 720 {
				selected = choice.media
				break
			}
		}
		for _, choice := range vvcChoices {
			selected.Variants = append(selected.Variants, choice.media)
		}
		return selected, nil
	}
	if keyErr != nil {
		return providerMedia{}, fmt.Errorf("红果 App 媒体密钥不可用: %w", keyErr)
	}
	return providerMedia{}, errors.New("红果 App 未返回兼容的媒体，已跳过不支持的编码")
}

func hongguoMediaAddresses(info map[string]any) []string {
	var addresses []string
	seen := map[string]bool{}
	var add func(any)
	add = func(value any) {
		switch value := value.(type) {
		case string:
			address := strings.TrimSpace(value)
			if len(address) > 8192 {
				return
			}
			if !isProviderHTTPMediaURL(address) {
				decoded, err := decodeHongguoBase64(address)
				if err != nil {
					return
				}
				address = strings.TrimSpace(string(decoded))
			}
			if isProviderHTTPMediaURL(address) && !seen[address] {
				seen[address] = true
				addresses = append(addresses, address)
			}
		case []any:
			for _, item := range value {
				add(item)
			}
		}
	}
	for _, key := range []string{"main_url", "backup_url", "backup_url_1", "backup_url_2", "backup_urls", "url_list"} {
		add(info[key])
	}
	return addresses
}
