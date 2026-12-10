//go:build windows

package webchat

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"win7harness/internal/core"
	"win7harness/internal/plugin"
)

type marketFixture struct {
	mu    sync.Mutex
	index []byte
	sig   []byte
	pkg   []byte
	priv  ed25519.PrivateKey
	pub   ed25519.PublicKey
	srv   *httptest.Server
}

func buildPackage(t *testing.T, id, version string, priv ed25519.PrivateKey) []byte {
	t.Helper()
	manifest := fmt.Sprintf(`{"schema_version":1,"id":%q,"name":"Demo","version":%q,"description":"demo","author":"tester","api_version":1,"min_app_version":"3.7.0","permissions":["process.exec"],"mcp":{"command":"node"}}`, id, version)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		plugin.ManifestFile: manifest,
		"server.js":         "console.log('ok')",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if priv != nil {
		sum := sha256.Sum256([]byte(manifest))
		sig := ed25519.Sign(priv, []byte(manifest))
		body := fmt.Sprintf(`{"schema_version":1,"algo":"ed25519","manifest_sha256":%q,"pubkey":%q,"signature":%q}`,
			hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
			base64.StdEncoding.EncodeToString(sig))
		w, err := zw.Create(plugin.SignatureFile)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newMarketFixture(t *testing.T) *marketFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &marketFixture{priv: priv, pub: pub}
	mux := http.NewServeMux()
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = w.Write(f.index)
	})
	mux.HandleFunc("/index.sig.json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = w.Write(f.sig)
	})
	mux.HandleFunc("/pkg.zip", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = w.Write(f.pkg)
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *marketFixture) publish(t *testing.T, id, version string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	pkg := buildPackage(t, id, version, f.priv)
	sum := sha256.Sum256(pkg)
	f.pkg = pkg
	f.index = []byte(fmt.Sprintf(`{"schema_version":1,"generated_at":"2026-12-10T00:00:00Z","entries":[{
      "id":%q,"name":"Demo","version":%q,"description":"demo","author":"tester",
      "author_pubkey":%q,"url":%q,"sha256":%q,"size":%d,
      "permissions":["process.exec"],"min_app_version":"3.7.0","api_version":1,"tags":["demo"]}]}`,
		id, version, base64.StdEncoding.EncodeToString(f.pub), f.srv.URL+"/pkg.zip",
		hex.EncodeToString(sum[:]), len(pkg)))
	sig := ed25519.Sign(f.priv, f.index)
	f.sig = []byte(fmt.Sprintf(`{"schema_version":1,"algo":"ed25519","key_id":"test-2026","signature":%q}`,
		base64.StdEncoding.EncodeToString(sig)))
}

func newMarketBackend(t *testing.T, f *marketFixture) *Backend {
	t.Helper()
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	cfg := &core.Config{
		Version:        core.Version,
		PluginIndexURL: f.srv.URL + "/index.json",
		PluginIndexKeys: []core.PluginIndexKey{{
			KeyID:  "test-2026",
			Pubkey: base64.StdEncoding.EncodeToString(f.pub),
		}},
	}
	b := &Backend{cfg: cfg, runtimes: map[string]*sessionRuntime{}, marketClient: f.srv.Client()}
	return b
}

func TestPluginMarketNotConfiguredDoesNotFetch(t *testing.T) {
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	b := &Backend{cfg: &core.Config{Version: core.Version}, runtimes: map[string]*sessionRuntime{}}
	view, err := b.pluginMarket()
	if err != nil {
		t.Fatal(err)
	}
	if view["configured"].(bool) {
		t.Fatal("未配置索引时不应标记 configured")
	}
	if n := len(view["entries"].([]map[string]interface{})); n != 0 {
		t.Fatalf("未配置时不应有市场条目：%d", n)
	}
}

func TestPluginMarketInstallAndUpdate(t *testing.T) {
	f := newMarketFixture(t)
	f.publish(t, "demo-plugin", "1.0.0")
	b := newMarketBackend(t, f)

	view, err := b.pluginMarket()
	if err != nil {
		t.Fatal(err)
	}
	entries := view["entries"].([]map[string]interface{})
	if len(entries) != 1 || entries[0]["id"] != "demo-plugin" {
		t.Fatalf("市场条目错误：%+v", entries)
	}

	if _, err := b.installPluginFromMarket("demo-plugin"); err != nil {
		t.Fatalf("市场安装失败：%v", err)
	}
	rec, ok := plugin.Find(b.cfg, "demo-plugin")
	if !ok || rec.Version != "1.0.0" || rec.Enabled {
		t.Fatalf("安装记录不对：%+v", rec)
	}
	if rec.Source != "registry" || !rec.Verified {
		t.Fatalf("应记录 registry 且已验签：%+v", rec)
	}

	f.publish(t, "demo-plugin", "1.1.0")
	view, err = b.pluginMarket()
	if err != nil {
		t.Fatal(err)
	}
	updates := view["updates"].([]map[string]interface{})
	if len(updates) != 1 || updates[0]["latest"] != "1.1.0" {
		t.Fatalf("应检测到更新：%+v", updates)
	}

	if _, err := b.installPluginFromMarket("demo-plugin"); err != nil {
		t.Fatalf("市场升级失败：%v", err)
	}
	rec, _ = plugin.Find(b.cfg, "demo-plugin")
	if rec.Version != "1.1.0" || rec.Previous != "1.0.0" {
		t.Fatalf("升级后记录不对：%+v", rec)
	}

	if _, err := b.rollbackPlugin("demo-plugin"); err != nil {
		t.Fatalf("回滚失败：%v", err)
	}
	rec, _ = plugin.Find(b.cfg, "demo-plugin")
	if rec.Version != "1.0.0" || rec.Previous != "1.1.0" {
		t.Fatalf("回滚后记录不对：%+v", rec)
	}
}

