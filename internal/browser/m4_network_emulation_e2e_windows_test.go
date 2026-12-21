//go:build windows

package browser

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pwcore "win7harness/internal/browser/core"
	"win7harness/internal/browser/page"
	wcore "win7harness/internal/core"
)

// m4NetworkSWJS 与 cmd/browsersite 的 handleServiceWorker 保持一致：
// 对查询含 swprobe=1 的请求由 SW 直接应答并带 x-served-by: sw 标记，其余路径透传。
const m4NetworkSWJS = `// browsersite fixture service worker
self.addEventListener('install', function () { self.skipWaiting(); });
self.addEventListener('activate', function (e) { e.waitUntil(self.clients.claim()); });
self.addEventListener('fetch', function (event) {
  var url = new URL(event.request.url);
  if (url.searchParams.get('swprobe') === '1') {
    event.respondWith(new Response('served-by-sw', { headers: { 'x-served-by': 'sw' } }));
    return;
  }
  /* 其余路径透传，仅用于验证注册与 bypass */
});
`

// networkFixture 启动内联 fixture 服务器（静态页来自 testdata/browsersite，
// /sw.js 内联复制带 swprobe 标记应答的脚本，不依赖 cmd/browsersite 进程）。
func networkFixture(t *testing.T) *httptest.Server {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "browsersite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "sw.html")); err != nil {
		t.Fatalf("fixture 目录缺失：%v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, m4NetworkSWJS)
	})
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "只支持 GET/HEAD", http.StatusMethodNotAllowed)
			return
		}
		name := path.Clean("/" + r.URL.Path)
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(name, "/"))))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(name, ".html") {
			data = []byte(strings.ReplaceAll(string(data), "{{ALT_ORIGIN}}", ""))
		}
		ct := mime.TypeByExtension(path.Ext(name))
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestM4NetworkFixture 不依赖浏览器：验证内联 fixture 的 /sw.js 含 swprobe 标记应答、
// 页面静态资源可访问，这样真机用例 SKIP 时 fixture 逻辑仍有确定证据。
func TestM4NetworkFixture(t *testing.T) {
	srv := networkFixture(t)
	for _, path := range []string{"/sw.js", "/sw.html", "/longpoll.html", "/form.html"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("GET %s status=%d len=%d", path, resp.StatusCode, len(body))
		}
		if path == "/sw.js" {
			text := string(body)
			if !strings.Contains(text, "swprobe") || !strings.Contains(text, `'x-served-by': 'sw'`) {
				t.Fatalf("/sw.js 缺少 swprobe 标记应答：%s", text)
			}
		}
	}
}

// networkNewIsolatedContext 在独立隔离 Context 中构造 NetworkEmulator 测试入口，
// 并注册"先清理仿真状态/unregister、再关闭 Context、最后关 Manager"的清理序（LIFO）。
func networkNewIsolatedContext(t *testing.T, ctx context.Context, mode string) (*page.Engine, pwcore.Context, pwcore.NetworkEmulator) {
	t.Helper()
	m := e2eManager(t)
	cfg := e2eConfig()
	cfg.Mode = mode
	eng, err := m.CoreEngine(ctx, cfg)
	if err != nil {
		t.Fatalf("CoreEngine: %v", err)
	}
	raw, err := eng.NewContext(ctx, pwcore.ContextOptions{Isolated: true})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close(context.Background()) })
	ne, ok := raw.(pwcore.NetworkEmulator)
	if !ok {
		t.Fatalf("Context 未实现 core.NetworkEmulator：%T", raw)
	}
	return eng, raw, ne
}

