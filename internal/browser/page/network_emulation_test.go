package page

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"win7harness/internal/browser/core"
)

// ---- 测试辅助 ----

// networkDecodedParams 是一次 emulateNetworkConditions 调用的解码结果。
type networkDecodedParams struct {
	Offline            bool  `json:"offline"`
	Latency            int64 `json:"latency"`
	DownloadThroughput int64 `json:"downloadThroughput"`
	UploadThroughput   int64 `json:"uploadThroughput"`
}

func networkDecodeConditions(t *testing.T, call protoCall) networkDecodedParams {
	t.Helper()
	raw, err := json.Marshal(call.Params)
	if err != nil {
		t.Fatalf("emulateNetworkConditions 参数序列化失败：%v", err)
	}
	var got networkDecodedParams
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("emulateNetworkConditions 参数解码失败：%v（%s）", err, raw)
	}
	return got
}

func networkAssertEmulate(t *testing.T, call protoCall, want networkDecodedParams) {
	t.Helper()
	got := networkDecodeConditions(t, call)
	if got != want {
		t.Fatalf("emulateNetworkConditions 参数=%+v，期望 %+v（原始 %+v）", got, want, call.Params)
	}
}

// networkAttachOOPIF 给页面挂上 frameRegistry 与一个 OOPIF 子 session 连接，
// 用来验证 Context 级扇出覆盖 root + OOPIF 子 session。
func networkAttachOOPIF(t *testing.T, p *Page, frameID string, child Conn) {
	t.Helper()
	if p.frames == nil {
		p.frames = newFrameRegistry(p.ID(), p.conn)
	}
	p.frames.mu.Lock()
	p.frames.sessions[frameID] = &frameSession{conn: child, id: "session-" + frameID, root: frameID}
	p.frames.mu.Unlock()
}

func networkAssertCallOrder(t *testing.T, conn *protoConn, first, second string) {
	t.Helper()
	firstIdx, secondIdx := -1, -1
	for i, call := range conn.snapshot() {
		if call.Method == first && firstIdx < 0 {
			firstIdx = i
		}
		if call.Method == second && secondIdx < 0 {
			secondIdx = i
		}
	}
	if firstIdx < 0 {
		t.Fatalf("%s 未调用：%+v", first, conn.snapshot())
	}
	if secondIdx < 0 {
		t.Fatalf("%s 未调用：%+v", second, conn.snapshot())
	}
	if firstIdx > secondIdx {
		t.Fatalf("%s 应在 %s 之前发出：%+v", first, second, conn.snapshot())
	}
}

func networkCountMethod(conn *protoConn, method string) int {
	return len(conn.callsBy(method))
}

// ---- SPEC-054 AC-4：SW bypass 扇出与参数 ----

func TestServiceWorkerBypassFanoutAndParams(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	p1, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)
	// OOPIF 子 session 也属于 context 下的 live session，应收到 bypass。
	child := newProtoConn()
	networkAttachOOPIF(t, p1, "child-frame", child)

	if err := c.SetServiceWorkerBypass(ctx, true); err != nil {
		t.Fatalf("SetServiceWorkerBypass(true): %v", err)
	}
	for _, conn := range []*protoConn{conn1, conn2, child} {
		networkAssertCallOrder(t, conn, "Network.enable", "Network.setBypassServiceWorker")
		calls := conn.callsBy("Network.setBypassServiceWorker")
		if len(calls) != 1 {
			t.Fatalf("每个 live session 应收到 1 次 setBypassServiceWorker，实际 %d：%+v", len(calls), conn.snapshot())
		}
		if got, ok := calls[0].Params["bypass"]; !ok || got != true {
			t.Fatalf("bypass=true 参数异常：%+v", calls[0].Params)
		}
	}

	if err := c.SetServiceWorkerBypass(ctx, false); err != nil {
		t.Fatalf("SetServiceWorkerBypass(false): %v", err)
	}
	for _, conn := range []*protoConn{conn1, conn2, child} {
		calls := conn.callsBy("Network.setBypassServiceWorker")
		if len(calls) != 2 {
			t.Fatalf("恢复 bypass=false 应再发 1 次，实际共 %d 次", len(calls))
		}
		if got, ok := calls[1].Params["bypass"]; !ok || got != false {
			t.Fatalf("bypass=false 参数异常：%+v", calls[1].Params)
		}
	}
}

