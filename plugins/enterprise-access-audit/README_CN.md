# enterprise-access-audit 插件配置与使用说明

`enterprise-access-audit` 是 CLIProxyAPI 的动态库插件，用于：

- 按 Enterprise Key 配置禁止访问的模型；
- 记录标准文本请求的人工审计信息；
- 对明确由上游返回 `cyber_policy` 的请求进行安全信号标记；
- 保存按 API Key Hash 和 UTC 日期分区的 JSONL 审计文件；
- 通过 Management Center 的插件资源页面查看审计记录、访问策略和插件设置。

插件只在请求执行阶段拒绝模型访问，不过滤模型目录，不自动封禁用户，也不自动进行内容风险判定。插件是 CPA 进程内动态库，只应安装来源可信且已校验版本的文件。

## 1. 选择正确的 CPA 发布包

插件必须与 CPA 的操作系统和 CPU 架构匹配。优先使用同一个版本号的 CPA 发布包，不要从其他版本单独复制插件。

| 操作系统 | amd64 发布包 | arm64 发布包 | 动态库文件 | 插件目录 |
|---|---|---|---|---|
| Windows | `windows_amd64` | `windows_aarch64` | `.dll` | `plugins/windows/amd64/` 或 `plugins/windows/arm64/` |
| macOS | `darwin_amd64` | `darwin_aarch64` | `.dylib` | `plugins/darwin/amd64/` 或 `plugins/darwin/arm64/` |
| Linux glibc | `linux_amd64` | `linux_aarch64` | `.so` | `plugins/linux/amd64/` 或 `plugins/linux/arm64/` |

发布包中的插件文件应当位于对应的 `plugins/<GOOS>/<GOARCH>/` 目录。例如：

```text
plugins/
├── windows/amd64/enterprise-access-audit.dll
├── darwin/arm64/enterprise-access-audit.dylib
└── linux/amd64/enterprise-access-audit.so
```

实际运行时只保留当前 CPA 所需的平台文件即可。插件加载器也支持将动态库直接放在 `plugins/` 根目录，但不建议混放多个平台或多个架构的同名文件。

### 不支持插件的发布包

以下发布包不包含或不支持动态库插件：

- Linux `*_no-plugin` 包；
- FreeBSD 包；
- 其他未明确标记为插件兼容的可移植构建。

Linux 需要选择普通的 glibc 包，而不是 `no-plugin` 包。普通 Linux 发布包和插件使用 GLIBC 2.17 基线构建；目标机器仍必须满足动态库加载条件。

## 2. 安装动态库

### 2.1 使用 CPA 发布包

1. 下载与 CPA 版本相同的插件兼容发布包。
2. 将压缩包完整解压到 CPA 的运行目录。
3. 确认动态库文件名和目录正确：
   - Windows：`plugins/windows/<架构>/enterprise-access-audit.dll`
   - macOS：`plugins/darwin/<架构>/enterprise-access-audit.dylib`
   - Linux：`plugins/linux/<架构>/enterprise-access-audit.so`
4. 确保 CPA 的工作目录、插件目录和插件数据目录对运行 CPA 的账户可读写。
5. 修改 `config.yaml`，启用动态插件和本插件。
6. 重启 CPA，或通过 CPA 支持的配置重载机制重新加载插件。

`enterprise-access-audit` 是插件 ID，动态库的基础文件名必须保持为 `enterprise-access-audit`。不要把 API Key、用户名、邮箱或请求 ID 放进文件名。

### 2.2 手动复制插件

如果使用单独下载的动态库，默认插件根目录是 CPA 工作目录下的 `plugins`。也可以在配置中指定其他目录：

```yaml
plugins:
  enabled: true
  dir: "/opt/cliproxyapi/plugins"
```

Windows 示例：

```yaml
plugins:
  enabled: true
  dir: "plugins"
```

将对应平台的动态库复制到以下任一位置：

```text
<插件根目录>/<GOOS>/<GOARCH>/enterprise-access-audit.<ext>
<插件根目录>/enterprise-access-audit.<ext>
```

