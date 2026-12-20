package mysql

// 库表数据量快照 DAO 测试。
//
// 测试策略说明：快照链路 SQL 使用 MySQL 方言（ON DUPLICATE KEY UPDATE、
// UNIQUE KEY DDL、DATE_FORMAT、反引号别名），SQLite 内存库无法等价执行，
// 为不在生产代码引入方言开关，本文件采用"门控真库"模式：
//   - 连接本地 MySQL（DSN 取 GORDS_TEST_MYSQL_DSN，缺省 root:123123@127.0.0.1:3306），
//     在独立临时库 go_rds_tables_size_test 中建表/灌数/断言，用后整库删除，
//     不触碰真实业务库数据；
//   - MySQL 不可达时自动 t.Skip（CI 无 MySQL 环境不失败）。
// 编排层（锁互斥/失败跳过/清理）的离线逻辑由 services/tables_size_test.go
// 的 seam 注入单测覆盖，不依赖数据库。

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/keepsty/go_rds/internal/cluster/models"
)

const tablesSizeTestDBName = "go_rds_tables_size_test"

// splitDSNForTest 拆分 DSN 的库路径与查询参数（user:pass@tcp(host:port)/[db][?params]）。
func splitDSNForTest(dsn string) (base, params string) {
	if i := strings.Index(dsn, "?"); i >= 0 {
		return dsn[:i], dsn[i+1:]
	}
	return dsn, ""
}

// setupTablesSizeTestDB 连接本地 MySQL，创建独立临时库并接管包级 db 句柄。
// MySQL 不可达时 Skip。Cleanup 顺序（LIFO）：还原 db → 关连接 → 删临时库。
func setupTablesSizeTestDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		dsn = "root:123123@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=True&loc=Local"
	}
	// 拆出查询参数：临时库 DSN = base + 库名 + 同参数（DATE 列扫描依赖 parseTime）
	base, params := splitDSNForTest(dsn)
	root, err := sqlx.Connect("mysql", base+"?"+params)
	if err != nil {
		t.Skipf("本地 MySQL 不可用，跳过快照 DAO 测试: %v", err)
	}
	origDB := db
	if _, err := root.Exec("DROP DATABASE IF EXISTS " + tablesSizeTestDBName); err != nil {
		root.Close()
		t.Fatalf("清理临时库失败: %v", err)
	}
	if _, err := root.Exec(fmt.Sprintf("CREATE DATABASE %s CHARACTER SET utf8mb4", tablesSizeTestDBName)); err != nil {
		root.Close()
		t.Fatalf("创建临时库失败: %v", err)
	}
	testDB, err := sqlx.Connect("mysql", base+tablesSizeTestDBName+"?"+params)
	if err != nil {
		_, _ = root.Exec("DROP DATABASE " + tablesSizeTestDBName)
		root.Close()
		t.Fatalf("连接临时库失败: %v", err)
	}
	db = testDB
	// 重置懒建表标记：包级标记跨测试残留会导致新临时库跳过建表
	tablesSizeTableLoaded = false
	if err := AutoMigrate(); err != nil {
		t.Fatalf("临时库建表失败: %v", err)
	}
	t.Cleanup(func() {
		db = origDB
		_ = testDB.Close()
		_, _ = root.Exec("DROP DATABASE " + tablesSizeTestDBName)
		_ = root.Close()
	})
}

func mustSnapshotDate(t *testing.T, offsetDays int) time.Time {
	t.Helper()
	now := time.Now()
	d := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return d.AddDate(0, 0, offsetDays)
}

func countSnapshots(t *testing.T, where string, args ...interface{}) int64 {
	t.Helper()
	var n int64
	if err := db.Get(&n, "select count(1) from database_tables_size_daily"+where, args...); err != nil {
		t.Fatalf("统计快照行失败: %v", err)
	}
	return n
}