// ---- SPEC-054 AC-4：SW unregister 仅对 root conn 下发，参数名 scopeURL ----

func TestServiceWorkerUnregisterEnableAndScopeURL(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	p1, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)
	child := newProtoConn()
	networkAttachOOPIF(t, p1, "child-frame", child)

	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); err != nil {
		t.Fatalf("UnregisterServiceWorkers: %v", err)
	}
	for _, conn := range []*protoConn{conn1, conn2} {
		networkAssertCallOrder(t, conn, "ServiceWorker.enable", "ServiceWorker.unregister")
		calls := conn.callsBy("ServiceWorker.unregister")
		if len(calls) != 1 {
			t.Fatalf("每个 root conn 应收到 1 次 ServiceWorker.unregister，实际 %d", len(calls))
		}
		if got := calls[0].Params["scopeURL"]; got != "http://127.0.0.1:18080/" {
			t.Fatalf("scopeURL=%v，期望 origin+\"/\"：%+v", got, calls[0].Params)
		}
	}
	// OOPIF 子 session 不接收 unregister（只针对 root conn）。
	if got := networkCountMethod(child, "ServiceWorker.unregister"); got != 0 {
		t.Fatalf("OOPIF 子 session 不应收到 ServiceWorker.unregister，实际 %d 次", got)
	}
	if got := networkCountMethod(child, "ServiceWorker.enable"); got != 0 {
		t.Fatalf("OOPIF 子 session 不应收到 ServiceWorker.enable，实际 %d 次", got)
	}

	// 带尾斜杠与 https 的 origin 规范化后不出现双斜杠。
	if err := c.UnregisterServiceWorkers(ctx, "https://example.test:8443/"); err != nil {
		t.Fatalf("UnregisterServiceWorkers 规范化失败：%v", err)
	}
	calls := conn1.callsBy("ServiceWorker.unregister")
	if len(calls) != 2 || calls[1].Params["scopeURL"] != "https://example.test:8443/" {
		t.Fatalf("带尾斜杠 origin 的 scopeURL 异常：%+v", calls)
	}
}

func TestServiceWorkerUnregisterInvalidOrigin(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)
	before := len(conn.snapshot())

	cases := []string{
		"",
		"   ",
		"example.test",
		"ftp://example.test",
		"file:///c:/tmp",
		"http://",
		"http://example.test/path",
		"http://example.test/?a=1",
		"http://example.test/#frag",
		"http://user:pass@example.test",
		"javascript:alert(1)",
		"http://exa mple.test",
	}
	for _, origin := range cases {
		err := c.UnregisterServiceWorkers(ctx, origin)
		if err == nil {
			t.Fatalf("非法 origin %q 应 fail fast", origin)
		}
		pe, ok := core.AsPwError(err)
		if !ok {
			t.Fatalf("非法 origin %q 应返回结构化 PwError，实际 %T: %v", origin, err, err)
		}
		if strings.TrimSpace(pe.Hint) == "" {
			t.Fatalf("非法 origin %q 错误应带 Hint：%v", origin, err)
		}
	}
	if got := len(conn.snapshot()); got != before {
		t.Fatalf("非法 origin 不应产生任何 CDP 调用，新增 %d 次", got-before)
	}
}

func TestServiceWorkerUnregisterFailureDoesNotStopFanout(t *testing.T) {
	logs := captureLogs(t)
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)
	conn1.mu.Lock()
	conn1.callErr = map[string]error{"ServiceWorker.unregister": errors.New("CDP ServiceWorker 通道忙")}
	conn1.mu.Unlock()

	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); err != nil {
		t.Fatalf("单 conn 失败不应阻断其余扇出：%v", err)
	}
	if got := networkCountMethod(conn2, "ServiceWorker.unregister"); got != 1 {
		t.Fatalf("另一 root conn 应正常收到 unregister，实际 %d 次", got)
	}
	if !logsContain(logs, "ServiceWorker.unregister", "通道忙") {
		t.Fatalf("失败应记脱敏日志：%v", *logs)
	}
}

// ---- SPEC-054 AC-4 / AC-2：预设档位 → emulateNetworkConditions 参数映射 ----

