# 对接变更说明 · 2026-12-08（池节点清单 + 每 IP 出口查询与钉住）

面向**外部对接平台**的单次变更说明。逐条标注「新增 / 修改」与生效日期；
接口的完整背景与已有接口请看 [api.md](api.md)。

| 项 | 值 |
|---|---|
| 变更日期 | 2026-12-08 |
| 生效版本 | 控制面提交 `522d191` 及之后（`GET /api/proxies/active` 的 `turnout.gateway_version` 可核对） |
| 兼容性 | 全部为新增，非 breaking；已有字段语义不变 |
| 影响面 | 只读接口新增两个；一个新写接口；`GET /api/pool/terminal` 只增加字段 |
| 鉴权 | 与现有 `/api/*` 一致：控制台账号登录后的会话 cookie（未登录 401） |

---

示例里的 `-b cookiejar` 是先登录得到的会话 cookie：

```bash
curl -s -c cookiejar -H 'Content-Type: application/json' \
  -d '{"username":"turnout","password":"turnout"}' \
  https://<node-ip>:18080/api/auth/login --cacert /var/lib/turnout/api-tls/cert.pem
```

## 一、变更清单

| 日期 | 类型 | 接口 | 说明 |
|---|---|---|---|
| 2026-12-08 | 新增 | `GET /api/pools/nodes` | 池节点清单：AI 池 / 非 AI 池下的节点，区分 VIP 与普通 |
| 2026-12-08 | 新增 | `GET /api/pool/terminals` | 枚举每个路由单元（IP 或 suffix 桶）的 AI / 非 AI 出口 |
| 2026-12-08 | 新增 | `PUT /api/pool/terminal?ip=X` | 钉住某 IP 各类的 primary 出口（写 `gateway.yaml` + 热重载） |
| 2026-12-08 | 修改 | `GET /api/pool/terminal?ip=X` | 顶层与 `pools[]` 各增加 `pinned` 字段（新增字段，旧字段不动） |
| 2026-12-08 | 修改 | `gateway.yaml` | 新增 `vip:` 与 `terminal_pins:` 两段（可选，缺省不影响运行） |
| 2026-12-08 | 新增 | `GET /api/pools/vip` | 读 VIP 分类规则 + 当前命中的节点 |
| 2026-12-08 | 新增 | `PUT /api/pools/vip` | 整体替换 VIP 规则；`dry_run` 只预览不落盘 |
| 2026-12-08 | 新增 | 控制台 | 「池节点」「每 IP 出口」两个页面（仅 UI，不影响接口） |

**老节点的兼容**：未升级的节点对三个新接口返回 `404`。对接方应先看
`GET /api/proxies/active` 的 `turnout.gateway_version`，或把三个新接口的 `404`
当作「该节点不支持本功能」而**不要**报错重试。

---

## 二、新增：`GET /api/pools/nodes`

回答「这个节点上有哪些出口节点、分别属于 AI 池还是非 AI 池、哪些是 VIP」。

```bash
curl -b cookiejar \
  "https://<node-ip>:18080/api/pools/nodes"
```

```json
{
  "generated_at": "2026-12-08T10:00:00Z",
  "subnet": "10.1.2.0/24",
  "node_count": 42,
  "vip": {
    "node_pattern": "美国_(BGP|IEPL)",
    "nodes": ["hutao/香港_独享"],
    "count": 6
  },
  "pools": [
    {
      "name": "ai-pool",
      "node_pattern": "美国_",
      "size": 8,
      "per_terminal": true,
      "membership_published": true,
      "member_count": 8,
      "vip_count": 6,
      "normal_count": 2,
      "nodes": [
        {
          "name": "hutao/美国_BGP_E",
          "subscription": "hutao",
          "type": "trojan",
          "server": "203.0.113.10",
          "vip": true,
          "member": true,
          "candidate": true,
          "health": {"name": "hutao/美国_BGP_E", "alive": true, "rtt_p95_ms": 252, "...": "..."}
        }
      ]
    }
  ],
  "other": {
    "name": "",
    "per_terminal": true,
    "membership_published": true,
    "member_count": 34,
    "vip_count": 0,
    "normal_count": 34,
    "nodes": ["..."]
  }
}
```