func TestEnsureTablesSizeTable(t *testing.T) {
	setupTablesSizeTestDB(t)
	// 重复调用幂等（IF NOT EXISTS）
	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("首次建表失败: %v", err)
	}
	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("重复建表失败: %v", err)
	}
	var n int64
	if err := db.Get(&n, "select count(1) from information_schema.tables where table_schema=? and table_name='database_tables_size_daily'", tablesSizeTestDBName); err != nil || n != 1 {
		t.Fatalf("快照表应存在: n=%d err=%v", n, err)
	}
}

func TestUpsertTableSizeSnapshots_Idempotent(t *testing.T) {
	setupTablesSizeTestDB(t)
	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	day := mustSnapshotDate(t, 0)

	// 首轮写入
	first := []*snapshotRow{
		{inst: 1, schema: "app", table: "t1", bytes: 100, rows: 10},
		{inst: 1, schema: "app", table: "t2", bytes: 50, rows: 5},
	}
	if err := UpsertTableSizeSnapshots(buildSnapshotRows(first, day)); err != nil {
		t.Fatalf("首轮写入失败: %v", err)
	}
	if n := countSnapshots(t, ""); n != 2 {
		t.Fatalf("首轮应有 2 行快照, got %d", n)
	}

	// 当日重复采集：同键覆盖 + 新增一行
	second := []*snapshotRow{
		{inst: 1, schema: "app", table: "t1", bytes: 200, rows: 20},
		{inst: 1, schema: "app", table: "t2", bytes: 50, rows: 5},
		{inst: 1, schema: "other", table: "t1", bytes: 30, rows: 3},
	}
	if err := UpsertTableSizeSnapshots(buildSnapshotRows(second, day)); err != nil {
		t.Fatalf("重复写入失败: %v", err)
	}
	if n := countSnapshots(t, ""); n != 3 {
		t.Fatalf("UPSERT 后应共 3 行（幂等不重复）, got %d", n)
	}
	var bytes, rows int64
	if err := db.Get(&bytes, "select data_bytes from database_tables_size_daily where instance_id=1 and table_schema='app' and table_name='t1'"); err != nil {
		t.Fatalf("查询覆盖结果失败: %v", err)
	}
	if err := db.Get(&rows, "select table_rows from database_tables_size_daily where instance_id=1 and table_schema='app' and table_name='t1'"); err != nil {
		t.Fatalf("查询覆盖结果失败: %v", err)
	}
	if bytes != 200 || rows != 20 {
		t.Fatalf("同键数据列应被覆盖: bytes=%d rows=%d, want 200/20", bytes, rows)
	}

	// 空批次安全
	if err := UpsertTableSizeSnapshots(nil); err != nil {
		t.Fatalf("空批次不应报错: %v", err)
	}
}

func TestDeleteExpiredTableSizeSnapshots(t *testing.T) {
	setupTablesSizeTestDB(t)
	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	old := mustSnapshotDate(t, -120)
	today := mustSnapshotDate(t, 0)
	rows := buildSnapshotRows([]*snapshotRow{
		{inst: 1, schema: "app", table: "t_old", bytes: 1, rows: 1},
		{inst: 1, schema: "app", table: "t_now", bytes: 2, rows: 2},
	}, today)
	// 老数据行单独指定过期日期
	rows[0].SnapshotDate = old
	if err := UpsertTableSizeSnapshots(rows); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	before := mustSnapshotDate(t, -90)
	deleted, err := DeleteExpiredTableSizeSnapshots(before)
	if err != nil {
		t.Fatalf("清理过期快照失败: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("应删除 1 行过期快照, got %d", deleted)
	}
	if n := countSnapshots(t, " where table_name='t_old'"); n != 0 {
		t.Fatalf("过期快照应被删除, got %d", n)
	}
	if n := countSnapshots(t, " where table_name='t_now'"); n != 1 {
		t.Fatalf("当日快照应保留, got %d", n)
	}
}

// seedAggFixture 灌聚合测试夹具：
// sg=100: inst1（主，app.t1/app.t2）+ inst2（从，app.t1 更大值/app.t3）
// sg=200: inst3（other.t1，隔离组）
func seedAggFixture(t *testing.T, day time.Time) {
	t.Helper()
	dbs := []string{
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (1, 1, 100, 3306, 1, 1)",
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (2, 1, 100, 3306, 1, 0)",
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (3, 1, 200, 3306, 1, 1)",
	}
	for _, q := range dbs {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("灌实例夹具失败: %v", err)
		}
	}
	rows := buildSnapshotRows([]*snapshotRow{
		{inst: 1, schema: "app", table: "t1", bytes: 100, rows: 10},
		{inst: 1, schema: "app", table: "t2", bytes: 50, rows: 5},
		{inst: 2, schema: "app", table: "t1", bytes: 120, rows: 12},
		{inst: 2, schema: "app", table: "t3", bytes: 30, rows: 3},
		{inst: 3, schema: "other", table: "t1", bytes: 999, rows: 99},
	}, day)
	if err := UpsertTableSizeSnapshots(rows); err != nil {
		t.Fatalf("灌快照夹具失败: %v", err)
	}
}