func TestEmulationPresetMapping(t *testing.T) {
	cases := []struct {
		name    string
		preset  core.NetworkPreset
		want    networkDecodedParams
		neutral bool
	}{
		{
			name:   "offline",
			preset: core.NetworkPresetOffline,
			want:   networkDecodedParams{Offline: true, Latency: 0, DownloadThroughput: 0, UploadThroughput: 0},
		},
		{
			name:   "slow-3G",
			preset: core.NetworkPresetSlow3G,
			want:   networkDecodedParams{Offline: false, Latency: 400, DownloadThroughput: 51200, UploadThroughput: 51200},
		},
		{
			name:   "fast-3G",
			preset: core.NetworkPresetFast3G,
			want:   networkDecodedParams{Offline: false, Latency: 150, DownloadThroughput: 204800, UploadThroughput: 96000},
		},
		{
			name:    "neutral",
			preset:  core.NetworkPresetNeutral,
			want:    networkDecodedParams{Offline: false, Latency: 0, DownloadThroughput: -1, UploadThroughput: -1},
			neutral: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, tr, c := routeNewContextForTest(t)
			_, conn := routeNewPage(t, c, tr)
			ctx := context.Background()

			if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: tc.preset}); err != nil {
				t.Fatalf("EmulateNetwork(%s): %v", tc.preset, err)
			}
			networkAssertCallOrder(t, conn, "Network.enable", "Network.emulateNetworkConditions")
			calls := conn.callsBy("Network.emulateNetworkConditions")
			if len(calls) != 1 {
				t.Fatalf("应发 1 次 emulateNetworkConditions，实际 %d", len(calls))
			}
			networkAssertEmulate(t, calls[0], tc.want)

			got, ok := c.CurrentNetworkConditions()
			if !ok {
				t.Fatalf("EmulateNetwork 后应记录当前条件")
			}
			if got.Preset != tc.preset || got.Offline != tc.want.Offline ||
				got.Latency != tc.want.Latency ||
				got.DownloadThroughput != tc.want.DownloadThroughput ||
				got.UploadThroughput != tc.want.UploadThroughput {
				t.Fatalf("当前条件记录不符：%+v", got)
			}
		})
	}
}

// ---- SPEC-054 AC-2：自定义数值直传与非法数值 fail fast ----

func TestThrottleCustomConditionsAndInvalid(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	_, conn := routeNewPage(t, c, tr)
	ctx := context.Background()

	custom := core.NetworkConditions{Latency: 250, DownloadThroughput: 100000, UploadThroughput: 50000}
	if err := c.EmulateNetwork(ctx, custom); err != nil {
		t.Fatalf("自定义条件应直传：%v", err)
	}
	calls := conn.callsBy("Network.emulateNetworkConditions")
	if len(calls) != 1 {
		t.Fatalf("应发 1 次 emulateNetworkConditions，实际 %d", len(calls))
	}
	networkAssertEmulate(t, calls[0], networkDecodedParams{
		Offline: false, Latency: 250, DownloadThroughput: 100000, UploadThroughput: 50000,
	})

	// 自定义单向不限（-1）合法。
	unlimited := core.NetworkConditions{Latency: 0, DownloadThroughput: -1, UploadThroughput: 20000}
	if err := c.EmulateNetwork(ctx, unlimited); err != nil {
		t.Fatalf("单向不限应合法：%v", err)
	}
	networkAssertEmulate(t, conn.callsBy("Network.emulateNetworkConditions")[1], networkDecodedParams{
		Offline: false, Latency: 0, DownloadThroughput: -1, UploadThroughput: 20000,
	})

	// 恢复 neutral：显式映射 offline=false / latency=0 / throughput=-1。
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetNeutral}); err != nil {
		t.Fatalf("恢复 neutral: %v", err)
	}
	networkAssertEmulate(t, conn.callsBy("Network.emulateNetworkConditions")[2], networkDecodedParams{
		Offline: false, Latency: 0, DownloadThroughput: -1, UploadThroughput: -1,
	})

	invalid := []struct {
		name string
		cond core.NetworkConditions
	}{
		{"unknown-preset", core.NetworkConditions{Preset: core.NetworkPreset("4g")}},
		{"preset-with-custom", core.NetworkConditions{Preset: core.NetworkPresetSlow3G, Latency: 1}},
		{"negative-latency", core.NetworkConditions{Latency: -1, DownloadThroughput: 1000, UploadThroughput: 1000}},
		{"zero-download", core.NetworkConditions{Latency: 10, DownloadThroughput: 0, UploadThroughput: 1000}},
		{"zero-upload", core.NetworkConditions{Latency: 10, DownloadThroughput: 1000}},
		{"download-below-minus-one", core.NetworkConditions{Latency: 10, DownloadThroughput: -2, UploadThroughput: 1000}},
		{"upload-below-minus-one", core.NetworkConditions{Latency: 10, DownloadThroughput: 1000, UploadThroughput: -2}},
		// Chromium 109 实测：latency>0 且 downloadThroughput=-1 会让请求挂起，组合 fail fast。
		{"latency-with-unlimited-download", core.NetworkConditions{Latency: 700, DownloadThroughput: -1, UploadThroughput: 1000}},
		{"latency-with-both-unlimited", core.NetworkConditions{Latency: 700, DownloadThroughput: -1, UploadThroughput: -1}},
	}
	before := len(conn.callsBy("Network.emulateNetworkConditions"))
	for _, tc := range invalid {
		err := c.EmulateNetwork(ctx, tc.cond)
		if err == nil {
			t.Fatalf("%s 非法条件应 fail fast", tc.name)
		}
		pe, ok := core.AsPwError(err)
		if !ok || strings.TrimSpace(pe.Hint) == "" {
			t.Fatalf("%s 应返回带 Hint 的结构化错误，实际 %v", tc.name, err)
		}
	}
	if got := len(conn.callsBy("Network.emulateNetworkConditions")); got != before {
		t.Fatalf("非法条件不应产生 CDP 调用，新增 %d 次", got-before)
	}
}

