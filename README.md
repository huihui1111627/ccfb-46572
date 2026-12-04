# 农资进销存近似查询引擎（aqengine）

面向「几百个网点、几十亿行、领导随口一问」的场景：统计员不必跑一个多小时的全表
精确查询，引擎在**可接受的误差**或**可等待的时间**内，用分层抽样给出带**可信误差
范围**的近似答案，并且保证小乡镇、小品类不被大乡镇淹没。

## 为什么这样设计

经典数据库给的是精确但慢的答案；本引擎给的是**带统计保证的快速近似答案**。核心是
三件事：

1. **分层蓄水池抽样（precomputed sample）**：按 `(年份, 乡镇)` 分层，每层独立维护一个
   蓄水池样本。分层保证每个乡镇每年都有自己的样本，小乡镇不会被大乡镇稀释；蓄水池让
   新数据进来后样本仍是总体的均匀样本。
2. **分层 Horvitz–Thompson 估计 + 每层独立的置信区间**：每个分组的误差范围由它实际
   涉及的那些分层的抽样方差合成，带有限总体校正（FPC）和 Satterthwaite 自由度。
3. **比率/差值用协方差，而非误差相加**：同比这类 `RATIO(a,b)`、`DIFF(a,b)` 共享同一
   批样本，两边强相关。引擎累积交叉项估计协方差，用 delta 方法传播误差，而不是把两个
   半宽简单相加。

## 七条需求的落实位置

| 需求 | 实现 |
| --- | --- |
| 1. 可指定误差或时间，引擎自行决定读多少，每个分组带可信区间 | `engine.go` 的 `RunApprox` 逐轮加倍抽样，`budgetMet` 在**每个分组**都满足相对/绝对误差或到达时间预算时停止；区间见 `accumulator.go` |
| 2. 分组很多时每组独立保证，网页可见每组读了多少 | 方差按分层逐组合成，`GroupResult.RowsRead` 是该组有效样本行数，前端逐组展示 |
| 3. 比率/差值/带过滤条件都给区间，不简单相加 | `estimateCov` 估计协方差；`buildMeasureCI` 的 RATIO/DIFF/AVG 分支用 delta 方法 + 稀疏感知膨胀；过滤条件下未选中行按 0 计入，方差天然正确 |
| 4. 预采样数据随新数据更新，更新后保证不变 | `SampleStore.MergeIngest` 用**超几何抽样**精确合并旧蓄水池与增量；`ingest_srs_test.go` 验证合并后仍是均匀 SRS |
| 5. MAX/MIN 明确拒绝 | 解析器 `parseMeasure` 直接返回 `ErrUnsupported`，前端显示拒绝原因 |
| 6. 先粗略后逐步收窄，网页可见收窄过程 | 蓄水池落盘前做 Fisher–Yates 洗牌，任意前缀都是均匀 SRS；SSE 每轮推送一个 `RoundResult` |
| 7. 两表连接后求和给近似区间 | 维度表 1:1 查找（无偏）；事实表 1:n 用代表行估计并在响应中标注语义、统计未命中 |

## 关键统计细节（这些决定了区间是否真的可信）

- **有限总体校正 FPC**：`Var = N² · (N−n)/N · s²/n`，抽样比例高时方差自动收缩，普查时
  退化为零半宽的点估计。
- **Satterthwaite 自由度**：多层方差相加后，用 `(Σv)² / Σ(v²/(nₕ−1))` 折算自由度，再取
  Student-t 临界值，小样本比正态 z 更保守。
- **偏态校正**：农资数据有重尾。引擎累积三阶矩估计层内偏态，临界值乘
  `1 + |γ|·z/(6√n)`（蒙特卡洛校准，见 `skew_calib_test.go`），偏态越高、样本越小，区间
  越宽；对称或大样本时收敛回普通 t 区间。
- **比率稀疏膨胀**：同比的年份 indicator 在大多数分层为 0，delta 方法会低估方差。用
  非零支撑样本量驱动的膨胀因子（下限 1.25）补偿，`ratio_calib_test.go` 校准。
- **MIN/MAX 为何拒绝**：样本里没看到的行完全可能取到更极端的值，无法给出可靠区间，
  给一个「看起来很准」的数是误导。

## 目录结构

```
cmd/aq            CLI：gen/sample/query/exact/selftest/ingest/serve/info
internal/engine   列式存储、mmap、分层蓄水池、解析器、估计器、精确引擎
internal/datagen  固定种子、强倾斜的数据生成器
internal/selftest 随机查询生成 + 覆盖率/Wilson 下界/小分组单独统计
internal/web      HTTP API、SSE 流式、单页前端（embed）
```

## 快速开始

```bash
go build -o bin/aq ./cmd/aq

# 1. 生成本地大表（固定种子，乡镇 zipf 倾斜 + 刻意的小乡镇）
./bin/aq gen -data data -sales 20000000 -inbound 4000000

# 2. 构建分层蓄水池样本
./bin/aq sample -data data

# 3. 近似查询：5% 相对误差 / 或 -deadline-ms 100 时间预算
./bin/aq query -data data -rel-err 5 \
  "SELECT town_id, SUM(amount) AS amt FROM sales GROUP BY town_id"

# 4. 精确对照
./bin/aq exact -data data \
  "SELECT town_id, SUM(amount) AS amt FROM sales GROUP BY town_id"

# 5. 自测：随机数百条查询，逐条另算精确结果，统计覆盖率
./bin/aq selftest -data data -queries 300 -rel-err 5

# 6. 网页
./bin/aq serve -data data -addr :8080
```

## 支持的 SQL 子集

`SUM / COUNT / AVG / RATIO / DIFF`（`MIN/MAX` 显式拒绝）、`WHERE`（含 `CASE WHEN`）、
`GROUP BY`、与 `products` 的 1:1 连接、与 `inbound` 的事实连接。同比用
`RATIO(SUM(CASE WHEN year=2025 THEN amount ELSE 0 END), SUM(CASE WHEN year=2024 ...))`。

## 自测怎么判定「站得住」

`selftest` 对每条随机查询都另跑一遍全表精确查询，逐个分组、逐个 measure 判定精确值是否
落在广告区间内（浮点容差），并报告：

- 总体经验覆盖率及其 **Wilson 下界**（不是只看点估计）；
- **小分组单独**的覆盖率与 Wilson 下界；
- 每组读取量占全表比例的中位/均值/最大值；
- 精确存在但近似漏报的分组数（应为 0）。

通过条件：经验覆盖率不低于声称的置信水平，且 Wilson 下界不过度低于标称，小分组同样达标。

### 2000 万行实测（置信水平 95%，150 条随机查询）

```
区间总数 32411  经验覆盖率 99.57%  Wilson 下界 99.50%
小分组区间 31201  覆盖率 99.67%  Wilson 下界 99.60%
精确存在但近似缺失的分组: 0   正确拒绝的 MIN/MAX: 2
结论: 通过
```

时间预算模式下，100ms 读取约 16% 数据即可给出全部分组的区间，而精确全扫约需 300ms。

## 已知边界

- 事实表 1:n 连接采用代表行近似而非完整 ripple join，响应中已标注语义；其覆盖率在 4%
  抽样时约 93%，收紧误差预算即回升。
- 偏态极端（偏度 > 8）且抽样比例极低时，经典区间理论上会欠覆盖；引擎用偏态校正补偿，
  数据生成器也把重尾控制在现实范围内。
