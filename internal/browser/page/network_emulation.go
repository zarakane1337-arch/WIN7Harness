package page

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"win7harness/internal/browser/core"
	"win7harness/internal/browser/redact"
)

const (
	// networkEmulationCallTimeout 是对单条 session 发 Network/ServiceWorker 命令的超时。
	networkEmulationCallTimeout = 3 * time.Second

	// opSetServiceWorkerBypass / opUnregisterServiceWorkers / opEmulateNetwork
	// 是三个入口的稳定 op 名（审计行与结构化错误共用）。
	opSetServiceWorkerBypass     = "set_service_worker_bypass"
	opUnregisterServiceWorkers   = "unregister_service_workers"
	opEmulateNetwork             = "emulate_network"
	networkEmulationCapabilityZh = "SW 控制与离线/限速"
)

// SPEC-054：Service Worker 控制与离线/限速仿真（NetworkEmulator 实现）。
//
// CDP 映射（SPEC-049 实测，Chromium 109）：
//   - SW bypass：Network.setBypassServiceWorker {"bypass":bool}，扇出到 context 下全部 live session；
//   - SW unregister：ServiceWorker.enable + ServiceWorker.unregister {"scopeURL": origin+"/"}，
//     只对全部 live page 的 root conn 下发（109 参数名是 scopeURL）；
//   - 离线/限速：Network.emulateNetworkConditions，扇出到 context 下全部 live session。
//
// Network 域命令扇出前对每条 conn 幂等补发 Network.enable（对齐 har.go 做法）。

var _ core.NetworkEmulator = (*Context)(nil)

// networkConditionsParams 把规范化的条件映射为 Network.emulateNetworkConditions 参数。
func networkConditionsParams(cond core.NetworkConditions) map[string]interface{} {
	return map[string]interface{}{
		"offline":            cond.Offline,
		"latency":            cond.Latency,
		"downloadThroughput": cond.DownloadThroughput,
		"uploadThroughput":   cond.UploadThroughput,
	}
}

// networkInvalidError 构造参数非法错误（SPEC-054 不新增错误码：通用 unknown + Hint）。
func networkInvalidError(op, reason, hint string) *core.PwError {
	if hint == "" {
		hint = "检查参数后重试"
	}
	return &core.PwError{
		Kind:  core.CodeUnknown,
		Op:    op,
		Cause: errors.New(reason),
		Hint:  hint,
	}
}

// networkCallError 构造 CDP 调用失败的结构化包装错误（SPEC-054 无专用错误码）。
func networkCallError(op, method string, cause error) *core.PwError {
	if cause == nil {
		cause = errors.New(method + " 失败")
	} else {
		cause = fmt.Errorf("%s 失败: %w", method, cause)
	}
	return &core.PwError{
		Kind:  core.CodeUnknown,
		Op:    op,
		Cause: cause,
		Hint:  "检查页面 session 是否存活、CDP 连接状态与 origin 对应注册后重试",
	}
}

// networkEntry 执行入口序（对齐 route.go）：nil guard → ctx 补 Background →
// c.touch() → c.mu 下 closed 检查 → 调用方取消检查。
func (c *Context) networkEntry(op string, ctx context.Context) (context.Context, error) {
	if c == nil {
		return ctx, networkInvalidError(op, "上下文未初始化", "先创建浏览器上下文再操作")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.touch()
	c.mu.Lock()
	if c.closed {
		err := c.closedErrorLocked(op)
		c.mu.Unlock()
		return ctx, err
	}
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return ctx, core.NewCanceled(op, "", err)
	}
	return ctx, nil
}

// networkLiveSessionConns 枚举 context 下全部 live 页面的 root + OOPIF 子 session 连接。
func (c *Context) networkLiveSessionConns() []Conn {
	var conns []Conn
	for _, p := range c.liveRoutePages() {
		conns = append(conns, pageSessionConns(p)...)
	}
	return conns
}

// networkLiveRootConns 枚举 context 下全部 live 页面的 root session 连接（不含 OOPIF）。
func (c *Context) networkLiveRootConns() []Conn {
	var conns []Conn
	for _, p := range c.liveRoutePages() {
		if conn := pageRootConn(p); conn != nil {
			conns = append(conns, conn)
		}
	}
	return conns
}

// pageRootConn 返回页面 root session 连接；带 frameRegistry 时取 root.conn，否则回退 p.conn。
func pageRootConn(p *Page) Conn {
	if p == nil {
		return nil
	}
	if p.frames != nil {
		p.frames.mu.Lock()
		defer p.frames.mu.Unlock()
		if p.frames.root != nil {
			return p.frames.root.conn
		}
		return nil
	}
	return p.conn
}