平台目录优先。不要同时在平台目录和根目录放置不同版本的同名插件，避免加载到不期望的文件。

## 3. 最小配置

在 CPA 的 `config.yaml` 中加入：

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
```

注意：

- `plugins.enabled` 是全局开关，必须为 `true`；
- `configs.enterprise-access-audit.enabled` 是本插件开关，也必须为 `true`；
- 只设置单个插件的 `enabled: true` 不会自动打开全局插件系统；
- `priority` 使用 `100` 即可，不要随意与其他拦截插件使用相同优先级；
- 配置键必须是精确的 `enterprise-access-audit`。

配置修改后，使用与平时相同的方式启动 CPA，例如：

```bash
./cli-proxy-api --config ./config.yaml
```

Windows PowerShell：

```powershell
.\cli-proxy-api.exe --config .\config.yaml
```

## 4. 完整配置

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
      data_dir: ".cli-proxy-api/plugins/enterprise-access-audit"
      database_path: ".cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite"
      retention_days: 30
      default_audit_enabled: false
      max_text_bytes: 32768
      cleanup_interval_seconds: 3600
      account_pool:
        enabled: true
        data_dir: ".cli-proxy-api/plugins/enterprise-access-audit/account-pool"
        reserve_seconds: 10
        window_seconds: 15
        max_wait_seconds: 30
```

配置字段如下：

| 字段 | 默认值 | 有效范围 | 说明 |
|---|---:|---:|---|
| `enabled` | `false` | — | 本插件开关，由 CPA 插件主配置读取。 |
| `priority` | `0` | — | 插件拦截优先级；建议使用 `100`。 |
| `data_dir` | `.cli-proxy-api/plugins/enterprise-access-audit` | — | JSONL、SQLite 及相关数据目录。相对路径以 CPA 工作目录为基准。 |
| `database_path` | `<data_dir>/enterprise-access-audit.sqlite` | — | SQLite 路径。只保存策略、设置和迁移记录，不保存审计正文。 |
| `retention_days` | `30` | `1–3650` | 审计记录保留天数。启动时和定时清理时执行。 |
| `audit_enabled` | `false` | — | 全局请求审计开关，默认关闭。关闭后停止新增审计记录，但模型拒绝策略仍继续生效。 |
| `default_audit_enabled` | `false` | — | 没有单独策略记录的 Enterprise Key 使用的默认审计状态；全局开关开启后才生效，已有 Key 的单独开关优先。 |
| `max_text_bytes` | `32768` | `1–1048576` | 单条用户文本最大保存字节数，超出时保留截断标记。 |
| `cleanup_interval_seconds` | `3600` | `1–86400` | 过期记录清理间隔。 |
| `account_pool.enabled` | `false` | — | 账号池调度与每账号并发准入总开关。开启后执行池策略和显式并发限制；Codex 与 Basis Points 账号共用同一套账号池和并发状态；关闭后这些限制均停止。若同级 `exclusive-scheduler-providers: [codex]` 仍保留，插件会委托 CPA 内置 round-robin 选号，避免继续由插件自行全局选号。 |
| `account_pool.data_dir` | `<data_dir>/account-pool` | — | 账号池策略与并发限制落盘目录（`account-pool-policy.json` / `account-pool-limits.json`）。 |
| `account_pool.reserve_seconds` | `10` | `1–300` | 调度预留秒数，防选号洪峰打爆单账号。 |
| `account_pool.window_seconds` | `15` | `1–3600` | 滚动准入窗口默认宽度。 |
| `account_pool.max_wait_seconds` | `30` | `1–300` | 并发准入最大等待，超时返回可重试的 `account_busy`（HTTP 503）。 |
| `account_pool.max_busy_rejections` | `3` | `1–100` | 连续 `account_busy` 拒绝达到该次数后，池层才把绑定会话交给已配置的 api-key provider（单账号真实感：池会话**绝不**换绑到池内其他 OAuth 账号）；任意一次成功准入会清零计数。未配置 api-key provider 时，会话在原账号上继续收到可重试的 `account_busy`，直到账号排空。 |
| `account_pool.session_idle_ttl_seconds` | `7200` | 秒 | 会话空闲超过该时长后绑定过期并允许重新选号。有上游状态依赖或已借用账号的会话保留绑定，独立请求可按下述规则在主池切换；调用方换池后，原账号仍属于新主池时保持绑定；否则（含选中账号移出主池）下一次只在当前主池重新选号，不跨池借用，失败后的重试也保持该限制。已经在途的请求仍使用原账号。 |
| `exclusive-scheduler-providers` | `—` | — | 插件条目同级配置 `exclusive-scheduler-providers: [codex]`，将 Codex 和同名模型的 Basis Points 调度锁定到本插件，避免与其他调度插件竞争。账号池页面的“启用账号池调度”开关会同时维护 `account_pool.enabled` 与该声明，无需手工编辑 YAML。 |