### 字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `generated_at` | string | 生成时间（RFC 3339） |
| `subnet` | string | 本节点拦截的 `client_subnet`；空串表示未配置 |
| `node_count` | int | 当前渲染的节点总数 |
| `vip.node_pattern` | string | 运营方在 `gateway.yaml` 声明的 VIP 正则（Go RE2，匹配 `订阅/节点名`） |
| `vip.nodes` | string[] | VIP 显式名单，与正则取并集 |
| `vip.count` | int | 去重后的 VIP 节点数 |
| `pools[]` | array | 每个 `gateway.yaml` 分类池一项；节点只出现在**第一个认领它**的池里 |
| `pools[].membership_published` | bool | `false` = 评分器尚未发布该池成员。此时 `member` 全为 `false`，含义是「还没算」，**不是「池为空」** |
| `pools[].member_count` | int | 当前承载该类流量的节点数 |
| `pools[].vip_count` / `normal_count` | int | 该池内 VIP / 普通节点数 |
| `nodes[].name` | string | 节点 tag（`订阅/节点名`），其他接口里的节点标识都用这个值 |
| `nodes[].subscription` | string | 订阅名（`name` 的前缀） |
| `nodes[].type` / `server` | string | 可选，协议与服务器地址 |
| `nodes[].vip` | bool | **新增分类**：是否为 VIP（运营方声明口径） |
| `nodes[].member` | bool | 当前是否在该类的渲染成员里（真正承载该类流量） |
| `nodes[].candidate` | bool | 该类能否从这个节点取流量。`PUT /api/pool/terminal` **只接受** `candidate=true` 的节点 |
| `nodes[].health` | object | 可选，与该节点在 `/api/nodes/health` 中的条目同形；评分器未启用时缺省 |
| `other` | object | 未被任何分类池认领的节点，即默认「非 AI」出口的来源。字段同 `pools[]`，`name` 为空串 |

### 错误

| 状态 | 含义 |
|---|---|
| 401 | 没有有效会话（未登录 / 会话过期） |
| 404 | 节点未升级到支持本接口的版本 |

---

## 三、新增：`GET /api/pool/terminals`

回答「每个 IP 当前走哪个出口」，并列出全部手动钉住（pin）。

> 与已有 `GET /api/pool/terminal?ip=X` 的区别：那个接口回答「这个 IP 在哪」，
> 这个接口回答「哪些 IP 在这个刚出问题的节点上」。前者单点查询，后者全量枚举。

```bash
curl -b cookiejar \
  "https://<node-ip>:18080/api/pool/terminals"
```

```json
{
  "subnet": "10.1.2.0/24",
  "bucket_mode": false,
  "total": 254,
  "pools": ["ai-pool"],
  "pins": [
    {"ip": "10.1.2.42", "class": "", "node": "hutao/香港_BGP_A", "applied": true}
  ],
  "terminals": [
    {
      "ip": "10.1.2.42",
      "match": "10.1.2.42/32",
      "bucket": false,
      "default": {
        "primary": "hutao/香港_BGP_A",
        "secondary": "momo/🇭🇰香港06_WD",
        "group_name": "fb-pin-9f2c1b7a4d03",
        "pinned": "hutao/香港_BGP_A"
      },
      "pools": [
        {
          "pool": "ai-pool",
          "primary": "hutao/美国_BGP_E",
          "secondary": "momo/🇺🇸美国07_WD",
          "group_name": "fb-ai-pool-p-6f5e4d3c2b1a"
        }
      ]
    }
  ]
}
```

### 字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `subnet` | string | `client_subnet` |
| `bucket_mode` | bool | `true` = 网段超过 1024 个主机，按地址后缀分桶：`total=1024`，每行是一个桶 |
| `total` | int | 路由单元数（`/24` 为 254；桶模式固定 1024） |
| `pools` | string[] | 已开启 `per_terminal: true` 的分类池名，与行的 `pools[]` 一一对应 |
| `pins[]` | array | 配置中的全部 pin，见下表 |
| `pins[].ip` | string | 被钉住的地址 |
| `pins[].class` | string | `""` = 默认（非 AI）类；其他值是分类池名 |
| `pins[].node` | string | 钉住的节点 tag |
| `pins[].applied` | bool | `false` = 该节点当前不在节点列表里（订阅被删/改名）。pin **仍保留**在 `gateway.yaml`，但渲染器会跳过它 |
| `terminals[].ip` | string | 地址；桶模式下是桶的后缀形式（如 `0.0.1.126`），**不是真实地址** |
| `terminals[].match` | string | 实际渲染的规则匹配式（`10.1.2.42/32` 或 `0.0.1.126/10`） |
| `terminals[].bucket` | bool | `true` = 桶行。桶没有唯一主人，因此**永远没有 pin** |
| `terminals[].default` | object | 默认（非 AI）类的出口：`primary` / `secondary` / `group_name` / `pinned` |
| `terminals[].pools[]` | array | 每个分类池的出口，字段同上，另含 `pool` |

### 注意

- **`primary` 是 HRW 选出的首选节点，不一定是当前正在用的那个**：`primary`
  的 alive 为 false 时 mihomo 会自动走 `secondary`。判断「此刻谁在承载流量」用
  单点接口 `GET /api/pool/terminal?ip=X` 的 `active_node`，它带健康数据。
