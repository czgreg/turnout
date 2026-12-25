# 转发程序运行说明

本页说明 `cmd/forwarder` 是什么、怎么配置、上线每一步看什么、怎么回退。设计依据见 [无感知切换设计](takeover-imperceptible-failover-design.md)，开发阶段和实测记录见 [开发计划](takeover-imperceptible-failover-plan.md)。

状态：已合并到 main 并部署到生产；当前生产使用转发程序并启用 `takeover.hedge.mode: hedge`。除特别说明外，本页的数字仍来自本机隔离实验，不是生产测量结果。

## 它是什么

节点上的数据面程序原来是官方 mihomo 发行版。转发程序是同一个引擎（固定版本，作为库链接）加上我们自己的主备线路组，以 `mihomo` 这个名字安装，命令行、配置文件、管理接口都和官方引擎相同。差别只有三处：

- 认识引擎配置里的 `turnout:` 段（官方引擎忽略它）。
- 管理接口多一个只读地址 `/turnout/lines`。
- `POST /upgrade` 返回 403：程序由部署流程替换，不自己升级。

`-v` 第一行是引擎版本（和官方发行版同样的格式），第二行是 `Turnout forwarder <版本>`。

控制程序 `turnout-gateway` 不链接引擎，两者仍是两个进程：控制程序重启不影响连接，转发程序重启会断开全部连接。

许可证：引擎是 GPL-3.0，所以转发程序整体按 GPL-3.0 分发，见 [internal/forwarder/LICENSE.md](../internal/forwarder/LICENSE.md)。仓库其余部分仍是 MIT。

## 它做什么

对范围内客户端的每个新连接：

1. 照常从组合的主线发出。主线拨号报错，立即换另一条线路；主线在“对冲延迟”内没有连上，并行从另一条线路再拨一次，先连上的胜出。
2. 连上以后，如果客户端的第一个包恰好是一个完整的 TLS ClientHello，同样的规则再用一次：主线在对冲延迟内没有回任何数据，就把这个包从另一条线路原样再发一次，先回数据的胜出。其他协议的首包不重发。
3. 胜出以后线路组退出数据路径，吞吐不受影响。

对冲延迟取这条线路最近 256 个连接耗时的 99 分位，夹在 `delay_min_ms` 和 `delay_max_ms` 之间；样本不足 20 个时用 400 毫秒。所以正常时约 1% 的连接会多一次尝试，一条一直偏慢的线路不会被每个连接都对冲。

线路是否失效只在有对照时下结论：同一个连接里另一条线路成功了，而这条报错或在宽限时间内没有回应，记一次“失效”。连续两次失效、中间没有成功过，这条线路进入避让：`hold_seconds` 内所有组合的新连接都先走另一条线路，组的 `now` 字段也随之变化。慢但有回应不算失效。

两条线路在同一个连接里都失败时记为“求救”。它不在转发程序里处理，是给控制程序的信号。

`stall_after_ms` 大于 0 时还有一件事：线路失效后，关闭还在这条线路上等回应的存量连接，让应用立刻重连。三个条件同时满足才关：这个连接发出请求后超过 `stall_after_ms` 没有收到任何数据；同一条线路上所有客户端连接这段时间都没有收到数据；经这条线路的探测失败（线路还没被判失效时要连续两次）。空闲连接和正在收数据的连接不动。

不在范围内的事：

- 控制程序自己的探测连接永不对冲，只跟随 `now`。否则探测结果会被对冲掩盖。
- UDP 不对冲，跟随 `now`。
- 故障那一刻正在传输的连接救不了（例如正在输出的 AI 回答）。
- 主备两条线路同时失效时没有第三条线路可用，仍然要等控制程序救援，这段时间用户是断的。

## 配置

在 `gateway.yaml` 的 `takeover` 下（需要 `takeover.enabled: true`）：

```yaml
takeover:
  hedge:
    mode: off            # off | observe | hedge
    scope: []            # 只对这些客户端网段生效；空 = 全部客户端
    sticky_pools: []     # 需要稳定出口的分类池
    stall_after_ms: 0    # 0 = 不处理存量连接
```

| 字段 | 默认 | 含义 |
|---|---|---|
| `mode` | `off` | `off`：不渲染 `turnout:` 段，线路组不安装，行为与官方引擎一致。`observe`：只计数，转发行为不变。`hedge`：对冲和避让生效 |
| `scope` | 空 | 客户端来源网段（CIDR）。范围之外的客户端走引擎原生逻辑 |
| `sticky_pools` | 空 | 这些池的组合使用更长的对冲延迟下限和避让时间，出口只在线路明显不通时才换 |
| `delay_min_ms` / `delay_max_ms` | 150 / 1500 | 对冲延迟的上下限 |
| `sticky_delay_min_ms` | 400 | `sticky_pools` 的对冲延迟下限 |
| `hold_seconds` / `sticky_hold_seconds` | 120 / 1800 | 线路被判失效后新连接绕开它的时间 |
| `stall_after_ms` | 0 | 见上。实验用的是 3000 |

