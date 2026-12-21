package page

import (
	"context"
	"errors"
	"strings"
	"testing"

	"win7harness/internal/browser/core"
)

// ---- SPEC-053 HTTP Auth 自动应答（假 transport，AC-4）----

// routeEmitAuth 向连接注入一条 Fetch.authRequired 事件（照 routeEmitPaused 写法）。
func routeEmitAuth(conn *protoConn, id, rawURL, realm, source string) {
	conn.emit("Fetch.authRequired", map[string]interface{}{
		"requestId": id,
		"request": map[string]interface{}{
			"url": rawURL,
		},
		"authChallenge": map[string]interface{}{
			"source": source,
			"origin": "http://t.test",
			"realm":  realm,
		},
		"frameId": "F1",
	})
}

// routeAuthResponse 取出一次 continueWithAuth 的 authChallengeResponse。
func routeAuthResponse(t *testing.T, call protoCall) map[string]interface{} {
	t.Helper()
	resp, ok := call.Params["authChallengeResponse"].(map[string]interface{})
	if !ok {
		t.Fatalf("continueWithAuth 缺少 authChallengeResponse：%+v", call.Params)
	}
	return resp
}

// routeAssertNoCredentialParams 断言一次 continueWithAuth 不携带凭据字段。
func routeAssertNoCredentialParams(t *testing.T, call protoCall) {
	t.Helper()
	resp := routeAuthResponse(t, call)
	for _, key := range []string{"username", "password"} {
		if _, ok := resp[key]; ok {
			t.Fatalf("空应答不应携带 %q：%+v", key, call.Params)
		}
	}
}

// ---- 注册凭据后：continueWithAuth(ProvideCredentials) 参数正确 ----

func TestAuthRegisteredAnswersProvideCredentials(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "pass"}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}
	// 无路由规则时以 guard 全量形态启用 Fetch（handleAuthRequests=true）。
	enable := conn.callsBy("Fetch.enable")
	if len(enable) != 1 {
		t.Fatalf("RegisterHTTPAuth 应触发 1 次 Fetch.enable，实际 %d 次", len(enable))
	}
	routeAssertEnable(t, enable[0], "*")

	routeEmitAuth(conn, "a1", "http://t.test/auth/basic", "browsersite", "Server")
	call := routeWaitCall(t, conn, "Fetch.continueWithAuth", "a1")
	resp := routeAuthResponse(t, call)
	if resp["response"] != "ProvideCredentials" {
		t.Fatalf("应答类型异常：%+v", resp)
	}
	if resp["username"] != "user" || resp["password"] != "pass" {
		t.Fatalf("凭据参数异常：%+v", resp)
	}
	routeWaitCond(t, func() bool { return c.RouteStats().AuthAnswered >= 1 }, "AuthAnswered 应至少为 1")

	// requestId 与事件对应；不应出现 continueRequest/failRequest 副作用。
	routeAssertNoCall(t, conn, "Fetch.continueRequest", "a1")
	routeAssertNoCall(t, conn, "Fetch.failRequest", "a1")
}

// ---- 同 realm 重试计数按 Context 递增至 3；第 4 次空应答；多 page 共享预算 ----

func TestAuthRetryBudgetSharedPerContext(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn1 := routeNewPage(t, c, tr)
	_, conn2 := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "pass"}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}
	// 同 origin+realm 连续挑战 3 次：全部 ProvideCredentials。
	for _, id := range []string{"r1", "r2", "r3"} {
		routeEmitAuth(conn1, id, "http://t.test/auth/basic", "browsersite", "Server")
		call := routeWaitCall(t, conn1, "Fetch.continueWithAuth", id)
		if resp := routeAuthResponse(t, call); resp["response"] != "ProvideCredentials" {
			t.Fatalf("%s 应答类型异常：%+v", id, resp)
		}
	}
	// 第 4 次（同 realm）：预算耗尽 → Default 空应答，不带凭据。
	routeEmitAuth(conn1, "r4", "http://t.test/auth/basic", "browsersite", "Server")
	exhausted := routeWaitCall(t, conn1, "Fetch.continueWithAuth", "r4")
	if resp := routeAuthResponse(t, exhausted); resp["response"] != "Default" {
		t.Fatalf("第 4 次挑战应收 Default：%+v", resp)
	}
	routeAssertNoCredentialParams(t, exhausted)
	routeWaitCond(t, func() bool { return c.RouteStats().AuthExhausted >= 1 }, "AuthExhausted 应至少为 1")

	// 第二个 page 同 realm：预算按 Context 共享，直接空应答。
	routeEmitAuth(conn2, "r5", "http://t.test/other", "browsersite", "Server")
	shared := routeWaitCall(t, conn2, "Fetch.continueWithAuth", "r5")
	if resp := routeAuthResponse(t, shared); resp["response"] != "Default" {
		t.Fatalf("同 Context 第二 page 应共享预算：%+v", resp)
	}
	routeAssertNoCredentialParams(t, shared)

	// 不同 realm 是独立预算：仍可应答凭据。
	routeEmitAuth(conn1, "r6", "http://t.test/auth/basic", "other-realm", "Server")
	fresh := routeWaitCall(t, conn1, "Fetch.continueWithAuth", "r6")
	if resp := routeAuthResponse(t, fresh); resp["response"] != "ProvideCredentials" {
		t.Fatalf("新 realm 应有独立预算：%+v", resp)
	}
}

