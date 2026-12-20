package mysql

import (
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/keepsty/go_rds/internal/cluster/models"
)

// maxUpsertBatch 单批 UPSERT 行数上限：information_schema 单实例可返回数千表，
// 分批拼 INSERT 避免单条语句过大（max_allowed_packet / 语句解析开销）。
const maxUpsertBatch = 500

// ---------- 懒建表 ----------

var (
	tablesSizeTableMu     sync.Mutex
	tablesSizeTableLoaded bool
)

// EnsureTablesSizeTable 确保快照表存在（懒建表，进程内幂等）。
//
// 说明：cluster 模块建表统一入口是 migrate.go 的 AutoMigrate（bootstrap 启动
// 时执行），本任务不改动既有迁移清单（其他会话正在改动该文件），故快照表
// 采用懒建表：采集轮与查询接口在操作前调用本函数；首次成功后进程内直接
// 返回，失败不缓存、下次调用重试。
func EnsureTablesSizeTable() error {
	tablesSizeTableMu.Lock()
	defer tablesSizeTableMu.Unlock()
	if tablesSizeTableLoaded {
		return nil
	}
	if _, err := db.Exec(models.TablesSizeDDL); err != nil {
		return fmt.Errorf("确保快照表存在失败: %w", err)
	}
	tablesSizeTableLoaded = true
	return nil
}

// ---------- 采集目标查询 ----------

// InstanceHostRef 待采集实例引用（database_instance × hosts 联查行）。
type InstanceHostRef struct {
	ID             int64  `db:"id"`
	ServiceGroupID int64  `db:"servicegroup_id"`
	Port           int64  `db:"port"`
	Hostname       string `db:"hostname"`
	IP             string `db:"ip"`
}

// GetInstancesForTablesSize 查询全部状态正常（status=1 online）的实例及其主机信息，
// 供快照采集遍历（offline/maintain/problem 实例不采集）。
func GetInstancesForTablesSize() ([]*InstanceHostRef, error) {
	rows := make([]*InstanceHostRef, 0, 16)
	sqlStr := `select di.id,
		di.servicegroup_id,
		di.port,
		IFNULL(h.name,'') as hostname,
		IFNULL(h.ip,'') as ip
		from database_instance di
		join hosts h on di.host_id = h.id
		where di.status = 1`
	if err := db.Select(&rows, sqlStr); err != nil {
		return nil, fmt.Errorf("查询待采集实例失败: %w", err)
	}
	return rows, nil
}

// InsightInstanceCred 平台实例（insight_instances）凭据只读引用。
//
// 跨模块只读说明（对齐 cluster.go 中 InsightInstanceRef 注释）：insight_instances
// 由 common/gorm 体系维护，本模块通过 sqlx 直连同一业务库，仅只读查询；
// password 为 AES 密文，由调用方经 pkg/utils.Decrypt 解密，本层不解密不落日志。
type InsightInstanceCred struct {
	ID       uint64 `db:"id"`
	Hostname string `db:"hostname"`
	Port     int    `db:"port"`
	User     string `db:"user"`
	Password string `db:"password"`
}

// GetInsightInstanceCredentialsByHostnames 按 hostname 列表批量查询平台实例凭据
// （id/hostname/port/user/password），供服务层复用 E2a 的 hostname/ip + port
// 匹配逻辑配对连接信息。
func GetInsightInstanceCredentialsByHostnames(hosts []string) ([]InsightInstanceCred, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In(`select id, hostname, port, user, password from insight_instances where hostname in (?)`, hosts)
	if err != nil {
		return nil, fmt.Errorf("构建平台实例凭据查询失败: %w", err)
	}
	query = db.Rebind(query)
	rows := make([]InsightInstanceCred, 0, len(hosts))
	if err := db.Select(&rows, query, args...); err != nil {
		return nil, fmt.Errorf("查询平台实例凭据失败: %w", err)
	}
	return rows, nil
}

// ---------- 快照写入 ----------

// UpsertTableSizeSnapshots 批量写入快照（当日重复采集幂等覆盖）。
//
// ON DUPLICATE KEY UPDATE 命中 uk_inst_schema_table_date（同实例同库同表同日）
// 时更新数据列，created_at 保留首次写入时间。分批执行（单批 maxUpsertBatch 行）。
func UpsertTableSizeSnapshots(rows []*models.TableSizeSnapshot) error {
	if len(rows) == 0 {
		return nil
	}
	const insertPrefix = `INSERT INTO database_tables_size_daily
		(instance_id, table_schema, table_name, data_bytes, table_rows, snapshot_date)
		VALUES `
	const upsertSuffix = ` ON DUPLICATE KEY UPDATE
		data_bytes = VALUES(data_bytes),
		table_rows = VALUES(table_rows)`

	for start := 0; start < len(rows); start += maxUpsertBatch {
		end := start + maxUpsertBatch
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]

		sqlStr := insertPrefix
		args := make([]interface{}, 0, len(batch)*6)
		for i, r := range batch {
			if i > 0 {
				sqlStr += ","
			}
			sqlStr += "(?,?,?,?,?,?)"
			args = append(args, r.InstanceID, r.TableSchema, r.TableName, r.DataBytes, r.TableRows, r.SnapshotDate)
		}
		sqlStr += upsertSuffix

		if _, err := db.Exec(sqlStr, args...); err != nil {
			return fmt.Errorf("写入快照失败(批次 %d-%d): %w", start, end, err)
		}
	}
	return nil
}

