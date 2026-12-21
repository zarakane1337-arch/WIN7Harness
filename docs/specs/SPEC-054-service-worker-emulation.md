---
id: SPEC-054
title: 支持 Service Worker 控制与离线/限速仿真
status: done
priority: P1
depends-on: [SPEC-049]
source:
  - docs/browser-core-requirements.md#FR-4.3
  - docs/browser-playwright-core-construction.md#M4-10
  - docs/browser-playwright-core-construction.md#M4-11
  - docs/browser-core-m4-plan.md
owner: ds-dev
---

# SPEC-054: 支持 Service Worker 控制与离线/限速仿真

## 背景

SW 缓存会让 Mock 与断言失真，CI 需要离线/弱网复现（需求 §2）。访谈 ⑦ 已定：SW 默认启用，bypass/unregister 为显式 action；限速提供预设档位 + 自定义数值，底层 `emulateNetworkConditions`。只读归属按 SPEC-049 决策表（unregister 一律 deny；bypass 与限速默认保守 deny，复核后定稿）。

## 范围

- 包含：
  - 新建 `internal/browser/page/network_emulation.go`。
  - SW bypass：`Network.setBypassServiceWorker`（per session），显式 action，默认不动 SW。
  - SW unregister：`ServiceWorker.enable` + `ServiceWorker.unregister`（按 origin），显式 action。
  - 离线/限速：`Network.emulateNetworkConditions`，预设 `offline / slow-3G / fast-3G` + 自定义 `latency / download / upload` 数值字段；作用域 per context（对其下全部 session 下发）；支持恢复 neutral。
  - 只读行为按 SPEC-049 决策表执行并写审计。
- 不包含：
  - `browser_network` 的 `sw_bypass/sw_unregister/offline/throttle` action（SPEC-055）。
  - SW 生命周期调试（worker 列表、消息注入）。
  - WebView2（`unsupported_capability`）。

## 验收标准

- [x] AC-1：bypass 开启后 fixture SW 页面的请求绕过 SW 直达网络；unregister 后 `navigator.serviceWorker.getRegistrations()` 为空，且页面重新加载不再被旧 SW 拦截。
- [x] AC-2：`offline` 下 `longpoll.html` 请求失败且页面状态可观察；`slow-3G` 下请求耗时落在预设区间；自定义数值生效；恢复 neutral 后行为恢复正常。
- [x] AC-3：只读模式下按 SPEC-049 决策表：unregister 返回 `read_only`；bypass/限速按定稿结论执行；全部拒绝有审计。
- [x] AC-4：先写失败测试（假 transport）断言参数映射（档位 → latency/throughput 数值）、恢复 neutral、per-session 下发与只读 deny，`-race` 通过。

## 技术说明

- 依赖矩阵结论：`Network.setBypassServiceWorker` 与 `ServiceWorker.unregister` 在 109 的支持状态由 SPEC-049 定；缺则按其降级路径执行。
- SW 用例必须使用独立 context/page 并在结束后 unregister 清理，避免 SW 缓存污染其他 E2E（m4-plan §7）。
- 预设档位的数值表（latency/download/upload）在实现时定稿并写入本票附录，档位名固定。

## 依赖与风险

- 依赖：SPEC-049（矩阵 + 决策表）；fixture 站 `sw.html`/`sw.js`（SPEC-017，已存在，不重建）。
- 风险：SW 注册的异步性导致 unregister 断言抖动——等待 registration 状态稳定后再断言。
- 风险：限速影响同 session 其他并发操作——作用域限定 context 且用后必须恢复。

## 验证方式

```powershell
go test ./internal/browser/core ./internal/browser/page -run 'TestServiceWorker|TestEmulation|TestThrottle' -race -count=1
go test ./internal/browser/core ./internal/browser/page -race -count=1
```

真实浏览器用例使用 `sw.html` 与 `longpoll.html`；完整 E2E 归 SPEC-056。

## 未决问题

- [x] 预设档位具体数值（slow-3G/fast-3G 对应 latency/throughput）——已按 Chromium 官方 network conditions 基准定稿并写入本票附录 A（2026-12-21）。

## 附录 A：预设档位数值表（2026-12-21 定稿）

| 档位 | latency(ms) | download(B/s) | upload(B/s) | offline |
| :-- | --: | --: | --: | :-- |
| offline | 0 | 0 | 0 | true |
| slow-3G | 400 | 51200（≈400Kbps） | 51200（≈400Kbps） | false |
| fast-3G | 150 | 204800（≈1.6Mbps） | 96000（≈750Kbps） | false |
| neutral | 0 | -1（不限） | -1（不限） | false |