// networkWaitEval 有界轮询页面表达式直到结果等于 want，返回最后一次结果。
func networkWaitEval(t *testing.T, ctx context.Context, p *page.Page, expr, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got string
	for {
		if err := p.EvalJS(ctx, expr, &got); err == nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s == %q 超时（%s），实际 %q", expr, want, timeout, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// networkFetchProbe 在页面发起一次带时间戳的 fetch，返回响应头 x-served-by（缺失为空串）。
func networkFetchProbe(t *testing.T, ctx context.Context, p *page.Page, url string) string {
	t.Helper()
	js := `fetch(` + jsStringLiteral(url) + `, { cache: 'no-store' }).then(function (r) {
  return r.headers.get('x-served-by') || 'none';
}).catch(function (e) { return 'error:' + String(e); })`
	var got string
	if err := p.EvalJS(ctx, js, &got); err != nil {
		t.Fatalf("fetch 探针执行失败：%v", err)
	}
	return got
}

// jsStringLiteral 生成 JS 单引号字符串字面量（测试 URL 只含 ASCII，转义引号/反斜杠足够）。
func jsStringLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// networkFetchTiming 是页面内计时 fetch 的结果。
type networkFetchTiming struct {
	OK    bool    `json:"ok"`
	MS    float64 `json:"ms"`
	Len   int     `json:"len"`
	Error string  `json:"error"`
}

// networkMeasureFetch 在页面发起一次带缓存破坏参数的 fetch 并计时（ms）。
func networkMeasureFetch(t *testing.T, ctx context.Context, p *page.Page) networkFetchTiming {
	t.Helper()
	js := `(function () {
  var t0 = performance.now();
  var url = '/form.html?probe=' + Date.now() + '-' + Math.random();
  return fetch(url, { cache: 'no-store' }).then(function (r) {
    return r.text().then(function (b) {
      return { ok: r.ok, ms: performance.now() - t0, len: b.length };
    });
  }).catch(function (e) {
    return { ok: false, ms: performance.now() - t0, error: String(e) };
  });
})()`
	var out networkFetchTiming
	evalCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := p.EvalJS(evalCtx, js, &out); err != nil {
		t.Fatalf("计时 fetch 执行失败：%v", err)
	}
	return out
}

// TestServiceWorkerControlE2E 是 SPEC-054 AC-1 真机验收：
// 注册 SW → bypass true 绕过 SW（无 x-served-by: sw）→ bypass false 恢复（有标记）→
// UnregisterServiceWorkers 后有界轮询 getRegistrations() 为空 → reload 后不再被旧 SW 控制。
func TestServiceWorkerControlE2E(t *testing.T) {
	srv := networkFixture(t)
	requireChromium109(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	_, cRaw, ne := networkNewIsolatedContext(t, ctx, "interactive")

	// SW 用例结束 unregister 清理（m4-plan §7：防 SW 缓存污染其他 E2E）。
	origin := srv.URL
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = ne.UnregisterServiceWorkers(cleanCtx, origin)
	})

	cp, err := cRaw.NewPage(ctx, pwcore.PageOptions{})
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	p, ok := cp.(*page.Page)
	if !ok {
		t.Fatalf("NewPage 未返回 *page.Page：%T", cp)
	}
	if err := p.Goto(ctx, srv.URL+"/sw.html", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("Goto sw.html: %v", err)
	}

	// 1) 注册 SW：点击 #sw-register，等待 window.__swState=='ok'。
	if err := p.Locator("#sw-register").Click(ctx, pwcore.ActionOptions{}); err != nil {
		t.Fatalf("点击 #sw-register: %v", err)
	}
	networkWaitEval(t, ctx, p, "String(window.__swState)", "ok", 12*time.Second)

	// 重载页面让当前客户端被新注册的 SW 控制，再确认 controller 非空。
	if err := p.Goto(ctx, srv.URL+"/sw.html", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("重载 sw.html: %v", err)
	}
	networkWaitEval(t, ctx, p, "navigator.serviceWorker.controller ? 'yes' : 'no'", "yes", 12*time.Second)

	// 基线：SW 命中 swprobe=1，响应带 x-served-by: sw。
	if got := networkFetchProbe(t, ctx, p, srv.URL+"/form.html?swprobe=1&t="+time.Now().Format("150405.000")); got != "sw" {
		t.Fatalf("注册后 swprobe 请求应被 SW 应答（x-served-by=sw），实际 %q", got)
	}

	// 2) bypass=true：请求绕过 SW，直达网络（无 x-served-by 标记）。
	if err := ne.SetServiceWorkerBypass(ctx, true); err != nil {
		t.Fatalf("SetServiceWorkerBypass(true): %v", err)
	}
	if got := networkFetchProbe(t, ctx, p, srv.URL+"/form.html?swprobe=1&bypass=1&t="+time.Now().Format("150405.000")); got != "none" {
		t.Fatalf("bypass=true 后应绕过 SW（无 x-served-by），实际 %q", got)
	}

	// 3) bypass=false：恢复 SW 拦截，标记重新出现。
	if err := ne.SetServiceWorkerBypass(ctx, false); err != nil {
		t.Fatalf("SetServiceWorkerBypass(false): %v", err)
	}
	if got := networkFetchProbe(t, ctx, p, srv.URL+"/form.html?swprobe=1&bypass=0&t="+time.Now().Format("150405.000")); got != "sw" {
		t.Fatalf("bypass=false 后应恢复 SW 应答（x-served-by=sw），实际 %q", got)
	}

	// 4) unregister：CDP 异步生效，有界轮询 ≤5s 直到 getRegistrations() 为空。
	if err := ne.UnregisterServiceWorkers(ctx, origin); err != nil {
		t.Fatalf("UnregisterServiceWorkers: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	count := -1
	for {
		if err := p.EvalJS(ctx, "navigator.serviceWorker.getRegistrations().then(function (rs) { return rs.length; })", &count); err != nil {
			t.Fatalf("读取 getRegistrations 失败：%v", err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unregister 后 5 秒内 getRegistrations 未清空：count=%d", count)
		}
		time.Sleep(300 * time.Millisecond)
	}

	// 5) reload 后旧 SW 不再控制页面：controller 为 null 且 swprobe 请求不再带 SW 标记。
	if err := p.Goto(ctx, srv.URL+"/sw.html", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("unregister 后重载 sw.html: %v", err)
	}
	networkWaitEval(t, ctx, p, "document.readyState", "complete", 10*time.Second)
	if got := evalValue[string](t, p, "navigator.serviceWorker.controller === null ? 'null' : 'controlled'"); got != "null" {
		t.Fatalf("unregister 并 reload 后 controller 应为 null，实际 %q", got)
	}
	if got := networkFetchProbe(t, ctx, p, srv.URL+"/form.html?swprobe=1&after=1&t="+time.Now().Format("150405.000")); got != "none" {
		t.Fatalf("unregister 后请求不应再被旧 SW 拦截（期望无标记），实际 %q", got)
	}
}

// TestEmulationOfflineAndThrottleE2E 是 SPEC-054 AC-2 真机验收：
// offline 下 longpoll 请求失败且 #longpoll-status 停止推进；slow-3G 单请求耗时落在
// [350ms, 5000ms] 区间（下界≈latency 400ms、上界留余量）；自定义 latency 生效；
// 恢复 neutral 后行为正常。
func TestEmulationOfflineAndThrottleE2E(t *testing.T) {
	srv := networkFixture(t)
	requireChromium109(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	_, cRaw, ne := networkNewIsolatedContext(t, ctx, "interactive")

	// 限速用例 cleanup 一律恢复 neutral（m4-plan §7）。
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = ne.EmulateNetwork(cleanCtx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral})
	})

	cp, err := cRaw.NewPage(ctx, pwcore.PageOptions{})
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	p := cp.(*page.Page)
	if err := p.Goto(ctx, srv.URL+"/longpoll.html", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("Goto longpoll.html: %v", err)
	}

	// 基线：longpoll 的 #longpoll-status 会推进（onload 更新为 poll N）。
	waitStatusChange := func(prev, why string) string {
		deadline := time.Now().Add(6 * time.Second)
		var cur string
		for {
			if err := p.EvalJS(ctx, "document.getElementById('longpoll-status').textContent", &cur); err != nil {
				t.Fatalf("读取 #longpoll-status 失败：%v", err)
			}
			if cur != prev {
				return cur
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s：#longpoll-status 6 秒内未推进（停留在 %q）", why, cur)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	before := evalValue[string](t, p, "document.getElementById('longpoll-status').textContent")
	advanced := waitStatusChange(before, "neutral 基线")
	if !strings.HasPrefix(advanced, "poll ") {
		t.Fatalf("基线 #longpoll-status 应为 poll N，实际 %q", advanced)
	}

	// 1) offline：请求失败，且 #longpoll-status 停止推进（可观察）。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetOffline}); err != nil {
		t.Fatalf("EmulateNetwork(offline): %v", err)
	}
	var fetchOutcome string
	if err := p.EvalJS(ctx, `fetch('/form.html?offline=' + Date.now(), { cache: 'no-store' }).then(function () { return 'ok'; }).catch(function () { return 'failed'; })`, &fetchOutcome); err != nil {
		t.Fatalf("offline fetch 探针执行失败：%v", err)
	}
	if fetchOutcome != "failed" {
		t.Fatalf("offline 下 fetch 应失败，实际 %q", fetchOutcome)
	}
	// 等在途请求失败后取基准状态，再观察 1.2 秒（约 4 个 300ms 轮询周期）不推进。
	time.Sleep(600 * time.Millisecond)
	stoppedAt := evalValue[string](t, p, "document.getElementById('longpoll-status').textContent")
	time.Sleep(1200 * time.Millisecond)
	still := evalValue[string](t, p, "document.getElementById('longpoll-status').textContent")
	if still != stoppedAt {
		t.Fatalf("offline 下 #longpoll-status 应停止推进：%q -> %q", stoppedAt, still)
	}

	// 2) 恢复 neutral：longpoll 状态重新推进，fetch 正常。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral}); err != nil {
		t.Fatalf("EmulateNetwork(neutral): %v", err)
	}
	if resumed := waitStatusChange(stoppedAt, "恢复 neutral 后"); !strings.HasPrefix(resumed, "poll ") {
		t.Fatalf("恢复 neutral 后 #longpoll-status 应重新推进，实际 %q", resumed)
	}
	if err := p.EvalJS(ctx, `fetch('/form.html?neutral=' + Date.now(), { cache: 'no-store' }).then(function (r) { return r.ok ? 'ok' : 'bad'; }).catch(function () { return 'failed'; })`, &fetchOutcome); err != nil || fetchOutcome != "ok" {
		t.Fatalf("恢复 neutral 后 fetch 应正常：outcome=%q err=%v", fetchOutcome, err)
	}

	// 3) slow-3G：单请求耗时落在 [350ms, 5000ms]（下界≈latency 400ms）。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetSlow3G}); err != nil {
		t.Fatalf("EmulateNetwork(slow-3G): %v", err)
	}
	slow := networkMeasureFetch(t, ctx, p)
	t.Logf("slow-3G fetch: ok=%v ms=%.0f len=%d err=%q", slow.OK, slow.MS, slow.Len, slow.Error)
	if !slow.OK {
		t.Fatalf("slow-3G 下 fetch 应成功：%+v", slow)
	}
	if slow.MS < 350 || slow.MS > 5000 {
		t.Fatalf("slow-3G 单请求耗时 %.0fms 不在 [350, 5000]ms 区间（latency 预设 400ms）", slow.MS)
	}

	// 4) 自定义 latency：700ms 生效（下界≈700ms 留 100ms 容差）。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Latency: 700, DownloadThroughput: 1 << 20, UploadThroughput: 1 << 20}); err != nil {
		t.Fatalf("EmulateNetwork(自定义): %v", err)
	}
	custom := networkMeasureFetch(t, ctx, p)
	t.Logf("自定义 latency fetch: ok=%v ms=%.0f len=%d err=%q", custom.OK, custom.MS, custom.Len, custom.Error)
	if !custom.OK {
		t.Fatalf("自定义 latency 下 fetch 应成功：%+v", custom)
	}
	if custom.MS < 600 || custom.MS > 5000 {
		t.Fatalf("自定义 latency=700ms 单请求耗时 %.0fms 不在 [600, 5000]ms 区间", custom.MS)
	}

	// 5) 恢复 neutral：请求恢复快速（<500ms），行为正常。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral}); err != nil {
		t.Fatalf("EmulateNetwork(neutral) 收尾: %v", err)
	}
	neutral := networkMeasureFetch(t, ctx, p)
	t.Logf("neutral fetch: ok=%v ms=%.0f len=%d err=%q", neutral.OK, neutral.MS, neutral.Len, neutral.Error)
	if !neutral.OK {
		t.Fatalf("恢复 neutral 后 fetch 应成功：%+v", neutral)
	}
	if neutral.MS >= 500 {
		t.Fatalf("恢复 neutral 后 fetch 应恢复快速（<500ms），实际 %.0fms", neutral.MS)
	}
}

