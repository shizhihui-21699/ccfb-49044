# 试验中心药房随机入组与发药服务（trialpharmacy）

用 Go 实现的药物临床试验中心药房后端，替代纸质信封分组。覆盖：筛选合格 → 分层随机入组 →
按访视窗口发药/还药 → 紧急揭盲封存 → 中心药物对账的完整闭环。纯标准库 + 纯 Go SQLite
（`modernc.org/sqlite`，无 CGO 依赖）。

## 一、业务难点与实现对照

| 需求难点 | 实现方式 |
|---|---|
| 分组不能轮流，要按**年龄段 × 研究中心**把两组拉平 | 分层**区组随机化**（permuted block，区组大小 2/4 随机选取）。每个层（中心×年龄段）一条独立随机流，由主种子 `SHA-256(seed‖stratum)` 派生，可复现；层内两组计数差恒 ≤ 2，区组结束即持平 |
| 随机号一落定不能回退 | 入组在一个可序列化事务内完成「读层内例数 → 派生组别 → 写随机号」；SQLite 触发器物理禁止 `randomizations` 表的 `UPDATE/DELETE`；重复入组请求幂等返回原号 |
| 紧急揭盲后号码作废、剩药封存 | 揭盲记录只追加；受试者置 `unblinded`，后续发药一律 409；其名下所有未归还药盒逐盒转 `quarantined` 并各写一条封存流水；重复揭盲被拒 |
| 访视有前后窗口，超窗单独记 | 计划日 ± 窗口；超窗**允许发药**但打 `out_of_window` 标记，并额外写一条独立的 `visit.out_of_window` 审计事件（方案偏离单独留痕）；跳号发药另记 `out_of_order` |
| 几个访视窗口撞一起先排哪个 | 仲裁规则固定：①未发药优先于已发药 → ②计划日早者优先 → ③同日按访视序号。不指定访视发药时服务按此规则自动选择，并在响应里回 `auto_selected_visit` |
| 各中心发出/退回的药物编号对得上 | 药盒状态机 `in_stock→dispensed→returned/quarantined` + 只追加流水（入库/发放/退回/封存，按 `rowid` 保序）。对账接口逐盒核验「末条流水 ⇔ 当前状态」并交叉核对流水计数与库存计数 |
| 双盲要求 | 普通接口的随机号、药盒、对账视图全部经过盲法 DTO，**不含 group_code**；组别只在紧急揭盲响应和受限的揭盲列表中出现 |

## 二、目录结构

```
cmd/pharmacy/            服务入口（-db/-addr/-config/-study）
configs/study.example.json  试验配置示例（中心/年龄段/访视窗口/种子）
internal/
  domain/                领域模型与常量、年龄计算
  random/                分层区组随机引擎（确定性、可复现）
  storage/               SQLite 存储、DDL、防篡改触发器、仓储方法
  service/               业务用例（入组/发药/还药/揭盲/对账/报表）
  httpapi/               JSON HTTP 接口
  id/                    随机标识生成
```

## 三、快速开始

```bash
go build ./...
go test ./...                 # 全部单测（含 -race 验证并发入组）

go run ./cmd/pharmacy \
  -db pharmacy.db \
  -addr :8080 \
  -config configs/study.example.json
```

所有写操作建议带 `X-Actor` 头（CRC/药师/研究者账号），值会写入审计流。

## 四、HTTP 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| PUT | `/admin/study` | 配置/更新试验（中心、年龄段、访视窗口、主种子） |
| POST | `/kits/receive` | 药盒入库（body: site_code、kit_nos[]、group_code） |
| POST | `/subjects/screen` | 筛选登记（site_code、screen_no、date_of_birth） |
| POST | `/subjects/enroll` | 随机入组；重复调用幂等返回原随机号 |
| GET | `/subjects/{id}` | 受试者盲法视图（不含组别） |
| GET | `/subjects/{id}/due-visits?on_date=` | 当日应发访视（已按撞窗仲裁排序，含超窗标记） |
| POST | `/dispensations` | 发药；不传 visit_code 则自动选应发访视；支持 on_date 补录 |
| POST | `/returns` | 还药（subject_id + visit_code） |
| POST | `/emergency-unblinding` | 紧急揭盲（reason 必填），返回组别并封存剩药 |
| GET | `/sites/{siteCode}/reconciliation` | 中心对账：状态计数、流水计数、逐盒一致性 |
| GET | `/kits/{kitNo}/trail` | 单盒完整 custody 流水 |
| GET | `/reports/balance` | 各中心×年龄段两组均衡报表 |
| GET | `/admin/audit?limit=` | 审计流（超窗/跳号/揭盲均为独立事件） |
| GET | `/admin/unblindings` | 揭盲记录（受限） |

错误统一为 `{"error":{"code":...,"message":...}}`，业务码：`VALIDATION_ERROR / CONFLICT /
NOT_FOUND / NO_INVENTORY / BLIND_BROKEN / IMMUTABLE / STUDY_NOT_READY`。

## 五、典型流程

```bash
# 入库（组别由非盲供药系统维护，药房界面不可见）
curl -X POST localhost:8080/kits/receive -H 'X-Actor: supply' -d '{
  "site_code":"S01","kit_nos":["S01-A-01","S01-A-02"],"group_code":"A"}'

# 筛选 → 入组（返回 R-000001 等随机号，无组别）
curl -X POST localhost:8080/subjects/screen -H 'X-Actor: crc' -d '{
  "site_code":"S01","screen_no":"SCR1","date_of_birth":"1990-05-01"}'
curl -X POST localhost:8080/subjects/enroll -H 'X-Actor: crc' -d '{
  "site_code":"S01","screen_no":"SCR1"}'

# 查看应发访视 → 自动选访视发药 → 还药
curl localhost:8080/subjects/$SID/due-visits
curl -X POST localhost:8080/dispensations -H 'X-Actor: pharm' -d "{\"subject_id\":\"$SID\"}"
curl -X POST localhost:8080/returns -H 'X-Actor: pharm' -d \
  "{\"subject_id\":\"$SID\",\"visit_code\":\"V1\"}"

# 紧急揭盲（剩药自动封存，号码作废）
curl -X POST localhost:8080/emergency-unblinding -H 'X-Actor: investigator' -d \
  "{\"subject_id\":\"$SID\",\"reason\":\"SAE\"}"

# 对账
curl localhost:8080/sites/S01/reconciliation
```

## 六、数据完整性与合规设计

- **只追加 + 触发器保护**：`randomizations`、`ledger`、`emergency_unblindings`、`audit_events`
  禁止 UPDATE/DELETE（测试中验证触发器真实生效）。
- **并发安全**：SQLite WAL + `_txlock=immediate`，写事务取 RESERVED 锁串行化；
  入组事务内重读受试者状态，20 并发入组测试无重号、无缺口（`go test -race` 通过）。
- **确定性随机**：相同主种子与层键在全新数据库中产生完全一致的分配序列，便于监查/重现随机表。
- **审计**：每个用例写审计事件；超窗、跳号、揭盲各为独立动作类型。
- **时间口径**：窗口比较统一归一化到 UTC 日历日，避免时分秒和时区造成跨日误判。

## 七、测试覆盖

`go test ./...` 覆盖：区组均衡不变量与确定性、随机号不可改删（触发器）、并发入组、
超窗独立留痕、撞窗仲裁与跳号标记、发还药闭环与对账、揭盲封存后禁发、零库存报错、
HTTP 端到端全流程及盲法不泄漏组别。