出处与换算说明：

- 档位名固定为 `offline / slow-3G / fast-3G / neutral`；常量定义见 `internal/browser/core/network_emulation.go`。
- 对照 Chrome DevTools 网络节流（Network conditions）官方预设基准核对：Slow 3G = 400 ms RTT、下行 400 kbps、上行 400 kbps；Fast 3G = 150 ms RTT、下行 1.6 Mbps、上行 750 kbps（与 DevTools 前端 ThrottlingPresets 及 Puppeteer/Playwright network emulation 同一口径）。
- 带宽换算为 CDP `downloadThroughput/uploadThroughput` 的 bytes/s（1 kbps = 1024/8 B/s）：400 kbps → 51200 B/s；1.6 Mbps → 204800 B/s；750 kbps → 96000 B/s；`-1` 表示该方向不限。
- `offline` = CDP `offline:true`、latency/throughput 取 0；`neutral` = `{"offline":false,"latency":0,"downloadThroughput":-1,"uploadThroughput":-1}`。
- 自定义条件（`Preset` 为空）直传 `latency / downloadThroughput / uploadThroughput`；负 latency、小于 -1 或（非离线时）为 0 的带宽 fail fast；`latency > 0` 且 `downloadThroughput = -1` 同样 fail fast（Chromium 109 下该组合会导致请求挂起，见实现记录）。

## 实现记录

- 日期：2026-12-21
- 状态：**done**
- 代码改动摘要：
  - `internal/browser/core/network_emulation.go`（新增）：`NetworkPreset`（offline/slow-3G/fast-3G/neutral）+ 预设常量、`NetworkConditions`（`Normalize`/`Validate`/`IsNeutral`）、`NetworkEmulator` 可选 Context 扩展接口（含 `CurrentNetworkConditions`）。SPEC-054 不新增错误码，参数非法复用通用结构化错误（`unknown` + Hint）；`Normalize` 拒绝 `latency > 0` 且 `downloadThroughput = -1` 的组合（Chromium 109 挂起怪癖，见下方风险处理）。
  - `internal/browser/core/engine.go`：新增 `CapabilityNetworkEmulation` 并并入 `CapabilitiesM4`；`internal/browser/core/engine_capabilities_test.go` 同步断言（`TestEmulationCapabilityNetworkEmulation`）。
  - `internal/browser/page/network_emulation.go`（新增）：`var _ core.NetworkEmulator = (*Context)(nil)`；`SetServiceWorkerBypass`（全 live session 扇出 `Network.enable` + `Network.setBypassServiceWorker`）、`UnregisterServiceWorkers`（url.Parse 校验 origin，对全部 live page root conn 发 `ServiceWorker.enable` + `ServiceWorker.unregister {"scopeURL": origin+"/"}`）、`EmulateNetwork`（全 live session 扇出 `Network.enable` + `Network.emulateNetworkConditions`，预设/自定义映射与 neutral 恢复）、`CurrentNetworkConditions` 状态查询；单 conn 失败记脱敏日志后继续扇出（全部 conn 失败才返回结构化错误）；closed→detached、调用方取消→canceled、能力位 fail closed→unsupported_capability。
  - `internal/browser/page/engine.go`：`Context` 新增网络仿真状态字段（受 `netMu` 保护）与 `NewPage` 补发钩子 `reapplyNetworkEmulation`（离线/限速非 neutral 或 bypass=true 时对新页 root session 补发；恢复默认后不补发；bypass 与限速同口径）。
  - `internal/browser/page/network_emulation_test.go`（新增）：假 transport 单测 `TestServiceWorker*` / `TestEmulation*` / `TestThrottle*`（预设映射、自定义与非法数值、per-context 多 page+OOPIF 扇出、单 conn 失败隔离、只读 deny/放行与审计、能力位/closed/canceled、NewPage 补发、unregister `scopeURL` 与非法 origin）。
  - `internal/browser/m4_network_emulation_e2e_windows_test.go`（新增，`//go:build windows`）：内联 fixture（静态页取自 `testdata/browsersite`，`/sw.js` 内联复制带 `swprobe=1` 标记应答的脚本）+ `TestServiceWorkerControlE2E`（AC-1）、`TestEmulationOfflineAndThrottleE2E`（AC-2）、`TestEmulationReadOnlyE2E`（AC-3）+ 无浏览器自检 `TestM4NetworkFixture`；SW 用例独立 isolated context 并在 `t.Cleanup` unregister，限速用例 `t.Cleanup` 一律恢复 neutral。
  - `cmd/browsersite/main.go`：`handleServiceWorker` 的 fetch handler 对查询含 `swprobe=1` 的请求 `event.respondWith(new Response(..., {headers:{"x-served-by":"sw"}}))`，其余路径维持透传；未改动 `testdata/browsersite/`。
