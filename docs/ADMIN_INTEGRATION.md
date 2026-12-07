# 同仓库管理后台

2026-12-07（后续）：实例“编辑”对运行中的全部策略开放，替代下一段只开放运行中market_maker四项铺单参数、其他策略禁用编辑的做法。执行时序（轮询间隔、操作期限、租约）运行中可改；杠杆显示账户当前杠杆，运行中保存时原样回传已保存的杠杆快照；WashTrade模式运行中锁定。保存时将已保存参数中表单未显示的值（如WashTrade运行标识与配额）合并回传，避免被当成结构修改。HTTP/operator契约不变，仅更新商户前端。语义见[运行中修改全部运行参数](DATABASE_PARAMETERS.md#运行中修改全部运行参数2026-12-07)。

2026-12-07：商户实例详情对运行中的market_maker实例开放编辑，仅允许修改档数、盘口数量倍数（相对Binance）、replacement_fraction和bridge_slots；执行参数表单项锁定并原样回传已保存值。HTTP/operator沿用原UpdateInstance契约，由Console判断是否为运行中铺单参数修改并先做铺单额度检查，其他模板或其他参数仍要求先停止。实例列表“详情”与“编辑”为两个独立按钮：详情只读，需muskdeer:instance:view；编辑需muskdeer:instance:update，仅有查看权限的用户不显示编辑。编辑先重新读取最新实例：运行中的market_maker只开放四项铺单参数（执行参数与身份锁定、原样回传，不递增修订），运行中的其他策略编辑按钮禁用并提示先停止，已停止实例可改全部参数。表单按Console规则校验（档数1–20、两项比例大于0且不超过1、过桥位不超过档数），拒绝原因（如铺单额度不足）直接显示。语义见[直发铺单](DIRECT_MAKER_QUOTES.md#运行中修改铺单参数2026-12-07)。

2026-11-24：商户做市管理的交易账户查询支持用户ID精确筛选和启用状态筛选（全部/已启用/已停用），可与原品种搜索组合。用户ID以规范正整数文本传递，保留完整int64数字；enabled省略与false明确区分。HTTP和operator使用独立的MuskdeerAccountListRequest。operator先确定商户账户范围，再读取全部可访问的Console账户页进行筛选、计数和分页；只保存所需输出页，不截断到当前页或固定账户数。核心Console协议不变，升级仅需operator/admin/商户前端，不需重启四核心或迁移业务表。

2026-11-23：商户交易账户列表提供“修改参数”，独立权限muskdeer:account:update；PUT /admin/v1/muskdeer/accounts/:id通过独立强类型HTTP、operator及Console请求传递expected_updated_at_ms和三项参数。保存后新报价/委托立即使用当前额度和杠杆，已有仓位不自动调整；账户有持仓或挂单时拒绝改杠杆，降低总额度受当前撮合敞口约束。并发/过期更新明确拒绝；网络结果未确认时应刷新核对，写请求不自动重试。实例详情同时显示当前账户杠杆及原保存时快照，实例编辑不再独立改变当前账户杠杆。

按用户 2026-11-20 要求，参考 Bullfrog 的顶层后台服务/前端及共享库布局，Muskdeer 保持一个 Go module、Go 1.27.3。来源为 hmlax/admin 的 codex/muskdeer-console 分支 022e626fe；框架 MIT 许可证保存在 deer/management/LICENSE。来源提交仅记录溯源，构建不需要另一份 admin 或 Bullfrog 工作区。

| 目录 | 职责 |
| --- | --- |
| admin | Hertz 管理 HTTP，JWT/会话、菜单/API/写操作权限和可信身份入口 |
| operator | Kratos 管理 RPC、独立管理数据库、账户商户绑定与 Console 客户端 |
| adminfrontend | 平台及商户两套 React 应用，共享 src，独立构建产物 |
| deer/management | 后台公共运行库、Nacos、安全、追踪、OpenAPI |
| deer/proto/operator/v1、deer/pb/operator/v1 | 管理 RPC 与原生 GORM 模型真源/生成物 |
| scripts/admin | Hertz/API/RPC 显式映射、模型及前端生成工具和回归 |

operator 直接使用 deer/pb/strategy/console/v1，原跨仓库 Console Proto、摘要和客户端副本移除。HTTP API 与 operator DTO 仍独立，经生成的显式字段映射适配。核心不依赖后台实现。

管理库与交易库继续独立；既有管理框架模型、租户身份、账户绑定、菜单权限、审计和 schema 不因路径调整而改变。商户管理实例/账户/挂单/成交/持仓，平台管理公共模板、品种和网关。operator 通过既有 mTLS/可信商户范围调用核心，保留独立管理 Nacos 配置；本次不统一 Nacos 文档或改动运行策略。

## 构建与验证

```sh
make tools admin-tools admin-deps
python3 -m pip install -r scripts/admin/test/requirements.txt
make generate                 # 核心及后台协议
make admin-generate           # 后台 Proto/GORM/Hertz/Wire/OpenAPI/TS
make generate-check admin-generate-check
make admin-test admin-check
make build                    # 全部 Go 入口，包括 admin/operator 与管理维护命令
make admin-build              # 管理后端及两套前端
make build-all                # 全部 Go 入口及两套前端
```

后台与核心统一使用 scripts/go.py 的固定工具链/缓存；Makefile 与 Docker 构建均注入 main.Name、main.Version、main.Build，ID 从运行主机获取。后台生成比较在临时目录运行，不改写工作区，失败也不删除已提交客户端。pnpm 使用 12.16.1 与已提交锁文件。

统一 `make verify` 也覆盖后台生成比较、Go 测试/静态检查/构建以及前端类型和权限回归。Python 解释器可通过 `make PYTHON=/path/to/python3 ...` 指定。对象存储单元测试使用自有进程内 S3 协议夹具，不探测或写入开发者已有对象存储；这不等同实际 MinIO 部署验收。

原后台使用 standard lint，与核心的注释/命名规则存在历史差异；部分方法名必须匹配已有 protobuf RPC。`tools/admin-style-baseline.json` 只记录逐条与来源提交核对过的样式问题，包含原文件摘要、规则、声明/语句摘要和出现次数。新增位置、增加次数、核心代码以及任何非样式问题均不能命中基线；静态分析、错误检查、浮点/SQL/迁移限制继续覆盖全部 Go 代码。修改命中的声明或增加例外时应实际修复问题，不扩大基线来放行新问题。原仓库另外创建基础服务的部署/测试脚本未迁入，当前验证继续复用已有基础设施。

前端公共构建参数在各应用 .env.development/.env.production。将 .env.example 复制为忽略的 .env.local，填写与已部署 Nacos 匹配的 VITE_AES_KEY；商户开发入口还需 VITE_MERCHANT_CODE。密钥及实际部署参数不提交。生产商户代码仍由部署 app-config.json 固定，代理覆盖浏览器传入的商户范围；两端本地存储隔离保持。

```sh
python3 scripts/go.py run ./operator/cmd/server
python3 scripts/go.py run ./admin
make admin-dev-platform
make admin-dev-merchant
```

后端环境只提供现有 NACOS_ADDR/NAMESPACE_ID/GROUP/CLUSTER/认证等连接参数；完整服务配置由 Nacos 提供，不使用本地 YAML 或业务环境变量回退。默认 HTTP 本地映射 17788，前端 15888/15889。容器入口见 compose.admin.yml，可与 compose.yml 合并为同一 muskdeer Compose 项目，复用已有 infra-network。合并源码不执行管理 bootstrap/migrate，不重启交易或其他项目；升级及部署使用现有配置显式进行。

例如在提供已有私有配置路径后，使用 `docker compose -f compose.yml -f compose.admin.yml --profile admin config` 检查完整项目。仅更新核心时，根 compose-up 不自动删除其他 profile 的容器。前端包缓存固定在忽略的 .cache/pnpm-store。独立本地 HTTP 若监听 7788，可在前端 .env.local 中显式配置 VITE_PROXY 指向该端口。

management 使用普通 bridge 网络，发布端口继续只绑定 127.0.0.1。不要将只连接此网络的前端改为 internal 网络：本机 Docker 实测会省略发布端口，容器内 nginx 启动成功仍无法访问。前端通过 Docker DNS 动态解析管理 HTTP 地址，缓存5秒；后端重建换 IP 后不要求同时重建前端。平台仍清除浏览器传入的商户头，商户端固定部署商户范围，原 URI 和查询参数保持。

共享启动流程只在当前 API 授权同时允许读取字典类型和字典项时预载字典；没有字典权限的商户直接进入其授权页面，不额外请求平台字典。该逻辑不赋予权限，后端仍独立鉴权。

已有部署升级时先备份管理库、交易库、现有 Nacos 文档及容器/镜像身份。使用私有 Compose override 将 operator-data 显式指向原外部数据卷，复用原证书、前端配对密钥和 Nacos 环境；若原配置引用旧 operator 容器名，为新 operator 保留该网络别名。先停止旧后台四容器，再启动合并项目的 operator/admin 和两套前端；仅指定这四个服务，不执行 bootstrap/migrate、核心重建或 remove-orphans。旧容器保留用于回退；切换后实际登录两端、比较实例参数与既有历史行、读取交易快照并观察策略运行。

2026-11-20 已完成当前本机的实际切换：平台端 http://127.0.0.1:15888，商户端 http://127.0.0.1:15889，后台HTTP http://127.0.0.1:17788。既有凭据、商户范围、业务参数、账户绑定和历史保留。后台源提交809db0f，最终前端8e30570；镜像摘要与私有部署清单逐项对应，详细验证与既有策略异常见 docs/PROGRESS.md 同日上线记录。浏览器登录/页面读取、权限隔离通过；两条旧UNKNOWN网格、DOT卖侧不足及SDK调用异常不因后台切换而宣称解决。

原框架文档保留在 docs/admin/framework，历史路径 backend/platform/frontend 分别对应根 admin/operator、deer/management 与 adminfrontend；当前路径以本页为准。