- 桶模式下行数是 1024 且 `ip` 不是可路由地址，不要拿它做终端资产盘点；需要
  逐个真实地址时请把 `client_subnet` 收敛到 `/22` 及更小的网段。
- 口径：`primary` / `secondary` 与渲染出的 mihomo 配置完全一致（同一个 HRW
  实现），不会出现「接口说 A、数据面走 B」。
- 响应可能较大（桶模式约 1024 行），建议客户端按页缓存，轮询间隔 ≥ 30s。

### 错误

| 状态 | 含义 |
|---|---|
| 401 | 没有有效会话（未登录 / 会话过期） |
| 404 | 节点未升级 |

---

## 四、新增：`PUT /api/pool/terminal?ip=X`

**这是本批唯一会写入状态的接口**：把某个 IP 在指定分类下的 primary 出口钉到
一个指定节点，写回 `gateway.yaml` 的 `terminal_pins:`，然后热重载 mihomo
（3–5 秒）。

```bash
curl -X PUT -b cookiejar -H 'Content-Type: application/json' \
  -d '{"default":"hutao/香港_BGP_A","pools":{"ai-pool":"hutao/美国_BGP_E"}}' \
  "https://<node-ip>:18080/api/pool/terminal?ip=10.1.2.42"
```

### 请求体

```json
{
  "default": "hutao/香港_BGP_A",
  "pools": {
    "ai-pool": "hutao/美国_BGP_E"
  }
}
```

| 字段 | 必填 | 说明 |
|---|---|---|
| `default` | 否 | 默认（非 AI）类的出口节点 tag。传 `""` 表示**清除**该类 pin，回到自动 HRW |
| `pools` | 否 | 分类池名 → 节点 tag。未出现在 `pools` 里的类**保留原 pin**；`""` 表示清除该类 |

`default` 与 `pools` 至少要给一个。两个都可选、**逐类合并**：这不是整体替换，
一次只提交改动的类即可。

### 成功响应

`200`，响应体与 `GET /api/pool/terminal?ip=X` 完全相同，反映**写入后**的状态
（含 `pinned` 与新的 `group_name`）。调用方不需要再发一次 GET。

### 错误

| 状态 | 条件 |
|---|---|
| 400 | `?ip=` 缺失 / 不是 IPv4 |
| 400 | IP 不在本节点的 `client_subnet` 内（本节点不拦截该源地址，pin 不会生效） |
| 400 | 请求体不是合法 JSON，或 `default` 与 `pools` 都未提供 |
| 400 | 节点 tag 当前不存在（`GET /api/pools/nodes` 里查不到） |
| 400 | 节点不是该类的候选（`candidate: false`），或 `pools` 里的类名不是已配置的分类池 |
| 409 | 订阅尚未加载，当前没有任何节点可供钉住 |
| 500 | 写 `gateway.yaml` 或热重载 mihomo 失败。注意：pin 可能**已写入** `gateway.yaml` 而热重载未完成——重发同一次 `PUT` 是幂等的（会再次渲染并重载），也可以调用 `POST /api/subscribe/refresh` 触发整份重载 |

### 语义（对接方必须知道的三点）

1. **只钉 primary。** `secondary` 仍按 HRW + 跨订阅选出，所以钉住一个节点
   不会让终端失去故障切换；被钉节点挂了，流量照常切到 secondary。
2. **钉的是单个地址。** 渲染时以精确的 `SRC-IP-CIDR,<ip>/32` 规则排在桶/主机
   规则之前，不会带走同桶的其余 1023 个地址。
3. **pin 是持久配置。** 写进 `gateway.yaml`，进程重启、重新部署都保留；
   要撤销就再发一次 `{"default":"","pools":{"ai-pool":""}}`。

---

## 五、新增：`GET / PUT /api/pools/vip`

VIP 是**纯分类标注**：网关据此在控制台和 `GET /api/pools/nodes` 里区分「VIP / 普通」，
数据面不读它。因此 `PUT` 之后**不会重渲染、不会重载 mihomo**，不会引起任何流量切换。

```bash
curl -b cookiejar "https://<node-ip>:18080/api/pools/vip"
curl -X PUT -b cookiejar -H "Content-Type: application/json" \
  -d '{"node_pattern":"美国_(BGP|IEPL)","nodes":["hutao/香港_独享"]}' \
  "https://<node-ip>:18080/api/pools/vip"
```

```json
{
  "node_pattern": "美国_(BGP|IEPL)",
  "nodes": ["hutao/香港_独享"],
  "matched": ["hutao/美国_BGP_A", "hutao/香港_独享"],
  "unmatched": []
}
```

