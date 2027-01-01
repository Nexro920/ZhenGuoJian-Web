package main

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func makeTestMP4Box(boxType string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func TestPatchByteVC2MP4OnlyPatchesMoov(t *testing.T) {
	moovPayload := []byte("xxxxbvc2yyyybvcCzzzz")
	mdatPayload := []byte("keep-bvc2-in-mdat-bvcC")
	src := append(makeTestMP4Box("ftyp", []byte("isom")), makeTestMP4Box("moov", moovPayload)...)
	src = append(src, makeTestMP4Box("mdat", mdatPayload)...)

	patched, ok := patchByteVC2MP4(src)
	if !ok {
		t.Fatal("expected patchByteVC2MP4 to patch bvc2/bvcC")
	}
	if !bytes.Contains(patched, []byte("xxxxvvc1yyyyvvcCzzzz")) {
		t.Fatalf("moov was not patched properly")
	}
	if !bytes.Contains(patched, mdatPayload) {
		t.Fatalf("mdat must remain untouched")
	}
	if !bytes.Contains(src, []byte("bvc2")) {
		t.Fatalf("source slice should not be mutated in place")
	}
}

func TestVVCLengthPrefixedToAnnexB(t *testing.T) {
	nal1 := []byte{0x01, 0x02, 0x03}
	nal2 := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	var raw bytes.Buffer
	for _, nal := range [][]byte{nal1, nal2} {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(nal)))
		raw.Write(lenBuf[:])
		raw.Write(nal)
	}
	got, err := vvcLengthPrefixedToAnnexB(raw.Bytes())
	if err != nil {
		t.Fatalf("vvcLengthPrefixedToAnnexB failed: %v", err)
	}
	want := []byte{0, 0, 0, 1, 0x01, 0x02, 0x03, 0, 0, 0, 1, 0xaa, 0xbb, 0xcc, 0xdd}
	if !bytes.Equal(got, want) {
		t.Fatalf("annex-b mismatch:\ngot:  %x\nwant: %x", got, want)
	}
	// Already Annex-B passthrough
	pass, err := vvcLengthPrefixedToAnnexB(want)
	if err != nil || !bytes.Equal(pass, want) {
		t.Fatalf("expected Annex-B passthrough, err=%v", err)
	}
	// Truncated input error
	if _, err := vvcLengthPrefixedToAnnexB([]byte{0, 0, 0, 10, 1, 2}); err == nil {
		t.Fatal("expected error for truncated NALU")
	}
}

func TestExtractMP4VideoFrameRate(t *testing.T) {
	// mdhd v0: version/flags(4) + creation(4) + mod(4) + timescale(4) + duration(4)
	mdhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhd[12:16], 90000)
	// hdlr: version/flags(4) + pre_defined(4) + handler_type("vide")
	hdlr := make([]byte, 12)
	copy(hdlr[8:12], "vide")
	// stts: version/flags(4) + entry_count(4) + [sample_count(4), sample_delta(4)]
	stts := make([]byte, 16)
	binary.BigEndian.PutUint32(stts[4:8], 1)
	binary.BigEndian.PutUint32(stts[8:12], 1500)
	binary.BigEndian.PutUint32(stts[12:16], 3600) // 90000 / 3600 = 25 fps

	stbl := makeTestMP4Box("stbl", makeTestMP4Box("stts", stts))
	minf := makeTestMP4Box("minf", stbl)
	mdia := makeTestMP4Box("mdia", append(append(makeTestMP4Box("mdhd", mdhd), makeTestMP4Box("hdlr", hdlr)...), minf...))
	trak := makeTestMP4Box("trak", mdia)
	mp4 := makeTestMP4Box("moov", trak)

	if fps := extractMP4VideoFrameRate(mp4); fps != "25/1" {
		t.Fatalf("expected 25/1, got %q", fps)
	}
}

func TestBuildVVCTranscodeArgs(t *testing.T) {
	asset := &vvcPreparedAsset{
		videoPath: "/tmp/video.vvc",
		audioPath: "/tmp/audio.aac",
		hasAudio:  true,
		frameRate: "25/1",
	}
	args := strings.Join(buildVVCTranscodeArgs(asset, "12.5"), " ")
	for _, want := range []string{"-framerate 25/1", "-f vvc", "-i /tmp/video.vvc", "-i /tmp/audio.aac", "-ss 12.50", "-c:v libx264", "-map 1:a:0"} {
		if !strings.Contains(args, want) {
			t.Fatalf("expected %q in args: %s", want, args)
		}
	}
}

func TestCENCSTSDPatchesByteVC2ToVVC1(t *testing.T) {
	frma := makeTestMP4Box("frma", []byte("bvc2"))
	tencBody := make([]byte, 24)
	tencBody[6] = 1 // isProtected
	tencBody[7] = 8 // perSampleIVSize
	schi := makeTestMP4Box("schi", makeTestMP4Box("tenc", tencBody))
	sinf := makeTestMP4Box("sinf", append(frma, schi...))
	bvcC := makeTestMP4Box("bvcC", []byte{1, 2, 3, 4})

	encvPayload := append(make([]byte, 78), append(bvcC, sinf...)...)
	encv := makeTestMP4Box("encv", encvPayload)
	stsdPayload := make([]byte, 8)
	binary.BigEndian.PutUint32(stsdPayload[4:8], 1)
	stsdPayload = append(stsdPayload, encv...)
	stsdBytes := makeTestMP4Box("stsd", stsdPayload)

	boxes := parseMP4Boxes(stsdBytes, 0, len(stsdBytes))
	cfg, found := parseAndUnwrapSTSD(stsdBytes, boxes[0])
	if !found || !cfg.isProtected || cfg.perSampleIVSize != 8 {
		t.Fatalf("unexpected cenc track config: %+v found=%v", cfg, found)
	}
	if !bytes.Contains(stsdBytes, []byte("vvc1")) || !bytes.Contains(stsdBytes, []byte("vvcC")) {
		t.Fatalf("expected encv/bvc2 and bvcC to be patched to vvc1/vvcC")
	}
}
