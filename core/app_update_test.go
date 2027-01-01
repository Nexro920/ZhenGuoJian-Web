package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func withUpdateServer(t *testing.T, handler http.HandlerFunc) *nativeEngine {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	previous := nativeUpdateServer
	nativeUpdateServer = server.URL
	t.Cleanup(func() { nativeUpdateServer = previous })
	engine, err := newNativeEngine(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestNativeCheckUpdate(t *testing.T) {
	latest := `{"version":"1.0.2+102","url":"https://github.com/Nexro920/ZhenGuoJian-Web/releases/tag/v1.0.2-102"}`
	engine := withUpdateServer(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/v1/latest" || request.URL.RawQuery != "" {
			http.Error(writer, "invalid", http.StatusBadRequest)
			return
		}
		writer.Write([]byte(latest))
	})

	update, err := engine.checkUpdate(context.Background(), "1.0.1+101")
	if err != nil || !update.Available || update.Version != "1.0.2+102" {
		t.Fatalf("update = %+v, err = %v", update, err)
	}
	if update, err = engine.checkUpdate(context.Background(), "1.0.2+102"); err != nil || update.Available {
		t.Fatalf("same build update = %+v, err = %v", update, err)
	}
	// 同构建号但语义版本更高时也应提示更新
	latest = `{"version":"1.0.3+102","url":"https://github.com/Nexro920/ZhenGuoJian-Web"}`
	if update, err = engine.checkUpdate(context.Background(), "1.0.2+102"); err != nil || !update.Available || update.Version != "1.0.3+102" {
		t.Fatalf("higher semver same build = %+v, err = %v", update, err)
	}
	latest = `{"version":"9.0.0+900","url":"https://example.test/app.apk"}`
	if update, err = engine.checkUpdate(context.Background(), "1.0.1+101"); err != nil || update.Available {
		t.Fatalf("foreign url update = %+v, err = %v", update, err)
	}
	latest = `{"version":"9.0.0+900","url":"https://github.com/Nexro920/ZhenGuoJian-Web-fake"}`
	if update, err = engine.checkUpdate(context.Background(), "1.0.1+101"); err != nil || update.Available {
		t.Fatalf("lookalike repo url update = %+v, err = %v", update, err)
	}
	latest = `{}`
	if update, err = engine.checkUpdate(context.Background(), "1.0.1+101"); err != nil || update.Available {
		t.Fatalf("empty update = %+v, err = %v", update, err)
	}
	if _, err = engine.checkUpdate(context.Background(), "1.0.1"); err == nil {
		t.Fatal("version without build number was accepted")
	}
}

func TestNativeCheckUpdateFromGitHubVersion(t *testing.T) {
	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "<html>bad gateway</html>", http.StatusBadGateway)
	}))
	t.Cleanup(badMirror.Close)

	remoteVersion := "1.0.14+114\n"
	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(remoteVersion))
	}))
	t.Cleanup(goodMirror.Close)

	prevServer := nativeUpdateServer
	prevURLs := nativeGitHubVersionURLs
	nativeUpdateServer = ""
	nativeGitHubVersionURLs = []string{badMirror.URL, goodMirror.URL}
	t.Cleanup(func() {
		nativeUpdateServer = prevServer
		nativeGitHubVersionURLs = prevURLs
	})

	engine, err := newNativeEngine(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	update, err := engine.checkUpdate(context.Background(), "1.0.13+113")
	if err != nil || !update.Available || update.Version != "1.0.14+114" || update.URL != nativeRepoURL {
		t.Fatalf("expected github version update, got %+v err=%v", update, err)
	}
	update, err = engine.checkUpdate(context.Background(), "1.0.14+114")
	if err != nil || update.Available {
		t.Fatalf("expected no update on same version, got %+v err=%v", update, err)
	}
	update, err = engine.checkUpdate(context.Background(), "1.0.15+115")
	if err != nil || update.Available {
		t.Fatalf("expected no update on newer local version, got %+v err=%v", update, err)
	}
}