func TestAggregationQueries(t *testing.T) {
	setupTablesSizeTestDB(t)
	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	day := mustSnapshotDate(t, 0)
	seedAggFixture(t, day)

	// 最近快照日
	latest, ok, err := GetLatestSnapshotDate(100)
	if err != nil || !ok {
		t.Fatalf("应查询到最近快照日: ok=%v err=%v", ok, err)
	}
	if latest.Format("2006-01-02") != day.Format("2006-01-02") {
		t.Fatalf("最近快照日不符: got %s want %s", latest.Format("2006-01-02"), day.Format("2006-01-02"))
	}
	if _, ok, _ := GetLatestSnapshotDate(999); ok {
		t.Fatalf("无快照集群应返回 ok=false")
	}

	// 当前量按库聚合：主从去重（t1 取 max=120）
	current, err := GetSchemaSizeCurrent(100, latest)
	if err != nil {
		t.Fatalf("聚合查询失败: %v", err)
	}
	if len(current) != 1 || current[0].Schema != "app" {
		t.Fatalf("sg=100 应只聚合出 app 库, got %+v", current)
	}
	if current[0].TotalBytes != 200 { // 120 + 50 + 30
		t.Fatalf("去重后总字节应为 200, got %d", current[0].TotalBytes)
	}
	if current[0].TotalRows != 20 { // 12 + 5 + 3
		t.Fatalf("去重后总行数应为 20, got %d", current[0].TotalRows)
	}
	if current[0].TableCount != 3 {
		t.Fatalf("表数应为 3, got %d", current[0].TableCount)
	}

	// 集群隔离：sg=200 不受 sg=100 数据影响
	current200, err := GetSchemaSizeCurrent(200, latest)
	if err != nil || len(current200) != 1 || current200[0].Schema != "other" || current200[0].TotalBytes != 999 {
		t.Fatalf("sg=200 聚合结果不符: err=%v %+v", err, current200)
	}

	// 按天趋势与按库拆分
	trend, err := GetDaySizeTrend(100, day.AddDate(0, 0, -6))
	if err != nil || len(trend) != 1 || trend[0].Date != day.Format("2006-01-02") || trend[0].TotalBytes != 200 {
		t.Fatalf("每日趋势不符: err=%v %+v", err, trend)
	}
	series, err := GetSchemaDaySizeTrend(100, day.AddDate(0, 0, -6))
	if err != nil || len(series) != 1 || series[0].Schema != "app" || series[0].TotalBytes != 200 {
		t.Fatalf("按库趋势不符: err=%v %+v", err, series)
	}
}

