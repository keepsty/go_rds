# clicktail 慢日志采集部署（GORDS 阶段 D-v2）

## 架构
MySQL/Doris slow log（MySQL 格式）→ clicktail mysql parser → CH 表1 mysql_slow_log
TiDB slow log（多行记录）→ shim 单行化（ts="..." key=value）→ clicktail regex parser → CH 表2 tidb_slow_query
Redis 慢查询：阶段 D 采集器直采（go_rds_slowquery MySQL，不走 clicktail）

## 验证结论（DV1，2026-12-19）
- 构建：GOPATH 模式，仓库须放 $GOPATH/src/github.com/honeycombio/honeytail（fork 保留 honeytail import 路径），
  需手补依赖：Altinity/libclick-go、facebookgo/{muster,limitgroup,clock,grace,httpcontrol}、alexcesaro/statsd
- libclick 强制注入 _date/_time/_ms 三列（RFC3339 截断到秒），表结构必须含这三列
- CH 认证走 APIHost URL 内嵌（http://default:123123@host:8123/）
- CH 24.8 需 allow_deprecated_syntax_for_merge_tree=1 建表（旧语法 schema）
- libclick 静默吞服务端错误（errors=map[EOF:n]）——写入失败仅靠入库行数校验发现
- TiDB 多行记录需 shim 单行化：ts="YYYY-MM-DD HH:MM:SS" key=value（时间不含 T/小数秒，
  或表改 DateTime64）；regex 命名组=列名，timefield 指定时间组
- Doris slow log 真实格式待环境样本验证（机制与 TiDB 同路：单行化+regex）

## 示例命令
# MySQL：
clicktail --api_host "http://default:123123@ch-host:8123/" -p mysql \
  -f /var/log/mysql/mysql-slow.log -d gorods_slowquery.mysql_slow_log
# TiDB（shim 产出的单行化文件）：
clicktail --api_host "http://default:123123@ch-host:8123/" -p regex \
  -f /var/log/tidb-slow-flat.log -d gorods_slowquery.tidb_slow_query \
  --regex.line_regex='<见 schema_tidb 对应正则>' \
  --regex.timefield=ts --regex.time_format="2006-01-02 15:04:05"