### 账号端点选择

用户请求模型名保持不变，例如始终使用 `gpt-6-astra`。在 CPA 的 Codex OAuth 源认证 JSON 中，为试用账号增加：

```json
{
  "type": "codex",
  "endpoint": "basispoints"
}
```

未设置 `endpoint` 或设置为 `openai` 的账号继续使用官方 OpenAI/Codex 端点；设置为 `basispoints` 的账号由同一个 `AuthID` 走 BPS 端点。账号池成员、session 粘滞、账号并发限制和审计仍按原始认证文件名统一生效，不会生成 `bp-*` 虚拟账号。

管理页面入口：

```text
/v0/resource/plugins/enterprise-access-audit/source-auths
```

页面可按账号切换“正常 OpenAI / BPS”，保存后由 CPA 文件监控重新加载认证。BPS 与普通端点均注册同一个逻辑模型名，最终端点由账号池选中的账号决定。

路径规则：

- 相对 `data_dir` 和 `database_path` 都以 CPA 当前工作目录为基准，不以 `config.yaml` 文件所在目录为基准；
- 插件会自动创建数据目录及数据库父目录；
- 数据目录建议放在 CPA 的受保护数据目录中，不要放在临时目录或公开 Web 目录中；
- Windows 配置中的路径可以使用 `/`，也可以使用转义正确的 `\\`。

## 5. 三个平台的配置示例

三种操作系统使用相同的 YAML 字段，主要差异是动态库后缀、CPA 二进制和平台目录。

### Windows

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
      data_dir: ".cli-proxy-api/plugins/enterprise-access-audit"
      database_path: ".cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite"
      retention_days: 30
      default_audit_enabled: false
      max_text_bytes: 32768
      cleanup_interval_seconds: 3600
```

动态库：

```text
plugins/windows/amd64/enterprise-access-audit.dll
plugins/windows/arm64/enterprise-access-audit.dll
```

确认 CPA 与 DLL 架构一致。Windows ARM64 必须使用 ARM64 DLL；不要用 amd64 DLL 代替。更新正在运行的插件前必须先停止 CPA，因为动态库会被进程加载并锁定；生产环境建议先将新文件放到临时名称，停止 CPA 后再完成替换和重启。

### macOS

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
      data_dir: ".cli-proxy-api/plugins/enterprise-access-audit"
      database_path: ".cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite"
      retention_days: 30
      default_audit_enabled: false
      max_text_bytes: 32768
      cleanup_interval_seconds: 3600
```

动态库：

```text
plugins/darwin/amd64/enterprise-access-audit.dylib
plugins/darwin/arm64/enterprise-access-audit.dylib
```

Apple Silicon 使用 arm64 包，Intel Mac 使用 amd64 包。若系统的安全策略阻止来自网络的动态库加载，应先核对 Release 校验和及来源，再按照组织的 macOS 软件信任流程处理，不要在未验证文件来源的情况下放宽系统安全策略。

### Linux

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
      data_dir: ".cli-proxy-api/plugins/enterprise-access-audit"
      database_path: ".cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite"
      retention_days: 30
      default_audit_enabled: false
      max_text_bytes: 32768
      cleanup_interval_seconds: 3600
