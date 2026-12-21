---
id: SPEC-053
title: 支持 HTTP Auth 自动应答
status: done
priority: P1
depends-on: [SPEC-049, SPEC-052]
source:
  - docs/browser-core-requirements.md#FR-4.3
  - docs/browser-playwright-core-construction.md#M4-09
  - docs/browser-core-m4-plan.md
owner: unassigned
---

# SPEC-053: 支持 HTTP Auth 自动应答

## 背景

内网 OA 大量使用 HTTP Basic/NTLM 挑战，自动化需要一次提供凭据后自动完成登录（需求 §2）。访谈 ⑤ 已定：凭据由调用参数传入、仅内存使用、不落盘不进配置；context 绑定自动应答，重复挑战 3 次上限后放行 401，防死循环。

## 范围

- 包含：
  - `Fetch.authRequired` 事件触发 `Fetch.continueWithAuth` 应答；凭据绑定到 context，内存持有，注册/触发路径全部过 SPEC-050 脱敏。
  - 同一 realm 挑战重试上限 3 次；超限后 `continueWithAuth` 空 response 放行 401，不重试、不挂死。
  - 只读模式：注册凭据即返回 `read_only`。
  - 凭据注销（清除绑定）接口，context 关闭时随上下文销毁。
- 不包含：
  - 凭据落盘、配置预置、DPAPI 加密（访谈 ⑤ 明确不做；M5-06 的 storageState 加密是另一条线）。
  - `browser_network` 的 `auth` action（SPEC-055）。
  - 表单登录（现有 Locator 能力已覆盖）。
  - WebView2（`unsupported_capability`）。

## 验收标准

- [x] AC-1：注册凭据后访问 `/auth/basic`，正确凭据自动应答成功登录（`/auth/check` 可达）；凭据不出现在任何日志、审计或产物中。
- [x] AC-2：错误凭据场景同一 realm 挑战至多重试 3 次，之后空 response 放行 401，页面显示 `#need-auth`，流程不挂死。
- [x] AC-3：只读模式注册即返回 `read_only`，不产生浏览器副作用；未注册凭据时 `authRequired` 默认空应答，行为等同 M3。
- [x] AC-4：先写失败测试（假 transport）断言事件到 `continueWithAuth` 的调用序列、重试计数、上限放行、只读 deny，`-race` 通过。

## 技术说明

- 落点：`page/route.go` auth 分支 + `core/route.go` 类型；复用 SPEC-052 的 Fetch 事件分发与 session 作用域。
- 依赖矩阵结论：`Fetch.continueWithAuth` 的 109 支持状态由 SPEC-049 定；若 partial/unsupported，按 SPEC-049 写明的降级路径执行（例如仅返回 401 提示 + 结构化错误码）。

## 依赖与风险

- 依赖：SPEC-052（Fetch 事件分支）、SPEC-050（脱敏）、SPEC-049（矩阵 + 决策表）。
- 风险：凭据经错误消息泄漏（如把 challenge 头原样进日志）——全部错误消息过脱敏引擎。
- 风险：多 page 同 realm 并发挑战——按 context 统一计数，避免重复消耗重试预算。

## 验证方式

```powershell
go test ./internal/browser/core ./internal/browser/page -run 'TestAuth|TestFetchAuth' -race -count=1
go test ./internal/browser -run 'TestM4E2EAuth' -count=1 -v
```

真实浏览器用例使用 fixture 站 `/auth/basic`（`cmd/browsersite/main.go:230`，凭据见 `main.go:111`），正确/错误凭据两组；完整 E2E 归 SPEC-056。

## 未决问题

- 无阻断问题。凭据在内存中的生命周期与 context 一致；不提供跨 context 共享。

## 实现记录（2026-12-21）

