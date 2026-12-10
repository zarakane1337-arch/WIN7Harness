# 插件市场架构 / Plugin Marketplace Architecture

状态：**M1/M2 已实现（SPEC-001~012）；未决问题见 [specs/index.md](specs/index.md) §6**
关联需求：[requirements.md](requirements.md)
关联规范：[plugin-spec.md](plugin-spec.md)
决策记录：[decisions.md](decisions.md)

## 1. 目标与边界

在**不新增进程内插件运行时**的前提下，把插件实现为「带清单的 MCP 服务包」：

- Go 主程序负责下载、验签、解压、依赖解析、配置、生命周期和 UI。
- 插件本体是独立子进程（MCP stdio），复用现有 `internal/mcp` 启动与注册。
- 权限、工具预算、信任标记、ask/auto/plan 全部沿用现有实现。
- 兼容 Win7 SP1、离线/内网、amd64/386、静态单文件交付。

明确不做：Go `plugin` 包、`.dll`/`.so` 加载、UI 面板/主题包、运行时自动安装、后台静默更新。

## 2. 与现有架构的关系

```mermaid
flowchart LR
  UI["WebView2 设置→扩展→插件市场"]
  WC["internal/webchat<br/>pages / bindings / market"]
  PL["internal/plugin<br/>manifest / index / install / deps / lifecycle"]
  CFG["internal/core<br/>Config.Plugins"]
  MCP["internal/mcp<br/>Boot / StartOne / RegisterDynamic"]
  TOOLS["internal/tools<br/>Registry / 权限 / external 标记"]
  AG["internal/agent<br/>工具集刷新 / ask-auto-plan"]
  NET["internal/llm / update 网络栈<br/>TLS / 代理 / 企业 CA"]

  UI --> WC
  WC --> PL
  WC --> MCP
  PL --> CFG
  PL --> NET
  MCP --> TOOLS
  TOOLS --> AG
```

插件不是新的一层，而是 **MCP 的打包与生命周期层**。

## 3. 新增包与文件

```text
internal/plugin/
  manifest.go     清单结构、严格解析、校验、转 core.MCPServer
  index.go        索引结构、拉取、缓存、搜索、条目校验
  verify.go       Ed25519 验签、SHA256、公钥指纹
  install.go      ZIP 下载/解压/安全校验/原子落盘/失败清理
  deps.go         插件间依赖解析、循环检测、卸载保护
  runtime.go      外部运行时检测（node/python/…）
  lifecycle.go    启停、升级、回滚、卸载
  paths.go        插件目录、版本目录、临时目录、索引缓存
  *_test.go       单元与集成测试
internal/webchat/
  pages.go        新增 pluginMarket / installPlugin / togglePlugin / uninstallPlugin / rollbackPlugin
  webchat_windows.go  绑定
  web/app.js      市场页交互
  web/test_probe.js / verify_ui.js  静态与绑定检查
internal/core/
  config_types.go     PluginConfig + Config.Plugins
  config_defaults.go  深拷贝
  config_validate.go  ID/版本/去重校验
```

## 4. 数据模型

### 4.1 配置

```go
type PluginConfig struct {
    ID       string `json:"id"`
    Version  string `json:"version"`
    Enabled  bool   `json:"enabled"`
    Previous string `json:"previous,omitempty"` // 回滚目标版本
    Source   string `json:"source,omitempty"`   // registry | local
}
```

- 只存 ID/版本/状态，不存绝对路径；路径由 `core.LocalDataDir()/plugins/<id>` 推导，兼容便携模式。
- 旧配置无 `plugins` 字段时按空列表处理。
- 配置深拷贝必须复制切片，避免多会话共享底层数组。

### 4.2 目录

```text
%LOCALAPPDATA%\Win7Harness\plugins\
  <id>\
    <version>\          # 当前与上一版
    current.json        # 可选：当前版本指针
  .index\
    index.json          # 上次成功索引
    meta.json           # URL / ETag / fetched_at
  .tmp\
```