func TestGetInstancesForTablesSize(t *testing.T) {
	setupTablesSizeTestDB(t)
	hosts := []string{
		"insert into hosts (id, name, ip) values (1, 'mysql-01', '127.0.0.1')",
		"insert into hosts (id, name, ip) values (2, 'mysql-02', '127.0.0.2')",
	}
	for _, q := range hosts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("灌主机夹具失败: %v", err)
		}
	}
	instances := []string{
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (1, 1, 100, 3306, 1, 1)",
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (2, 1, 100, 3307, 0, 0)", // offline 不采集
		"insert into database_instance (id, host_id, servicegroup_id, port, status, role) values (3, 2, 200, 3306, 1, 0)",
	}
	for _, q := range instances {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("灌实例夹具失败: %v", err)
		}
	}

	rows, err := GetInstancesForTablesSize()
	if err != nil {
		t.Fatalf("查询待采集实例失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应返回 2 个 status=1 实例, got %d: %+v", len(rows), rows)
	}
	ids := map[int64]bool{}
	for _, r := range rows {
		ids[r.ID] = true
		if r.Hostname == "" || r.IP == "" {
			t.Fatalf("实例 %d 主机信息不应为空: %+v", r.ID, r)
		}
	}
	if !ids[1] || !ids[3] {
		t.Fatalf("应包含实例 1/3, got %+v", ids)
	}
}

// ---------- 真实业务库端到端验证（显式门控，不默认执行） ----------

// TestTablesSizeRealDatabase 端到端验证：直连真实 go_rds 平台库执行建表 +
// 实例清单 + 平台凭据查询（只读），并校验聚合 SQL 在真实数据上可用。
// 快照写入由 /tmp 下的采集 harness 走完整生产入口验证（避免单测并发写真实库）。
// 门控：GORDS_TABLESSIZE_REAL=1 时执行，否则跳过。
func TestTablesSizeRealDatabase(t *testing.T) {
	if os.Getenv("GORDS_TABLESSIZE_REAL") != "1" {
		t.Skip("需要 GORDS_TABLESSIZE_REAL=1 才对真实业务库执行")
	}
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		dsn = "root:123123@tcp(127.0.0.1:3306)/go_rds?charset=utf8mb4&parseTime=True&loc=Local"
	}
	origDB := db
	realDB, err := sqlx.Connect("mysql", dsn)
	if err != nil {
		t.Fatalf("连接真实库失败: %v", err)
	}
	db = realDB
	t.Cleanup(func() { db = origDB; _ = realDB.Close() })

	if err := EnsureTablesSizeTable(); err != nil {
		t.Fatalf("真实库建表失败: %v", err)
	}
	instances, err := GetInstancesForTablesSize()
	if err != nil {
		t.Fatalf("真实库实例清单查询失败: %v", err)
	}
	hosts := make([]string, 0, len(instances)*2)
	for _, inst := range instances {
		for _, h := range []string{inst.Hostname, inst.IP} {
			if h != "" {
				hosts = append(hosts, h)
			}
		}
	}
	creds, err := GetInsightInstanceCredentialsByHostnames(hosts)
	if err != nil {
		t.Fatalf("真实库平台凭据查询失败: %v", err)
	}
	t.Logf("真实库实例 %d 个，平台凭据映射 %d 条", len(instances), len(creds))

	// 聚合 SQL 在真实数据上可执行（无快照时应返回空集而非报错）
	_, ok, err := GetLatestSnapshotDate(1)
	if err != nil {
		t.Fatalf("真实库聚合查询失败: %v", err)
	}
	if ok {
		current, err := GetSchemaSizeCurrent(1, mustSnapshotDate(t, 0))
		if err != nil {
			t.Fatalf("真实库当前量聚合失败: %v", err)
		}
		t.Logf("sg=1 当前量聚合: %+v", current)
	}
}

// ---------- 测试夹具辅助 ----------

type snapshotRow struct {
	inst   int64
	schema string
	table  string
	bytes  int64
	rows   int64
}

func buildSnapshotRows(in []*snapshotRow, day time.Time) []*models.TableSizeSnapshot {
	rows := make([]*models.TableSizeSnapshot, 0, len(in))
	for _, r := range in {
		rows = append(rows, &models.TableSizeSnapshot{
			InstanceID:   r.inst,
			TableSchema:  r.schema,
			TableName:    r.table,
			DataBytes:    r.bytes,
			TableRows:    r.rows,
			SnapshotDate: day,
		})
	}
	return rows
}
