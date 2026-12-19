-- TiDB 慢日志表（clicktail regex parser 写入，命名捕获组=列名；
-- 慢日志先经 slowlog-shim 单行化并注入 instance_id）
-- 注意：_time/_date/_ms 三列由 libclick 强制注入，不可改名
-- 引擎说明：ReplacingMergeTree（以 (_time, digest) 为去重键，重复采集时
-- 按键去重）——检索层明细/聚合统一带 FINAL，普通 MergeTree 不支持 FINAL
-- （CH code 181），DV2a 验证结论。
CREATE TABLE IF NOT EXISTS gorods_slowquery.tidb_slow_query
(
    `_time` DateTime,
    `_date` Date default toDate(`_time`),
    `_ms` UInt32,

    -- 平台实例 ID（go_rds insight_instances.id）：由 slowlog-shim 单行化时
    -- 以 instance_id= 键注入，clicktail regex parser 命名捕获组同名写入。
    -- 旧库存量升级：ALTER TABLE gorods_slowquery.tidb_slow_query ADD COLUMN instance_id UInt32 AFTER `_ms`;
    instance_id UInt32,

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
) ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(_time)
-- 去重键必须含 instance_id：不同实例同秒同指纹是不同事件，
-- 缺 instance_id 会被 FINAL 合并消失（DV2a 规格审查实测）
ORDER BY (_time, instance_id, digest)
TTL _time + INTERVAL 90 DAY;