改这些字段按原来改 `gateway.yaml` 的流程走（`make deploy-yaml`，重启控制程序）：控制程序重新渲染并热重载引擎配置，转发程序不重启，现有连接不断。转发程序学到的计数和避让状态在重载后保留，进程重启后丢失。

同一份 `gateway.yaml` 在官方引擎上也合法：官方引擎忽略 `turnout:` 段，控制程序读不到线路报告时退回原有行为。

## 监控

| 位置 | 内容 |
|---|---|
| `GET /api/takeover/lines` | 完整线路报告，字段见 [api.md](api.md) |
| `GET /api/takeover/status` 的 `lines` | 转发程序版本、模式、正在避让的线路、正在求救的组合 |
| 网关事件日志 | `line_avoided`（某条线路被真实流量判为失效）、`hold`（单元被换到以另一条线路为主的组合）、`rescue` |
| `turnout-healthwatch` 采样的 `lines` | 各计数的全局合计，累计值；两次采样相减得到区间值 |
| `turnout-healthwatch` 采样的 `deploy` | 网关/引擎版本、订阅数、接管是否启用、`generation`、活跃与恢复中的单元数 |
| `turnout-opscheck`（每 5 分钟 systemd timer） | 读最近的 healthwatch 采样逐项判定，写一行结论到 `/var/lib/turnout/health/ops-YYYY-MM-DD.jsonl`，结果 `pass` / `warn` / `fail` |
| 引擎日志 | `[Turnout] <线路> failed real traffic twice in a row…` |

### 周期监控（opscheck）

`turnout-opscheck` 不连 API、不要凭据，只读 `healthwatch` 每分钟写下的记录，默认看最近 15 分钟（至少 5 个样本），检查：

- `sampler`：最新样本不超过 3 分钟，窗口内没有超过 3 分钟的采样空洞。
- `health` / `watchdog`：最新样本健康；窗口内出现过失败只记 `warn`。
- `engine`：转发程序的线路报告存在、`mode` 符合预期（`OPSCHECK_EXPECT_MODE`）、版本符合预期（`OPSCHECK_EXPECT_FORWARDER`）；网关与转发程序版本不一致记 `warn`。
- `lines`：`off` 模式下所有计数必须保持为 0（出现任何增长即 `fail`）；`observe` 模式不允许出现对冲或回收计数；`hedge` 模式下对冲比例超过连接数 10%、`both_dead` 增长或有求救组合记 `warn`。
- `takeover`：`OPSCHECK_EXPECT_TAKEOVER`（默认 1）要求接管启用且 `active_units > 0`；`recovering_units > 2` 记 `warn`。
- `pool` / `dns` / `direct`（`1.1.1.1:853`）/ `proxy`：池大小、DNS 探测成功率、直连 DNS、代理探测成功率。
- `reload`：热重载失败、网关错误日志、渲染配置里 fallback 组和 per-term 规则数量。
- `resources`：RSS、可用内存、磁盘、load。

判定为 `fail` 时进程退出码 1（systemd 里显示为单元失败），`warn` 仍为 0。查看方式：

```
make opscheck NODE=<用户>@<节点>     # 立即跑一次并更新结论
make opslog NODE=<用户>@<节点>       # 最近 20 条结论（JSONL）
```

期望随上线阶段变化时改节点上的 `/etc/turnout/opscheck.env`，例如进入第 2 步时写 `OPSCHECK_EXPECT_MODE=observe`，进入第 3 步时写 `OPSCHECK_EXPECT_MODE=hedge`；不写时只检查各模式自身的不变量，不比对阶段。

线路报告不含客户端地址和访问目标；求救记录里的目的地只有哈希。

各计数怎么读：

- `conns`：范围内客户端经主备组发起的连接数，其他比例的分母。
- `hedged_dials` + `hedged_first`：发生了对冲的连接数。健康时应当在 `conns` 的 1% 上下。明显更高说明延迟下限低于线路的真实耗时，调大 `delay_min_ms`。
- `alt_won`：对冲后另一条线路胜出的连接数，也就是“没有对冲就会失败或明显变慢”的连接数。这是这套机制实际帮到用户的次数。
- `both_dead` 和 `distress`：两条线路都失败。持续出现说明该组合需要救援，对照事件日志里的 `rescue`。
- `unhedged`：首包不是完整 ClientHello、没有做首包对冲的连接数。比例高说明嗅探没有覆盖这些端口，首包对冲对它们无效。
- `would_hedge`（观察模式）：如果开着对冲，会触发的连接数。它除以 `conns` 就是打开对冲后预期的额外连接比例。
- `no_response`：没有对照的连接在收到数据前结束的次数。目的地自己不应答也会计入，只作参考。
- `reaped`：被主动关闭的等待中连接数。

