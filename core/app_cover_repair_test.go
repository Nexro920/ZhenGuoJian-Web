package core

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestCoverNeedsPreemptiveRepair(t *testing.T) {
	now := time.Unix(1798780000, 0)
	cases := []struct {
		name   string
		source string
		url    string
		want   bool
	}{
		{"empty", sourceHuangguoAI, "", true},
		{"dead_drleao_host", sourceHuangguoAI, "https://pic.drleao.cn/upload_01/a.jpg?auth_key=1999999999-0-0-abc", true},
		{"expired_auth_key", sourceHuangguoAI, "https://pic.efzstic.cn/upload_01/a.jpg?auth_key=1798779000-0-0-abc", true},
		{"fresh_auth_key", sourceHuangguoAI, "https://pic.efzstic.cn/upload_01/a.jpg?auth_key=1798783600-0-0-abc", false},
		{"expired_x_expires", sourceHongguo, "https://p3-reading-sign.fqnovelpic.com/novel-pic/a~tplv.heic?x-expires=1798779000", true},
		{"fresh_x_expires", sourceHongguo, "https://p3-reading-sign.fqnovelpic.com/novel-pic/a~tplv.heic?x-expires=1798783600", false},
		{"normal_static_cover", sourceHuangju, "https://video.huangju.net/posters/a.jpg", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coverNeedsPreemptiveRepair(tc.source, tc.url, now); got != tc.want {
				t.Fatalf("coverNeedsPreemptiveRepair(%q, %q) = %v, want %v", tc.source, tc.url, got, tc.want)
			}
		})
	}
}

func TestHuangguoAICoverRefererAndPreemptiveRepair(t *testing.T) {
	var encoded bytes.Buffer
	picture := image.NewRGBA(image.Rect(0, 0, 2, 2))
	picture.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	freshCoverURL := "https://pic.efzstic.cn/upload_01/repaired.png?auth_key=1999999999-0-0-ok"
	var sawDeadHost bool
	var sawFreshHost bool
	var sawReferer string

	engine := sourceFixtureEngine(t, func(request *http.Request) (*http.Response, error) {
		switch {
		case strings.EqualFold(request.URL.Hostname(), "pic.drleao.cn"):
			sawDeadHost = true
			return sourceFixtureResponse(request, 502, "dead host"), nil
		case strings.HasSuffix(request.URL.Path, "/api/edge/request"):
			body := `{"status":1,"data":{"id":42,"title":"测试短剧","cover":"` + freshCoverURL + `","episodes":[]}}`
			return sourceFixtureResponse(request, 200, body), nil
		case request.URL.String() == freshCoverURL:
			sawFreshHost = true
			sawReferer = request.Header.Get("Referer")
			return sourceFixtureResponse(request, 200, encoded.String()), nil
		default:
			return sourceFixtureResponse(request, 404, "unexpected: "+request.URL.String()), nil
		}
	})
	engine.downloader.cfg.HuangguoAIURL = "https://fixture.huangguoai.test"

	drama := nativeDrama{
		ID:     "huangguoai:42",
		Source: sourceHuangguoAI,
		Cover:  "https://pic.drleao.cn/upload_01/stale.jpg?auth_key=1700000000-0-0-old",
	}
	path, err := engine.covers.load(context.Background(), drama, false)
	if err != nil {
		t.Fatalf("covers.load failed: %v", err)
	}
	if sawDeadHost {
		t.Fatal("preemptive repair should skip dialing dead pic.drleao.cn host")
	}
	if !sawFreshHost {
		t.Fatal("expected cover download from repaired URL")
	}
	if sawReferer != "https://huangguoai.com/" {
		t.Fatalf("huangguoai cover referer = %q, want https://huangguoai.com/", sawReferer)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, encoded.Bytes()) {
		t.Fatalf("cached cover mismatch: err=%v len=%d", err, len(got))
	}
}