```

动态库：

```text
plugins/linux/amd64/enterprise-access-audit.so
plugins/linux/arm64/enterprise-access-audit.so
```

请选择普通 Linux glibc 发布包。`*_no-plugin` 包是无动态插件的可移植版本，即使手动复制 `.so` 也不会加载。Linux 服务器上可以使用以下命令检查主程序、架构和动态库：

```bash
file ./cli-proxy-api
file ./plugins/linux/amd64/enterprise-access-audit.so
ldd --version
```

如果使用容器或精简发行版，请确认镜像包含 glibc 和动态加载器；musl-only 镜像应使用项目明确支持插件的 glibc 运行环境，而不是 `no-plugin` 包。

## 6. 启用后的验证

### 6.1 查看插件状态

使用管理认证访问 CPA 的插件列表接口：

```text
GET /v0/management/plugins
```

应能看到：

```text
id                 = enterprise-access-audit
enabled            = true
effective_enabled  = true
```

如果插件文件存在但 `effective_enabled` 不是 `true`，不要把它当作“没有策略”的正常状态，应先处理加载或配置错误。

### 6.2 打开插件管理页面

Management Center 不会把审计页面放入核心请求监控或 Enterprise Key 页面侧边栏。插件成功加载后，使用 Management Center 的插件资源入口打开 **Enterprise Access Audit** 工作区。该页面包含：

- 审计记录查询、筛选、分页和详情；
- 按 Key Hash 查看和编辑禁止模型；
- 审计默认开关、保留天数和最大文本长度设置；账号池页面直接控制账号池调度启用状态，并显示策略是否已由 CPA 实际接管。

Enterprise Key 页面中的模型访问策略控件也只在本插件 `effective_enabled=true` 时显示。插件未安装、被禁用或加载失败时，核心页面保持官方默认形式。

插件资源接口为：

```text
GET /v0/resource/plugins/enterprise-access-audit/ui
```

浏览器页面应通过已认证的 Management Center 打开，不要把管理认证信息写入插件页面或请求日志。

### 用户名展示和 Hash 对应关系

通过 Management Center 的插件资源页面打开时，插件会读取企业 Key 的**非敏感元数据投影**，将审计记录和访问策略优先显示为用户名。该投影只包含 API Key Hash、用户名、邮箱、部门 ID 和已配置的部门名称，不包含原始 API Key。

- 审计和策略的内部关联仍使用 CPA 的 8 位 Key Hash，这是插件执行请求策略所需的标识；
- 页面主标识显示企业 Key 的用户名，同一用户名拥有多个 Key 时，候选项会同时显示部门、邮箱和 Key 尾码，从而可以选择单个 Key；
- 页面同时显示 Hash 尾码，尾码采用完整 Hash 的最后 8 位，与请求监控页面保持一致；
- 如果插件页面无法访问元数据接口，则退回显示内部 Hash，不影响审计查询和策略保存；
- 用户名变化不会改变历史 JSONL 文件名，也不会把用户名写入文件名；文件仍按 Key Hash 和日期分区。

因此，日常查找应使用“用户名”筛选，而不是手工对照插件内部的 8 位 Hash。

插件资源页面中的“请求审计”在输入用户名、邮箱或部门时只更新待应用条件，不会因为输入变化而立即重新加载记录；点击“应用筛选”后才查询。输入框会提供候选建议，候选项按“用户名 · 部门 · 邮箱 · Key 尾码”展示。选择候选项后，查询只使用该 Key 的 8 位 Hash；如果直接输入普通关键字，则匹配该关键字对应的全部 Key。点击输入框外部或按下 Esc 会收起候选建议。元数据暂时不可用时，应先恢复 `/v0/management/enterprise/key-bindings/metadata` 的管理访问权限。

## 7. Enterprise Key 禁止模型配置

模型目录保持完整可见，插件只在请求执行时校验策略。操作员可以在插件资源页面按用户名、邮箱或部门名称搜索用户，也可以打开部门多选筛选器，任意勾选多个部门后批量选择用户，为单个用户或多个用户设置禁止模型。列表中的部门展示使用 Enterprise Key 管理中配置的部门名称，找不到名称时才回退到部门 ID。

策略页面的模型选择器会读取当前 CPA 的管理模型目录和已加载认证文件的实际模型列表；读取不到目录时仍可手动输入动态模型 ID。批量保存模型限制会统一覆盖所选用户的禁止列表；如果只修改批量审计开关，则不会清空每个用户原有的模型限制。

规则：

- 模型 ID 会去除首尾空格、转换为 ASCII 小写、去重并排序；
- 第一阶段只支持精确匹配，不支持通配符、前缀或正则表达式；
- 同时检查客户端请求的模型和 CPA 解析/重写后的模型；
- 空禁止列表表示允许所有模型；
- 命中禁止规则时，在上游请求发送前返回 HTTP `403`，错误类型为 `model_not_allowed`；
- 策略按 API Key Hash 关联，不按用户名或邮箱作为唯一身份；
- 原始 API Key 不会写入策略、日志、文件名或管理接口响应。

## 8. 审计范围和内容

第一阶段审计标准文本请求，包括：

- OpenAI Chat Completions；
- OpenAI legacy Completions；
- OpenAI Responses；
- Claude Messages；
- Gemini 文本生成。

审计记录保存 Key Hash、时间、模型、来源格式、请求 ID、结果、状态码以及受限的用户文本。普通多轮对话只保存最后一个明确的 `role=user` 消息。迭代式 agent 请求经常会重复提交完整上下文；如果本次请求没有新增用户轮次，而只是 assistant、tool 或框架输出的继续迭代，则不会新增重复审计记录。

以下内容不会保存为用户正文：

- system、developer、assistant 历史消息；
- tool 参数、工具输出和 token ID；
- 图片、音频、视频等媒体内容；
- 原始请求 JSON；
- Authorization 头和原始 API Key。

支持的接口携带会话 ID 时仍会审计。续写请求没有新用户输入时，仅从本次请求携带的历史消息中提取最近一条有效用户文本，并标明来源。没有可提取文本时保留原因，旧记录不回填。

账号状态默认显示已启用的账号。新会话优先使用仍有容量的绿色账号。WebSocket、固定凭据、依赖前序响应、包含加密推理状态或缺少配对调用的工具结果不自动迁移。没有可用替代账号时仍受原排队和重试上限约束。

同时启用 Codex 账号保护和插件调度时，绿色 OAuth 账号按已保存的正并发上限执行，未设置正值的受保护账号默认串行。限流冻结期间不接收新请求，解冻后默认串行 10 分钟。保护计时保存在主程序进程内。主程序和插件需一起更新。

矩阵外的实时接口、token-count、模型列表、媒体请求及其他不在第一阶段路径矩阵内的请求不会保存用户文本，也不会应用本插件的 Enterprise Key 审计策略。

### cyber_policy 安全信号

只有上游响应中明确出现以下任一字段时，失败审计记录才会标记安全信号：

```json
{"error":{"code":"cyber_policy"}}
```

或：

```json
{"response":{"error":{"code":"cyber_policy"}}}
```

匹配必须是大小写敏感的精确值 `cyber_policy`。普通 HTTP 400/403/500、错误消息中的文字提及或本地模型拒绝，都不会被推断为该安全信号。安全消息会清理控制字符并限制长度，插件只提供人工审计，不会自动封禁用户。

## 9. 数据文件和备份

默认目录结构如下：

```text
.cli-proxy-api/plugins/enterprise-access-audit/
├── enterprise-access-audit.sqlite
├── key-abcdef12-20260830.jsonl
├── key-abcdef12-20260831.jsonl
└── key-12345678-20260831.jsonl
```

存储规则：

- 每个 API Key Hash 每个 UTC 日期一个 JSONL 文件；
- 文件名使用 `key-<hash>-<YYYYMMDD>.jsonl`，不包含用户名、邮箱或原始 API Key；
- SQLite 只保存策略、设置和迁移记录，不保存审计正文；
- 旧版本的 `key-<hash>.jsonl` 文件保持可读，新记录写入日期分区文件；
- 启动时会跳过损坏或截断的 JSONL 行，并执行必要的重复记录清理；
- 过期记录会按保留策略清理，清理后为空的日期文件会删除；
- 从旧 SQLite 审计正文存储升级时，旧数据库会先备份为 `.legacy-*.sqlite`，旧正文不会导入新的 JSONL 日志。

备份时同时保护 SQLite 和 JSONL 文件，并限制文件系统访问权限。不要把 API Key 放入备份文件名、工单、日志或压缩包密码提示中。Windows 请使用 NTFS ACL；macOS/Linux 请确保数据目录仅对 CPA 运行账户和受控运维账户可访问。

## 10. 常用管理接口

所有接口都需要 CPA Management API 的认证，不接受普通 provider API Key：

```text
GET /v0/management/enterprise-access-audit/policies
PUT /v0/management/enterprise-access-audit/policies/batch
PUT /v0/management/enterprise-access-audit/policy
GET /v0/management/enterprise-access-audit/audit
GET /v0/management/enterprise-access-audit/audit/detail?id=<id>
GET /v0/management/enterprise-access-audit/settings
PUT /v0/management/enterprise-access-audit/settings
```

接口中的身份字段只使用规范化的 API Key Hash。例如：

```json
{
  "key_hash": "abcdef12",
  "denied_models": ["gpt-4", "claude-3-5-sonnet"],
  "audit_enabled": true
}
```

不要在接口请求、浏览器开发者工具截图或问题报告中粘贴原始 API Key。

## 11. 故障排查

### 插件列表中没有 `enterprise-access-audit`

依次检查：

1. `plugins.enabled: true`；
2. `plugins.dir` 是否指向动态库所在的插件根目录；
3. `configs.enterprise-access-audit.enabled: true`；
4. 文件名是否为 `enterprise-access-audit.<ext>`；
5. `GOOS`、`GOARCH` 和动态库后缀是否匹配；
6. 是否误用了 Linux `*_no-plugin` 或 FreeBSD 包；
7. CPA 进程账户是否有权读取动态库及父目录；
8. 是否已重启 CPA 或完成配置重载。

### `effective_enabled` 为 `false`

这通常表示全局插件开关关闭、实例配置关闭、动态库加载失败或插件初始化/数据库配置失败。查看 CPA 启动日志和 `/v0/management/plugins` 返回的状态，不要通过清空策略或关闭审计来掩盖加载错误。

### Enterprise Key 页面没有模型策略控件

只有插件状态为 `effective_enabled: true` 时才显示模型策略控件。确认 CPA 已加载新插件，再刷新 Management Center；如果只替换了前端而没有重启 CPA，插件能力状态仍可能是旧状态。

### 审计页面没有新记录

确认：

- 本次请求属于第一阶段标准文本路径；
- Enterprise Key Hash 有效且策略中的审计开关已开启；
- 请求是新的用户轮次，而不是 agent 对已有上下文的继续迭代；
- 没有超过 `retention_days`；
- 查看的是正确的 Key Hash 和 UTC 日期文件；
- 插件已被当前 CPA 进程加载，而不是只替换了磁盘上的动态库。

### 动态库加载失败

优先重新下载同版本、同平台、同架构的 CPA 发布包，并校验 Release 提供的 `checksums.txt`。不要把其他操作系统、其他架构或 `no-plugin` 包中的文件强行改名后加载。动态库是进程内代码，无法像普通外部进程一样隔离运行。

## 11. 账号池与 Codex 并发调度（可选功能）

账号池是 `enterprise-access-audit` 插件的内建扩展能力（实现于独立的 `go/internal/accountpool` 子包，便于后续合并上游时保持隔离）。开启后：

- 插件在 `scheduler.pick` 阶段按调用方 API Key Hash（`quota_key_hash`）定位主池；普通用户的新会话严格在主池内选号，仅明确开启跨池豁免的用户可在主池无法立即准入时借用其他现有启用部门池的持续闲置账号；有主池余量时始终优先主池；
- 在「账号池 → 会话调度」设置全局默认或单池策略，勾选「继承全局策略」可取消单池覆盖。保存后下次调度生效。关闭粘滞时每个独立请求重新按负载选号，严格粘滞保留原账号，可能等待或失败。解冻后串行时间可设为 1 至 1440 分钟，共享账号取所属启用池的最长时间。
- 默认智能粘滞，停用、额度耗尽和冻结的自动切换可独立关闭。可独立执行的请求在原账号满载时默认等待 3 秒（可设为 0 至 300 秒，受排队设置限制），仍繁忙时在同池选择有容量的绿色账号。原账号停用、冻结或额度耗尽时可直接尝试替代账号。改绑后优先复用新账号。已借用的会话保留绑定；调用方从池 A 换绑到池 B 后，下一次请求校验原账号是否仍属于新主池；若已不属于（含账号移出主池），只在当前主池重新选号，后续重试也不跨池借用；已经在途的请求仍使用原账号。未发生显式换池/移池时，连续空闲超过 2 小时才允许正常过期重选；执行中或排队中的请求不会使绑定过期；
- 未绑定用户不受影响，走 CPA 原有全局调度（`delegate_builtin`）；
- 已绑定用户的请求在 `request.intercept_after` 做有界并发准入；仅对显式配置了并发限制（`/concurrency-limits`）的账号做并发/窗口 gate，未配置或 0 限制的账号不限流；
- `request.complete` 释放占位；审计功能仍按原有范围工作。

池中已配置成员，不代表该账号进入了这次请求的 CPA 可选候选（例如模型正在冷却）。`bound account is not an eligible candidate` 表示现存合法会话的原账号被候选过滤；`assigned account pool has no eligible candidates` 表示新会话或显式换绑后的当前主池暂无候选。两种错误都不能单独证明凭证过期或额度耗尽。

### 11.1 启用

1. 将 `exclusive-scheduler-providers: [codex]` 加入插件条目（这一配置由 CPA 主机读取）；
2. 打开插件管理页面 → 「账号池」页签：创建账号池 → 勾选 Codex 认证文件作为成员 → 按部门批量绑定用户 → 保存并发限制。

> 注意：启用账号池后，本插件成为 Codex 的唯一调度 owner，其他插件（如 cpa-account-config-manager）对 Codex 的调度/并发能力将被旁路；如同时部署该插件建议将其停用。账号池成员使用 CPA 认证文件的 `id`（Auth ID）标识，与调度候选一一对应；并发限制也按该 Auth ID 配置。

### 11.2 管理接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v0/management/enterprise-access-audit/account-pool` | 读取当前策略快照与生效状态 |
| GET/PUT | `.../account-pool/policy` | 读取 / 原子替换策略快照（`version` 单调递增，`hash` 由插件规范化） |
| GET/PUT | `.../account-pool/concurrency-limits` | 读取 / 替换每账号并发限制 |
| GET | `.../account-pool/state?authId=...` | 单账号诊断：`active` / `waiting` / `reserved` / `windowHit`，以及 `averageActive`（60 秒均值）、`borrowReady`（观察完成）、`borrowable`（容量满足借用条件） |