| 字段 | 说明 |
|---|---|
| `node_pattern` | Go RE2 正则，匹配 `<订阅名>/<节点名>`；不支持 lookaround，用 `|` 代替 |
| `nodes` | 精确 tag 名单，与正则取并集 |
| `matched` | 只读。当前命中的已加载节点 |
| `unmatched` | 只读。名单里当前没有任何节点匹配的项（改名后残留），不是错误 |
| `dry_run` | 仅 PUT 请求体；`true` = 校验并回显，不写 `gateway.yaml` |

- PUT 是**整体替换**：未再列出的名单项会被删除；`{}` 即清空规则。
- 入参规范化：去首尾空白、去重、丢弃空项。
- `400`：JSON 非法 / 正则无法编译 / `nodes` 不是数组。非法正则必须在保存前拒绝，
  否则 `gateway.yaml` 会成为下次启动的加载错误。

> 预览建议走 `dry_run` 而不是在客户端用 JS `RegExp` 算：RE2 与 JS 正则对
> lookaround、字符类里 `\d` 等写法的处理并不一致。

---

## 六、修改：`GET /api/pool/terminal?ip=X`

只**新增字段**，不改变任何已有字段的含义。

| 日期 | 位置 | 变更 | 说明 |
|---|---|---|---|
| 2026-12-08 | 顶层 | 新增 `pinned` | 默认类出口被钉住且生效时等于 `primary`；此时 `group_name` 为 `fb-pin-*` |
| 2026-12-08 | `pools[]` | 新增 `pinned` | 同上，作用于该分类；`group_name` 为 `fb-<pool>-pin-*` |

两处均为 `omitempty`：未钉住时不出现该字段，因此旧的解析代码不受影响。

---

## 七、配置变更：`gateway.yaml`

两段都是可选的，缺省时行为与升级前完全一致。

```yaml
# VIP 标记：纯展示分类，不影响数据面。两个选择器取并集。
vip:
  node_pattern: "美国_(BGP|IEPL)"   # Go RE2，匹配 <订阅>/<节点名>；不支持 lookahead
  nodes: ["hutao/香港_独享"]         # 显式名单

# 按 IP 钉住分类出口（通常由 PUT /api/pool/terminal 写入，也可手写）。
terminal_pins:
  - {ip: 10.1.2.42, class: "",       node: "hutao/香港_BGP_A"}
  - {ip: 10.1.2.42, class: ai-pool,  node: "hutao/美国_BGP_E"}
```

- `class: ""` 是默认（非 AI）类；其他值必须是 `pools[].name`。
- 同一 IP 可以在不同类里各钉一个节点；同一 `(ip, class)` 重复是加载错误。
- `node` 必须在当前订阅里存在，否则渲染时跳过（不会让 mihomo 因
  `proxy not found` 拒绝整份配置）。
- 控制面写回本文件时**保留 `subscriptions:` 块原样**——该块是逐节点运维资产，
  对接方改 yaml 时也必须遵守，不要在同步配置时覆盖它。

---

## 八、对接建议清单

1. **升级探测**：先看 `GET /api/proxies/active` 的 `turnout.gateway_version`，或把
   新接口的 `404` 当作「不支持」。
2. **权限**：三个接口都要登录会话，节点上只有一个控制台账号、没有角色划分——
   能读就能写。因此**不要把控制台密码暴露给只读看板或前端**；需要只读
   接入时，由对接平台自己登录并代理请求，只放行两个 `GET`。
3. **轮询节奏**：`/api/pools/nodes` 与 `/api/pool/terminals` 都是实时计算，桶模式
   下行数多，建议 ≥ 30s 一次；`GET /api/pool/terminal?ip=` 单点查询可更高频。
4. **写操作要确认**：`PUT` 会在 3–5 秒内重载 mihomo，期间新建连接可能短暂中断。
   人工界面应先二次确认；自动化流程应串行调用，并对 409/500 做退避重试。
5. **VIP 只读**：`vip` 由节点运维在 `gateway.yaml` 声明，接口只返回分类结果，
   没有写入口。
6. **`group_name` 可用于对账**：它和 mihomo 里实际的 fallback 组名一致，可以拿
   它去 clash-api 的 `/proxies` 交叉验证。

---

## 九、回滚

- **接口层**：回退控制面到 `522d191` 之前的版本即可；三个新接口消失，`GET
  /api/pool/terminal` 的 `pinned` 字段消失（旧解析代码本就忽略未知字段）。
- **配置层（必须先做）**：`gateway.yaml` 的解析是 `KnownFields(true)` —— 未知键
  是**加载错误**，不是忽略。所以降级前必须删掉 `vip:` 与 `terminal_pins:` 两段，
  否则旧版本控制面起不来。升级方向没有这个问题：新版本对两段缺省完全兼容。
- 若只是不想保留某些 pin，不需要回滚版本：`PUT /api/pool/terminal` 传 `""` 清除
  对应类即可。