// ---- 未注册凭据：直接 Default 空应答，无重试（行为等同 M3）----

func TestAuthUnregisteredDefaultAnswer(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	// 有路由规则（消费循环运行中）但无凭据。
	if err := c.AddRoute(ctx, core.RouteRule{Pattern: "**/api/**", Action: core.RouteActionBlock}); err != nil {
		t.Fatalf("AddRoute: %v", err)
	}
	routeEmitAuth(conn, "u1", "http://t.test/auth/basic", "browsersite", "Server")
	call := routeWaitCall(t, conn, "Fetch.continueWithAuth", "u1")
	if resp := routeAuthResponse(t, call); resp["response"] != "Default" {
		t.Fatalf("未注册凭据应空应答：%+v", resp)
	}
	routeAssertNoCredentialParams(t, call)

	// 无任何注册（消费循环未启动，防御路径）：同样空应答，不挂死。
	_, tr2, c2 := routeNewContextForTest(t)
	_, conn2 := routeNewPage(t, c2, tr2)
	routeEmitAuth(conn2, "u2", "http://t.test/auth/basic", "browsersite", "Server")
	defensive := routeWaitCall(t, conn2, "Fetch.continueWithAuth", "u2")
	if resp := routeAuthResponse(t, defensive); resp["response"] != "Default" {
		t.Fatalf("无注册防御路径应空应答：%+v", resp)
	}
	if stats := c2.RouteStats(); stats.AuthAnswered != 0 {
		t.Fatalf("未注册不应消耗凭据应答计数：%+v", stats)
	}
}

// ---- 只读模式：注册即 read_only + 审计；authRequired 仍空应答无副作用 ----

func TestAuthReadOnlyRegisterDenied(t *testing.T) {
	logs := captureLogs(t)
	tr := &routeTransport{ctxTransport: *newCtxTransport()}
	e := NewEngineWithGuardPolicy(core.EngineOptions{
		Capabilities: core.CapabilitiesM2 | core.CapabilitiesM3 | core.CapabilitiesM4,
	}, tr, func() (string, bool, []string) {
		return "readonly", true, nil
	})
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	ctx := context.Background()
	raw, err := e.NewContext(ctx, core.ContextOptions{})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	c := raw.(*Context)
	_, conn := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "pass"}); !core.IsCode(err, core.CodeReadOnly) {
		t.Fatalf("只读下注册应返回 read_only，实际 %v", err)
	}
	if !logsContain(logs, "register_http_auth", "read_only") {
		t.Fatalf("只读 deny 应写审计日志：%v", *logs)
	}
	// deny 不产生浏览器副作用，凭据不入内存。
	if got := len(conn.callsBy("Fetch.enable")); got != 0 {
		t.Fatalf("只读 deny 不应调用 Fetch.enable，实际 %d 次", got)
	}
	c.routes.authMu.Lock()
	stored := c.routes.authCred != nil
	c.routes.authMu.Unlock()
	if stored {
		t.Fatal("只读 deny 的凭据不应入内存")
	}

	// authRequired 仍走 Default 空应答，无副作用。
	routeEmitAuth(conn, "ro1", "http://t.test/auth/basic", "browsersite", "Server")
	call := routeWaitCall(t, conn, "Fetch.continueWithAuth", "ro1")
	if resp := routeAuthResponse(t, call); resp["response"] != "Default" {
		t.Fatalf("只读下挑战应空应答：%+v", resp)
	}
	routeAssertNoCredentialParams(t, call)
}

// ---- 动态只读降级：已注册凭据切只读后空应答 + 一次性审计；恢复交互可继续应答 ----