关闭账号池调度后，已保存的并发/窗口限制不执行，但执行中请求仍记入观测并在完成时释放；重新启用不能将关闭期间尚未结束的请求误判为闲置。界面在停用时明确显示“账号池未启用”。

选号预留按宿主执行 ID 精确关联；重复准入只释放本请求新产生的重选预留，不增加执行计数，不消耗其他请求的预留。私有关联头在执行前同时从返回头更新和 `ClearHeaders` 流程清除，避免宿主先删除、再合并时重新带入。

### 11.3 数据文件

- `account-pool-policy.json`：版本化完整策略（池、成员、绑定），SHA-256 校验；
- `account-pool-limits.json`：每账号并发/窗口限制。

### 11.4 指定用户跨池豁免

页面不再提供显式豁免复选框，也不展示专门的豁免说明。该能力保留为高级配置：同时更新插件 DLL 和管理中心后，登录并打开 `<管理中心地址>/management.html#/plugin-pages/enterprise-access-audit/0/account-pool-exemptions`。此专用页不出现在普通导航中，可搜索已绑定用户/Key，勾选或撤销后自动保存；多个 Key 分别设置，用户元数据不可用时仍可按 Hash 配置。隐藏地址不是权限凭证，不绕过管理认证。

自动化仍可通过已有管理认证的完整策略 API，将指定绑定的 `crossPoolExempt` 设置为 `true`，保留完整 pools/members/bindings，递增 `version` 并去掉旧 `hash`，由插件计算权威摘要。默认关闭，用户主池仍保留；省略或 false 不改变旧策略的编码与哈希。普通页面编辑会保留已有字段，发布获得插件确认后生效。这只是界面收敛，不是权限隔离；有权读取策略接口的人仍可看到配置。

