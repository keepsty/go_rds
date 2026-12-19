-- TiDB 慢日志表（clicktail regex parser 写入，命名捕获组=列名）
-- 注意：_time/_date/_ms 三列由 libclick 强制注入，不可改名
CREATE TABLE IF NOT EXISTS gorods_slowquery.tidb_slow_query
(
    `_time` DateTime,
    `_date` Date default toDate(`_time`),
    `_ms` UInt32,
    query_time Float32,
    cop_time Float32,
    parse_time Float32,
    compile_time Float32,
    optimize_time Float32,
    process_time Float32,
    backoff_time Float32,
    mem_max UInt64,
    disk_max UInt64,
    total_keys UInt64,
    process_keys UInt64,
    return_rows UInt64,
    scan_rows UInt64,
    digest String,
    conn_id UInt32,
    txn_start_ts String,
    user String,
    host String,
    db String,
    query String,
    plan String DEFAULT '',
    succ UInt8 DEFAULT 1,
    is_internal UInt8 DEFAULT 0
) ENGINE = MergeTree PARTITION BY toYYYYMM(_time) ORDER BY (_time, digest) TTL _time + INTERVAL 90 DAY;