// ---- SPEC-054 AC-4：per-context 扇出（多 page + OOPIF）与单 conn 失败隔离 ----

func TestEmulationFanoutPerContextSession(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	p1, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)
	child := newProtoConn()
	networkAttachOOPIF(t, p1, "child-frame", child)

	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetSlow3G}); err != nil {
		t.Fatalf("EmulateNetwork: %v", err)
	}
	want := networkDecodedParams{Offline: false, Latency: 400, DownloadThroughput: 51200, UploadThroughput: 51200}
	for _, conn := range []*protoConn{conn1, conn2, child} {
		networkAssertCallOrder(t, conn, "Network.enable", "Network.emulateNetworkConditions")
		calls := conn.callsBy("Network.emulateNetworkConditions")
		if len(calls) != 1 {
			t.Fatalf("每个 session 应收到 1 次 emulateNetworkConditions，实际 %d", len(calls))
		}
		networkAssertEmulate(t, calls[0], want)
	}
}

func TestEmulationFanoutFailureDoesNotStopOthers(t *testing.T) {
	logs := captureLogs(t)
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)
	conn1.mu.Lock()
	conn1.callErr = map[string]error{"Network.emulateNetworkConditions": errors.New("CDP Network 通道忙 token=secret123")}
	conn1.mu.Unlock()

	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetOffline}); err != nil {
		t.Fatalf("单 conn 失败不应阻断其余扇出：%v", err)
	}
	if got := networkCountMethod(conn1, "Network.emulateNetworkConditions"); got != 1 {
		t.Fatalf("失败 conn 应尝试过 1 次调用，实际 %d", got)
	}
	calls := conn2.callsBy("Network.emulateNetworkConditions")
	if len(calls) != 1 {
		t.Fatalf("另一 conn 应正常收到调用，实际 %d 次", len(calls))
	}
	networkAssertEmulate(t, calls[0], networkDecodedParams{Offline: true, Latency: 0, DownloadThroughput: 0, UploadThroughput: 0})
	if !logsContain(logs, "Network.emulateNetworkConditions", "失败") {
		t.Fatalf("失败应记日志：%v", *logs)
	}
	if logsContain(logs, "secret123") {
		t.Fatalf("日志未脱敏：%v", *logs)
	}
}

// ---- SPEC-054 AC-3 / AC-4：只读映射（R7-R11）与审计 ----