// DeleteExpiredTableSizeSnapshots 删除 snapshot_date 早于 before 的过期快照，
// 返回删除行数。采集轮顺带调用，保留期由 config.tables_size.retention_days 控制。
func DeleteExpiredTableSizeSnapshots(before time.Time) (int64, error) {
	result, err := db.Exec(`DELETE FROM database_tables_size_daily WHERE snapshot_date < ?`, before)
	if err != nil {
		return 0, fmt.Errorf("清理过期快照失败: %w", err)
	}
	return result.RowsAffected()
}

// ---------- 聚合查询 ----------

// GetLatestSnapshotDate 查询集群最近一个有快照的日期。
// 第二个返回值 false 表示该集群尚无任何快照。
func GetLatestSnapshotDate(servicegroupID int64) (time.Time, bool, error) {
	var latest sql.NullTime
	sqlStr := `SELECT MAX(t.snapshot_date)
		FROM database_tables_size_daily t
		JOIN database_instance di ON t.instance_id = di.id
		WHERE di.servicegroup_id = ?`
	if err := db.Get(&latest, sqlStr, servicegroupID); err != nil {
		return time.Time{}, false, fmt.Errorf("查询最近快照日期失败: %w", err)
	}
	if !latest.Valid {
		return time.Time{}, false, nil
	}
	return latest.Time, true, nil
}

// GetSchemaSizeCurrent 集群当前量按库聚合（指定快照日）。
//
// 去重口径：主从架构下同一张表在每个实例上各有一条快照，内层子查询按
// (table_schema, table_name) 取 max(data_bytes)/max(table_rows) 消除主从重复
// 计数（不依赖 role 数据正确性），外层再按库求和并统计表数。
func GetSchemaSizeCurrent(servicegroupID int64, date time.Time) ([]*models.SchemaSizeCurrent, error) {
	rows := make([]*models.SchemaSizeCurrent, 0, 16)
	sqlStr := `SELECT t.table_schema AS ` + "`schema`" + `,
		SUM(t.data_bytes) AS total_bytes,
		SUM(t.table_rows) AS total_rows,
		COUNT(*) AS table_count
		FROM (
			SELECT t.table_schema, t.table_name,
				MAX(t.data_bytes) AS data_bytes,
				MAX(t.table_rows) AS table_rows
			FROM database_tables_size_daily t
			JOIN database_instance di ON t.instance_id = di.id
			WHERE di.servicegroup_id = ? AND t.snapshot_date = ?
			GROUP BY t.table_schema, t.table_name
		) t
		GROUP BY t.table_schema
		ORDER BY total_bytes DESC`
	if err := db.Select(&rows, sqlStr, servicegroupID, date); err != nil {
		return nil, fmt.Errorf("查询当前量聚合失败: %w", err)
	}
	return rows, nil
}

// GetDaySizeTrend 集群按天趋势（[fromDate, 最新] 内逐日总字节，去重口径同上）。
func GetDaySizeTrend(servicegroupID int64, fromDate time.Time) ([]*models.DaySizePoint, error) {
	rows := make([]*models.DaySizePoint, 0, 32)
	sqlStr := `SELECT DATE_FORMAT(t.snapshot_date, '%Y-%m-%d') AS ` + "`date`" + `,
		SUM(t.data_bytes) AS total_bytes
		FROM (
			SELECT t.snapshot_date, t.table_schema, t.table_name,
				MAX(t.data_bytes) AS data_bytes
			FROM database_tables_size_daily t
			JOIN database_instance di ON t.instance_id = di.id
			WHERE di.servicegroup_id = ? AND t.snapshot_date >= ?
			GROUP BY t.snapshot_date, t.table_schema, t.table_name
		) t
		GROUP BY t.snapshot_date
		ORDER BY t.snapshot_date`
	if err := db.Select(&rows, sqlStr, servicegroupID, fromDate); err != nil {
		return nil, fmt.Errorf("查询每日趋势失败: %w", err)
	}
	return rows, nil
}

// GetSchemaDaySizeTrend 集群按天按库拆分趋势（series）。
func GetSchemaDaySizeTrend(servicegroupID int64, fromDate time.Time) ([]*models.SchemaDaySizePoint, error) {
	rows := make([]*models.SchemaDaySizePoint, 0, 64)
	sqlStr := `SELECT DATE_FORMAT(t.snapshot_date, '%Y-%m-%d') AS ` + "`date`" + `,
		t.table_schema AS ` + "`schema`" + `,
		SUM(t.data_bytes) AS total_bytes
		FROM (
			SELECT t.snapshot_date, t.table_schema, t.table_name,
				MAX(t.data_bytes) AS data_bytes
			FROM database_tables_size_daily t
			JOIN database_instance di ON t.instance_id = di.id
			WHERE di.servicegroup_id = ? AND t.snapshot_date >= ?
			GROUP BY t.snapshot_date, t.table_schema, t.table_name
		) t
		GROUP BY t.snapshot_date, t.table_schema
		ORDER BY t.snapshot_date, t.table_schema`
	if err := db.Select(&rows, sqlStr, servicegroupID, fromDate); err != nil {
		return nil, fmt.Errorf("查询按库趋势失败: %w", err)
	}
	return rows, nil
}