// TestEmulationReadOnlyE2E 是 SPEC-054 AC-3 真机验收：动态切只读后，
// unregister / bypass(true) / 离线限速均返回 read_only 并写审计；neutral 与 bypass(false) 恢复语义放行。
func TestEmulationReadOnlyE2E(t *testing.T) {
	srv := networkFixture(t)
	requireChromium109(t)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	eng, cRaw, ne := networkNewIsolatedContext(t, ctx, "interactive")
	t.Cleanup(func() { eng.SetGuardPolicy(func() (string, bool, []string) { return "interactive", false, nil }) })

	origin := srv.URL
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = ne.EmulateNetwork(cleanCtx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral})
		_ = ne.SetServiceWorkerBypass(cleanCtx, false)
		_ = ne.UnregisterServiceWorkers(cleanCtx, origin)
	})

	cp, err := cRaw.NewPage(ctx, pwcore.PageOptions{})
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	p := cp.(*page.Page)
	if err := p.Goto(ctx, origin+"/form.html", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("Goto form.html: %v", err)
	}

	countAudit := func(substrs ...string) int {
		n := 0
		for _, line := range wcore.RecentLogs() {
			ok := true
			for _, s := range substrs {
				if !strings.Contains(line, s) {
					ok = false
					break
				}
			}
			if ok {
				n++
			}
		}
		return n
	}

	// 动态切只读（同一引擎、已打开页面）。
	eng.SetGuardPolicy(func() (string, bool, []string) { return "readonly", true, nil })

	beforeUnregister := countAudit("browser.audit network", "op=unregister_service_workers", "result=denied", "reason=read_only")
	beforeBypass := countAudit("browser.audit network", "op=set_service_worker_bypass", "result=denied", "reason=read_only")
	beforeEmulate := countAudit("browser.audit network", "op=emulate_network", "result=denied", "reason=read_only")

	if err := ne.UnregisterServiceWorkers(ctx, origin); !pwcore.IsCode(err, pwcore.CodeReadOnly) {
		t.Fatalf("只读下 unregister 应返回 read_only，实际 %v", err)
	}
	if err := ne.SetServiceWorkerBypass(ctx, true); !pwcore.IsCode(err, pwcore.CodeReadOnly) {
		t.Fatalf("只读下 bypass=true 应返回 read_only，实际 %v", err)
	}
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetOffline}); !pwcore.IsCode(err, pwcore.CodeReadOnly) {
		t.Fatalf("只读下 offline 应返回 read_only，实际 %v", err)
	}
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetSlow3G}); !pwcore.IsCode(err, pwcore.CodeReadOnly) {
		t.Fatalf("只读下 slow-3G 应返回 read_only，实际 %v", err)
	}

	// R11：neutral 与 bypass=false 视同恢复默认状态，只读下放行。
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral}); err != nil {
		t.Fatalf("只读下恢复 neutral 应放行：%v", err)
	}
	if err := ne.SetServiceWorkerBypass(ctx, false); err != nil {
		t.Fatalf("只读下 bypass=false 应放行：%v", err)
	}

	if after := countAudit("browser.audit network", "op=unregister_service_workers", "result=denied", "reason=read_only", origin); after <= beforeUnregister {
		t.Fatalf("unregister deny 未写审计日志（%d -> %d）", beforeUnregister, after)
	}
	if after := countAudit("browser.audit network", "op=set_service_worker_bypass", "result=denied", "reason=read_only"); after <= beforeBypass {
		t.Fatalf("bypass deny 未写审计日志（%d -> %d）", beforeBypass, after)
	}
	if after := countAudit("browser.audit network", "op=emulate_network", "result=denied", "reason=read_only"); after <= beforeEmulate {
		t.Fatalf("限速/离线 deny 未写审计日志（%d -> %d）", beforeEmulate, after)
	}

	// 切回 interactive 后基线仍可用：恢复 neutral 生效，页面仍可正常 fetch。
	eng.SetGuardPolicy(func() (string, bool, []string) { return "interactive", false, nil })
	if err := ne.EmulateNetwork(ctx, pwcore.NetworkConditions{Preset: pwcore.NetworkPresetNeutral}); err != nil {
		t.Fatalf("切回 interactive 后恢复 neutral 应成功：%v", err)
	}
}