// callConns 对一组 conn 逐条执行 enableMethod（可空）+ method 调用。
//
// 单 conn 失败只记脱敏日志并继续扇出（route.go 口径）；全部 conn 都失败时返回
// 结构化包装错误，部分成功或没有 conn 时返回 nil。
func (c *Context) callConns(ctx context.Context, op string, conns []Conn, enableMethod, method string, params map[string]interface{}) error {
	attempted, succeeded := 0, 0
	var firstErr error
	for _, conn := range conns {
		if conn == nil {
			continue
		}
		attempted++
		if enableMethod != "" {
			callCtx, cancel := context.WithTimeout(ctx, networkEmulationCallTimeout)
			err := conn.Call(callCtx, enableMethod, nil, nil)
			cancel()
			if err != nil {
				// 与 har.go 的 Network.enable 一致：失败只记录不中断后续下发。
				logf("browser: 网络仿真 %s 失败（已忽略）: %s", enableMethod, redact.Text(err.Error()))
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, networkEmulationCallTimeout)
		err := conn.Call(callCtx, method, params, nil)
		cancel()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			logf("browser: 网络仿真 %s 失败（已忽略）: %s", method, redact.Text(err.Error()))
			continue
		}
		succeeded++
	}
	if err := ctx.Err(); err != nil {
		return core.NewCanceled(op, "", err)
	}
	if attempted > 0 && succeeded == 0 && firstErr != nil {
		return networkCallError(op, method, firstErr)
	}
	return nil
}

// SetServiceWorkerBypass 对 context 下全部 live session 下发 Network.setBypassServiceWorker（SPEC-054）。
//
// 只读映射（SPEC-049 附录 A）：bypass=true 属 R8 deny（read_only + 审计）；
// bypass=false 按 R11 恢复语义视同恢复默认状态，只读下放行。
func (c *Context) SetServiceWorkerBypass(ctx context.Context, bypass bool) error {
	ctx, err := c.networkEntry(opSetServiceWorkerBypass, ctx)
	if err != nil {
		return err
	}
	// 能力门禁 fail closed（WebView2 等未声明引擎返回 unsupported_capability）。
	if err := c.engine.requireCapability(opSetServiceWorkerBypass, networkEmulationCapabilityZh, core.CapabilityNetworkEmulation); err != nil {
		return err
	}
	// 只读判定沿用 localFilesReadOnly() 口径：非 interactive 一律视为只读。
	if bypass && c.engine.localFilesReadOnly() {
		logf("browser.audit network op=%s result=denied reason=read_only bypass=true", opSetServiceWorkerBypass)
		return core.NewReadOnly(opSetServiceWorkerBypass, "开启 Service Worker bypass")
	}
	params := map[string]interface{}{"bypass": bypass}
	if err := c.callConns(ctx, opSetServiceWorkerBypass, c.networkLiveSessionConns(),
		"Network.enable", "Network.setBypassServiceWorker", params); err != nil {
		return err
	}
	c.netMu.Lock()
	c.swBypass = bypass
	c.netMu.Unlock()
	return nil
}

// UnregisterServiceWorkers 按 origin 对全部 live page 的 root conn 下发
// ServiceWorker.enable + ServiceWorker.unregister（SPEC-054）。
//
// Chromium 109 参数名为 scopeURL，值为 origin+"/"（SPEC-049 实测）；
// 只读映射 R7：只读模式一律 deny（read_only + 审计），origin 先脱敏再写审计。
func (c *Context) UnregisterServiceWorkers(ctx context.Context, origin string) error {
	ctx, err := c.networkEntry(opUnregisterServiceWorkers, ctx)
	if err != nil {
		return err
	}
	if err := c.engine.requireCapability(opUnregisterServiceWorkers, networkEmulationCapabilityZh, core.CapabilityNetworkEmulation); err != nil {
		return err
	}
	normalized, err := normalizeServiceWorkerOrigin(origin)
	if err != nil {
		return err
	}
	if c.engine.localFilesReadOnly() {
		logf("browser.audit network op=%s result=denied reason=read_only origin=%s",
			opUnregisterServiceWorkers, redact.Text(normalized))
		return core.NewReadOnly(opUnregisterServiceWorkers, "注销 Service Worker（"+redact.Text(normalized)+"）")
	}
	params := map[string]interface{}{"scopeURL": normalized + "/"}
	return c.callConns(ctx, opUnregisterServiceWorkers, c.networkLiveRootConns(),
		"ServiceWorker.enable", "ServiceWorker.unregister", params)
}

