# 数据库业务执行参数

2026-12-07（后续）：全部运行参数均可在运行中修改并在约1秒内生效、无需重启，替代下一段只限四项铺单参数的例外；杠杆快照、WashTrade模式与运行配额等结构参数仍须停止并重启加载。需要迁移0009，见[运行中修改全部运行参数](#运行中修改全部运行参数2026-12-07)。

2026-12-07：market_maker实例的四项铺单参数（depth、quantity_fraction、replacement_fraction、bridge_slots）为启动快照规则的第二个例外。只有这四项变化时不递增修订、运行中也可在商户后台修改（须先通过新参数的铺单额度检查），strategy每个控制刷新周期、execution每轮读取当前值，无需重启；其他参数仍须停止、递增修订并重启加载。需要迁移0008放宽修订触发器，见[直发铺单](DIRECT_MAKER_QUOTES.md#运行中修改铺单参数2026-12-07)。

2026-11-23：账户三项实时参数为本文件启动快照规则的明确例外。总名义额度、单笔名义额度、杠杆由TradingAccountPolicy当前行权威提供，后台保存后用于所有关联实例的后续报价/委托；实例execution.leverage仅保留参数保存时快照，后台另示当前账户杠杆。账户身份/品种/来源/交易精度不在此编辑范围；其他算法参数仍显式重启加载。修改总额度不能低于新鲜撮合观察的敞口，有持仓或挂单时不能改杠杆；已有订单/持仓不被保存操作直接修改。

## 长网格止损后继续（2026-12-16）

- 迁移0010（`deer/migrate/schemaformat/0010_long_grid_continue.sql`）只重建`strategy_instances`的`current_instance_parameters`约束，不改写任何行：长网格`halt_after_stop_loss`由“必须为true”放宽为“缺省或为JSON布尔值”（false按存储约定省略该键），`open_on_start`仍须为true，其余参数规则不变。
- 四核心启动检查10条账本，部署须停止四核心、经`instanceupgrade`升级后配套更新四核心镜像。行为见[长网格](LONG_GRID.md#止损后继续与回执丢失恢复2026-12-16)。

## 运行中修改全部运行参数（2026-12-07）

- 范围：执行时序`poll_interval_ms`、`operation_timeout_ms`、`lease_ttl_ms`；market_maker四项铺单参数；固定网格全部参数；长网格全部参数（间距、止损、单笔名义、持仓名义上限、启动开仓、止损后停止）；WashTrade数量上限`quantity`、数量倍数`quantity_fraction`、间隔`interval_ms`。只有这些值变化时不递增修订（运行或停止均如此），控制版本CAS加一并追加完整参数历史，无需重启核心服务。
- 仍须停止、递增修订并重启加载：杠杆快照`execution.leverage`、schema版本、增删参数段、WashTrade模式`mode`（决定订阅盘口还是成交流）、`development_only`、运行标识与配额（`run_id`、`maximum_events`、`maximum_notional`）及模板/来源/绑定。运行中提交这类修改返回冲突。
- 校验：保存前按当前账户政策完整校验（与创建、启动相同，如长网格单笔/持仓名义不超过账户单笔/总额度）；运行中改铺单梯子另需通过铺单检查（整梯名义与保证金）。长网格运行中修改不再要求没有持仓批次：新值用于下一次动作，已记录的批次、入场价与已存的下一买入价不变（下一笔成交后按新间距计算），止盈价按当前间距逐批重算；停止状态下有批次时改杠杆等结构参数仍冲突。
- strategy：铺单每次控制刷新读取（新档数/倍数用于下一次目标，轮询间隔与操作期限随之更新）；网格、长网格每个tick读取；WashTrade由每500ms一次查询的控制循环刷新全部实例，事件路径只读内存，采样结构（跟随成交或按间隔采样）变化时立即重建订阅。
- execution：每500ms一个控制循环（与WashTrade启停读取同一循环）一次查询刷新全部子实例的当前设置。WashTrade数量/间隔校验、网格目标上限/预算/库存、长网格规则、每轮操作期限及计划有效期（租约）使用当前值，每次决策只取一次；`bridge_slots`仍每轮读取。共享SDK会话的单次调用上限跟随全部实例当前操作期限的最大值（不低于1秒），SDK内部上限固定为最大允许值5秒，每次调用仍受本实例当前期限约束。读取失败、实例已停止或修订已换时保留上次值。
- 刷量过渡窗口：strategy与execution各自约每500ms刷新，修改后约1秒内可能一侧已用新值、另一侧仍用旧值；此期间被execution校验拒绝的事件计入WASH_SOURCE_STATS失败、不重发，对应源成交不补发。
- 数据库：迁移0009（`deer/migrate/schemaformat/0009_live_instance_parameters.sql`）只替换`guard_instance_revision()`触发器函数，不改写任何行。同修订改参数时，除`market_maker`、`grid`、`long_grid`三段（新旧存在性须一致）、`execution`三项时序及`wash_trade`三项外，参数须完全相同；身份不可变、`management_change`与控制版本检查保持。四核心启动检查9条账本，部署须停止四核心、经`instanceupgrade`升级后配套更新四核心镜像。
- 后台：运行中的全部策略都可编辑。执行时序可改；杠杆显示账户当前杠杆，运行中保存原样回传已保存的杠杆快照；WashTrade模式运行中锁定。表单未显示的已保存值（如WashTrade运行标识与配额）原样回传。

所有具体业务执行参数均以 PostgreSQL 为权威。Nacos 的 `data.yaml` 仅定义 PostgreSQL、Redis、JetStream 和 `venue_connection` 连接，`service.yaml` 定义服务身份、监听、TLS、日志和生命周期。两份文档都不接受 `business`，即使是空对象或关闭状态也拒绝。

## 参数归属

| 参数 | 数据库记录与字段 | Proto 定义 |
|---|---|---|
| 通道品种的账户、基金、交易对、杠杆、额度、行情源、tick/lot | `TradingAccountPolicy`；四核心读取同一份业务资料 | [trading_account.proto](../deer/proto/common/model/v1/trading_account.proto) |
| 模拟器的服务启用、执行路径、扫描账户、轮询/操作期限、租约、行情绑定和模拟场景 | `ServiceRuntimePolicy.parameters`，按 market/strategy/execution/portfolio 各一条 | [runtime_policy.proto](../deer/proto/common/model/v1/runtime_policy.proto)、[config.proto](../deer/proto/common/config/v1/config.proto) |
| 通道铺单的 `depth`、`quantity_fraction`、`replacement_fraction`、`bridge_slots` | `StrategyConfigVersion.maker_parameters.venue_runtime.venue`；分别是档数、来源数量比例、每轮安全旧档替换比例、每侧额外交接容量 | [config.proto](../deer/proto/common/config/v1/config.proto) |
| WashTrade 的启用、模式、轮次、频率、次数、币种和数量/金额上限 | `StrategyConfigVersion.maker_parameters.venue_runtime.venue.synthetic_tape`；四核心共读同一组实例请求版本 | [开发测试成交策略](SYNTHETIC_TAPE.md) |
| 通用做市的档数、间距、价差、每档金额、单侧预算、库存限制和刷新参数 | `StrategyConfigVersion.maker_parameters` | [strategy_parameters.proto](../deer/proto/common/v1/strategy_parameters.proto) |
| 网格的上下限价格、网格数、总预算、单笔金额、库存上限和行情时效 | `StrategyConfigVersion.grid_parameters`：`lower_price`、`upper_price`、`grid_count`、`total_budget`、`per_order_notional`、`inventory_limit`、`max_market_age_ms` | [strategy.proto](../deer/proto/strategy/model/v1/strategy.proto)、[strategy_parameters.proto](../deer/proto/common/v1/strategy_parameters.proto) |

网格和通用做市沿用既有的不可变参数版本，实例保存请求版本和当前激活版本。通道铺单和 WashTrade 同样使用 StrategyConfigVersion 的不可变版本（schema=2），每个品种一个实例；账户与财务限额仍只来自 TradingAccountPolicy，不复制到参数版本。通道四核心只读同一组实例版本，不使用 ServiceRuntimePolicy 作为第二份运行参数来源。一次启动的公共工作器控制必须一致，逐品种数量及金额上限分别保留。服务级参数没有另外复制策略实例参数。各类金额、价格、数量和比例均使用精确十进制字符串。

## 显式维护

`policyinit` 是一次性维护命令，服务启动不会调用它。先停止共享此数据库的交易节点并等待租约到期；工具也会拒绝活跃的执行、策略和行情 owner。此检查不能替代停止整个服务组，特别是没有持有租约的空闲节点。

1. 使用同版本 `/migrate -apply` 完成核心结构，再运行 `/policyinit -schema-only` 创建独立参数结构。两者从 Nacos 读取连接；SDK 通道已有的扩展仍由 `/venueinit -schema-only` 显式升级。
2. 准备 `RuntimePolicyImport` 的严格 Proto JSON，使用 `/policyinit -policies /path/to/reviewed-policies.json` 整批导入。公开的 [runtime-policies.example.json](../configs/examples/runtime-policies.example.json) 全部关闭，仅展示格式，不包含真实账户或凭据。
3. 四核心使用同一版本代码，Nacos 配对中删除整个 `business` 字段并重新计算 `data_sha256`，再显式重启。

首次创建使用 `expected_revision="0"`；变更使用当前数据库 revision。不同参数的陈旧 revision 导入失败，整批事务回滚；内容完全相同的重放保持原身份、时间和版本。删除、未知 schema 或摘要不符的记录拒绝读取，不自动修复。维护文件只接受强类型业务参数，不接受数据库连接、SDK 地址或密钥。

服务在 Deer 初始化唯一数据库池之后读取并校验自身记录，得到当前进程独立的启动快照。缺记录或参数无效即拒绝启动，不从 Nacos、环境变量或本地文件补业务参数，也不在启动时自动迁移或初始化。修改数据库后显式重启相关服务，没有在线热切换。配置完全省略 PostgreSQL 的基础健康探针不创建交易工作器；配置 PostgreSQL 的核心进程必须有自身记录，即使该记录表示关闭。

本地模拟器的 `/coreinit` 显式创建缺失的四服务参数，保留所有已有参数及禁用状态，同时仅准备两个回放绑定和一个禁用、未注资的账户，不生成策略实例或订单。网关账户资料仍通过 `/venueinit -profiles FILE` 单独维护；单独的资料导入不启用预算；`-enable` 是独立启用操作，`-strategies` 则明确把资料、版本和启用作为同一批事务维护，均不注资。

此次迁移不自动复制当前 Nacos 中的交易参数，不清空订单、风险预留、UNKNOWN、WashTrade 轮次或审计。有限测试轮次的指纹仍使用原业务合同，SDK 地址从纯连接配置装配，不改变已有轮次的身份。

## 通道品种维护

先停止四核心并等待全部租约到期，使用 `/venueinit -strategies /path/to/reviewed-strategies.json` 显式导入。输入为 VenueStrategyImport，按品种提供已审查的账户绑定、基础/报价资产、最小金额以及 BusinessRuntime；该输入不是 Nacos 文档。工具在同一事务中维护资金策略、追加 StrategyConfigVersion 并启用选中预算，不注资、不改原生订单或仓位。已有版本禁止修改；变更必须给当前 expected_revision，批次任一冲突会回滚全部参数。

启动以 `StrategyInstance.desired_running` 选择 gateway 品种，每项读取 requested_config_version，缺失、非法或不一致都拒绝；预算只加载这些版本明确选中的品种，其他原有预算和审计保持。Nacos 为四核心配置 venue_connection，从而选择数据库通道策略路径；SDK 凭据仍只注入 execution。网关扩展 0008 显式扩展已有强类型做市参数的 schema=2 形状和不可变约束，保留原核心迁移及历史交易记录。

已识别的历史无审计分支以原始 0007_stateless_orders/0008_plan_grace 的精确校验和区分。显式升级保留这八条历史记录，追加 0009 恢复未来业务审计结构、0010 使用相同的版本化策略参数约束；不会重新执行历史 DROP，也不会伪造已经被旧版本删除的审计。现有预算、持仓观察及历史 grace 列原值保持。未知校验和仍拒绝，服务启动不做该升级。标准新库和保留审计的旧库继续使用八版本路径。
