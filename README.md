# openwebui-gateway

一个 Go 中间件，把 [Open WebUI](https://docs.openwebui.com/) 的三类外部能力接到一个或多个上游供应商：

- **联网搜索**（`external` web search）—— 当前实现 [TinyFish](https://docs.tinyfish.ai/)（TinySearch + TinyFetch）。
- **网页读取**（`external` web loader）—— 同上。
- **图片生成 / 图片修改**（OpenAI 兼容图片接口）—— 当前实现 [SenseNova 日日新](https://platform.sensenova.cn/doc)。
- **向量化**（OpenAI 兼容 embeddings 接口）—— 当前实现 [硅基流动 SiliconFlow](https://docs.siliconflow.cn/docs/api/embeddings-post)，模型固定 `BAAI/bge-m3`，内置限流队列。

形态是单个 Go 二进制，只做协议翻译：不缓存结果、不重排、不自动抓取正文、不改写图片。

---

## 目录

- [快速开始](#快速开始)
- [它做什么、不做什么](#它做什么不做什么)
- [联网搜索接口](#联网搜索接口)
- [图片接口](#图片接口)
- [向量化接口](#向量化接口)
- [配置](#配置)
- [部署](#部署)
- [扩展新的上游](#扩展新的上游)
- [开发](#开发)

---

## 快速开始

```bash
cp .env.example .env
# 编辑 .env：搜索要填 GATEWAY_SOURCES + TINYFISH_API_KEY，
# 图片要填 GATEWAY_IMAGE_SOURCES + GATEWAY_IMAGE_MODELS + SENSENOVA_API_KEY，
# 向量化要填 GATEWAY_EMBEDDING_SOURCES + SILICONFLOW_API_KEY。
# 三类能力互相独立，可以只开其中一类。
go run ./cmd/gateway
```

启动时会自动加载工作目录下的 `.env`：

- **环境变量优先**。已存在的变量不会被文件覆盖，容器与 CI 里注入的值始终生效。
- 默认的 `.env` 缺失时静默跳过；`GATEWAY_ENV_FILE` 显式指定时文件必须存在。
- 文件语法错误会直接报错并指出行号。

编译二进制注意参数顺序是 `-o <输出文件> <包路径>`：

```bash
go build -o gateway.exe ./cmd/gateway
```

---

## 它做什么、不做什么

**做：**

- 把 Open WebUI 的搜索请求翻译成上游搜索 API 调用，并归一化返回结果。
- 把 Open WebUI 的批量读取请求翻译成上游抓取调用，按上游单次数量限制切分批次。
- 把 Open WebUI 的 OpenAI 兼容图片请求翻译成 SenseNova 的 JSON 图片接口，包括把 multipart 的参考图转成 SenseNova 要求的 data URL / 公网 URL。
- 在配置了多个上游时按策略路由，失败自动降级到下一个。
- 把 OpenAI 兼容的向量化请求转发给硅基流动，并用队列 + 令牌桶把上游调用压在账户限流之内，遇到 429 自动退避重试。
- 搜索/读取失败返回 `200` + `[]`，让一次上游故障只影响这一次请求；图片失败返回真实错误码与上游原因，因为 Open WebUI 会把图片错误直接展示给用户。

**不做：**

- 不缓存结果、不重新排序、不计算相关性分数。
- 不在搜索阶段抓取正文（正文由 Open WebUI 通过 `/fetch` 单独请求）。
- 不解析或改写页面内容，`page_content` 就是上游返回的文本。
- 不把 SenseNova 返回的 24 小时临时链接转存到自己的存储。
- 向量化不做跨请求合批：合批需要精确 token 计数才能安全凑满 TPM，而精确计数要引入 bge-m3 的词表；在 2000 RPM 档位下收益不足以抵消延迟与复杂度。
- 向量化不做静默截断：超长文本交由上游判定，需要截断时由运维显式开启 `GATEWAY_EMBEDDING_TRUNCATE`。

---

## 联网搜索接口

### 兼容性要求

Open WebUI 对响应格式的校验很严格，且失败时的表现是「静默没结果」而不是报错：

| 规则 | 违反后的表现 |
| --- | --- |
| 两个响应都必须是**顶层 JSON 数组** | 包成 `{"results":[...]}` 会解析失败，搜索变空 |
| 每条搜索结果必须有**非空 `link`** | 任一条目 `link` 缺失或为空，整份响应被丢弃 |
| `/fetch` 的 `metadata.source` 必须**原样回填**请求中的 URL | 被规范化过的 URL 匹配不上，该页被静默丢弃 |
| 失败时返回 `200` + `[]`，而非 4xx/5xx | Open WebUI 用 `raise_for_status()`，非 2xx 会让整次搜索清空 |
| `/fetch` 必须能处理**一批最多 20 个 URL** | Open WebUI 按 20 个一批发送，假设只有 1 个会漏数据 |

### `POST /search`

请求体：

```json
{ "query": "搜索词", "count": 5 }
```

响应体：

```json
[
  { "link": "https://example.com/a", "title": "标题", "snippet": "摘要" }
]
```

### `POST /fetch`

请求体：

```json
{ "urls": ["https://a.example", "https://b.example"] }
```

响应体：

```json
[
  {
    "page_content": "页面正文……",
    "metadata": { "source": "https://a.example", "title": "标题" }
  }
]
```

`metadata.source` 严格等于请求中的原始字符串。取不到内容的 URL 不会出现在结果里。

### `GET /healthz`

返回 `{"status":"ok"}`，**不参与鉴权**。容器健康检查靠二进制自身完成（distroless 镜像里没有 shell、`curl` 或 `wget`）：

```bash
/gateway -healthcheck   # /healthz 返回 200 时退出码 0，否则 1
```

---

## 向量化接口

向量化接口是 **OpenAI 兼容** 的，路径与 OpenAI embeddings API 一致，因此 Open WebUI 只需按 OpenAI 连接配置。上游固定为硅基流动，模型固定 `BAAI/bge-m3`（1024 维，单条上下文 8192 tokens）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `POST` | `/v1/embeddings` | 主路径，OpenAI 规范 |
| `POST` | `/embeddings` | 兼容 base URL 不带 `/v1` 的客户端 |
| `GET` | `/v1/models` | 模型发现，返回 `BAAI/bge-m3` |

### 在 Open WebUI 中配置

**Admin Panel → Settings → Documents → Embedding** 新增一个 OpenAI 连接：

| 字段 | 值 |
| --- | --- |
| 引擎 | `OpenAI` |
| Base URL | `http://gateway:8000/v1`（也可以填 `http://gateway:8000`，两条路径都提供） |
| API Key | 与 `GATEWAY_API_KEY` 相同 |
| 模型 | `BAAI/bge-m3` |

### 请求与响应

请求体就是 OpenAI 规范，`input` 支持字符串与字符串数组：

```json
{ "model": "BAAI/bge-m3", "input": ["第一段", "第二段"], "encoding_format": "float" }
```

响应：

```json
{
  "object": "list",
  "model": "BAAI/bge-m3",
  "data": [
    { "object": "embedding", "index": 0, "embedding": [0.01, -0.02, "..."] },
    { "object": "embedding", "index": 1, "embedding": [0.03, 0.04, "..."] }
  ],
  "usage": { "prompt_tokens": 12, "total_tokens": 12 }
}
```

网关与上游的差异由本程序消化：

| 项目 | 行为 |
| --- | --- |
| `model` | 一律改写为 `GATEWAY_EMBEDDING_MODEL`（默认 `BAAI/bge-m3`），忽略客户端传值 |
| `dimensions` | 丢弃。bge-m3 固定 1024 维，该参数只对 Qwen3 系列有效 |
| `encoding_format` | 接受 `float` / `base64`。上游始终按 `float` 请求，`base64` 由网关本地编码（小端 float32），不依赖上游实现细节 |
| `input` 为 token 数组 | 返回 `400`。没有词表无法还原文本，转发没有意义 |
| `input` 条数 | 无内置上限（上游中文手册未规定数组长度上限，实测 40 条正常）。可用 `GATEWAY_EMBEDDING_MAX_INPUTS` 加安全阀 |
| 单条超长 | 交由上游判定，上游的 `400` 原样透传。需要自动截断时设 `GATEWAY_EMBEDDING_TRUNCATE=left\|right` |

### 限流与队列

硅基流动的限流是**账户级、按模型**计算的，不是按 API Key 计算，所以整个进程只有一个限流器，多个 Key 共享同一份预算。

```
客户端 → FIFO 队列（深度 GATEWAY_EMBEDDING_QUEUE_DEPTH）
       → 固定 worker 池（GATEWAY_EMBEDDING_WORKERS）
       → 令牌桶（RPM + TPM 双桶）
       → 上游
```

行为：

- 队列满时新的请求**阻塞等待**，不丢弃、不返回 429。
- 单个请求**没有总等待预算**：一直排队/重试，直到客户端断开连接。
- 上游返回 `429` / `5xx` / 网络错误时退避重试，退避从 `GATEWAY_EMBEDDING_RETRY_BASE` 指数增长到 `GATEWAY_EMBEDDING_RETRY_MAX`，带 ±20% 抖动。
- 退避是**全局生效**的：一次 429 会暂停所有 worker，避免各自重试形成二次冲击。
- 上游若返回 `Retry-After`，优先采用它。
- `400` 等请求本身的错误不重试，直接透传给客户端。
- `401`/`403` 会切换到 Key 池里的下一个 Key；`429` 不会（账户级限流换 Key 无效）。

已实测：`RPM=6` 时连发 8 个请求，前 6 个立即返回，第 7、8 个分别等待约 9s、19s 后成功，全部 `200`。

### 错误响应

向量化失败会返回真实的 HTTP 状态码与 OpenAI 错误信封，因为 OpenAI 客户端会据此重试或展示原因：

```json
{ "error": { "message": "TPM limit reached", "type": "rate_limit_error", "code": 429 } }
```

| 状态码 | 场景 |
| --- | --- |
| `400` | 请求体非法、`input` 为空、token 数组输入、上游拒绝该输入（如超长） |
| `401` | 入站鉴权失败 |
| `429` | 上游持续限流且 `GATEWAY_EMBEDDING_MAX_ATTEMPTS` 用尽 |
| `502` | 上游返回不可重试的错误 |
| `503` | 未配置 `GATEWAY_EMBEDDING_SOURCES` |

---

## 图片接口

图片接口是 **OpenAI 兼容** 的，路径与 OpenAI images API 一致，因此 Open WebUI 只需按 OpenAI 连接配置：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `POST` | `/images/generations` | 文生图，JSON 请求 |
| `POST` | `/images/edits` | 图生图 / 修改，multipart 请求 |
| `GET` | `/models` | 模型列表，Open WebUI 用它在连接未填 model_ids 时发现模型 |
| `GET` | `/model/info` | 能力声明，告诉 Open WebUI 该模型支持生成与修改 |

### 在 Open WebUI 中配置

**Admin Panel → Settings → Image** 新增一个连接：

| 字段 | 值 |
| --- | --- |
| 类型 | `openai` |
| Base URL | `http://gateway:8000`（末尾不带 `/v1`） |
| API Key | 与 `GATEWAY_API_KEY` 相同 |
| Model IDs | `sensenova-u1.6-lite`（与 `GATEWAY_IMAGE_MODELS` 一致） |

Open WebUI 会请求 `{url}/images/generations`、`{url}/images/edits`、`{url}/models` 与 `{url}/model/info`，本网关全部提供。若在连接里显式填了 Model IDs，`/models` 与 `/model/info` 不是必需，但保留它们不影响使用。

### 请求与响应的差异

Open WebUI 按 OpenAI 规范发请求，SenseNova 与之有三处不同，由网关消化：

| 项目 | Open WebUI（OpenAI 规范） | SenseNova | 网关处理 |
| --- | --- | --- | --- |
| 请求体 | 生成用 JSON，修改用 **multipart** | 两者都是 **JSON** | 解析 multipart，组装成 JSON |
| 参考图 | multipart 文件（data URL） | `images: [{"image_url": ...}]`，必须是 URL 或完整 data URL | 上传文件转成 `data:{mime};base64,...` |
| 额外参数 | `quality` / `style` / `background` | 无对应字段 | 读取后丢弃，不透传 |
| 模型 | `model` 必填 | `model` 必填，默认 `sensenova-u1.6-lite` | 请求里的 `model` 优先，否则用配置默认值 |
| 返回 | `data[].b64_json` 或 `data[].url` | 同样二选一 | 原样映射，默认请求 `b64_json` |

关于 `response_format`：Open WebUI 对非 `gpt-image*` 模型显式发送 `response_format=b64_json`。SenseNova 的 `url` 有效期只有 24 小时，因此默认也请求 `b64_json`，避免对话历史里的图片过期。需要临时链接时可设 `SENSENOVA_IMAGE_RESPONSE_FORMAT=url`。

### 错误处理

图片与搜索不同：Open WebUI 会把图片接口的错误原因直接展示给用户，所以本网关返回真实状态码，并保留上游错误信息：

```json
{ "error": { "code": 502, "message": "all sources failed (tried sensenova): sensenova: upstream returned status 400: {\"error\":{\"message\":\"Invalid size\"}}", "type": "upstream_error" } }
```

| 状态码 | 含义 |
| --- | --- |
| `400` | 请求本身有问题（缺 prompt、multipart 无法解析、图片过大） |
| `502` | 上游拒绝或全部上游失败，`message` 含上游原因 |
| `503` | 未配置图片上游（`GATEWAY_IMAGE_SOURCES` 为空） |
| `401` | 入站鉴权失败 |

### SenseNova 接口约束

网关按 SenseNova 文档校验并规范化：

- `size` 必须是 `auto` 或 `WIDTHxHEIGHT`，宽高为 32 的倍数、介于 512–4096、比例不超过 3:1。配置里的 `SENSENOVA_IMAGE_SIZE` 在启动时校验，请求里的 `size` 交由上游判定。
- `n` 当前仅支持 1，超过的值不会透传。
- 修改接口最多 5 张参考图，第 1 张为主编辑图；超出部分截断（`GATEWAY_MAX_EDIT_IMAGES` 可调）。
- `self_correction` 仅生成接口支持，修改请求不发送。
- `watermark`、`prompt_extend`、`self_correction`、`output_format` 通过环境变量配置，因为 Open WebUI 界面没有对应字段。

---

## 配置

完整示例见 [.env.example](.env.example)。时长字段既可写 `30s`，也可写纯数字秒 `30`。配置有误时进程启动即失败，并一次性列出所有问题。

### 网关变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `GATEWAY_LISTEN_ADDR` | `:8000` | 监听地址 |
| `GATEWAY_API_KEY` | 空 | 入站 Bearer Token，逗号分隔可配多个；留空则不校验 |
| `GATEWAY_SOURCES` | 空 | 搜索/读取来源列表，逗号分隔，顺序即优先级；留空则只提供图片 |
| `GATEWAY_IMAGE_SOURCES` | 空 | 图片来源列表；留空则关闭图片接口 |
| `GATEWAY_IMAGE_MODELS` | 空 | `/models` 与 `/model/info` 暴露的模型 id；配置了图片来源时必填 |
| `GATEWAY_EMBEDDING_SOURCES` | 空 | 向量化来源，只接受一个值（`siliconflow`）；留空则关闭向量化接口 |
| `GATEWAY_EMBEDDING_MODEL` | `BAAI/bge-m3` | 对外暴露并向上游请求的模型 id |
| `GATEWAY_EMBEDDING_RPM` | `2000` | 全局每分钟请求预算 |
| `GATEWAY_EMBEDDING_TPM` | `500000` | 全局每分钟 token 预算 |
| `GATEWAY_EMBEDDING_WORKERS` | `8` | 上游并发 worker 数 |
| `GATEWAY_EMBEDDING_QUEUE_DEPTH` | `512` | 队列深度，满时入队阻塞 |
| `GATEWAY_EMBEDDING_MAX_ATTEMPTS` | `0` | 单请求最多尝试次数，`0` 为不限（直到客户端断开） |
| `GATEWAY_EMBEDDING_RETRY_BASE` | `1s` | 退避基数 |
| `GATEWAY_EMBEDDING_RETRY_MAX` | `30s` | 退避上限 |
| `GATEWAY_EMBEDDING_TIMEOUT` | `60s` | 单次上游 HTTP 预算 |
| `GATEWAY_EMBEDDING_MAX_INPUTS` | `0` | 单请求 input 条数上限，`0` 为不限 |
| `GATEWAY_EMBEDDING_TRUNCATE` | 空 | `left` / `right` / 空；交给上游截断超长文本 |
| `GATEWAY_STRATEGY` | `primary_fallback` | `primary_fallback` 或 `random` |
| `GATEWAY_SEARCH_TIMEOUT` | `15s` | 单个来源的搜索预算 |
| `GATEWAY_FETCH_TIMEOUT` | `60s` | 单个来源的读取预算 |
| `GATEWAY_IMAGE_TIMEOUT` | `180s` | 单个来源的图片预算 |
| `GATEWAY_MAX_BODY_BYTES` | `1048576` | 搜索/读取请求体上限 |
| `GATEWAY_MAX_SEARCH_COUNT` | `20` | 搜索结果条数上限 |
| `GATEWAY_MAX_FETCH_URLS` | `50` | 单次读取的 URL 上限 |
| `GATEWAY_MAX_SNIPPET_CHARS` | `2000` | snippet/title 截断长度 |
| `GATEWAY_MAX_RESULTS_PER_SOURCE` | `0` | 单来源结果上限，`0` 为不限 |
| `GATEWAY_MAX_IMAGE_BODY_BYTES` | `33554432` | 图片请求体上限 |
| `GATEWAY_MAX_IMAGE_MEMORY_BYTES` | `8388608` | multipart 内存上限，超出落盘 |
| `GATEWAY_MAX_IMAGE_BYTES` | `10485760` | 单张图片上限 |
| `GATEWAY_MAX_EDIT_IMAGES` | `5` | 单次修改转发的参考图上限 |
| `GATEWAY_LOG_LEVEL` | `warn` | `debug` / `info` / `warn` / `error` |

`GATEWAY_SOURCES`、`GATEWAY_IMAGE_SOURCES` 与 `GATEWAY_EMBEDDING_SOURCES` 不能同时为空；同一来源可同时出现在多个列表中，各取所需的能力。### 路由策略

| 值 | 行为 |
| --- | --- |
| `primary_fallback` | 严格按配置顺序尝试 |
| `random` | 每次请求随机打乱来源顺序 |

降级规则：

- **搜索**：取第一个非空结果。空结果与错误都算失败，继续下一个来源。
- **读取**：继续向后面的来源索取前面没拿到的 URL。
- **图片**：取第一个返回至少一张图的结果，错误与空结果都继续下一个来源。

### TinyFish 变量

| 变量 | 说明 |
| --- | --- |
| `TINYFISH_API_KEY` | 必需，逗号分隔可配多个，作为 `X-API-Key` 发送 |
| `TINYFISH_LOCATION` / `LANGUAGE` / `DOMAIN_TYPE` / `PURPOSE` | 搜索参数 |
| `TINYFISH_INCLUDE_DOMAINS` / `EXCLUDE_DOMAINS` | JSON 数组或逗号分隔 |
| `TINYFISH_RECENCY_MINUTES` / `AFTER_DATE` / `BEFORE_DATE` | 时间过滤 |
| `TINYFISH_PUB_YEAR_MIN` / `PUB_YEAR_MAX` | 仅 `research_paper` |
| `TINYFISH_FETCH_FORMAT` / `FETCH_TTL` / `FETCH_PER_URL_TIMEOUT_MS` | 抓取参数 |
| `TINYFISH_SEARCH_TIMEOUT` / `FETCH_TIMEOUT` | 单次上游 HTTP 超时 |

### SenseNova 变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `SENSENOVA_API_KEY` | — | 必需，逗号分隔可配多个 |
| `SENSENOVA_IMAGE_MODEL` | `sensenova-u1.6-lite` | 默认模型 |
| `SENSENOVA_IMAGE_SIZE` | 空 | `auto` 或 `WIDTHxHEIGHT` |
| `SENSENOVA_IMAGE_OUTPUT_FORMAT` | `png` | `png` / `jpeg` / `webp` |
| `SENSENOVA_IMAGE_RESPONSE_FORMAT` | `b64_json` | `b64_json` / `url` |
| `SENSENOVA_IMAGE_WATERMARK` | `true` | 官方 Logo 水印 |
| `SENSENOVA_IMAGE_PROMPT_EXTEND` | `true` | 提示词自动润色 |
| `SENSENOVA_IMAGE_SELF_CORRECTION` | `true` | 文字自修正（仅生成） |
| `SENSENOVA_IMAGE_TIMEOUT` | `180s` | 单次上游 HTTP 超时 |

### SiliconFlow 变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `SILICONFLOW_API_KEY` | — | 必需，逗号分隔可配多个。账户级限流下多 Key 不增加吞吐，只在某个 Key 失效时切换 |
| `SILICONFLOW_EMBEDDING_MODEL` | `BAAI/bge-m3` | 上游模型，应与 `GATEWAY_EMBEDDING_MODEL` 一致 |
| `SILICONFLOW_EMBEDDING_TRUNCATE` | 空 | `left` / `right` / 空 |
| `SILICONFLOW_EMBEDDING_TIMEOUT` | `60s` | 单次上游 HTTP 超时 |

### Key 池行为

所有上游共用同一套规则（`internal/keypool`）：

- 按顺序尝试，重复的 key 会被丢弃。
- 遇到 `401` / `402` / `403` / `429` / `500` / `503` 换下一个 key。
- 遇到 `400` / `422` 立即失败，不按 key 数量放大同一份坏请求。
- 瞬时传输错误先对同一个 key 重试最多 2 次，再考虑换 key。
- 调用方自身超时（`context.DeadlineExceeded`）不重试。

向量化（SiliconFlow）例外：`429` 是**账户级**限流，换 Key 无效，所以只对 `401`/`402`/`403` 换 Key，`429` 交给队列统一退避。

### 固定值

| 项目 | 固定值 |
| --- | --- |
| 搜索 / 读取 / 健康路径 | `/search` / `/fetch` / `/healthz` |
| 图片路径 | `/images/generations` / `/images/edits` / `/models` / `/model/info` |
| TinySearch 端点 | `https://api.search.tinyfish.ai` |
| TinyFetch 端点 | `https://api.fetch.tinyfish.ai` |
| SenseNova 端点 | `https://token.sensenova.cn` |
| 向量化路径 | `/v1/embeddings`（兼容 `/embeddings`）、`/v1/models` |
| SiliconFlow 端点 | `https://api.siliconflow.cn/v1/embeddings` |

端点固定避免了把 API Key 误发到未知主机。需要走代理时用标准的 `HTTP_PROXY` / `HTTPS_PROXY`。

---

## 部署

### 二进制

```bash
go build -o gateway ./cmd/gateway
./gateway
```

### 容器

```bash
docker run --rm -p 8000:8000 \
  -e GATEWAY_API_KEY=change-me \
  -e GATEWAY_IMAGE_SOURCES=sensenova \
  -e GATEWAY_IMAGE_MODELS=sensenova-u1.6-lite \
  -e SENSENOVA_API_KEY=your-sensenova-key \
  ghcr.io/77taibai/openwebui-gateway:latest
```

只跑向量化时，`GATEWAY_SOURCES` 与 `GATEWAY_IMAGE_SOURCES` 都可以留空：

```bash
docker run --rm -p 8000:8000 \
  -e GATEWAY_API_KEY=change-me \
  -e GATEWAY_EMBEDDING_SOURCES=siliconflow \
  -e SILICONFLOW_API_KEY=your-siliconflow-key \
  ghcr.io/77taibai/openwebui-gateway:latest
```

镜像基于 distroless，以非 root 用户运行，内置 CA 证书。镜像自带 `HEALTHCHECK`，compose 里也可以显式覆盖：

```yaml
services:
  gateway:
    image: ghcr.io/77taibai/openwebui-gateway:latest
    ports:
      - "8000:8000"
    environment:
      GATEWAY_API_KEY: change-me
      GATEWAY_SOURCES: tinyfish
      GATEWAY_IMAGE_SOURCES: sensenova
      GATEWAY_IMAGE_MODELS: sensenova-u1.6-lite
      GATEWAY_EMBEDDING_SOURCES: siliconflow
      TINYFISH_API_KEY: your-tinyfish-key
      SENSENOVA_API_KEY: your-sensenova-key
      SILICONFLOW_API_KEY: your-siliconflow-key
    healthcheck:
      test: ["CMD", "/gateway", "-healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 5s
```

`test` 必须用 exec 形式（`CMD`）并写绝对路径：镜像里没有 `/bin/sh`。

---

## 扩展新的上游

1. 新建 `internal/provider/<name>/`。
2. 实现 `provider.Searcher` / `Fetcher` / `ImageGenerator` / `ImageEditor` / `Embedder` 中需要的接口。配置通过 `provider.Env` 读取，键名不带前缀：写 `API_KEY` 即读 `<NAME>_API_KEY`。
3. 在 [cmd/gateway/main.go](cmd/gateway/main.go) 的 `registerSources` 注册。
4. 把名字加入 `GATEWAY_SOURCES` 或 `GATEWAY_IMAGE_SOURCES`。

向量化目前只接受单个来源：上游限流是账户级的，配置多个来源只会让同一个预算被重复计算，因此 `GATEWAY_EMBEDDING_SOURCES` 多于一个会启动失败。

```go
func registerSources(r *provider.Registry) error {
	if err := r.Register(tinyfish.Name, tinyfish.New); err != nil {
		return err
	}
	if err := r.Register(sensenova.Name, sensenova.New); err != nil {
		return err
	}
	return r.Register(siliconflow.Name, siliconflow.New)
}
```

---

## 开发

```bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
```
