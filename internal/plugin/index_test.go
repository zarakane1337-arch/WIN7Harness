package plugin

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testIndexEntry(id, version string) string {
	return fmt.Sprintf(`{
      "id": %q,
      "name": "Demo %s",
      "version": %q,
      "description": "demo entry",
      "author": "tester",
      "url": "https://example.com/%s-%s.zip",
      "sha256": "%s",
      "size": 1024,
      "permissions": ["process.exec"],
      "min_app_version": "3.7.0",
      "api_version": 1,
      "tags": ["demo"]
    }`, id, id, version, id, version, strings.Repeat("a", 64))
}

func testIndexJSON(entries ...string) string {
	if len(entries) == 0 {
		entries = []string{testIndexEntry("demo-plugin", "1.2.0")}
	}
	return `{"schema_version":1,"generated_at":"2026-12-09T00:00:00Z","entries":[` +
		strings.Join(entries, ",") + `]}`
}

type signedServer struct {
	*httptest.Server
	keyID string
	priv  ed25519.PrivateKey
	idx   string
	etag  string
	reqs  atomic.Int32
	// mode: normal | notmodified | fail | slow | nosig | badsig
	mode atomic.Value
}

func newSignedServer(t *testing.T, index string) (*signedServer, map[string][]byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &signedServer{keyID: "test-2026", priv: priv, idx: index, etag: `"v1"`}
	s.mode.Store("normal")
	mux := http.NewServeMux()
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, r *http.Request) {
		s.reqs.Add(1)
		switch s.mode.Load().(string) {
		case "fail":
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		case "slow":
			time.Sleep(200 * time.Millisecond)
		}
		if r.Header.Get("If-None-Match") == s.etag && s.mode.Load().(string) != "fail" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", s.etag)
		_, _ = w.Write([]byte(s.idx))
	})
	mux.HandleFunc("/index.sig.json", func(w http.ResponseWriter, r *http.Request) {
		switch s.mode.Load().(string) {
		case "nosig":
			http.NotFound(w, r)
			return
		case "badsig":
			_, _ = w.Write([]byte(`{"schema_version":1,"algo":"ed25519","key_id":"` + s.keyID + `","signature":"` +
				base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + `"}`))
			return
		}
		sig := ed25519.Sign(s.priv, []byte(s.idx))
		raw := fmt.Sprintf(`{"schema_version":1,"algo":"ed25519","key_id":%q,"signature":%q}`,
			s.keyID, base64.StdEncoding.EncodeToString(sig))
		_, _ = w.Write([]byte(raw))
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s, map[string][]byte{s.keyID: pub}
}

func fetchOpts(t *testing.T, s *signedServer, keys map[string][]byte) IndexFetchOptions {
	t.Helper()
	return IndexFetchOptions{
		URL: s.URL + "/index.json", Client: s.Client(), Timeout: 2 * time.Second,
		AllowHTTP: true, Keys: keys, CacheDir: t.TempDir(),
	}
}

func TestFetchIndexCachesAndReuses304(t *testing.T) {
	idx := testIndexJSON(testIndexEntry("demo-plugin", "1.2.0"))
	s, keys := newSignedServer(t, idx)
	opts := fetchOpts(t, s, keys)

	res, err := FetchIndex(context.Background(), opts)
	if err != nil {
		t.Fatalf("首次拉取: %v", err)
	}
	if res.Cached || res.Stale || res.Unsigned {
		t.Fatalf("首次拉取状态不对：%+v", res)
	}
	if len(res.Index.Entries) != 1 || res.Index.Entries[0].ID != "demo-plugin" {
		t.Fatalf("条目解析错误：%+v", res.Index.Entries)
	}
	for _, name := range []string{IndexFileName, IndexSigFileName, IndexMetaFileName} {
		if _, err := os.Stat(filepath.Join(opts.CacheDir, name)); err != nil {
			t.Fatalf("缺少缓存文件 %s：%v", name, err)
		}
	}

	before := s.reqs.Load()
	res2, err := FetchIndex(context.Background(), opts)
	if err != nil {
		t.Fatalf("二次拉取: %v", err)
	}
	if !res2.Cached || res2.Stale {
		t.Fatalf("304 应复用缓存：%+v", res2)
	}
	if s.reqs.Load() != before+1 {
		t.Fatalf("第二次应只发一次条件请求")
	}
}

func TestFetchIndexOfflineFallsBackToCache(t *testing.T) {
	idx := testIndexJSON()
	s, keys := newSignedServer(t, idx)
	opts := fetchOpts(t, s, keys)
	if _, err := FetchIndex(context.Background(), opts); err != nil {
		t.Fatalf("首次拉取: %v", err)
	}
	s.mode.Store("fail")
	res, err := FetchIndex(context.Background(), opts)
	if err != nil {
		t.Fatalf("失败时应回退缓存：%v", err)
	}
	if !res.Cached || !res.Stale || len(res.Index.Entries) != 1 {
		t.Fatalf("离线回退结果不对：%+v", res)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("离线回退应有警告")
	}
}

func TestFetchIndexTimeoutWithoutCacheFails(t *testing.T) {
	s, keys := newSignedServer(t, testIndexJSON())
	s.mode.Store("slow")
	opts := fetchOpts(t, s, keys)
	opts.Timeout = 20 * time.Millisecond
	_, err := FetchIndex(context.Background(), opts)
	if err == nil {
		t.Fatal("无缓存时超时应报错")
	}
	if !errors.Is(err, &Error{Stage: StageDownload}) {
		t.Fatalf("应为下载阶段错误：%v", err)
	}
}

func TestFetchIndexRejectsBadSignature(t *testing.T) {
	s, keys := newSignedServer(t, testIndexJSON())
	opts := fetchOpts(t, s, keys)
	s.mode.Store("badsig")
	_, err := FetchIndex(context.Background(), opts)
	if err == nil {
		t.Fatal("验签失败应拒绝")
	}
	if !errors.Is(err, &Error{Stage: StageVerify}) {
		t.Fatalf("应为校验阶段错误：%v", err)
	}
}

func TestFetchIndexUnknownKeyRejected(t *testing.T) {
	s, _ := newSignedServer(t, testIndexJSON())
	opts := fetchOpts(t, s, map[string][]byte{})
	_, err := FetchIndex(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "key_id") {
		t.Fatalf("未知 key_id 应拒绝：%v", err)
	}
}

func TestFetchIndexDevModeAllowsUnsigned(t *testing.T) {
	s, keys := newSignedServer(t, testIndexJSON())
	opts := fetchOpts(t, s, keys)
	opts.AllowUnsigned = true
	s.mode.Store("nosig")
	res, err := FetchIndex(context.Background(), opts)
	if err != nil {
		t.Fatalf("开发模式应放行：%v", err)
	}
	if !res.Unsigned {
		t.Fatal("应标记未验证来源")
	}
}

func TestParseIndexSkipsBadEntries(t *testing.T) {
	bad := strings.Replace(testIndexEntry("bad-hash", "1.0.0"), strings.Repeat("a", 64), "zz", 1)
	good := testIndexEntry("good-plugin", "2.0.0")
	idx, warnings, err := ParseIndex([]byte(testIndexJSON(bad, good)))
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	if len(idx.Entries) != 1 || idx.Entries[0].ID != "good-plugin" {
		t.Fatalf("应只保留合法条目：%+v", idx.Entries)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bad-hash") {
		t.Fatalf("应记录跳过原因：%v", warnings)
	}
}

func TestParseIndexWarnsUnknownTopField(t *testing.T) {
	raw := strings.Replace(testIndexJSON(), `"schema_version":1`, `"schema_version":1,"future":"x"`, 1)
	idx, warnings, err := ParseIndex([]byte(raw))
	if err != nil {
		t.Fatalf("未知顶层字段不应致命：%v", err)
	}
	if len(idx.Entries) != 1 || len(warnings) == 0 {
		t.Fatalf("应保留条目并告警：%v", warnings)
	}
}

func TestSelectEntryHighestSatisfyingVersion(t *testing.T) {
	idx := &Index{Entries: []IndexEntry{
		{ID: "p", Version: "1.0.0"},
		{ID: "p", Version: "1.4.0"},
		{ID: "p", Version: "2.0.0"},
	}}
	e, ok := SelectEntry(idx, "p", "^1.0.0")
	if !ok || e.Version != "1.4.0" {
		t.Fatalf("应选满足约束的最高版本：%+v", e)
	}
	e, ok = SelectEntry(idx, "p", "")
	if !ok || e.Version != "2.0.0" {
		t.Fatalf("无约束应选最高版本：%+v", e)
	}
	if _, ok := SelectEntry(idx, "missing", ""); ok {
		t.Fatal("不存在的 ID 不应返回条目")
	}
}

func TestVerifyIndexSignatureTampered(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	body := []byte(testIndexJSON())
	sig := ed25519.Sign(priv, body)
	is := &IndexSignature{SchemaVersion: 1, Algo: "ed25519", KeyID: "k",
		Signature: base64.StdEncoding.EncodeToString(sig)}
	if err := VerifyIndexSignature(body, is, map[string][]byte{"k": pub}); err != nil {
		t.Fatalf("合法签名应通过：%v", err)
	}
	tampered := append([]byte(nil), body...)
	tampered[10] ^= 0xff
	if err := VerifyIndexSignature(tampered, is, map[string][]byte{"k": pub}); err == nil {
		t.Fatal("被篡改的索引应拒绝")
	}
}

func TestIndexMetaDropsQueryToken(t *testing.T) {
	idx := testIndexJSON()
	s, keys := newSignedServer(t, idx)
	opts := fetchOpts(t, s, keys)
	opts.URL = s.URL + "/index.json?token=secret123"
	if _, err := FetchIndex(context.Background(), opts); err != nil {
		t.Fatalf("拉取: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(opts.CacheDir, IndexMetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret123") {
		t.Fatalf("meta.json 不应包含 query token：%s", raw)
	}
	var meta map[string]interface{}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
}
