# clicktail 慢日志采集部署（GORDS 阶段 D-v2）

## 架构（DV2a 裁定：mysql parser 链路退役，统一 shim + regex）

MySQL/Doris slow log（MySQL 格式）→ **slowlog-shim**（单行化，注入
instance_id / normalized_query）→ clicktail regex parser → CH 表1 mysql_slow_log
TiDB slow log（多行记录）→ **slowlog-shim**（单行化，key: value 解析）→
clicktail regex parser → CH 表2 tidb_slow_query
Redis 慢查询：阶段 D 采集器直采（go_rds_slowquery MySQL，不走 clicktail）

> 备用说明：DV1 曾验证 clicktail `-p mysql`（mysql parser）直采 MySQL 慢日志
> 的路径；该链路无法注入 instance_id/normalized_query（v2 检索契约必需），
> 已退役。仅在 shim 不可用的应急场景临时使用（此时 v2 的 digest 过滤/
> top-digests 对该表数据不生效）。

## 验证结论（DV1，2026-12-19）
- 构建：GOPATH 模式，仓库须放 $GOPATH/src/github.com/honeycombio/honeytail（fork 保留 honeytail import 路径），
  需手补依赖：Altinity/libclick-go、facebookgo/{muster,limitgroup,clock,grace,httpcontrol}、alexcesaro/statsd
- libclick 强制注入 _date/_time/_ms 三列（RFC3339 截断到秒），表结构必须含这三列
- CH 认证走 APIHost URL 内嵌（http://default:123123@host:8123/）
- libclick 静默吞服务端错误（errors=map[EOF:n]）——写入失败仅靠入库行数校验发现
- regex 命名捕获组=列名，timefield 指定时间组；时间不含 T/小数秒（shim 已截断，
  DateTime 列精度取舍见 shim 包注释）
- DV2a 补充：两表引擎为 ReplacingMergeTree（普通 MergeTree 不支持 FINAL，
  检索层统一 FINAL 依赖此引擎）；**去重键必须含 instance_id**
  （mysql: `(_time, instance_id, query)`、tidb: `(_time, instance_id, digest)`），
  否则不同实例同秒同 SQL/指纹的行会被 FINAL 合并消失
- **时区约定：clicktail/shim 宿主机必须与 CH 服务器同时区**（墙钟直存；
  否则事件时间漂移，DV2a 本地实测 UTC 服务器 + +8 宿主机出现 8h 偏移）

## 实测 line_regex（DV2a 端到端验证通过，与 shim 输出字段一一对应）

### MySQL/Doris（shim -format mysql|doris）

clicktail --api_host "http://default:123123@ch-host:8123/" -p regex \
  -f /var/log/mysql/mysql-slow.flat --backfill \
  -d gorods_slowquery.mysql_slow_log \
  --regex.line_regex='instance_id=(?P<instance_id>\d+) ts="(?P<ts>[^"]+)" query_time=(?P<query_time>[0-9.eE+-]+) lock_time=(?P<lock_time>[0-9.eE+-]+) rows_sent=(?P<rows_sent>\d+) rows_examined=(?P<rows_examined>\d+) user="(?P<user>[^"]*)" client="(?P<client>[^"]*)" connection_id=(?P<connection_id>\d+) schema="(?P<schema>[^"]*)" query_cache_hit=(?P<query_cache_hit>\d+) normalized_query="(?P<normalized_query>[^"]*)" query="(?P<query>.*)"$' \
  --regex.timefield=ts --regex.time_format="2006-01-02 15:04:05"

### TiDB（shim -format tidb）

clicktail --api_host "http://default:123123@ch-host:8123/" -p regex \
  -f /var/log/tidb-slow.flat --backfill \
  -d gorods_slowquery.tidb_slow_query \
  --regex.line_regex='instance_id=(?P<instance_id>\d+) ts="(?P<ts>[^"]+)" query_time=(?P<query_time>[0-9.eE+-]+) cop_time=(?P<cop_time>[0-9.eE+-]+) parse_time=(?P<parse_time>[0-9.eE+-]+) compile_time=(?P<compile_time>[0-9.eE+-]+) optimize_time=(?P<optimize_time>[0-9.eE+-]+) process_time=(?P<process_time>[0-9.eE+-]+) backoff_time=(?P<backoff_time>[0-9.eE+-]+) mem_max=(?P<mem_max>\d+) disk_max=(?P<disk_max>\d+) total_keys=(?P<total_keys>\d+) process_keys=(?P<process_keys>\d+) return_rows=(?P<return_rows>\d+) scan_rows=(?P<scan_rows>\d+) digest="(?P<digest>[^"]*)" conn_id=(?P<conn_id>\d+) txn_start_ts="(?P<txn_start_ts>[^"]*)" user="(?P<user>[^"]*)" host="(?P<host>[^"]*)" db="(?P<db>[^"]*)" succ=(?P<succ>\d) is_internal=(?P<is_internal>\d) plan="(?P<plan>.*)" query="(?P<query>.*)"$' \
  --regex.timefield=ts --regex.time_format="2006-01-02 15:04:05"

注意：
- `--backfill` 为存量文件一次性消费（读到底后退出）；常驻采集（tail -f 语义）
  去掉该参数
- shim 输出为**固定字段顺序**（缺失字段补 0/空串占位），正则可一次写死；
  shim 输出格式变更时两处必须同步（键名=列名=命名捕获组）
- `ts` 为 timefield（时间组），libclick 由此注入 _time/_date/_ms；该键无对应
  列，本地实测 CH 容忍未知字段（写入成功），生产环境请以行数校验确认

## 采集状态口径（GET /api/v1/slowquery/v2/collect-status）

- last_write_time 取 CH system.parts 的 max(modification_time)，为**表级**口径：
  同一表（mysql_slow_log 对应全部 MySQL/Doris 实例）只有一份 part 元数据，
  无法按 instance_id 区分单实例写入延迟。实例级 last_event_time/rows 按数据
  分组给出，仅作参考
- 状态判定：无 active parts 或滞后 >24h → interrupted；滞后 >120s → delayed；
  其余 → normal。**低峰期实例长时间无慢查询属正常现象**，是否健康以
  last_write_time 为准

## shim 用法

slowlog-shim -format mysql -file /var/log/mysql/mysql-slow.log -instance-id 3 -out /var/log/mysql/mysql-slow.flat
slowlog-shim -format tidb  -file /var/log/tidb/tidb-slow.log   -instance-id 5 -stdout >> /var/log/tidb/tidb-slow.flat

- `-format mysql|tidb|doris`（doris 走 mysql 分支）；`-instance-id` 注入平台
  实例 ID（insight_instances.id）；`-stdout`/`-out` 二选一
- 跳过记录（无法定位时间/缺耗时/无 SQL）计数上报 stderr；全部跳过时退出码 1
- normalized_query 由 GoRDS pkg/query.Fingerprint 现算（与采集侧指纹同口径）；
  digest 不由 shim 产出，检索层以 lower(hex(MD5(normalized_query))) 计算列
  统一（TiDB 表为原生 digest 列）
