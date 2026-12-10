# 插件规范 / Plugin Package & Registry Spec

状态：**草案（待复核）**
版本：`schema_version = 1`
关联：[requirements.md](requirements.md) · [architecture.md](architecture.md) · [decisions.md](decisions.md)

本文定义插件 ZIP、清单、签名、索引和上架流程。示例均为规范草案，字段以本文为准。

## 1. 术语与约定

- 所有 JSON 使用 UTF-8、无 BOM。
- 时间使用 RFC 3339 UTC。
- 版本使用 [SemVer 2.0.0](https://semver.org/)。
- 客户端对未知字段**严格拒绝**（便于演进时显式升级 `schema_version`）。
- 保留前缀：MCP 服务名 `plugin_<id>`；工具名 `mcp_plugin_<id>_<tool>`。

## 2. 包结构

```text
my-plugin-1.2.0.zip
  harness-plugin.json     # 必需，根目录唯一
  plugin.sig.json         # 必需，作者签名
  bin/                    # 可选，随包程序
  server/                 # 可选，脚本
  README.md               # 可选
```

规则：

- 清单必须在 ZIP 根目录，不能嵌套在子目录。
- 不允许绝对路径、盘符、UNC、`..`、符号链接、硬链接、设备文件。
- 文件数 ≤ 2000；单文件 ≤ 64 MB；解压总量 ≤ 256 MB；压缩比 > 200:1 拒绝。
- 包内不得包含自动更新器、下载器或自解压脚本（审核拒绝项）。

## 3. 清单 `harness-plugin.json`

### 3.1 字段

| 字段 | 类型 | 必需 | 说明 |
| :--- | :--- | :-- | :--- |
| `schema_version` | int | 是 | 清单结构版本，当前 `1` |
| `id` | string | 是 | `[a-z0-9][a-z0-9_-]{0,47}`，全局唯一 |
| `name` | string | 是 | 展示名，≤ 64 字符 |
| `version` | string | 是 | SemVer |
| `description` | string | 是 | ≤ 500 字符 |
| `author` | string | 是 | 作者/组织名，≤ 64 字符 |
| `homepage` | string | 否 | HTTPS URL |
| `license` | string | 否 | SPDX 标识 |
| `api_version` | int | 是 | 插件使用的 Harness 插件 API 版本，当前 `1` |
| `min_app_version` | string | 是 | 最低 WIN7 Harness 版本（SemVer） |
| `permissions` | string[] | 是 | 见 §4，可为空数组 |
| `dependencies` | object[] | 否 | 见 §5 |
| `runtime` | object[] | 否 | 见 §6 |
| `mcp` | object | 是 | 见 §7 |
| `tags` | string[] | 否 | ≤ 8 个，每个 ≤ 24 字符 |

### 3.2 示例

```json
{
  "schema_version": 1,
  "id": "sqlite-explorer",
  "name": "SQLite Explorer",
  "version": "1.2.0",
  "description": "只读查询工作区内的 SQLite 数据库。",
  "author": "example-org",
  "homepage": "https://example.com/sqlite-explorer",
  "license": "MIT",
  "api_version": 1,
  "min_app_version": "3.7.0",
  "permissions": ["process.exec", "fs.read"],
  "dependencies": [
    { "id": "sqlite-runtime", "version": "^1.0.0" }
  ],
  "runtime": [
    { "command": "node", "min_version": "18.0.0" }
  ],
  "mcp": {
    "command": "node",
    "args": ["server/index.js"],
    "env": ["SQLITE_ALLOW_WRITE=0"]
  },
  "tags": ["database", "sqlite", "readonly"]
}
```

### 3.3 校验规则

- `id` 与安装目录一致；重复 ID 以索引为准，安装时拒绝不同作者的同 ID 包。
- `version` 必须严格递增（升级场景）。
- `min_app_version` 高于当前 `core.Version` 时拒绝安装。
- `api_version` 不在客户端支持范围时拒绝安装。
- `mcp.command` 为空或参数非法时拒绝。
- 所有字符串去除首尾空白后校验；拒绝控制字符。

## 4. 权限枚举

| 权限 | 含义 | 展示文案示例 |
| :--- | :--- | :--- |
| `process.exec` | 启动子进程/执行命令 | 可运行本地程序 |
| `fs.read` | 读取文件 | 可读取工作区文件 |
| `fs.write` | 写入/删除文件 | 可修改工作区文件 |
| `net.http` | 发起网络请求 | 可访问网络 |
| `env.read` | 读取环境变量 | 可读取环境变量 |

说明：

- 权限是**告知**，不是强制隔离；未声明也可能发生，客户端只记录与提示。
- `process.exec` 实际是任何 MCP 插件的隐含能力，仍要求显式声明，避免误导。
- 后续新增权限必须提升 `schema_version` 或 `api_version`。

## 5. 依赖

```json
"dependencies": [
  { "id": "sqlite-runtime", "version": "^1.0.0" }
]
```

规则：

- 只允许依赖同一索引源中的插件。
- `version` 使用 SemVer 范围；首版支持 `^`、`~`、精确版本、`>=`、`<` 组合。
- 每个 ID 只允许一个已安装版本；冲突、循环或缺失时拒绝安装。
- 卸载被依赖插件时拒绝，并列出依赖者。
- 依赖解析不引入传递性可选依赖；`optional` 字段暂不支持。

## 6. 运行时依赖

```json
"runtime": [
  { "command": "node", "min_version": "18.0.0" }
]
```

规则：

- 客户端在安装与启用时检测：`exec.LookPath` + `--version` 解析。
- 缺失或版本不足时阻止安装/启用，提示用户自行安装。
- 不自动下载、不修改 PATH、不代装运行时。
- 随包可执行文件必须使用相对路径，且落在插件目录内。

## 7. MCP 定义

```json
"mcp": {
  "command": "node",
  "args": ["server/index.js"],
  "env": ["SQLITE_ALLOW_WRITE=0"],
  "cwd": "."
}
```

| 字段 | 必需 | 说明 |
| :--- | :-- | :--- |
| `command` | 是 | PATH 命令或插件目录内相对路径（`./` 开头） |
| `args` | 否 | 参数数组 |
| `env` | 否 | `KEY=VALUE` 数组；不允许覆盖系统关键变量 |
| `cwd` | 否 | 相对插件目录，默认 `.`；不得逃逸 |

约束：

- 相对 `command` 与 `cwd` 解析后必须位于插件目录内。
- 禁止 `command` 为 `cmd.exe`/`powershell.exe` 直接拼接字符串；如需 shell 必须显式声明并审核。
- 客户端以 `plugin_<id>` 作为 MCP 服务名，工具名由 `mcp.toolNameFor` 生成。

## 8. 签名 `plugin.sig.json`

作者使用 Ed25519 私钥对**清单文件原始字节**签名。

```json
{
  "schema_version": 1,
  "algo": "ed25519",
  "manifest_sha256": "9f2c...",
  "pubkey": "base64(32-byte raw public key)",
  "signature": "base64(64-byte signature)"
}
```

校验步骤：

1. 计算 `harness-plugin.json` 的 SHA-256，与 `manifest_sha256` 比较。
2. 用 `pubkey` 验证 `signature` 覆盖清单原始字节。
3. 比较 `pubkey` 与索引条目 `author_pubkey`。
4. 比较包 SHA-256 与索引条目 `sha256`。

失败处理：任一不一致即拒绝安装，提示具体阶段。

## 9. 索引 `index.json`

### 9.1 结构

```json
{
  "schema_version": 1,
  "generated_at": "2026-12-09T00:00:00Z",
  "entries": [
    {
      "id": "sqlite-explorer",
      "name": "SQLite Explorer",
      "version": "1.2.0",
      "description": "只读查询工作区内的 SQLite 数据库。",
      "author": "example-org",
      "author_pubkey": "base64(32-byte raw public key)",
      "url": "https://example.com/releases/sqlite-explorer-1.2.0.zip",
      "sha256": "hex64",
      "size": 123456,
      "permissions": ["process.exec", "fs.read"],
      "dependencies": [{ "id": "sqlite-runtime", "version": "^1.0.0" }],
      "min_app_version": "3.7.0",
      "api_version": 1,
      "tags": ["database", "sqlite"],
      "published_at": "2026-12-09T00:00:00Z"
    }
  ]
}
```

### 9.2 索引签名（强制）

索引旁必须提供 `index.sig.json`，由 registry 的 Ed25519 密钥对 `index.json` **原始字节**签名：

```json
{
  "schema_version": 1,
  "algo": "ed25519",
  "key_id": "official-2026",
  "signature": "base64(64-byte signature)"
}
```

规则：

- 客户端内置官方 registry 公钥，按 `key_id` 选择；未知 `key_id` 拒绝。
- 私有索引源必须在设置中显式导入公钥并命名 `key_id`，否则拒绝加载。
- 签名缺失、算法不支持、验签失败、`index.json` 被修改但签名未更新，均拒绝使用该索引。
- 仅显式开发模式可放行未签名索引，并在 UI 持续标记“未验证来源”。
- 私钥由 registry 仓库 CI 的密钥变量提供，不进入客户端、不写入日志。

### 9.3 客户端规则

- 只使用 HTTPS；重定向仅允许同源或 HTTPS。
- 超时 ≤ 10s；失败使用上次缓存并提示。
- 条目缺字段或哈希格式错误时跳过该条并记录，不整体失败。
- 同一 ID 多版本时，客户端选择满足约束的最高版本。

## 10. 上架流程（官方索引仓库）

```text
registry/
  index.json
  index.sig.json
  plugins/
    sqlite-explorer.json
```

1. 作者发布插件 ZIP 到自己仓库 Release，记录 SHA-256。
2. 作者向 registry 仓库提交 PR，新增 `plugins/<id>.json` 或直接更新 `index.json` 条目。
3. CI 执行校验脚本：
   - JSON schema 与未知字段；
   - ID/版本/URL/SHA256 格式；
   - 下载 URL 可达且哈希一致（允许缓存）；
   - 作者签名可验证（拉取 ZIP 或由 PR 提供）；
   - 权限枚举合法；
   - 依赖存在且版本可解；
   - ZIP 安全扫描（路径、大小、可执行文件清单）。
4. 维护者人工复审：代码意图、权限与行为一致性、描述是否误导、是否含自动更新器。
5. 合并后由 CI 重新生成 `index.json` 与签名。

审核清单（建议）：

- [ ] 清单字段完整且与包一致
- [ ] 无网络外联以外的高危行为
- [ ] 无静默下载/自更新/提权
- [ ] 权限声明与实际行为相符
- [ ] README 说明数据去向
- [ ] 许可证明确

## 11. 版本与兼容

| 字段 | 规则 |
| :--- | :--- |
| `schema_version` | 清单结构；不兼容变更时 +1，客户端拒绝未知版本 |
| `api_version` | 插件 API；客户端支持 `N` 与 `N-1`【假设】 |
| `min_app_version` | 低于当前客户端版本则拒绝 |
| 插件 `version` | 升级必须更高；回滚目标为上一版 |

## 12. 命名与工具

- 服务名：`plugin_<id>`，`<id>` 中的 `-` 保留；`mcp.toolNameFor` 会清洗非法字符。
- 工具名：`mcp_plugin_<id>_<tool>`，总长 ≤ 64。
- 插件不得声明与内建工具或普通 MCP 工具相同的最终名称；冲突时插件启动失败。
- 工具描述 ≤ 500 字符；schema 计入全局预算。

## 13. 打包示例

```powershell
# 目录
# my-plugin/
#   harness-plugin.json
#   plugin.sig.json
#   server/index.js

Compress-Archive -Path my-plugin\* -DestinationPath sqlite-explorer-1.2.0.zip
Get-FileHash sqlite-explorer-1.2.0.zip -Algorithm SHA256
```

签名（示意，具体工具随 M4 提供）：

```powershell
# 对清单原始字节签名，输出 plugin.sig.json
go run ./cmd/plugin-sign -key author.key -manifest my-plugin\harness-plugin.json -out my-plugin\plugin.sig.json
```

## 14. 安全要求（作者与审核）

作者：

- 私钥不入库、不入包、不上传。
- 不捆绑自动更新器、下载器、提权工具。
- 最小权限声明；不得虚报。
- 处理用户数据需在 README 说明。

审核：

- 拒绝混淆、加密载荷、动态从网络取代码的插件。
- 拒绝声明只读但实际写盘的插件。
- 拒绝与描述不符的高危命令。

## 15. 待确认

- 权限枚举是否加入 `clipboard`、`ui.notify`（Q2）。
- `api_version` 兼容窗口（Q3）。
- ZIP 最大体积（Q8）。