func TestNativeCheckUpdateGitHubConcurrentRace(t *testing.T) {
	slowMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte("1.0.15+115\n"))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slowMirror.Close)

	fastMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("1.0.15+115\n"))
	}))
	t.Cleanup(fastMirror.Close)

	prevServer := nativeUpdateServer
	prevURLs := nativeGitHubVersionURLs
	nativeUpdateServer = ""
	nativeGitHubVersionURLs = []string{slowMirror.URL, fastMirror.URL}
	t.Cleanup(func() {
		nativeUpdateServer = prevServer
		nativeGitHubVersionURLs = prevURLs
	})

	engine, err := newNativeEngine(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	update, err := engine.checkUpdate(context.Background(), "1.0.14+114")
	elapsed := time.Since(start)
	if err != nil || !update.Available || update.Version != "1.0.15+115" {
		t.Fatalf("expected fast race winner, got %+v err=%v", update, err)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("expected concurrent race to finish before slow mirror (2s), took %v", elapsed)
	}
}

func TestNativeUpdateServerUnset(t *testing.T) {
	previous := nativeUpdateServer
	prevURLs := nativeGitHubVersionURLs
	nativeUpdateServer = ""
	nativeGitHubVersionURLs = nil
	defer func() {
		nativeUpdateServer = previous
		nativeGitHubVersionURLs = prevURLs
	}()
	engine, err := newNativeEngine(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if update, err := engine.checkUpdate(context.Background(), "1.0.1+101"); err != nil || update.Available {
		t.Fatalf("update = %+v, err = %v", update, err)
	}
	if err := engine.reportUsage(context.Background(), "1.0.1+101"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(engine.directory, "install-id")); !os.IsNotExist(err) {
		t.Fatalf("install id created without update server: %v", err)
	}
}

func TestNativeReportUsage(t *testing.T) {
	var payloads []map[string]string
	engine := withUpdateServer(t, func(writer http.ResponseWriter, request *http.Request) {
		var payload map[string]string
		if request.Method != http.MethodPost || request.URL.Path != "/v1/ping" || json.NewDecoder(request.Body).Decode(&payload) != nil {
			http.Error(writer, "invalid", http.StatusBadRequest)
			return
		}
		payloads = append(payloads, payload)
		writer.WriteHeader(http.StatusNoContent)
	})

	for range 2 {
		if err := engine.reportUsage(context.Background(), "1.0.1+101"); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.reportUsage(context.Background(), "1.0.1"); err == nil {
		t.Fatal("version without build number was accepted")
	}

	if len(payloads) != 2 {
		t.Fatalf("payloads = %d", len(payloads))
	}
	first := payloads[0]
	if !nativeInstallIDPattern.MatchString(first["id"]) || first["version"] != "1.0.1+101" || first["platform"] != runtime.GOOS || first["build"] != "hongguojian" && first["build"] != "zhenguojian" {
		t.Fatalf("payload = %+v", first)
	}
	if payloads[1]["id"] != first["id"] {
		t.Fatalf("install id changed: %q -> %q", first["id"], payloads[1]["id"])
	}
}

func TestNativeUpdateServerFallback(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unavailable", http.StatusBadGateway)
	}))
	t.Cleanup(down.Close)
	pings := 0
	engine := withUpdateServer(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/ping" {
			pings++
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		writer.Write([]byte(`{"version":"1.0.2+102","url":"https://github.com/Nexro920/ZhenGuoJian-Web/releases/tag/v1.0.2-102"}`))
	})
	nativeUpdateServer = down.URL + "/ , " + nativeUpdateServer

	if update, err := engine.checkUpdate(context.Background(), "1.0.1+101"); err != nil || !update.Available {
		t.Fatalf("update = %+v, err = %v", update, err)
	}
	if err := engine.reportUsage(context.Background(), "1.0.1+101"); err != nil || pings != 1 {
		t.Fatalf("pings = %d, err = %v", pings, err)
	}
}
