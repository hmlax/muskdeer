# 行情协议与独立订单簿

协议核对日期：2026-10-27。首批只选择 binance、okx，候选仍不启用；外部 symbol 由调用方显式配置，Frame 的 source/instrument/symbol 必须与目标 Book 完全一致。不匹配事件不会写入另一个来源的订单簿。

## P05.1 序列与深度

Binance 现货使用 REST 快照锚点与 `U/u` 增量范围：快照安装后为 SYNCHRONIZING，不输出价格；忽略已覆盖的增量，下一有效范围必须覆盖当前序列+1，再进入 READY。缺口使当前簿 INVALID，必须重新获取快照并衔接，不能继续使用旧价格。依据 [官方 Spot Streams](https://github.com/binance/binance-spot-api-docs/blob/master/web-socket-streams.md#how-to-manage-a-local-order-book-correctly)。

OKX `books` 快照以 prevSeqId=-1 建立完整簿，更新的 prevSeqId 匹配上一 seqId。空更新允许相同序列；内容相同的最后一个重复事件不再次应用或刷新数据时间。维护重置仅在前序仍匹配时接受 seqId 回退，同时增加本地 generation；其他乱序/缺口失效。依据 [官方 Sequence ID 说明](https://tr.okx.com/docs-v5/en/#order-book-trading-market-data-ws-order-book-channel)。

OKX 的 JSON books checksum 已于2026-06-23停用，字段固定为0，不能再用于完整性判定；本实现使用序列链，网络接入必须使用 TLS。依据 [官方弃用公告](https://www.okx.com/en-sg/help/okx-order-book-channels-checksum-field-deprecation)。

深度价格/数量使用 decimal，更新数量0删除对应档位；同一侧重复的规范化价格、零快照数量、空一侧、交叉簿和超过容量都拒绝。每侧最多5000档，超过界限不静默截断；使用新的完整快照恢复。本地 generation 标识簿重建/序列重置，不能作为跨进程所有权或执行 fencing。

快照可能未包含更深且一直没变化的档位。P05.4 起保存快照最低bid/最高ask边界；若删除后最优价超出已知覆盖边界，即使map仍有新增的更远档位也失效重建，不能假定遗漏深度为空。

Book 属于单个 actor，调用者串行操作；输入切片不保留，内部深度 map 不外露。Top 只返回同步且形态有效的 BBO、来源、时间与序列，mid 使用显式 QuoRem 保留半个最小价格单位；仍须经过后续新鲜度/离群质量与风险校验才能驱动报价。

## P05.2 Typed 行情 JSON

`market/marketwire` 解码 Binance REST depth、原始 spot depthUpdate 及 OKX books 的具体结构，绑定明确 instrument ID/外部 symbol 和本地 receive time。REST 响应本身没有 symbol/event time，沿原 HTTP 请求身份关联，不伪造交易所时间；增量及 OKX 使用实际协议时间。

价格/数量只接受 JSON string，直接按20位整数/18位小数解析为 decimal。Binance 档位必须2个字段，OKX必须4个字段且订单数为规范非负整数；空增量与0数量有效，快照空侧/0数量拒绝。必需数组和序列的缺失/NULL 与合法0序列明确区分；OKX checksum 只作可选整数元数据接收，不判断其数值有效性。

消息最多1MiB、数组最多5000项、结构深度最多64。先用 UseNumber 的 token 扫描核对具体 Go wire struct 的准确字段/schema，拒绝重复键、大小写别名、未知字段、错误类型和尾随数据，再解码回同一 typed struct；schema map 只保存字段类型，不承载或转换业务值。所有业务 JSON 始终使用显式字段，不经 map/any 转换桥或浮点。

decoder 保留取消 cause，错误文本不输出原始 payload；交易对或 channel/action 不匹配明确拒绝。

## P05.3 TLS 网络会话

`market/marketfeed` 每个 Run 绑定一家来源/产品；构造不联网。使用固定公开 TLS 地址、原生 HTTP/握手/读写期限、无环境代理/重定向，无账户或交易权限。Gorilla WebSocket 固定 v1.5.3；[Go 漏洞记录](https://pkg.go.dev/vuln/GO-2026-6278)标明弱掩码随机数问题影响此版本之前版本，所选版本使用 crypto/rand。

Binance 使用[官方无鉴权 market-only 地址](https://github.com/binance/binance-spot-api-docs/blob/master/faqs/market_data_only.md)：`data-stream.binance.vision:443` 的原始现货 depth@100ms，以及 `data-api.binance.vision` 的 depth。先读取首条增量再请求 REST，读任务同时保留最多256条/8MiB缓冲，单消息1MiB；落后快照最多刷新3次。只在范围衔接后输出价格，已覆盖增量不刷新时效。服务器 PING 的 PONG 复制原 payload；默认23小时50分重建会话，早于24小时限制。

OKX 使用 `wss://ws.okx.com:8443/ws/v5/public`，显式 typed `books` 订阅；准确检查对应产品的确认消息后接受快照/增量。控制事件、pong、重复更新不制造新价格。空闲20秒发送文本 ping，再一段相同期限未响应则重建，见[官方连接与心跳约定](https://app.okx.com/docs-v5/en/)。error/维护通知、坏消息、序列缺口、缓冲溢出或连接失败先输出无价格 INVALID，再按配置的有限间隔重连同一来源，完全重新同步；无跨源 fallback。

单 actor 负责订单簿和应用写入；独立读任务负责读期限和协议控制回复，连接关闭可并发。Run 取消会终止 HTTP、关闭 WS，并等待 reader 与关闭回调退出。observer 串行且有期限，持久化/下游 observer 失败会终止 Run，由 Deer 上层处理；不在失败后悄悄跳过。process-local Connection/Generation 仅为诊断，不能充当跨进程 fencing。

`python3 scripts/go.py run ./cmd/marketprobe -source binance -symbol BTCUSDT -duration 30s -reconnect-after 5s`（OKX 改 source=okx、symbol=BTC-USDT）只读输出 JSONL，小数仍为 string。每个连接至少2次完整簿观察、至少2个连接后成功退出；人为限制会话寿命验证实际重连恢复。两家本轮实连证据见 [P05.3](validation/P05-03.md)。

## 当前边界

协议、网络回放、两家公共行情实连、质量/持久发布、market服务装配及独立进程按源读取已通过，P05行情层完成。Book READY只表示协议同步，必须经过下列质量及后续风险门禁；A05/A24的策略失效保护、撤旧单及完整L1继续P06–P10。

## P05.4 来源独立质量

`market/marketquality` 的单 actor Tracker 固定 source/instrument/symbol/LIVE或REPLAY，读取另一来源不会影响本源参考价或基准。检查队列处理时的 exchange/receive 时间、未来偏移与时钟回退、准确BBO/mid、价差和本源价格跳变。默认门槛为2秒时效、500ms时钟偏差、100bps价差、200bps跳变；均是明确的模拟配置，不是生产SLA。

所有价差/跳变使用 decimal 交叉相乘比较，保留19位甚至更精细的mid，不依赖全局除法精度。异常读数、断连或静默到期输出零价格及具体质量/原因；Current 在没有新消息时也会过期。消费者的 domain.MarketReading.Selected 再检查实例准确来源/产品/模式、契约版本、时效和数值，不以持久的 HEALTHY 字样永久授权。

初始同步、连接重建、维护generation切换、异常后恢复，至少3个不同序列/簿观察且持续200ms才健康；重复观察不计数。建立后的基准只由健康价格更新，离群价格不替换基准、断线不清除基准；真实价格已大幅跳变时保持保护，后续需要明确的重新定基操作。首次启动尚无已接受基准时，候选序列需连续一致才建立基准，单条初始离群不能直接报价或永久污染候选。

当前质量处理器不拥有网络、数据库、goroutine或发布租约；LIVE/REPLAY 不互相冒充。跨进程恢复基准、持久发布授权及按实例撤旧单仍在后续步骤，不把纯处理器当作完整策略保护。

## P05.5 持久来源绑定与租约

版本11的生成 MarketFeed Model 保存唯一 `(source, instrument_id, mode)`、准确 external_symbol、source_version 和具体 MarketPolicy Proto/JSONB。小数bps始终string，毫秒期限有范围检查后才转换为time.Duration。创建对完全相同的typed值幂等；同范围换产品或政策拒绝，不静默覆盖。LIVE、REPLAY和两家来源各有独立记录。

首版现货明确校验外部产品等于执行产品的相同base/quote资产编码：Binance拼接，OKX以横线连接。不会自动映射另一个产品或资产别名。数据库保留相同约束，并禁止删除/改写绑定或改变已有绑定产品的底层资产；政策变化需要后续明确版本流程，不能直接UPDATE。

独立 MarketPublisherLease 以feed ID为资源，由既有原生context/数据库时间/行锁租约仓储获取和续期；同时竞争只有一个owner，过期即便同一owner也必须递增epoch，旧owner不能续期/释放接管者。租约范围与策略/执行账户严格分开，不能给执行授权额外携带feed范围。当前这一步只建立持久绑定与协调；行情写入目标仍须下一步事务内fencing，不能用独立Acquire替代最终发布校验。

## P05.6 快照发布目标与基准恢复

版本12的生成 MarketSnapshot Model 每feed只保留当前快照及诊断基准，使用明确numeric(38,18)的价格/数量与numeric(76,36)的mid/baseline。domain.MarketPublication 分开保存读取值、发布者信息和基准；基准可能很旧，不能作为可执行行情。

Publish 锁定产品与实际行情租约，基于数据库时间、owner/epoch及持久revision进行CAS，拒绝旧连接/簿/序列、相同序列改价及错误来源。库内提交阶段再检查当前权限和健康时效/价差；到期之前读过租约不能授权后续提交。基准只由真正健康且符合已保存跳变门槛的价格更新，新的owner或重新启动的处理器无法用一条新初始价覆盖既有基准。

Get 在同一读取事务内锁定发布授权，核对当前owner/epoch/数据库时间和行情时效。即使行内仍为HEALTHY，权限已变/已过期或引用已过期时只返回无价格状态；不会延长旧价格的ValidUntil。更新次数、发布epoch、来源契约版本、连接/簿序列分别保留，不混作一个时钟。

Tracker.Restore 只允许新处理器在观察数据之前恢复一次同来源/产品/模式/契约的已接受基准，拒绝未来时间和无界小数；不恢复健康、样本、所有权或旧簿。重新健康仍需新完整行情和恢复样本。

## P05.7 Typed 行情读取

`market.v1.MarketData.GetReference` 精确选择 source/instrument/mode，返回具体Proto的feed、source_version、发布owner/epoch/revision、原生连接/簿/seq、质量/原因、明确UTC毫秒时间及string价格/数量/mid。consumer的MarketReference类型和消息没有baseline，诊断/恢复能力留在发布仓储。

只允许经过验证的strategy/execution/portfolio/api/cron证书身份读取，拒绝元数据伪造及其他身份；要求最多5秒的原生deadline。未知/candidate来源、无模式、未知字段或过大请求拒绝；不存在所选源或模式明确NotFound，不回退到其他源。返回持久快照前重新核对读取scope，健康及过期逻辑沿用最终发布仓储。

NewReader借用Deer的只读unary factory，每次原生调用使用新发现/mTLS和无隐藏重试的传输。具体Proto响应在转换前检查未知字段/大小/shape/精确小数、产品及来源；客户端重新检查传输后的授权/行情过期，失效清空价格。消费者仍须Selected按实例更严格的时效与配置再次检查。完整验证见 [P05.7](validation/P05-07.md)。

## P05.8 单来源工作器与显式回放

`market/marketworker` 绑定不可变feed与process incarnation。备用节点只等待数据库租约，不创建数据流；获取后加载持久revision/已接受基准，启动串行发布actor与owned续租任务。续租、提交或数据流异常会退出，取消先等待数据流/续租，再用独立小预算释放；若释放失败保留错误，实际到期仍以数据库为准。未请求的子流cancel算异常，panic传播前也等待续租退出。

新连接同步时清空旧簿generation/seq，随后接受该连接的新簿；只失效当前源。数据库时间/质量可能拒绝本地候选，此时本地处理器重新加载返回的已接受基准，不能让未持久接受的价格污染后续判断。

LIVE 工厂只创建对应固定公开TLS适配；REPLAY 工厂要求显式bid/ask/quantity、更新间隔和callback期限，使用同一订单簿源协议（Binance先锚点再桥接，OKX快照/增量），标记仍为REPLAY。两工厂互相拒绝另一模式，不在实连失败后回放数据。

真实PG两个owner竞争/持续续租/有序取消/接管验证只有一个活动数据流，接管增加epoch并恢复同一基准；检查见 [P05.8](validation/P05-08.md)。

## P05.9 默认 market 命令

显式business.market配置加载最多16个已有feed，按库内LIVE/REPLAY模式装配工作器及MarketData RPC；不存在/重复ID、不完整回放、错模式或不安全期限均拒绝。Deer拥有公共连接、监听、注册和工作器启动/取消/join，market不要求无用的JetStream，也不自动迁移/创建绑定/资金。

实际两个market命令PID经Nacos/mTLS提供两来源参考价，客户端使用真正Deer unary factory。停止Binance进程后该源无价格，OKX仍健康且owner epoch保持；没有创建账户/订单。P05行情层验收见 [P05.9](validation/P05-09.md)，策略消费与行情失效撤单按P06继续。


## USDm 深度断流恢复（2026-12-05）

本次现场确认：WS会话失败原先会结束同会话REST兜底并清除源书，98品种共用8次/秒REST且500ms总期限包含排队，导致断流时大量等待者在发起HTTP前失去名额。dw五分钟取证中BTC/ETH分别37/43次源Unavailable，30/40次聚合空侧中29/39次伴随源不可用。失败原因原先仅有RECOVERING，无法区分WS、HTTP与准入。

当前每个深度Feed拥有一个WS重连所有者、一个同源REST兜底所有者和单一发布协调器。WS错误仅进入有界指数退避加抖动，不结束REST或清除仍在原有效期内的缓存；短连接反复失败不会因收到一帧就重置退避，连续工作至少30秒后才重置。握手429/418或有效Retry-After推迟重连。两个输入分别最多保留一帧，协调器只接受原序列不倒退且仍有效的完整观察；父级取消、发布/日志失败会取消并加入所有读取、排队和套接字。聚合成交订阅沿用原生命周期，共用套接字函数只增加安全错误分类。

REST按尝试开始到下一次尝试开始的750ms节奏刷新（长排队后重新入FIFO尾部），避免成功HTTP耗时再叠加完整等待而产生可避免的过期。REST在750ms没有已接纳WS更新时独立等待共享准入，最多每品种一笔排队或读取。预算仍每125ms发放一个名额，显式FIFO且取消会移除等待者，不预占未来配额；共享429/418冷却延长时会唤醒已排队队首重新核验。WS恢复会取消该品种尚在排队/读取的冗余REST，因此繁忙兜底不能阻塞新的WS帧发布。排队不是观察：500ms HTTP期限与原1.5秒观察期限从准入后的真实请求开始算；保留交易所事件/序列，读取失败不刷新缓存时间，已排队时长不能伪造为新鲜观察。

同源备用接入仍为同一币安USDm品种的REST，不改所选行情源或在未知域名间切换。官方深度20 REST权重为2，接口配额仍由服务实际限制决定，详见[币安市场数据接口](https://developers.binance.me/en/docs/catalog/core-trading-derivatives-trading-usd-s-m-futures/api/rest-api/market-data)。保持8次/秒意味着98品种同时只能经REST恢复时，容量折算全体覆盖约需12.25秒；FIFO避免饥饿，不提供全体1.5秒内恢复保证。全部通道失效仍使源过期并触发既有风险保护，不能把延长旧书有效期作为容灾。

事件market.source.failed记录ws_dial/ws_read/ws_decode/rest_admission/rest_http/rest_decode、原因类别、HTTP状态、WS关闭码、重连次数、排队和Retry-After冷却；ws_ready标记重连后首次有效WS帧，fallback/recovered标记协调器接纳通道切换。只保留安全类别与数值，不记录原始异常、响应、URL或帧体。应用配置、策略参数和启停继续使用原权威。

回归先复现WS握手失败令REST直接死亡、500ms排队期限无法发起真实HTTP；修复后覆盖反复WS失败下连续新鲜REST、WS恢复不受排队阻塞且取消冗余工作、失败不续期、共享限流、队首取消、98等待者公平前进、冷却动态延长、诊断脱敏和日志失败退出。market全包-race含goleak、全仓普通测试、生成检查及lint通过。已仅部署dw market并完成前后五分钟及最终版一分钟只读补验；实际版本、完整分母和剩余限制见[部署记录](DW_DEPLOYMENT.md#2026-12-05-源深度-ws-独立恢复与-rest-公平兜底)。

2026-12-05 发布后诊断额外确认：币安人生USDT 的 REST 查询原先直接拼接非 ASCII symbol，持续被 HTTP 400 拒绝。查询值现用 URL 百分号编码，服务端解码身份保持；本地回归和 dw 同源公开接口只读 HTTP 200 验证通过，不改品种绑定、参数或账户状态。

WS 原有时间拒绝细分为 STALE_EVENT/FUTURE_EVENT，附带 event_age_ms（本地接收时间减源事件时间）；错误仍可用 errors.Is 识别原 ErrInvalid，拒绝边界不变。结构、身份、序列和档位异常仍为 INVALID_SOURCE。该数值能识别到达时消息已旧或时间超前，单独不能证明网络、VM调度或两端时钟中的具体根因。

## 安静盘口的有效期（2026-12-29）

币安USDm `depth20@100ms` 只在前20档变化时推送。冷门品种连接正常时也可能数秒没有推送，而原规则把“没有推送”与“连接中断”同样按1.5秒过期处理，只能依赖全体共用8次/秒的REST排队续上。2026-12-29在dw对97个品种连续只读采样6分钟，41个品种共出现79次空盘，73次紧跟源盘口过期；同期REST排队p50/p90/最大为624/1094/1673ms。

改动前用公开接口确认了两个前提：

- 币安应答客户端ping。6个品种各60秒、每500ms一次，几乎全部收到pong，往返中位约20ms；同一时段最长7.5秒没有深度推送。
- 安静期间盘口确实没有变化。8个品种在至少700ms无推送时读取REST共96次：86次前20档与最后一次推送完全相同（其中多数`lastUpdateId`更大，属于20档以外的变化），10次有变化且推送在400ms内到达，没有“档位已变但不推送”的情况。

当前规则：

| 情况 | 盘口有效期 | REST |
|---|---|---|
| 刚收到推送 | 事件时间与接收时间较早者 + 1.5秒 | 750ms无推送时读取 |
| 无推送，本连接持续应答ping | 最近一次有应答的ping发出时刻 + 1.5秒，且不超过最后一次完整观察 + 5秒 | 距最后一次完整观察2秒时核对一次 |
| pong停止、连接断开 | 不再续期，最近一次有应答的ping + 1.5秒内过期 | 最近一次有应答的ping后750ms读取，之后每750ms一次 |
| 重连后的新连接 | 不能给建立之前的盘口续期 | 原750ms节奏，读取成功后由新连接续期 |
| REST档位不同而推送没有到 | 不再凭pong续期 | 原750ms节奏，直到再次收到推送 |

pong只证明同一条有序连接在ping发出时仍可用，因此续期只改`valid_until_ms`；事件时间、序列、接收时间、REST开始时间和档位保持原观察。ping载荷是连接内的本地发送偏移，缺失、格式错误、非正数或晚于当前时间的pong一律忽略。每500ms一次低于币安每连接每秒10条的上限；选500ms而不是更短，是因为网络卡顿后积压的ping会集中到达。ping写入失败会关闭连接，由原重连所有者处理。策略对同序号推送不重复计算，沿用200ms轮询取得新的有效期，因此策略与执行无需改动。

代价：若币安网关仍应答ping但深度推送静默停止，旧盘口最多使用到下一次REST核对，约2秒加排队，上限5秒；此前约为1.5秒。

测试使用真实TLS WebSocket，覆盖：应答时连续有效且不超过5秒、观察内容不被改写、REST约每2秒核对一次、断开后1.5秒内过期并恢复快速REST、重连不能续旧盘口、REST与静默推送矛盾时停止信任并在下次推送后恢复、伪造pong无效，以及REST排期。逐条去掉5秒上限、连接覆盖、矛盾检查和载荷校验后，对应测试均失败。原“安静盘口”和“失败读取不续期”两个测试保留原断言，测试端改为不应答ping。新代码直连公开行情，4个最冷品种60秒内没有任何时刻缺少有效盘口，最长一次6.4秒无推送。

已部署dw market。97个品种采样6分钟没有出现空盘，源盘口过期由387次降为0，REST排队p50由624ms降为0ms；完整对比见[部署记录](DW_DEPLOYMENT.md#2026-12-29-停机恢复与安静盘口续期发布)。