func TestPluginInstallMarketRejectsIncompatible(t *testing.T) {
	f := newMarketFixture(t)
	f.publish(t, "demo-plugin", "1.0.0")
	f.mu.Lock()
	f.index = bytes.Replace(f.index, []byte(`"min_app_version":"3.7.0"`), []byte(`"min_app_version":"99.0.0"`), 1)
	sig := ed25519.Sign(f.priv, f.index)
	f.sig = []byte(fmt.Sprintf(`{"schema_version":1,"algo":"ed25519","key_id":"test-2026","signature":%q}`,
		base64.StdEncoding.EncodeToString(sig)))
	f.mu.Unlock()

	b := newMarketBackend(t, f)
	_, err := b.installPluginFromMarket("demo-plugin")
	if err == nil || !strings.Contains(err.Error(), "更高版本") {
		t.Fatalf("不兼容条目应拒绝：%v", err)
	}
}

func TestPluginSetIndexValidatesHTTPS(t *testing.T) {
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	b := &Backend{cfg: &core.Config{Version: core.Version}, runtimes: map[string]*sessionRuntime{}}
	if _, err := b.pluginSetIndex("http://example.com/index.json", "", ""); err == nil {
		t.Fatal("http 索引地址应拒绝")
	}
	res, err := b.pluginSetIndex("https://example.com/index.json", "", "")
	if err != nil {
		t.Fatalf("https 应接受：%v", err)
	}
	if res["index_url"] != "https://example.com/index.json" || b.cfg.PluginIndexURL == "" {
		t.Fatalf("索引地址未保存：%+v", b.cfg.PluginIndexURL)
	}
}

func TestPluginMarketShowsRecentError(t *testing.T) {
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	b := &Backend{cfg: &core.Config{Version: core.Version}, runtimes: map[string]*sessionRuntime{}}
	b.recordPluginError("demo-plugin", &plugin.Error{Stage: plugin.StageVerify, PluginID: "demo-plugin", Err: fmt.Errorf("签名不匹配 token=abc123")})
	view, err := b.pluginMarket()
	if err != nil {
		t.Fatal(err)
	}
	errs := view["plugin_errors"].(map[string]pluginErrInfo)
	e, ok := errs["demo-plugin"]
	if !ok || e.Stage != "verify" || e.At == "" {
		t.Fatalf("应记录最近错误：%+v", errs)
	}
	if strings.Contains(e.Message, "abc123") {
		t.Fatalf("错误信息应脱敏：%s", e.Message)
	}
}

func TestPluginMarketUnreachableIndexReportsError(t *testing.T) {
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	b := &Backend{cfg: &core.Config{
		Version:        core.Version,
		PluginIndexURL: "https://127.0.0.1:1/index.json",
	}, runtimes: map[string]*sessionRuntime{}}
	view, err := b.pluginMarket()
	if err != nil {
		t.Fatalf("索引不可达不应让页面失败：%v", err)
	}
	if view["error"] == nil || view["error"] == "" {
		t.Fatalf("应把错误交给 UI 展示：%+v", view)
	}
}

func TestPluginErrorRedactedInView(t *testing.T) {
	t.Setenv("WIN7HARNESS_HOME", t.TempDir())
	b := &Backend{cfg: &core.Config{Version: core.Version}, runtimes: map[string]*sessionRuntime{}}
	b.recordPluginError("p", fmt.Errorf("download failed: https://x/y.zip?token=SECRET"))
	info, ok := b.pluginError("p")
	if !ok || strings.Contains(info.Message, "SECRET") {
		t.Fatalf("视图错误应脱敏：%+v", info)
	}
}

func TestBackendPluginErrsFieldInitialised(t *testing.T) {
	b := &Backend{cfg: &core.Config{Version: core.Version}, runtimes: map[string]*sessionRuntime{}}
	b.recordPluginError("", nil) // nil 不应 panic
	if b.pluginErrs != nil {
		t.Fatal("nil 错误不应写入记录")
	}
	_ = os.Getenv("WIN7HARNESS_HOME")
	_, _ = json.Marshal(b.pluginView())
}
