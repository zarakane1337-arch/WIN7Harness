//go:build windows

package browser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"win7harness/internal/core"

	pwcore "win7harness/internal/browser/core"
	"win7harness/internal/browser/page"
)

// SPEC-053（HTTP Auth 自动应答）的真机 E2E（AC-1/AC-2）。完整 M4 端到端回归归 SPEC-056。
//
// fixture 与 cmd/browsersite 的 handleAuthBasic/handleAuthCheck 语义一致
// （测试内联副本，避免 internal/browser import cmd 包）：凭据 user/pass，
// 401 时回 WWW-Authenticate: Basic realm="browsersite" 与 #need-auth，
// 成功回 #protected；/auth/check 成功回 {"ok":true}。
//
// 两组用例各自使用全新 isolated context + 全新引擎 profile：Chrome 会把成功
// 应答过的 Basic 凭据缓存在 profile 认证缓存（109 无清除命令），同 realm 不再
// 挑战——正确/错误凭据两组绝不可共用 context 或 profile。
const (
	authFixtureUser  = "user"
	authFixturePass  = "pass"
	authFixtureRealm = `Basic realm="browsersite"`
)

func authFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/basic", func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != authFixtureUser || pass != authFixturePass {
			w.Header().Set("WWW-Authenticate", authFixtureRealm)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "<!doctype html><meta charset=\"utf-8\"><title>401</title><h1 id=\"need-auth\">需要登录</h1>\n")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><meta charset=\"utf-8\"><title>已登录</title><h1 id=\"protected\">受保护页面</h1><p id=\"who\">"+user+"</p>\n")
	})
	mux.HandleFunc("/auth/check", func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != authFixtureUser || pass != authFixturePass {
			w.Header().Set("WWW-Authenticate", authFixtureRealm)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// authWaitMarker 轮询页面直到 #protected 或 #need-auth 出现，返回命中的标记。
//
// 超时即失败——断言自动应答流程不挂死（AC-2 的超时口径）。
func authWaitMarker(t *testing.T, p *page.Page, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		marker := ""
		_ = p.EvalJS(ctx, `document.getElementById('protected') ? 'protected' : (document.getElementById('need-auth') ? 'need-auth' : '')`, &marker)
		cancel()
		if marker != "" {
			return marker
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("页面标记在 %s 内未出现（自动应答流程疑似挂死）", timeout)
	return ""
}

// authAssertNoCredentialLeak 断言产物与日志零命中凭据原文（明文与 Basic base64 两种形态）。
func authAssertNoCredentialLeak(t *testing.T, extra ...string) {
	t.Helper()
	needle := "user:pass"
	b64 := "dXNlcjpwYXNz" // base64("user:pass")
	for _, line := range core.RecentLogs() {
		if strings.Contains(line, needle) || strings.Contains(line, b64) {
			t.Fatalf("日志泄漏凭据原文：%s", line)
		}
	}
	for _, art := range extra {
		if strings.Contains(art, needle) || strings.Contains(art, b64) {
			t.Fatalf("产物泄漏凭据原文：%s", art)
		}
	}
}

// TestM4E2EAuthBasicAutoLogin 是 AC-1 的真机验收：注册正确凭据后访问
// /auth/basic 自动应答成功登录，/auth/check 可达，凭据零命中日志。
func TestM4E2EAuthBasicAutoLogin(t *testing.T) {
	srv := authFixtureServer(t)
	requireChromium109(t)
	m := e2eManager(t)
	cfg := e2eConfig()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	eng, err := m.CoreEngine(ctx, cfg)
	if err != nil {
		t.Fatalf("CoreEngine: %v", err)
	}
	// 全新 isolated context：不复用任何既有凭据缓存。
	cRaw, err := eng.NewContext(ctx, pwcore.ContextOptions{Isolated: true})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	defer cRaw.Close(context.Background())
	provider, ok := cRaw.(pwcore.HTTPAuthProvider)
	if !ok {
		t.Fatalf("Context 未实现 core.HTTPAuthProvider：%T", cRaw)
	}
	if err := provider.RegisterHTTPAuth(ctx, pwcore.Credentials{
		Username: authFixtureUser, Password: authFixturePass,
	}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}

	cp, err := cRaw.NewPage(ctx, pwcore.PageOptions{})
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	p := cp.(*page.Page)
	if err := p.Goto(ctx, srv.URL+"/auth/basic", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("Goto /auth/basic: %v", err)
	}
	if marker := authWaitMarker(t, p, 30*time.Second); marker != "protected" {
		t.Fatalf("自动应答后应进入受保护页，实际标记 %q", marker)
	}

	// /auth/check 可达（AC-1 的第二断言）：同源 fetch 携带自动应答后的凭据。
	probe := `(function(){
  window.__authCheck = null;
  fetch('/auth/check').then(function (r) {
    return r.text().then(function (b) { window.__authCheck = { status: r.status, body: b }; });
  }).catch(function (e) { window.__authCheck = { status: 0, body: String(e) }; });
})()`
	if err := p.EvalJS(ctx, probe, nil); err != nil {
		t.Fatalf("EvalJS 启动 /auth/check 探针失败：%v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		check := evalValue[map[string]interface{}](t, p, "window.__authCheck")
		if check != nil {
			if check["status"] != float64(200) || check["body"] != `{"ok":true}` {
				t.Fatalf("/auth/check 应答异常：%+v", check)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/auth/check 探针未在期限内返回（15s）")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 产物/日志零命中凭据原文（AC-1 脱敏断言）。
	authAssertNoCredentialLeak(t)
}

// TestM4E2EAuthWrongCredentialsRetryBudget 是 AC-2 的真机验收：错误凭据
// 同 realm 重试至多 3 次后空 response 放行 401，页面显示 #need-auth，不挂死。
func TestM4E2EAuthWrongCredentialsRetryBudget(t *testing.T) {
	srv := authFixtureServer(t)
	requireChromium109(t)
	// 全新引擎（独立 profile）：正确凭据组缓存过的 realm 不会再挑战。
	m := e2eManager(t)
	cfg := e2eConfig()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	eng, err := m.CoreEngine(ctx, cfg)
	if err != nil {
		t.Fatalf("CoreEngine: %v", err)
	}
	cRaw, err := eng.NewContext(ctx, pwcore.ContextOptions{Isolated: true})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	defer cRaw.Close(context.Background())
	provider, ok := cRaw.(pwcore.HTTPAuthProvider)
	if !ok {
		t.Fatalf("Context 未实现 core.HTTPAuthProvider：%T", cRaw)
	}
	if err := provider.RegisterHTTPAuth(ctx, pwcore.Credentials{
		Username: authFixtureUser, Password: "wrong-pass",
	}); err != nil {
		t.Fatalf("RegisterHTTPAuth: %v", err)
	}

	cp, err := cRaw.NewPage(ctx, pwcore.PageOptions{})
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	p := cp.(*page.Page)
	if err := p.Goto(ctx, srv.URL+"/auth/basic", pwcore.GotoOptions{WaitUntil: pwcore.WaitUntilLoad}); err != nil {
		t.Fatalf("Goto /auth/basic: %v", err)
	}
	// 超时口径：重试 3 次后空应答放行 401，流程必须在期限内落到 #need-auth。
	if marker := authWaitMarker(t, p, 30*time.Second); marker != "need-auth" {
		t.Fatalf("错误凭据耗尽预算后应放行 401（#need-auth），实际标记 %q", marker)
	}

	// 预算按 Context 统一：同 realm 的后续子资源挑战直接空应答，无新一轮重试。
	probe := `(function(){
  window.__authRetry = null;
  fetch('/auth/basic').then(function (r) {
    window.__authRetry = { status: r.status };
  }).catch(function (e) { window.__authRetry = { status: 0 }; });
})()`
	if err := p.EvalJS(ctx, probe, nil); err != nil {
		t.Fatalf("EvalJS 启动重试探针失败：%v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		retry := evalValue[map[string]interface{}](t, p, "window.__authRetry")
		if retry != nil {
			if retry["status"] != float64(401) {
				t.Fatalf("预算耗尽后子资源应放行 401：%+v", retry)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("重试探针未在期限内返回（15s）")
		}
		time.Sleep(100 * time.Millisecond)
	}

	authAssertNoCredentialLeak(t)
}