// normalizeServiceWorkerOrigin 校验并规范化 origin：仅接受 http/https 的
// scheme://host[:port] 形态（可带单个尾斜杠），非法输入 fail fast 返回结构化错误。
func normalizeServiceWorkerOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", networkInvalidError(opUnregisterServiceWorkers, "origin 不能为空",
			"传入形如 http://host:port 的 origin（http/https，不含路径、查询或片段）")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", networkInvalidError(opUnregisterServiceWorkers, "origin 解析失败："+redact.Text(err.Error()),
			"传入形如 http://host:port 的 origin（http/https，不含路径、查询或片段）")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", networkInvalidError(opUnregisterServiceWorkers, "origin 仅支持 http/https",
			"传入形如 http://host:port 的 origin（http/https，不含路径、查询或片段）")
	}
	if u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", networkInvalidError(opUnregisterServiceWorkers, "origin 格式非法（只允许 scheme://host[:port]）",
			"传入形如 http://host:port 的 origin（http/https，不含路径、查询或片段）")
	}
	return scheme + "://" + strings.ToLower(u.Host), nil
}

// EmulateNetwork 对 context 下全部 live session 下发 Network.emulateNetworkConditions（SPEC-054）。
//
// 只读映射（SPEC-049 附录 A）：R9（离线）/R10（限速）deny（read_only + 审计）；
// R11：neutral（offline=false、latency=0、throughput=-1）视同恢复默认状态，只读下放行。
func (c *Context) EmulateNetwork(ctx context.Context, cond core.NetworkConditions) error {
	ctx, err := c.networkEntry(opEmulateNetwork, ctx)
	if err != nil {
		return err
	}
	if err := c.engine.requireCapability(opEmulateNetwork, networkEmulationCapabilityZh, core.CapabilityNetworkEmulation); err != nil {
		return err
	}
	norm, err := cond.Normalize()
	if err != nil {
		return err // 非法档位/数值 fail fast，不产生 CDP 副作用
	}
	if !norm.IsNeutral() && c.engine.localFilesReadOnly() {
		preset := string(norm.Preset)
		if preset == "" {
			preset = "custom"
		}
		logf("browser.audit network op=%s result=denied reason=read_only preset=%s offline=%t latency=%d download=%d upload=%d",
			opEmulateNetwork, preset, norm.Offline, norm.Latency, norm.DownloadThroughput, norm.UploadThroughput)
		return core.NewReadOnly(opEmulateNetwork, "设置离线/限速条件（"+preset+"）")
	}
	if err := c.callConns(ctx, opEmulateNetwork, c.networkLiveSessionConns(),
		"Network.enable", "Network.emulateNetworkConditions", networkConditionsParams(norm)); err != nil {
		return err
	}
	c.netMu.Lock()
	c.networkCond = norm
	c.networkHasCond = true
	c.netMu.Unlock()
	return nil
}

// CurrentNetworkConditions 返回当前生效的网络条件与是否已设置（SPEC-054）。
func (c *Context) CurrentNetworkConditions() (core.NetworkConditions, bool) {
	if c == nil {
		return core.NetworkConditions{}, false
	}
	c.netMu.Lock()
	defer c.netMu.Unlock()
	return c.networkCond, c.networkHasCond
}

// reapplyNetworkEmulation 把当前在效的网络条件与 SW bypass 补发给新建页面（SPEC-054，
// 镜像 NewPage 的 routes 补发钩子）。
//
// 口径：仅在条件非 neutral 或 bypass=true 时补发（恢复默认后新页无需下发）；
// bypass 与离线/限速同口径一并补发，避免同一 context 内新旧页面 SW 行为不一致。
func (c *Context) reapplyNetworkEmulation(ctx context.Context, p *Page) {
	if c == nil || p == nil {
		return
	}
	c.netMu.Lock()
	cond, hasCond := c.networkCond, c.networkHasCond
	bypass := c.swBypass
	c.netMu.Unlock()

	conns := pageSessionConns(p)
	if len(conns) == 0 {
		return
	}
	if hasCond && !cond.IsNeutral() {
		_ = c.callConns(ctx, opEmulateNetwork, conns,
			"Network.enable", "Network.emulateNetworkConditions", networkConditionsParams(cond))
	}
	if bypass {
		_ = c.callConns(ctx, opSetServiceWorkerBypass, conns,
			"Network.enable", "Network.setBypassServiceWorker", map[string]interface{}{"bypass": true})
	}
}