跨池仅针对新会话或连续空闲过期的会话，需要稳定的 session 标识。借用目标必须来自现有启用池的启用成员，同一 AuthID 跨池重复出现时去重，且显式配置并发上限大于 1。初始保守判定如下：

- 至少观测满 60 个完整秒；最近 60 秒平均执行并发不超过账号上限的 40%（上限 5 时不超过 2）。
- 当前没有排队，最近 15 秒没有排队或执行并发满额；刚释放一个名额的繁忙账号不能马上借用。
- 当前执行中 + 有效选号预留 + 本次选号 ≤ 并发上限 − 1。上限 5 时借用后只留一个名额；还需有请求窗口余量。

检查与预留在同一锁内完成，避免同时到来的新会话扎堆。没有合格目标则保持主池排队或拒绝，不放宽阈值。**只在借用选号当时留名额，不持续保护本部门**；已绑定的借用会话后续可以按普通准入占用第 5 个名额。仅撤销豁免不迁移已有借用会话；调用方换池后，原账号仍属于新主池时继续保持绑定；否则（含借用账号移出全部原借出池），下一次请求及其重试只在当前主池重选，不跨池借用。绑定键仍不依赖部门池、策略版本或豁免状态；在途请求不迁移。

「预留」仅表示已选号、尚未进入准入的短期占位，不是活跃会话数或本部门保护名额。进入执行或排队时仅按宿主执行 ID 消耗自己的预留一次，过期或未选号的请求不得消耗后来请求的预留；未采用的另一 provider 层选号释放自己的预留。插件通过既有请求拦截接口传递宿主生成的关联 ID，覆盖客户端伪造值并在准入后移除，不向上游转发；缺少关联 ID 时不允许新会话跨池。API-provider 兜底请求在执行期间同样保护原 OAuth 会话绑定；未消耗预留默认 10 秒过期。账号状态表使用中性的「容量状态」展示观测进度、余量与 60 秒均值。观测数据有界且仅在当前进程内维护，重启后重新预热；这些阈值不保证未来没有突发流量，也不是上游风控安全保证。会话绑定仍按既有实现保存在进程内，本次不新增重启持久化。

Windows 专项验证：`scripts/windows/verify-account-pool-exemption.ps1 -Phase Full -Race`，编译产物暂存 `build/`、日志进入 `logs/`；不要在验证过程中替换正在运行的部署。

## 12. 从源码构建


源码位于：

```text
plugins/enterprise-access-audit/go
```

普通测试和包构建：

```bash
cd plugins/enterprise-access-audit/go
go test ./...
go test -race ./...
go build ./...
```

C-shared 动态库需要目标平台的 CGO C 编译器，并且必须为实际运行的 `GOOS/GOARCH` 构建。Windows 下可以使用仓库提供的 PowerShell 脚本：

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\plugins\enterprise-access-audit\build.ps1
```

不要把普通 Go 的 `-buildmode=plugin` 产物当作 CPA 插件。CPA 使用现有的 C-shared JSON ABI：

- Windows：`-buildmode=c-shared` 生成 `.dll`；
- macOS：生成 `.dylib`；
- Linux：生成 `.so`。

生产部署优先使用与 CPA 同版本的官方发布包，避免自行交叉编译出 ABI、C 运行库或架构不匹配的动态库。