- **core 契约**（`internal/browser/core/route.go`）：新增 `Credentials{Username,Password}` 与可选 Context 扩展接口 `HTTPAuthProvider{RegisterHTTPAuth/ClearHTTPAuth}`（沿 `Router` 先例，调用方对 `core.Context` 类型断言）；`core/errors.go` 新增 `auth_failed` 稳定错误码与 `NewAuthFailed`（SPEC-049 附录 B 归属本票）；`core/route_test.go` 的 `routeStub` 补契约锁与 `TestAuthErrorConstructor`。fake 包与 `Router` 同口径不实现该可选接口（契约锁在 stub 侧）。
- **page 实现**（`internal/browser/page/route.go`）：`Fetch.enable` 恒带 `handleAuthRequests:true`（无规则但已注册凭据时以 guard 全量形态 `*` 启用）；`handleFrameEvent`/`handleEvent` 新增 `Fetch.authRequired` 分支 → `routeObserveAuth`，复用 Context 级有界队列（`routePausedEvent` 加 `auth` 种类字段），队列满/无归属 context fail-open 走 `continueWithAuth(Default)` 空应答；消费分支 `routeHandleAuth`：无凭据→Default，有凭据且同 origin+realm 计数<3→ProvideCredentials（计数按 Context 统一、键=origin+realm，`RouteStats` 暴露 `auth_answered`/`auth_exhausted`），≥3→Default 放行 401；动态只读时已注册凭据降级空应答+一次性审计（仿 `routeDowngrade` 口径，恢复交互可继续应答）；`RegisterHTTPAuth` 能力门禁复用 `CapabilityRoute`、只读 deny 返回 `read_only`+审计；凭据存 Context 内存字段，`Context.shutdown` 一并销毁；auth 失败文案统一过 `redact.Text`（`NewAuthFailed` 的 cause 先脱敏），凭据值绝不进任何日志/审计原文；`Fetch.authRequired` 不进 HAR（HAR 只采集 `Network.*`，无需改动）。
- **测试先行**：`page/route_auth_test.go` 先行落地（红灯证据：`RegisterHTTPAuth`/`AuthAnswered`/`authMu` 未定义编译失败），实现后 `go test ./internal/browser/core ./internal/browser/page -run 'TestAuth|TestFetchAuth' -race -count=1` 全绿；`route_fetch_test.go` 的 `routeAssertEnable` 同步改为断言 `handleAuthRequests=true`。
- **E2E**（`internal/browser/m4_auth_e2e_windows_test.go`）：`TestM4E2EAuthBasicAutoLogin`（AC-1，全新 isolated context，`#protected` 可见、`/auth/check` 回 `{"ok":true}`、日志零命中 `user:pass` 明文与 base64 形态）与 `TestM4E2EAuthWrongCredentialsRetryBudget`（AC-2，错误凭据重试 3 次后空应答放行 401、`#need-auth` 可见、30s 超时口径不挂死、同 realm 子资源直接 401）；两组各自全新引擎 profile + isolated context（Chrome profile 缓存成功 Basic 凭据，109 无清除命令）。本机经 `WIN7H_CHROMIUM109_DIR` 指向既有 Chromium 109 运行时实测两组 PASS（3.14s / 2.65s）；缺运行时环境按既有约定 Skip（`W7H_REQUIRE_BROWSER=1` 则 Fatal）。fixture 为 cmd/browsersite auth 端点的测试内联副本（凭据 user/pass、realm `browsersite`）。
- **回归**：`go test ./internal/browser/... -count=1`、core/page 全量 `-race`、`go build ./...`、`go vet` 全通过；含 Chromium 109 的 `internal/browser` 全量真机套件（144s）无回归。未修改 CI workflow。
- **独立复核**（ds-test，2026-12-21）：重跑两条验收命令（`-race` 单测 ok；E2E 借用主仓 Chromium 109 运行时实测两组 PASS）、`internal/browser` 全量回归、`gofmt`/`go vet`（本票范围）通过；全量 diff 审读确认凭据原文仅出现在发往浏览器的 CDP 参数与 authWipe 清零点，无任何日志/审计/错误文案泄漏路径；重试预算 Context 级共享、fail-open、只读 deny、shutdown 销毁、锁序与 atomic 使用均确认正确。结论：通过，无阻断或重要问题（4 条次要观察项已在复核报告记录，均不构成缺陷）。
- **CI 影响：待评估** —— 变更：新增真机门控用例 `TestM4E2EAuthBasicAutoLogin`/`TestM4E2EAuthWrongCredentialsRetryBudget`（`internal/browser/m4_auth_e2e_windows_test.go`），现有 `e2e-browser` workflow 的 `-run` 模式与 required 清单均未覆盖；命令与出处：`go test ./internal/browser -run 'TestM4E2EAuth' -count=1 -v`（票据「验证方式」）；本地结果：设 `WIN7H_CHROMIUM109_DIR` 后两组 PASS（3.03s / 2.61s，独立复核复测）；影响范围：`internal/browser` 的 e2e-browser job 候选。是否纳入 required 交 stage-ci 在阶段收口时统一决定。