- 验证命令与结果（2026-12-21，本机 Windows 11 + Chromium 109.0.5414.0）：
  - `go test ./internal/browser/core ./internal/browser/page -run 'TestServiceWorker|TestEmulation|TestThrottle' -race -count=1` → core ok 1.337s、page ok 1.705s（先写失败测试确认缺失符号后实现转绿）。
  - `go test ./internal/browser/core ./internal/browser/page -race -count=1` → core ok 2.216s、page ok 17.912s。
  - `go test ./cmd/browsersite ./cmd/cdp_probe -count=1` → 两个包均 ok。
  - `go vet ./...` → 仅剩既有 `plugins/asr-vosk` 与 `internal/win32` 的 12 条 `possible misuse of unsafe.Pointer`（未触碰文件）；`go vet ./internal/browser/... ./cmd/browsersite ./cmd/cdp_probe` 退出码 0。
  - `gofmt -l internal cmd` → 无输出；`go build ./...`、`GOARCH=386 go build ./internal/...` → 通过。
  - 真机：`WIN7H_CHROMIUM109_DIR=<chromium109 x64 运行时目录> W7H_REQUIRE_BROWSER=1 go test ./internal/browser -run 'TestServiceWorker|TestEmulation|TestThrottle' -count=1 -v` → `TestServiceWorkerControlE2E` PASS（2.64s）、`TestEmulationOfflineAndThrottleE2E` PASS（6.00s；slow-3G 实测 529ms、自定义 latency=700ms 实测 710ms、neutral 实测 3ms）、`TestEmulationReadOnlyE2E` PASS（2.29s）。
- 只读映射实现说明（SPEC-049 附录 A）：
  - R7：`UnregisterServiceWorkers` 只读一律 deny → `read_only` + 审计行 `browser.audit network op=unregister_service_workers result=denied reason=read_only origin=<redact.Text(origin)>`。
  - R8：`SetServiceWorkerBypass(true)` deny → `read_only` + 审计行 `browser.audit network op=set_service_worker_bypass result=denied reason=read_only bypass=true`。
  - R9/R10：`EmulateNetwork` 在规范化后非 neutral（离线或任一带宽/延迟限速，含自定义）deny → `read_only` + 审计行 `browser.audit network op=emulate_network result=denied reason=read_only preset=<preset|custom> offline=... latency=... download=... upload=...`。
  - R11：`EmulateNetwork(neutral)` 放行；`SetServiceWorkerBypass(false)` 视同恢复默认状态（避免残留半配置）只读下放行。两者均在只读下产生 CDP 下发但不写 deny 审计。
  - 只读判定沿用 `engine.localFilesReadOnly()`（非 interactive 一律视为只读）；参数校验在只读判定之前 fail fast；deny 不产生任何 CDP 副作用。
- 已知风险与后续建议：
  - Chromium 109 实测：自定义条件 `latency > 0` 且 `downloadThroughput = -1` 时请求会挂起（20s 超时未返回）；`downloadThroughput` 为正数（如 `1<<20`）时 latency 正常生效（710ms≈700ms）。**处理（2026-12-21 补丁）**：已在 `NetworkConditions.Normalize` 参数校验层 fail fast 拒绝该组合（含 `uploadThroughput` 亦为 -1 的情形），并补假 transport 用例 `latency-with-unlimited-download` / `latency-with-both-unlimited`；`latency = 0` 时单向 `downloadThroughput = -1` 仍合法（测试 `unlimited` 用例保留）。`TestEmulationOfflineAndThrottleE2E` 自定义用例原本即用正带宽（`1<<20`），不受影响。
- CI 影响：无（未改 `.github/workflows/`）。单测位于 `internal/browser/core`、`internal/browser/page`，由现有 `go test ./...` 自动覆盖；新增 Windows 真机用例因现有 e2e 步骤使用 `-run` 白名单（`TestM4HARSmoke|TestM4RouteSmoke` 等，未含 `TestServiceWorker/TestEmulation/TestThrottle`）暂不会被 CI 自动执行，本地已验证通过，建议在 SPEC-057 收尾或后续票中评估是否将其加入 e2e 白名单。