## 5. 安装流水线

```mermaid
sequenceDiagram
  participant U as 用户
  participant UI as webchat
  participant P as internal/plugin
  participant N as 网络
  participant FS as 文件系统
  participant M as mcp

  U->>UI: 点击安装
  UI->>P: Install(id, version)
  P->>N: 下载 zip（或读取本地文件）
  N-->>P: bytes
  P->>P: SHA256 对比索引
  P->>P: 验作者签名（清单）
  P->>P: 依赖解析 + 运行时检测
  P->>FS: 解压到 .tmp（路径/类型/大小校验）
  P->>P: 二次校验清单与文件
  P->>FS: 原子重命名到 <id>/<version>
  P->>P: 写 Config.Plugins（默认禁用）
  U->>UI: 确认启用
  UI->>M: 检查运行态
  M-->>UI: 空闲
  UI->>M: Boot(合并后的 MCP 列表)
  M-->>UI: 状态 + 工具数
```

关键顺序：

1. **先校验后落盘**：任何解压内容在通过路径/类型/大小校验前不进入最终目录。
2. **临时目录 + 原子重命名**：同卷 `os.Rename`，失败不污染现有版本。
3. **配置最后写**：配置保存失败则删除新目录。
4. **默认禁用**：安装成功不等于启动；启用是独立动作。
5. **运行态保护**：启用/禁用/卸载/回滚前检查会话与工具运行态，运行中直接拒绝。

## 6. 安全校验（ZIP）

安装器必须在解压前检查条目元数据，不能先解压再检查：

