package main

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildSimpleVideoMP4ForSignature(codec string, width, height uint16, extendedMoov bool) []byte {
	ftyp := mp4MakeBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	var sampleEntry [78]byte
	binary.BigEndian.PutUint16(sampleEntry[24:26], width)
	binary.BigEndian.PutUint16(sampleEntry[26:28], height)
	entryBox := mp4MakeBox(codec, sampleEntry[:])
	var stsdCount [4]byte
	binary.BigEndian.PutUint32(stsdCount[:], 1)
	stsd := mp4MakeFullBox("stsd", 0, 0, stsdCount[:], entryBox)
	stbl := mp4MakeBox("stbl", stsd)
	minf := mp4MakeBox("minf", stbl)
	mdia := mp4MakeBox("mdia", minf)
	trak := mp4MakeBox("trak", mdia)

	var moov []byte
	if extendedMoov {
		total := uint64(16 + len(trak))
		moov = make([]byte, 16, total)
		binary.BigEndian.PutUint32(moov[0:4], 1)
		copy(moov[4:8], "moov")
		binary.BigEndian.PutUint64(moov[8:16], total)
		moov = append(moov, trak...)
	} else {
		moov = mp4MakeBox("moov", trak)
	}
	return append(ftyp, moov...)
}

func TestInspectMP4SignatureStandardExtendedAndInvalid(t *testing.T) {
	dir := t.TempDir()

	pStd := filepath.Join(dir, "std.mp4")
	if err := os.WriteFile(pStd, buildSimpleVideoMP4ForSignature("avc1", 1080, 1920, false), 0600); err != nil {
		t.Fatalf("write std.mp4: %v", err)
	}
	sig, err := inspectMP4Signature(pStd)
	if err != nil || sig.codec != "avc1" || sig.width != 1080 || sig.height != 1920 {
		t.Fatalf("unexpected std signature: sig=%+v err=%v", sig, err)
	}

	pExt := filepath.Join(dir, "ext.mp4")
	if err := os.WriteFile(pExt, buildSimpleVideoMP4ForSignature("hvc1", 720, 1280, true), 0600); err != nil {
		t.Fatalf("write ext.mp4: %v", err)
	}
	sigExt, err := inspectMP4Signature(pExt)
	if err != nil || sigExt.codec != "hvc1" || sigExt.width != 720 || sigExt.height != 1280 {
		t.Fatalf("unexpected extended-moov signature: sig=%+v err=%v", sigExt, err)
	}

	pBad := filepath.Join(dir, "bad.mp4")
	if err := os.WriteFile(pBad, []byte("not an mp4"), 0600); err != nil {
		t.Fatalf("write bad.mp4: %v", err)
	}
	if _, err := inspectMP4Signature(pBad); err == nil {
		t.Fatalf("expected error for invalid mp4")
	}
}

func TestSanitizeAttachmentNameAndMergeValidation(t *testing.T) {
	if got := sanitizeAttachmentName("   "); got != "短剧" {
		t.Fatalf("expected fallback 短剧, got %q", got)
	}
	if got := sanitizeAttachmentName(`a<b>c:d"e/f\g|h?i*j`); got != "a_b_c_d_e_f_g_h_i_j" {
		t.Fatalf("unexpected sanitized name: %q", got)
	}
	longTitle := strings.Repeat("剧", 80)
	if got := []rune(sanitizeAttachmentName(longTitle)); len(got) != 60 {
		t.Fatalf("expected rune truncation to 60, got %d", len(got))
	}

	dir := t.TempDir()
	// Fewer than 2 episodes must fail.
	if _, _, err := mergeEpisodesToTempMP4(context.Background(), dir, []mergeInputEpisode{{episode: 1}}); err == nil {
		t.Fatalf("expected error for <2 merge items")
	}

	// Mismatched resolutions must fail before invoking FFmpeg.
	ep1 := filepath.Join(dir, "ep1.mp4")
	ep2 := filepath.Join(dir, "ep2.mp4")
	_ = os.WriteFile(ep1, buildSimpleVideoMP4ForSignature("avc1", 1080, 1920, false), 0600)
	_ = os.WriteFile(ep2, buildSimpleVideoMP4ForSignature("avc1", 720, 1280, false), 0600)
	if _, _, err := mergeEpisodesToTempMP4(context.Background(), dir, []mergeInputEpisode{
		{episode: 2, title: "测试", path: ep2},
		{episode: 1, title: "测试", path: ep1},
	}); err == nil || !strings.Contains(err.Error(), "分辨率或编码") {
		t.Fatalf("expected resolution mismatch error, got %v", err)
	}
}
