package models

import "time"

// TablesSizeDDL 库表数据量每日快照表（database_tables_size_daily）建表语句。
// 独立导出而非加入 migrate.go 迁移清单：本任务不触碰既有迁移代码，由
// dao/mysql.EnsureTablesSizeTable 懒建表（首次采集/查询前确保存在）。
// 幂等键 uk_inst_schema_table_date 保证当日重复采集走 UPSERT（幂等覆盖）。
const TablesSizeDDL = `CREATE TABLE IF NOT EXISTS database_tables_size_daily (
	id BIGINT AUTO_INCREMENT PRIMARY KEY COMMENT '快照ID',
	instance_id BIGINT NOT NULL COMMENT '实例ID(database_instance.id)',
	table_schema VARCHAR(64) NOT NULL DEFAULT '' COMMENT '库名',
	table_name VARCHAR(64) NOT NULL DEFAULT '' COMMENT '表名',
	data_bytes BIGINT NOT NULL DEFAULT 0 COMMENT '数据量(data_length+index_length)',
	table_rows BIGINT NOT NULL DEFAULT 0 COMMENT '行数(information_schema.table_rows)',
	snapshot_date DATE NOT NULL COMMENT '快照日期',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP COMMENT '写入时间',
	UNIQUE KEY uk_inst_schema_table_date (instance_id, table_schema, table_name, snapshot_date),
	INDEX idx_sg_date (snapshot_date)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='库表数据量每日快照表'`

// TableSizeSnapshot 单实例单表单日数据量快照（database_tables_size_daily 行）。
type TableSizeSnapshot struct {
	InstanceID   int64     `json:"instance_id" db:"instance_id"`
	TableSchema  string    `json:"table_schema" db:"table_schema"`
	TableName    string    `json:"table_name" db:"table_name"`
	DataBytes    int64     `json:"data_bytes" db:"data_bytes"`
	TableRows    int64     `json:"table_rows" db:"table_rows"`
	SnapshotDate time.Time `json:"snapshot_date" db:"snapshot_date"`
}

// SchemaSizeCurrent 当前量按库聚合行（最近一个快照日）。
// 聚合口径见 dao/mysql.GetSchemaSizeCurrent：同集群多实例（主从）对同一张表
// 取 max(data_bytes) 去重后再按库求和，避免主从重复计数。
type SchemaSizeCurrent struct {
	Schema     string `json:"schema" db:"schema"`
	TotalBytes int64  `json:"total_bytes" db:"total_bytes"`
	TotalRows  int64  `json:"total_rows" db:"total_rows"`
	TableCount int64  `json:"table_count" db:"table_count"`
}

// DaySizePoint 按天趋势点（日期 → 集群总字节）。
type DaySizePoint struct {
	Date       string `json:"date" db:"date"`
	TotalBytes int64  `json:"total_bytes" db:"total_bytes"`
}

// SchemaDaySizePoint 按天按库拆分趋势点。
type SchemaDaySizePoint struct {
	Date       string `json:"date" db:"date"`
	Schema     string `json:"schema" db:"schema"`
	TotalBytes int64  `json:"total_bytes" db:"total_bytes"`
}

// TablesSizeResponse 集群库表数据量接口响应（当前量 + 按天趋势 + 按库拆分序列）。
type TablesSizeResponse struct {
	// SnapshotDate 当前量对应的快照日期（yyyy-MM-dd）；无快照时为空串。
	SnapshotDate string                `json:"snapshot_date"`
	Current      []*SchemaSizeCurrent  `json:"current"`
	Trend        []*DaySizePoint       `json:"trend"`
	Series       []*SchemaDaySizePoint `json:"series"`
}
