# DeepSeek Search / Fetch 北向适配面

把 WorkBuddy agenttool（`/agenttool/v1/search`、`/agenttool/v1/webfetch`）适配成 DeepSeek
的 `POST /v1/tools/search` 与 `POST /v1/tools/fetch`。形状、类型严格性、降级码与错误码以
DeepSeek 官方契约（2026-11）为准；能力清单见
[`search-adapter-capabilities.json`](./search-adapter-capabilities.json)。

实现：`internal/server/search_adapter.go`；探针：`scripts/search_adapter_conformance.sh`。

## 与既有入口的关系

| 路径 | 形态 | 说明 |
|---|---|---|
| `/v1/search/messages` | Anthropic Messages | 既有入口，行为不变 |
| `/v1/fetch` | 项目自定义 JSON | 既有入口，行为不变 |
| **`/v1/tools/search`** | DeepSeek Search | 新增，严格契约 |
| **`/v1/tools/fetch`** | DeepSeek Fetch | 新增，严格契约 |

四条路径共用同一套选号 / 在途租约 / token 刷新 / 错误冷却（`rotateAgentTool`），
北向密钥沿用网关的 `api_key`。

面板的工具目录（`panelToolEntries`）只暴露两个**契约入口**：`/v1/tools/search`
与 `/v1/tools/fetch`。旧入口属于兼容层，不再出现在能力目录里——否则客户端会按
错的 schema（Anthropic tools vs `{query,count}`）发请求。

## 能力与降级

WorkBuddy 上游的搜索请求体只有 `{query, type:"text2text", max_results}`，**没有**域名、
语言、时间、本地化、原始问题的结构化参数。因此：

| 能力 | 支持度 | 码 |
|---|---|---|
| `site:` | forwarded | `site_forwarded` |
| `-site:` | forwarded | `exclude_site_forwarded` |
| `lang:` | forwarded | `lang_forwarded` |
| `after:` / `before:` | forwarded | `after_forwarded` / `before_forwarded` |
| `ori_question` | ignored | `ori_question_ignored` |
| `localization` | ignored | `localization_ignored` |
| `need_content` | structured | 逐条 `/agenttool/v1/webfetch` 补全 |
| `summary` | 上游长摘录原文，`snippet` 由它按句末截到 200 字 | 无（非能力缺失） |
| `count > 10` | 截断到 10 | `count_limited` |

`forwarded` 的含义是「原样留在查询文本，语义不保证」，不是「已实现」。
实测 `site:example.com deepseek` 会返回站外结果，说明上游并未结构化消费该运算符。

`after` 与 `before` 同时出现且区间为空时，适配层直接返回 `{"results":[]}`，
不产生上游调用（这是唯一一处对 forwarded 运算符的结构化短路）。

## 结果字段

| 字段 | 取值 |
|---|---|
| `rerank_score` | 恒 `0`。上游无相关性分数；0 同时表示「未知」与「最低」，禁止跨 provider 比较 |
| `site_name` | 上游 `site`（站点显示名）存在时使用，否则 `null`；不拿 hostname 冒充 |
| `site_icon` | 上游 `favicon` 存在时使用，否则 `null` |
| `date` | 恒 `null`（上游无发布时间） |
| `authority` | 恒 `-1`（上游无权威层级） |
| `summary` / `snippet` | `summary` 用上游长摘录原文（700–1024 字）；`snippet` 由它按句末标点截到 200 字内，截断时补 `…` |
| `content` | `need_content=false` 时恒 `""`；`true` 时有界补全 |

## 错误映射

| 上游 | 北向 |
|---|---|
| 401 / 403 | **500** `upstream_authentication_error`（部署方配置问题，绝不透传 401/403） |
| 402 / 14018 | **500** `upstream_billing_error`（不声明北向余额语义） |
| 429 | 429 `upstream_rate_limit` + `Retry-After`（整数秒，上限 300） |
| 5xx / 队列满 | 500 `upstream_service_error` |
| 2xx 但响应体无法解析 | 500 `upstream_invalid_response`（不归到网络错误） |
| 连接层失败（Search） | 500 `upstream_network_error` |
| 超时（单次上游 20s） | 504 `upstream_timeout` |
| 总预算耗尽（30s） | 504 `deadline_exceeded` |
| 其他 4xx | 500 `upstream_request_rejected` |
| Fetch 目标 404 | 404 `fetch_not_found` |
| Fetch 连接层失败 | 404 `fetch_unavailable`（可重试） |
| Fetch 空正文 | 404 `fetch_no_content` |
| Fetch 正文 > 1 MiB | 404 `fetch_content_too_large` |
| Fetch 字面私网 IP | 403 `fetch_private_address` |
| Fetch 端口非 80/443 | 403 `fetch_forbidden` |