func TestAuthDynamicReadOnlyDowngrade(t *testing.T) {
	logs := captureLogs(t)
	e, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "pass"}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}
	// interactive 基线：凭据应答。
	routeEmitAuth(conn, "d1", "http://t.test/auth/basic", "browsersite", "Server")
	call := routeWaitCall(t, conn, "Fetch.continueWithAuth", "d1")
	if resp := routeAuthResponse(t, call); resp["response"] != "ProvideCredentials" {
		t.Fatalf("interactive 下应答凭据：%+v", resp)
	}

	// 切只读：凭据降级为空应答 + 一次性审计。
	e.SetGuardPolicy(func() (string, bool, []string) { return "readonly", true, nil })
	routeEmitAuth(conn, "d2", "http://t.test/auth/basic", "browsersite", "Server")
	downgraded := routeWaitCall(t, conn, "Fetch.continueWithAuth", "d2")
	if resp := routeAuthResponse(t, downgraded); resp["response"] != "Default" {
		t.Fatalf("只读降级应空应答：%+v", resp)
	}
	routeAssertNoCredentialParams(t, downgraded)
	if !logsContain(logs, "op=auth_required", "result=downgraded", "read_only") {
		t.Fatalf("降级应写一次审计：%v", *logs)
	}

	// 恢复交互：可继续凭据应答；降级审计只写一次。
	e.SetGuardPolicy(func() (string, bool, []string) { return "interactive", false, nil })
	routeEmitAuth(conn, "d3", "http://t.test/auth/basic", "browsersite", "Server")
	call = routeWaitCall(t, conn, "Fetch.continueWithAuth", "d3")
	if resp := routeAuthResponse(t, call); resp["response"] != "ProvideCredentials" {
		t.Fatalf("恢复交互后应可继续凭据应答：%+v", resp)
	}
	downgradedLines := 0
	for _, line := range *logs {
		if strings.Contains(line, "result=downgraded") {
			downgradedLines++
		}
	}
	if downgradedLines != 1 {
		t.Fatalf("降级审计应只写一次，实际 %d 次：%v", downgradedLines, *logs)
	}
}

// ---- ClearHTTPAuth 回退空应答；context Close 销毁凭据 ----

func TestAuthClearAndCloseDestroysCredentials(t *testing.T) {
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "pass"}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}
	routeEmitAuth(conn, "c1", "http://t.test/auth/basic", "browsersite", "Server")
	call := routeWaitCall(t, conn, "Fetch.continueWithAuth", "c1")
	if resp := routeAuthResponse(t, call); resp["response"] != "ProvideCredentials" {
		t.Fatalf("注册后应答凭据：%+v", resp)
	}

	if err := c.ClearHTTPAuth(ctx); err != nil {
		t.Fatalf("ClearHTTPAuth: %v", err)
	}
	routeEmitAuth(conn, "c2", "http://t.test/auth/basic", "browsersite", "Server")
	cleared := routeWaitCall(t, conn, "Fetch.continueWithAuth", "c2")
	if resp := routeAuthResponse(t, cleared); resp["response"] != "Default" {
		t.Fatalf("清除后应回退空应答：%+v", resp)
	}
	routeAssertNoCredentialParams(t, cleared)

	// Close 后凭据销毁（内存清零，不留原文）。
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.routes.authMu.Lock()
	cred := c.routes.authCred
	retries := c.routes.authRetries
	c.routes.authMu.Unlock()
	if cred != nil || retries != nil {
		t.Fatalf("Close 后凭据与重试计数应销毁：%+v %v", cred, retries)
	}
}

// ---- 错误消息脱敏：auth_failed 日志零命中凭据原文 ----

func TestAuthFailureLogRedactsCredentials(t *testing.T) {
	logs := captureLogs(t)
	_, tr, c := routeNewContextForTest(t)
	ctx := context.Background()
	_, conn := routeNewPage(t, c, tr)

	if err := c.RegisterHTTPAuth(ctx, core.Credentials{Username: "user", Password: "s3cret-pw"}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}
	// 模拟 CDP 错误文案被 challenge 头污染（含 password= 键值对）。
	conn.mu.Lock()
	conn.callErr = map[string]error{"Fetch.continueWithAuth": errors.New(`Fetch.continueWithAuth 被拒: password=s3cret-pw realm="browsersite"`)}
	conn.mu.Unlock()

	routeEmitAuth(conn, "f1", "http://t.test/auth/basic", "browsersite", "Server")
	routeWaitCall(t, conn, "Fetch.continueWithAuth", "f1")
	routeWaitCond(t, func() bool { return c.RouteStats().CallFailed >= 1 }, "失败应计入 CallFailed")

	if !logsContain(logs, "auth_failed") {
		t.Fatalf("应答失败应记 auth_failed 日志：%v", *logs)
	}
	for _, line := range *logs {
		if strings.Contains(line, "s3cret-pw") {
			t.Fatalf("日志泄漏凭据原文：%s", line)
		}
	}
}