func TestEmulationReadOnlyDenyAndRestoreAllowed(t *testing.T) {
	logs := captureLogs(t)
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	// 动态切只读：同一 context 在 interactive → readonly 之间切换均按当前策略判定。
	e := c.engine
	e.SetGuardPolicy(func() (string, bool, []string) { return "readonly", true, nil })
	t.Cleanup(func() { e.SetGuardPolicy(nil) })

	// R7：unregister 一律 deny。
	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); !core.IsCode(err, core.CodeReadOnly) {
		t.Fatalf("只读下 unregister 应返回 read_only，实际 %v", err)
	}
	if !logsContain(logs, "browser.audit network", "op=unregister_service_workers", "result=denied", "reason=read_only", "http://127.0.0.1:18080") {
		t.Fatalf("unregister deny 应写审计日志：%v", *logs)
	}
	// R8：bypass=true deny。
	if err := c.SetServiceWorkerBypass(ctx, true); !core.IsCode(err, core.CodeReadOnly) {
		t.Fatalf("只读下 bypass=true 应返回 read_only，实际 %v", err)
	}
	if !logsContain(logs, "browser.audit network", "op=set_service_worker_bypass", "result=denied", "reason=read_only") {
		t.Fatalf("bypass deny 应写审计日志：%v", *logs)
	}
	// R9/R10：offline 与限速 deny。
	for _, cond := range []core.NetworkConditions{
		{Preset: core.NetworkPresetOffline},
		{Preset: core.NetworkPresetSlow3G},
		{Latency: 100, DownloadThroughput: 10000, UploadThroughput: 10000},
	} {
		if err := c.EmulateNetwork(ctx, cond); !core.IsCode(err, core.CodeReadOnly) {
			t.Fatalf("只读下 %+v 应返回 read_only，实际 %v", cond, err)
		}
	}
	if !logsContain(logs, "browser.audit network", "op=emulate_network", "result=denied", "reason=read_only") {
		t.Fatalf("限速/离线 deny 应写审计日志：%v", *logs)
	}
	// deny 不产生任何 CDP 副作用。
	for _, method := range []string{"Network.setBypassServiceWorker", "Network.emulateNetworkConditions", "ServiceWorker.unregister", "ServiceWorker.enable"} {
		if got := networkCountMethod(conn, method); got != 0 {
			t.Fatalf("只读 deny 不应调用 %s，实际 %d 次", method, got)
		}
	}

	// R11：neutral 与 bypass=false 视同恢复默认状态，只读下放行。
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetNeutral}); err != nil {
		t.Fatalf("只读下恢复 neutral 应放行：%v", err)
	}
	if got := networkCountMethod(conn, "Network.emulateNetworkConditions"); got != 1 {
		t.Fatalf("只读下 neutral 应下发 emulateNetworkConditions，实际 %d 次", got)
	}
	if err := c.SetServiceWorkerBypass(ctx, false); err != nil {
		t.Fatalf("只读下 bypass=false 应放行：%v", err)
	}
	if got := networkCountMethod(conn, "Network.setBypassServiceWorker"); got != 1 {
		t.Fatalf("只读下 bypass=false 应下发 setBypassServiceWorker，实际 %d 次", got)
	}

	// 切回 interactive：三类变更恢复可用。
	e.SetGuardPolicy(func() (string, bool, []string) { return "interactive", false, nil })
	if err := c.SetServiceWorkerBypass(ctx, true); err != nil {
		t.Fatalf("切回 interactive 后 bypass=true 应可用：%v", err)
	}
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetOffline}); err != nil {
		t.Fatalf("切回 interactive 后 offline 应可用：%v", err)
	}
	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); err != nil {
		t.Fatalf("切回 interactive 后 unregister 应可用：%v", err)
	}
}

// ---- SPEC-054：能力位 fail closed / closed / canceled ----

func TestEmulationCapabilityFailClosed(t *testing.T) {
	tr := &routeTransport{ctxTransport: *newCtxTransport()}
	e := newCtxEngine(core.EngineOptions{}, tr, 0)
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	ctx := context.Background()
	raw, err := e.NewContext(ctx, core.ContextOptions{})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	c := raw.(*Context)
	_, conn := routeNewPage(t, c, tr)
	before := len(conn.snapshot())

	for name, call := range map[string]func() error{
		"bypass":     func() error { return c.SetServiceWorkerBypass(ctx, true) },
		"unregister": func() error { return c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080") },
		"emulate":    func() error { return c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetSlow3G}) },
	} {
		err := call()
		if !core.IsCode(err, core.CodeUnsupported) {
			t.Fatalf("%s 未声明能力位应返回 unsupported_capability，实际 %v", name, err)
		}
		if !strings.Contains(err.Error(), "chromium109") {
			t.Fatalf("%s 错误消息应说明需要 chromium109：%v", name, err)
		}
	}
	if got := len(conn.snapshot()); got != before {
		t.Fatalf("能力门禁后不应产生任何 CDP 副作用，新增 %d 次", got-before)
	}
}

