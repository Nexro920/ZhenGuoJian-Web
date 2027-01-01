package core

import "testing"

func hongguoVVCVariant(codec, definition, height, width string) map[string]any {
	return map[string]any{
		"main_url": "https://cdn.example.test/" + height + ".mp4",
		"video_meta": map[string]any{
			"codec_type": codec,
			"vheight":    height,
			"vwidth":     width,
			"definition": definition,
		},
		"gear_des_key": "0:MP4|2:" + codec + "|4:" + definition,
	}
}

func TestHongguoAppMediaSelectsByteVC2FallbackAsVVC(t *testing.T) {
	model := map[string]any{
		"video_duration": 60,
		"video_list": []any{
			hongguoVVCVariant("bytevc2", "1080p", "1080", "1920"),
			hongguoVVCVariant("bytevc2", "720p", "720", "1280"),
			hongguoVVCVariant("bytevc2", "360p", "360", "640"),
		},
	}
	media, err := selectHongguoAppMedia(model)
	if err != nil {
		t.Fatalf("expected bytevc2 to be selected as VVC fallback, got %v", err)
	}
	if media.Codec != "vvc" {
		t.Fatalf("expected Codec=vvc, got %q", media.Codec)
	}
	if media.Quality != 720 {
		t.Fatalf("expected <=720p VVC default selection, got %d", media.Quality)
	}
	if len(media.Variants) != 3 {
		t.Fatalf("expected 3 VVC variants, got %d", len(media.Variants))
	}
	for _, variant := range media.Variants {
		if variant.Codec != "vvc" {
			t.Fatalf("expected every VVC variant to have Codec=vvc, got %q", variant.Codec)
		}
	}
}

func TestHongguoAppMediaPrefersNativeCodecOverByteVC2(t *testing.T) {
	model := map[string]any{
		"video_duration": 60,
		"video_list": []any{
			hongguoVVCVariant("bytevc2", "1080p", "1080", "1920"),
			hongguoVVCVariant("bytevc1", "720p", "720", "1280"),
		},
	}
	media, err := selectHongguoAppMedia(model)
	if err != nil {
		t.Fatalf("selectHongguoAppMedia failed: %v", err)
	}
	if media.Codec != "hevc" || media.Quality != 720 {
		t.Fatalf("expected bytevc1 720p to win over bytevc2 1080p, got codec=%q quality=%d", media.Codec, media.Quality)
	}
}