- 名称：拒绝空名、绝对路径、盘符（`C:`）、UNC（`\\`）、`..`、以 `/` 或 `\` 开头。
- 类型：只允许普通文件与目录；拒绝符号链接、硬链接、设备文件。
- 数量与大小：文件数 ≤ 2000；单文件 ≤ 64 MB；总量 ≤ 256 MB；压缩比异常（> 200:1）拒绝。
- 路径归一化后必须仍在目标根目录内（`filepath.Rel` 不出现 `..`）。
- 根目录唯一清单；清单 `id` 与目标目录一致。
- 解压后再次校验实际文件类型（防止声明与内容不一致）。

## 7. 索引与市场

### 7.1 读取

- `index.json` 可来自官方 URL 或用户配置 URL。
- 拉取带超时（≤ 10s）、条件请求（ETag/Last-Modified）、磁盘缓存。
- 拉取失败时使用缓存并标记“离线/过期”，不阻塞启动。
- 解析失败不回退到空索引，避免误显示“无插件”。

### 7.2 搜索

- 客户端内存过滤：ID、名称、描述、作者、标签。
- 不依赖服务端搜索，保持离线可用。

### 7.3 条目一致性

安装时以**索引条目**为准校验：

- `sha256` 与实际包一致。
- `author_pubkey` 与清单签名公钥一致。
- `version` 与清单一致。
- `min_app_version` 不高于当前 `core.Version`。

## 8. 依赖解析

- 输入：目标插件 + 当前索引 + 已安装列表。
- 只允许同一索引源内依赖，避免跨源信任混乱。
- 算法：递归收集依赖 → 检查 semver 范围 → 冲突/循环/缺失则失败。
- 不追求通用 SAT 求解；首版采用“每个 ID 只允许一个版本”的简单模型。
- 卸载：若存在已安装插件依赖目标，拒绝并列出依赖者。
- 升级：依赖者版本范围必须仍被新版本满足，否则拒绝。

## 9. 运行时检测

- 清单声明 `runtime: [{command, min_version}]`。
- 检测：`exec.LookPath` + `command --version` 解析；失败或不满足则阻止安装/启用。
- 允许插件随包携带可执行文件，但相对路径必须落在插件目录内。
- 不自动下载、不修改 PATH、不代装运行时。

## 10. 与 MCP 启动链路合并

```go
// 伪代码
specs := append([]core.MCPServer{}, cfg.MCPServers...)
for _, p := range enabledPlugins(cfg.Plugins) {
    m, err := plugin.MCPSpec(p) // Name = "plugin_" + p.ID
    if err != nil { ... }
    if nameConflict(specs, m.Name) { ... }
    specs = append(specs, m)
}
statuses := mcp.Boot(specs, cfg.SandboxMode)
```

- 保留前缀 `plugin_` 防止与普通 MCP 混淆。
- 名称冲突时拒绝启动该插件，不替换已有连接。
- 单插件失败只影响自身；`mcp.Boot` 逐项返回状态。
- 工具名由 `mcp.toolNameFor` 生成：`mcp_plugin_<id>_<tool>`。
- 共享现有预算：64 工具 / 128 KB schema / 16000 描述字符。
- `tools.RegisterDynamic` 已禁止覆盖内建工具；冲突时降级并记录。

## 11. UI 接入

扩展页新增「插件市场」区域/页签：

- 已安装：名称、版本、作者指纹、权限、依赖、启用状态、连接状态、最近错误、更新/回滚/卸载按钮。
- 市场：搜索框、条目列表、安装按钮、版本选择、权限摘要。
- 本地导入：文件选择 + 安装。
- 操作期间禁用生命周期按钮；运行中给出明确提示。
- 所有后端方法通过现有 `w.Bind` 方式注册，命名与 `installMCP`/`reloadMCP` 保持一致。

## 12. 失败模型与回滚

| 阶段 | 失败处理 |
| :--- | :--- |
| 下载 | 删除临时文件，保留旧版本 |
| 验签/哈希 | 拒绝，保留旧版本，记录原因 |
| 解压校验 | 删除临时目录，保留旧版本 |
| 原子落盘 | 删除临时目录，保留旧版本 |
| 配置保存 | 删除新目录，恢复旧配置 |
| 启用失败 | 保持禁用状态，显示错误 |
| 卸载失败 | 停止进程后重试；仍失败则恢复目录与配置 |
| 升级失败 | 保留当前版本与上一版，可回滚 |

## 13. 安全边界

- 插件与普通 MCP 一样是**用户权限下的任意代码**，不是沙箱。
- 权限声明是告知，不是强制；文档与 UI 不得暗示隔离。
- 作者签名证明“谁发布”，不证明“代码安全”；审核负责最低质量与恶意行为筛查。
- 索引必须签名（ADR-013）：客户端内置官方 registry 公钥，私有源显式导入公钥；索引被替换时可被检出。
- 插件工具输出按不可信内容处理，沿用现有 `external` 标记与长度限制。

## 14. 测试策略

| 层 | 内容 |
| :--- | :--- |
| 单元 | 清单解析、严格字段、ID 校验、路径穿越、ZIP 炸弹、签名、哈希、semver、依赖循环 |
| 集成 | 临时目录安装/卸载/升级/回滚；配置保存失败；运行态拒绝 |
| MCP | 合并启动、名称冲突、单插件失败隔离、工具预算 |
| UI | `test_probe.js` 绑定检查；`verify_ui.js` 静态检查；市场页交互 |
| 系统 | Win7 SP1 x64 / 386 自检与 UI 探针 |

## 15. 分期落地映射

| 里程碑 | 代码范围 |
| :--- | :--- |
| M1 | `manifest.go`、`install.go`（本地）、`paths.go`、配置字段、卸载、MCP 合并 |
| M2 | `index.go`、`verify.go`、市场页、一键安装/更新 |
| M3 | `deps.go`、`runtime.go`、升级/回滚、运行态保护 |
| M4 | `docs/plugin-spec.md`、`scripts/plugin_index_check.ps1`/Go 工具、示例 index/插件 |
| M5 | Win7 验证与证据归档 |