## 上线顺序

每一步都从合并后的 `main` 构建，单独确认后再做下一步。第 1 步会重启数据面，断开全部连接；之后各步都是热重载。

| 步骤 | 动作 | 通过标准 | 回退 |
|---|---|---|---|
| 1 | `make deploy-engine NODE=<用户>@<节点> ENGINE=embedded`，`mode` 保持 `off` | 脚本在节点上先用新程序检查现行配置，再替换，起不来自动换回。之后 `make watchdog` 健康，`/api/takeover/status` 的 `generation` 不变且没有 `publish_error`，连接数和重载耗时与之前相当；`make opscheck` 为 `pass`（`mode=off`、网关与转发程序版本一致） | `make deploy-engine … ENGINE=official` |
| 2 | `mode: observe`，至少覆盖一个工作日 | `lines.mode` 为 `observe`（同时把 `OPSCHECK_EXPECT_MODE` 改成 `observe`）；各线路的 `first_p99_ms` 和 `dial_p99_ms`；`would_hedge / conns`。如果这个比例远高于 1%，先调 `delay_min_ms` 再进下一步 | 改回 `off`，热重载（期望值改回 `off`） |
| 3 | `mode: hedge`，`scope` 设为一个测试网段 | 测试网段：`alt_won` 增长时用户没有报障；`line_avoided` 事件之后有对应的 `hold`。其他网段的行为不变（期望值改成 `hedge`） | `scope` 留着，`mode` 改回 `observe` |
| 4 | 清空 `scope` | 同上；另看 `sticky_pools` 里各池的换出口次数（事件日志里的 `hold`）是否可接受 | 同上 |
| 5（可选） | `stall_after_ms: 3000` | `reaped` 只在线路失效时增长；没有“长时间等待的请求被断开”的报障 | 改回 0 |

`make deploy-engine` 只换 `/usr/local/bin/mihomo` 并重启 `turnout-mihomo`，不动网关程序、`gateway.yaml`、已渲染的引擎配置、nft 规则和内核参数，也不经过全量重装的预检。旧程序保留在节点的 `/var/lib/turnout/engine-rollback-*/`。全量重装（`make redeploy`）默认使用 embedded 转发程序；需要官方引擎时显式设置 `ENGINE=official`。

升级引擎版本：改 `go.mod` 里的引擎版本和 `MIHOMO_VERSION`（两者不一致时构建会拒绝），在隔离实验里重跑全部对照，再按第 1 步部署。

## 实验

`scripts/forwarder-lab.sh <官方引擎二进制> [测试名模式] [KEY=VALUE…]` 把官方引擎和转发程序放进一个没有网络、非 root、只读的容器里，在回环上搭中继和源站，人为制造线路故障，对比客户端看到的结果。实验不接触任何真实线路。

| 测试 | 回答的问题 |
|---|---|
| `TestCommandLine`、`TestManagement` | 命令行、管理接口、重载、健康检查是否与官方引擎一致 |
| `TestFaults` | 六种主线故障下各模式的失败数 |
| `TestProtocols` | 真实代理协议作线路时对冲是否仍然成立 |
| `TestScope` | 范围外客户端和探测通道是否不受影响 |
| `TestSlowLine`、`TestDeadDestination` | 主线只是慢、目的地本身不应答时的表现 |
| `TestSplitHello` | 首包分片时的表现 |
| `TestStuckConnections`、`TestLongPollSurvives` | 存量连接处理的收益和误伤 |
| `TestThroughput`、`TestScale` | 吞吐、生产规模拓扑的重载耗时 |
| `LAB_PKG=./internal/takeover … TestIsolated` | 真实控制循环配官方引擎和转发程序 |

`LAB_RACE=1 LAB_IMAGE=python:3.12-slim-bookworm scripts/forwarder-lab.sh …` 用竞态检测构建转发程序跑同一批实验（需要 `zig` 作 C 交叉编译器）。引擎日志里的竞态报告按是否有转发程序自己的代码参与访问来分类，有参与则测试失败；实测只有引擎自身的问题，`off` 模式同样出现。

`scripts/engine-swap-test.sh` 在沙盒里验证节点侧替换脚本的三种结局（成功、配置不能加载时不安装、起不来时换回）。
