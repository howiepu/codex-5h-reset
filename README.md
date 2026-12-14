# Codex 5H Reset

用于 [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) 的 **ChatGPT / Codex 模型额度窗口预热插件**，支持每日计划、手动执行、日志归档和异常通知。

**原始参考项目：[Codex Five-Hour Quota Warmer](https://github.com/Windyskr/codex-5h-quota-warmer)，作者 [Windyskr](https://github.com/Windyskr)。** 本项目基于原项目的预热方案扩展实现，以独立插件 ID `codex-5h-reset` 维护和发布。

> 仅处理 CPA 中 `provider=codex` 的账号，面向 ChatGPT / Codex 模型，不支持 Claude、Gemini 等其他供应商。预热通过正常模型请求尝试触发五小时额度窗口，**不会强制重置或增加额度**；窗口是否开启由上游决定，请求可能消耗额度。

## 保留与新增

沿用原项目的每日定时、手动全量预热、按启用账号逐个发送和 HTTP 2xx 成功判定。固定消息模式继续使用普通非流式 Chat 请求。

| 新增或优化 | 内容 |
| --- | --- |
| 消息模式 | 固定消息、随机算术题二选一；随机模式使用 Responses Lite 请求参数，保留固定消息草稿。 |
| 执行控制 | 勾选账号预热、异步进度、请求耗时、柔性停止；本进程最近 64 个请求 ID 去重。 |
| 令牌刷新 | 独立页签展示到期时间和下次刷新；默认提前 5 天，可自定义天数或小时，后台串行调用 CPA 原生刷新接口。 |
| 日志增强 | 按 UTC 日期归档、配置保留天数、关键词与级别筛选、导出、长文本展开。 |
| 异常通知 | Webhook / Bark 预热失败汇总、定时任务无可用账号告警、后台额度告警与恢复、测试通知。Webhook 支持自定义方法、请求头和模板。 |
| 模型提示 | 展示已启用账号的注册模型及当前模型注册情况，不额外发送模型探测请求。 |
| 额度保护 | 按凭证 ID 分别设置 5 小时／周最低剩余比例，通过 CPA 原生调度排除账号，复查通过后恢复。 |
| 预热额度检查 | 默认开启；关闭后只允许本插件的手动和定时预热跳过额度保护，普通请求仍受保护。 |
| 管理界面 | 默认打开“状态与日志”，在同一页查看预热状态、计划和运行日志。支持深浅主题与窄屏，刷新保留未保存的设置，鉴权失败停止轮询。 |

预热执行规则：启动不补发错过的计划；同一时间只运行一轮；每个目标账号只提交一次请求，插件不自动重试或替换模型，CPA 自身执行规则仍然生效。“停止本轮”会等待当前请求结束，再跳过剩余账号。HTTP 2xx 只表示请求成功，不验证算术答案或额度是否重置。

## 安装与使用

已在 **CPA v8.1.18、v8.1.23 和 v8.1.25** 真实宿主上验证。[Release](https://github.com/howiepu/codex-5h-reset/releases) 提供 **Linux amd64** 安装包。自 0.1.10 起，Linux 动态库使用与 CPA 默认 Linux 包一致的 **GLIBC 2.17** 构建基线。CPA 的 `no-plugin` 构建和 musl 环境不支持动态插件。

1. 在 CPA 插件商店添加自定义源：

   ```text
   https://raw.githubusercontent.com/howiepu/codex-5h-reset/main/registry.json
   ```

   也可将以下设置合并到现有 CPA 配置，保留原有插件目录、配置和其他商店源：

   ```yaml
   plugins:
     enabled: true
     store-sources:
       - https://raw.githubusercontent.com/howiepu/codex-5h-reset/main/registry.json
   ```

2. 从该源安装并启用 `Codex 5H Reset`。若已使用原 Warmer，先停用原插件，避免重复预热。
3. 打开 `/v0/resource/plugins/codex-5h-reset/status`，输入 CPA 管理密钥。
4. 在“预热设置”中选择可用的 ChatGPT / Codex 模型、消息模式、时区和每日时刻，点击“保存配置”。完整示例见 [config.example.yaml](config.example.yaml)。

从原 Warmer 迁移时可沿用模型、固定消息、时区和日程；不要复制原插件的 `store` 来源字段，旧插件历史不会自动导入。“记住密钥”仅控制浏览器保存，默认只在当前标签页记住输入；后台连接另存于服务器缓存。

### 自定义账号名称

在“账号结果”→“手动选择账号”点击“编辑名称”，可一次为多个账号改名。每张卡片在名称下方展示去掉末尾 `.json` 的凭证文件名，便于区分同一邮箱下的账号。留空并保存可恢复原名称。

点击“保存名称”后，账号卡片、预热进度和结果、模型提示、额度状态和保护规则、令牌刷新列表及下次刷新摘要都显示新名称。近期和归档日志按当前名称显示，可用自定义名称或原凭证 ID 搜索，详情保留原始信息。

名称仅用于本插件管理页，保存在插件配置 `account_names` 中，按完整 CPA 凭证 ID 区分。改名保留当前勾选和未保存的额度设置，不修改 CPA 凭证、其他插件、预热目标或保护规则。原始日志、JSON 导出和 Webhook/Bark 通知不写入自定义名称。

### 管理接口与并发编辑

从 v0.1.11 起，账号名称、预热、令牌刷新和额度保护都通过 `/v8/management/config/plugins/configs/codex-5h-reset` 读取和保存。插件自己的管理接口和页面仍使用 CPA 支持的 `/v0/management/plugins/codex-5h-reset/` 和 `/v0/resource/plugins/codex-5h-reset/`。反向代理需放行以上路径，并透传 `ETag` 和 `If-Match`。

保存只替换本插件的配置，保留 `enabled`、`priority`、`store` 等管理字段。版本号覆盖整个 CPA 配置文件，其他页面或服务修改配置也可能触发冲突。遇到 409 或 412 时，插件保留草稿且不会自动重试。先复制需要保留的内容，再点击“放弃未保存的更改并重新读取”核对最新配置。拿不到有效的 ETag 时，页面仍可查看状态，保存会被阻止。

首次通过 v8 接口写入时，CPA 可能将配置文件规范化为新版布局并补充服务标识。升级前建议备份配置。详见 [CPA v8 管理接口说明](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.25/docs/management-api-v8.md)。

## 额度保护与预热检查

额度保护需要 **CPA v8.1.4 或更新版本**，默认关闭。打开“额度保护”页，启用总开关、勾选目标账号，设置 5 小时及每周的最低剩余百分比后保存。支持 0～99%，0 表示不检查该窗口，两个窗口不能同时为 0。规则绑定 CPA 凭证 ID，Token 刷新后继续生效。

- CPA 明确标为 API Key 的凭证不参与预热、OAuth 额度查询或令牌刷新。旧宿主未声明凭证类型时沿用原逻辑。已绑定 API Key 的旧规则保持阻断，可在额度保护页取消。没有绑定规则的凭证不受影响。
- 插件启动后的前 90 秒内，列表读取成功但尚未出现的受保护账号会保持阻断，每 3 秒重新查看列表，期间不累计缺失错误，也不清除刷新记录。已经加载的账号立即检查。超过等待期限仍缺失的账号按普通查询异常处理。账号列表读取失败、401、403 等真实错误仍按原有规则处理。

后台复用顶部已缓存的管理连接，通过 `/v8/management/requests/api-call` 查询 Codex 额度，Token 替换及账号代理出口由 CPA 处理。每个账号通常每分钟查询一次；用量响应头可提前更新。首次使用或重连后先串行验证一次查询，再按已配置账号数量安排最多三批并发查询，最多 67 个在途请求，单次超时 20 秒，覆盖最多 200 个保护账号。读数超过两分钟、缺少已配置窗口，或窗口已到重置时间但尚未确认新额度时，该账号等待复查。遇到管理认证错误时取消其余查询、暂停整个队列，请在顶部重新连接；重连会取消旧查询并丢弃旧连接的结果。上游限流按 Retry-After 退避，期间保持阻断。

任一窗口剩余小于等于下限，就从 CPA 调度候选中排除该凭证；两个窗口均复查通过后恢复。恢复另留 2 个百分点缓冲，最高 100%。没有重置前释放预留的策略，到达预计重置时间本身不会放行。插件不修改 CPA 的 `disabled` 字段，人工停用账号不会被自动启用，令牌刷新仍按原有逻辑运行。插件重启或重新配置后先复查额度。

在“预热设置”里可以控制 **预热前检查额度**（`warmup_quota_check`），默认开启：

- 开启：手动与定时预热均遵守额度保护，受保护或额度未确认的账号记录为跳过，不计入失败。
- 关闭：本插件发起的预热可以跳过保护、消耗保留额度；不会修改保护阈值或给普通请求授权。临时授权通过宿主内部 caller scope 绑定本次预热，结束即清除。

额度查询的账号认证失败、CPA 管理认证失败和网络／接口错误均立即阻断调度；预热时分别显示“认证失败”“管理认证失败”或“额度查询失败”，计入失败，不继续发送模型请求。这里的 HTTP 状态属于额度查询。失败时页面上的剩余额度标注为上次读数。正常额度不足、等待首次复查或窗口重置确认属于保护跳过，不触发失败通知。

额度保护需要插件持续启用；停用或卸载插件会解除其调度排除。若同时使用其他调度插件，应让本插件先过滤候选。并发和在途请求、上游计数延迟及其他客户端消耗仍可能越过设置的比例，本功能不能提供上游额度的绝对硬下限。

## 令牌刷新

在顶部连接设置输入一次 CPA 管理密钥，验证成功后自动读取 CPA 服务地址，并将后台连接保存到 `state_file + ".connection.json"` 缓存文件，权限为 `0600`。该文件应与历史一起放在持久目录内，不要提交到 Git；密钥不写入插件配置、历史或日志，也不会返回浏览器。

在“令牌刷新”页签设置提前时长后保存启用。默认关闭、提前 **5 天**，支持天数或小时；页面顶部和账号列表展示下次刷新时间，关闭页面或重启插件后仍会运行。无法读取 CPA 服务地址或缓存不可用时暂停，页面会提示重新连接。

每分钟检查一次启用的 Codex 账号，按外层 access token 到期时间排队，串行调用 CPA 的单账号刷新接口。JWT `exp` 优先于文件的 `expired`；没有有效期或外层 refresh token 的账号跳过。成功后重新排期，临时失败退避，凭据失效停止重试；管理认证失败暂停队列，在顶部重新连接后恢复。重启后先核对最新凭据，不直接重放未确认请求。

插件通过 `POST /v8/management/credentials/refresh` 逐账号请求 CPA 刷新，结果未确认时不切换到旧接口重发。CPA 自身的后台和 401 刷新仍然生效。明确失效的授权（包括 `token_revoked`、`invalid_client` 和需要重新登录的刷新错误）停止重试，更新凭据后重新排期。重连前的迟到认证错误不会重新暂停队列。

“最近刷新”读取账号文件的外层 `last_refresh`，与插件的“最近尝试”分开展示。插件启用期间每分钟观察凭据变化，即使自动刷新关闭或后台连接未缓存，也会将检测到的更新写入插件运行日志和 UTC 归档，持久化去重；首次读取只建立基线。外部变化标记为“CPA 更新”，不推断自动或手动来源，也不导入 CPA 系统日志。

## 历史与通知

### 历史持久化

将 `state_file` 放在 CPA 的持久化挂载目录内，例如 Docker 中：

```yaml
state_file: /CLIProxyAPI/plugins/data/codex-5h-reset/history.json
```

最近日志默认保留 200 条，完整事件按 UTC 日期保存在同目录 `logs/` 下，默认保留 30 天。升级时保留挂载和文件路径；修改路径不会自动搬迁历史。历史不保存管理密钥、账号凭据和模型返回正文。

### 异常通知

Webhook 和 Bark 地址留空即关闭。预热失败和定时任务无可用账号时按轮次汇总。**后台额度检查独立告警**，不需要等下次预热或打开管理页。两者复用相同的通知渠道和模板，摘要最多列出 5 项，其余请查看运行日志。

- 账号 401（认证失败）、403（访问受限）首次发生即触发。CPA 管理接口 401 / 403 / 404 会暂停整个队列，作为一次管理故障告警，请检查连接和版本。不会因此自动刷新令牌。
- 额度超时、网关错误等连续 3 次才告警。前两次超时、网络或 5xx 错误分别最早在 15、30 秒后复查，实际执行按 15 秒巡检节拍。429 和带有效 `Retry-After` 的 503 遵守退避。失败期间仍阻断调度，预热前检查不会绕过告警门槛，模型请求本身的失败仍按轮次汇总。
- 后台将 20 秒内的事件合并为一次通知（`source=quota_guard`，`run_id` 为空）。同一凭证持续异常不重复推送，预热汇总与后台去重，重启保留已投递记录。已告警的临时故障转为 401 / 403 时另报认证异常。
- 主动复查成功后，只向曾成功接收告警的渠道发送一次恢复通知；合并窗口内已恢复的异常会合并说明。**查询恢复不代表额度已恢复**，达到保留下限的账号仍受保护。被动用量响应头、正常低额度和主动停用不会触发异常通知。

- **Webhook**：支持 GET / POST / PUT / PATCH / DELETE，以及 JSON / Form / Text。认证填写在 `Authorization` 等请求头中，旧 Basic Auth 字段会自动转换。
- **请求体模板**：支持 `{{notification}}`、`{{title}}`、`{{run_id}}`、`{{source}}`、`{{group}}`。JSON 变量放在字符串引号内；Form 使用值均为字符串的 JSON 对象；GET 不发送请求体。
- **测试通知**：使用当前表单，无需先保存；会实际向已填写渠道发送消息，不执行模型预热或保存配置。

例如 Apprise 可使用 JSON 请求体：

```json
{"body": "{{notification}}", "format": "text"}
```

通知请求每渠道超时 5 秒，不跟随重定向、不重试；失败不改变预热结果。通知地址、认证信息和请求模板不写入运行日志。

## 开发与发布

<details>
<summary>本地验证与构建</summary>

需要 Go 1.26、CGO / C 编译器、Python 3 和 Node.js。仅依赖 `gopkg.in/yaml.v3`，无前端框架或 npm 依赖。项目没有 TypeScript / lint 脚本，Go 静态检查使用 `go vet`。

以下为 Apple Silicon macOS 的本地验证命令；Linux 构建将 `.dylib` 换为 `.so`：

```sh
go test -race ./...
go vet ./...
python3 scripts/check_ui.py
node scripts/ui_auth_smoke.mjs
node scripts/ui_config_smoke.mjs
node scripts/ui_settings_smoke.mjs
node scripts/ui_quota_smoke.mjs
mkdir -p dist
go build -buildmode=c-shared -o dist/codex-5h-reset.dylib .
python3 scripts/abi_smoke.py dist/codex-5h-reset.dylib 0.1.11
python3 scripts/ui_server_smoke.py dist/codex-5h-reset.dylib
# 指向支持插件的 CPA 可执行文件，使用隔离的临时配置和空账号目录。
python3 scripts/cpa_host_smoke.py /path/to/cli-proxy-api dist/codex-5h-reset.dylib 0.1.11
```

启动模拟页面：

```sh
python3 scripts/ui_test_server.py dist/codex-5h-reset.dylib
```

使用模拟密钥 `test-management-key`；账号、模型请求和默认 Webhook 均为本地模拟数据。

使用 Docker 运行 `bash scripts/build_linux.sh 0.1.11` 构建 Linux 发布包。脚本在 manylinux2014 中构建，检查最高 GLIBC 版本不超过 2.17，并实际加载动态库验证 ABI。

</details>

推送 `vX.Y.Z` 标签后，[发布工作流](.github/workflows/release.yml) 自动检查和构建。工作流对 CPA v8.1.18、v8.1.23、v8.1.25 和最新稳定版去重，校验每个宿主包的 SHA-256，验证加载、鉴权、插件路由、v8 配置冲突、热重配置和空账号刷新响应。全部通过后发布 Linux amd64 ZIP 和 `checksums.txt`。动态库位于 ZIP 根目录。管理接口实现见 [plugin.go](plugin.go)，打包脚本见 [scripts/package.py](scripts/package.py)。
