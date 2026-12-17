-- ============================================================================
-- GORDS Wave 3 / B8：db_type 枚举扩展（新增 Doris、Redis）
-- ============================================================================
--
-- 变更目的：
--   平台接入 Apache Doris（分析型数据库，FE 兼容 MySQL 协议）与
--   Redis（KV 型数据库）实例管理。insight_instances.db_type、
--   insight_order_records.db_type 与 insight_order_tasks.db_type 的 ENUM
--   需增加 'Doris'、'Redis' 两个取值。
--   应用代码侧（forms oneof 校验、orders DBType 常量、元数据同步分支）
--   已随 B8 代码先行放开（代码先于表结构）。
--
-- 影响表：
--   - insight_instances        实例配置表（db_type 列，原注释「数据库类型」，默认 'MySQL'）
--   - insight_order_records    工单记录表（db_type 列，原注释「DB类型」，默认 'MySQL'）
--   - insight_order_tasks      工单任务表（db_type 列，原注释「DB类型」，默认 'MySQL'）
--     该表由 orders/services/gen_tasks.go 从工单记录（insight_order_records）
--     原样复制 DBType 生成任务行；Doris 工单执行链路（Wave 4 启用）落任务时
--     若该列未扩展，任务行写入将报 ENUM 校验错（Redis 不走 DDL/DML 工单，
--     理论不受影响，扩展后对存量行为无影响），故一并纳入本次扩展。
--
-- 部署顺序要求（重要）：
--   新代码写入新值（Doris/Redis）在列扩展前会被 ENUM 列校验拒绝
--   （"Data truncated"），故必须先改表。真正的滚动发布风险在于：
--   旧版本二进制重启时，bootstrap 的 gorm AutoMigrate 会按旧 gorm tag
--   （三值 ENUM）比对现表结构，可能将列改回三值——届时新值行将无法通过
--   列校验。因此必须在同一发布窗口内按以下顺序执行：
--     1. 先执行本脚本（改表）
--     2. 再发布新版本二进制
--   禁止先发代码后改表；滚动发布期间禁止旧版本二进制重启，
--   直至迁移与新版本全部就位。
--
-- 执行前检查（人工确认项）：
--   1. 备份 insight_instances、insight_order_records 与 insight_order_tasks 三表；
--   2. 用 SHOW CREATE TABLE 核对三列当前的 COMMENT / 可空性 / 默认值。
--      注意：DEFAULT 'MySQL' 来自 gorm tag 的 default 声明（现网列据此建出，
--      MODIFY 漏写会静默丢失默认值）；而 NOT NULL 在三张表的 gorm tag 中
--      均未声明，属按现网惯例的预设值。两者均非事实来源——可空性与默认值
--      必须经 SHOW CREATE TABLE 核对后确认或调整（现列为允许 NULL 时须去掉
--      NOT NULL；现网默认值与 'MySQL' 不符时以现网为准），未经核对不得
--      直接执行；
--   3. 在测试环境验证后，生产执行需人工批准。
--
-- 回滚方案：
--   前置条件：三表均不存在 db_type 为 'Doris' 或 'Redis' 的记录
--   （SELECT count(*) FROM <表> WHERE db_type IN ('Doris','Redis') 须为 0），
--   否则反向 MODIFY 会因非法枚举值失败。满足前置后执行（DEFAULT 恢复原
--   gorm tag default，与正向同理须与现网核对一致）：
--     ALTER TABLE insight_instances
--       MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse') NOT NULL DEFAULT 'MySQL' COMMENT '数据库类型';
--     ALTER TABLE insight_order_records
--       MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse') NOT NULL DEFAULT 'MySQL' COMMENT 'DB类型';
--     ALTER TABLE insight_order_tasks
--       MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse') NOT NULL DEFAULT 'MySQL' COMMENT 'DB类型';
--
-- 兼容性说明：
--   - ENUM 追加取值（尾部追加）为在线 DDL，不重写表数据，锁影响可忽略；
--   - 若中间版本曾回滚删除过枚举值，追加顺序可能与历史 ENUM 定义不一致，
--     触发表重建，需在低峰期执行（执行前检查第 2 项可发现该情况）；
--   - Go 驱动扫描 ENUM 字面量为字符串，旧二进制读 'Doris'/'Redis' 行本身
--     不会报错；真正的滚动发布风险是旧版本二进制重启时 gorm AutoMigrate
--     按旧 tag 将列改回三值（见部署顺序要求）——滚动发布期间禁止旧版本
--     二进制重启，直至迁移与新版本全部就位。
--   - 本脚本的 ALTER 会在从库重放：ENUM 尾部追加为瞬时 DDL（不重写表数据），
--     通常无复制延迟顾虑；MGR 或大规模复制集群建议执行前再确认一次。

ALTER TABLE insight_instances
  MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse','Doris','Redis') NOT NULL DEFAULT 'MySQL' COMMENT '数据库类型';

ALTER TABLE insight_order_records
  MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse','Doris','Redis') NOT NULL DEFAULT 'MySQL' COMMENT 'DB类型';

-- insight_order_tasks.db_type：由 gen_tasks.go 从工单记录原样复制 DBType，
-- Doris 工单（Wave 4 启用）落任务行前必须扩展，否则任务写入报 ENUM 校验错；
-- 同样须经 SHOW CREATE TABLE 核对原属性（COMMENT/可空性/默认值）后执行。
ALTER TABLE insight_order_tasks
  MODIFY COLUMN db_type ENUM('MySQL','TiDB','ClickHouse','Doris','Redis') NOT NULL DEFAULT 'MySQL' COMMENT 'DB类型';
