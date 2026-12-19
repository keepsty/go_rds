-- MySQL/Doris 慢日志表（clicktail regex parser 写入，命名捕获组=列名；
-- 慢日志先经 slowlog-shim 单行化并注入 instance_id）
-- 注意：_time/_date/_ms 三列由 libclick 强制注入，不可改名
-- 引擎说明：ReplacingMergeTree（以 (_time, query) 为去重键，重复采集同一
-- 慢日志文件时按键去重）——检索层明细/聚合统一带 FINAL，普通 MergeTree
-- 不支持 FINAL（CH code 181），DV2a 验证结论。
CREATE TABLE IF NOT EXISTS gorods_slowquery.mysql_slow_log
(
    `_time` DateTime,
    `_date` Date default toDate(`_time`),
    `_ms` UInt32,

    -- 平台实例 ID（go_rds insight_instances.id）：由 slowlog-shim 单行化时
    -- 以 instance_id= 键注入，clicktail regex parser 命名捕获组同名写入。
    -- 旧库存量升级：ALTER TABLE gorods_slowquery.mysql_slow_log ADD COLUMN instance_id UInt32 AFTER `_ms`;
    instance_id UInt32,

    client String,
    query String,
    normalized_query String,
    query_time Float32,
    user String,
    statement String,
    tables String,
    schema String,
    rows_examined UInt32,
    rows_sent UInt32,
    lock_time Float32,
    connection_id UInt32,

    error_num UInt32,
    killed UInt16,

    rows_affected UInt32,
    database String,
    comments String,

    bytes_sent UInt32,
    tmp_tables UInt8,
    tmp_disk_tables UInt8,
    tmp_table_sizes UInt32,
    transaction_id String,
    query_cache_hit UInt8,
    full_scan UInt8,
    full_join UInt8,
    tmp_table UInt8,
    tmp_table_on_disk UInt8,
    filesort UInt8,
    filesort_on_disk UInt8,
    merge_passes UInt32,
    IO_r_ops UInt32,
    IO_r_bytes UInt32,
    IO_r_wait_sec Float32,
    rec_lock_wait_sec Float32,
    queue_wait_sec Float32,
    pages_distinct UInt32,

    sl_rate_type String,
    sl_rate_limit UInt16,

    hosted_on String,
    read_only UInt8,
    replica_lag UInt64,
    role String

) ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(_date)
-- 去重键必须含 instance_id：不同实例同秒同 SQL 是不同事件，
-- 缺 instance_id 会被 FINAL 合并消失（DV2a 规格审查实测）
ORDER BY (_time, instance_id, query);