func TestEmulationClosedContextDetached(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before := len(conn.snapshot())

	if err := c.SetServiceWorkerBypass(ctx, true); !core.IsCode(err, core.CodeDetached) {
		t.Fatalf("closed 后 bypass 应返回 detached，实际 %v", err)
	}
	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); !core.IsCode(err, core.CodeDetached) {
		t.Fatalf("closed 后 unregister 应返回 detached，实际 %v", err)
	}
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetOffline}); !core.IsCode(err, core.CodeDetached) {
		t.Fatalf("closed 后 emulate 应返回 detached，实际 %v", err)
	}
	if got := len(conn.snapshot()); got != before {
		t.Fatalf("closed 后不应产生 CDP 调用，新增 %d 次", got-before)
	}
}

func TestEmulationCanceledContext(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	_, conn := routeNewPage(t, c, tr)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := len(conn.snapshot())

	if err := c.SetServiceWorkerBypass(ctx, true); !core.IsCode(err, core.CodeCanceled) {
		t.Fatalf("调用方取消时 bypass 应返回 canceled，实际 %v", err)
	}
	if err := c.UnregisterServiceWorkers(ctx, "http://127.0.0.1:18080"); !core.IsCode(err, core.CodeCanceled) {
		t.Fatalf("调用方取消时 unregister 应返回 canceled，实际 %v", err)
	}
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetSlow3G}); !core.IsCode(err, core.CodeCanceled) {
		t.Fatalf("调用方取消时 emulate 应返回 canceled，实际 %v", err)
	}
	if got := len(conn.snapshot()); got != before {
		t.Fatalf("取消后不应产生 CDP 调用，新增 %d 次", got-before)
	}
}

// ---- SPEC-054：NewPage 补发钩子（限速/offline 与 SW bypass） ----

func TestEmulationNewPageReapply(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn1 := routeNewPage(t, c, tr)

	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetFast3G}); err != nil {
		t.Fatalf("EmulateNetwork: %v", err)
	}
	if err := c.SetServiceWorkerBypass(ctx, true); err != nil {
		t.Fatalf("SetServiceWorkerBypass: %v", err)
	}

	_, conn2 := routeNewPage(t, c, tr)
	networkAssertCallOrder(t, conn2, "Network.enable", "Network.emulateNetworkConditions")
	networkAssertCallOrder(t, conn2, "Network.enable", "Network.setBypassServiceWorker")
	emulate := conn2.callsBy("Network.emulateNetworkConditions")
	if len(emulate) != 1 {
		t.Fatalf("新页应补发 1 次 emulateNetworkConditions，实际 %d", len(emulate))
	}
	networkAssertEmulate(t, emulate[0], networkDecodedParams{Offline: false, Latency: 150, DownloadThroughput: 204800, UploadThroughput: 96000})
	bypass := conn2.callsBy("Network.setBypassServiceWorker")
	if len(bypass) != 1 || bypass[0].Params["bypass"] != true {
		t.Fatalf("新页应补发 bypass=true：%+v", bypass)
	}
	if got := networkCountMethod(conn1, "Network.emulateNetworkConditions"); got != 1 {
		t.Fatalf("既有页不应被重复下发：%d", got)
	}

	// 恢复默认后新建页不再补发。
	if err := c.EmulateNetwork(ctx, core.NetworkConditions{Preset: core.NetworkPresetNeutral}); err != nil {
		t.Fatalf("恢复 neutral: %v", err)
	}
	if err := c.SetServiceWorkerBypass(ctx, false); err != nil {
		t.Fatalf("恢复 bypass=false: %v", err)
	}
	_, conn3 := routeNewPage(t, c, tr)
	if got := networkCountMethod(conn3, "Network.emulateNetworkConditions"); got != 0 {
		t.Fatalf("默认状态下新页不应收到 emulateNetworkConditions，实际 %d 次", got)
	}
	if got := networkCountMethod(conn3, "Network.setBypassServiceWorker"); got != 0 {
		t.Fatalf("默认状态下新页不应收到 setBypassServiceWorker，实际 %d 次", got)
	}
}