错误体固定四键（`message` / `type` / `param` / `code`），`param` 恒 `null`；
message 为固定文案，不回贴上游原文。

## 预算

| 项 | 值 |
|---|---|
| 请求体 | 8 KiB（超出 413） |
| 单次上游调用 | 20 s（超出 504 `upstream_timeout`） |
| 单请求总预算 | 30 s（检索 + 正文补全共用；耗尽 504 `deadline_exceeded`） |
| 补全页数 | ≤ `count`（≤ 10） |
| 单页正文 | 1 MiB（超出该页正文置空） |
| 单响应正文总量 | 2 MiB（超出从末位裁剪，报 `content_truncated`） |
| 重试 | 0（以「换号」代替同号退避，次数由 `max_rotate` 决定，默认 3） |

## 已知限制与偏差

1. `query` 契约允许 1 个字符，上游 schema 要求 ≥ 2：适配层提前 400，避免把合法单字
   查询变成 5xx。
2. 上游只有一个长摘录字段（700–1024 字）：`summary` 用原文，`snippet` 截到 200 字并尽量落在句末标点；因此不再产生 `summary_fallback`。
3. `after/before/lang/site` 均为文本透传，上游不保证消费（见上）。
4. `localization` 无论是否为合法 IP 都忽略并报码——上游没有可传的参数。
5. Fetch 的 `title` 优先用上游值；上游把站点名当标题（≤8 字）或标题为空、且正文开头有更长的一级标题时，改用该 H1（页面自身标题）。公众号实测：`title` 由「微信公众平台」修正为文章标题。
6. Fetch 的 SSRF 防护分两层：本层只拦字面私网 IP 与非 80/443 端口；
   DNS 解析与重定向逐跳校验由上游服务端负责，本层未独立验证其覆盖度。
7. Fetch 不跟随重定向（由上游处理），跳数上限不可观测，故 `max_redirects` 记为 0。
8. 无 408/429/5xx 的同号重试预算；重试表现为换号。
9. `Retry-After` 只透传纯数字秒；HTTP-date 形式按契约丢弃（不编造数值）。

## 探针

对本地实例（mock 上游 + 假账号，不接触真实凭据）实测：

```bash
BASE=http://127.0.0.1:18090 KEY=probe-key MOCK=1 \
  bash scripts/search_adapter_conformance.sh
# == 汇总: PASS=46 FAIL=0 ==
```

覆盖 P0 形状（顶层仅 `results`、10 字段、类型、`content` 空串、空结果、count 上限、
Fetch 形状）、P1 严格性（空白/超长 query、count 边界与类型、`need_content` 类型、
`ori_question` 空串、`localization` null、非法 JSON、Content-Type、405、404、Fetch URL）、
P2 语义（运算符报码、空区间、本地化、正文补全、去重、`date`/`authority`/`rerank_score`）、
P3 可观测性（`X-Request-Id` 回显、降级码字典序去重）、P5 安全（私网 IP、端口、401+WWW-Authenticate、
伪造 `X-Provider`）、P4 部分（401→500、500→500、原文不泄露）。

补充真实上游验证（不产生积分消耗）：

- `反重力` 检索：`snippet` 198 / 169 / 193 字，`summary` 1024 / 790 / 697 字，无降级头。
- 公众号抓取：`title` 由上游的「微信公众平台」修正为文章标题，正文 3090 字，0.21s。

单独人工验证：上游 429 + `Retry-After: 3` → 北向 429 + `Retry-After: 3`。

未做：真实上游 P6 联调（会计费，需用户提供凭据并要求）。真实上游的语义差异
（尤其 `site:` 不被消费）已在能力清单中声明为 `forwarded`。
