package mysql

// 备份配置/记录工具矩阵列扩展 DAO 测试（阶段 F1）。
//
// 测试策略与 tables_size_test.go 一致，采用"门控真库"模式：
//   - 连接本地 MySQL（DSN 取 GORDS_TEST_MYSQL_DSN，缺省 root:123123@127.0.0.1:3306），
//     在独立临时库 go_rds_backup_test 中跑 AutoMigrate + EnsureBackupToolColumns、
//     建表/灌数/断言，用后整库删除，不触碰真实业务库数据；
//   - MySQL 不可达时自动 t.Skip（CI 无 MySQL 环境不失败）。
// 工具矩阵校验（ValidateBackupMethodTool/NormalizeBackupMethodTool）为纯函数，
// 一并在本文件离线覆盖。

import (
	"os"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"

	"github.com/keepsty/go_rds/internal/cluster/models"
)

const backupTestDBName = "go_rds_backup_test"

// setupBackupTestDB 连接本地 MySQL，创建独立临时库并接管包级 db 句柄。
// 复用 tables_size_test.go 的门控模式：MySQL 不可达时 Skip；
// Cleanup 顺序（LIFO）还原 db → 关连接 → 删临时库。
func setupBackupTestDB(t *testing.T) {
	t.Helper()
	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		dsn = "root:123123@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=True&loc=Local"
	}
	root, err := sqlx.Connect("mysql", dsn)
	if err != nil {
		t.Skipf("本地 MySQL 不可用，跳过备份 DAO 测试: %v", err)
	}

	origDB := db
	if _, err := root.Exec("DROP DATABASE IF EXISTS " + backupTestDBName); err != nil {
		root.Close()
		t.Fatalf("清理临时库失败: %v", err)
	}
	if _, err := root.Exec("CREATE DATABASE " + backupTestDBName + " CHARACTER SET utf8mb4"); err != nil {
		root.Close()
		t.Fatalf("创建临时库失败: %v", err)
	}
	testDB, err := sqlx.Connect("mysql", rootBackupTestDSN(dsn))
	if err != nil {
		_, _ = root.Exec("DROP DATABASE " + backupTestDBName)
		root.Close()
		t.Fatalf("连接临时库失败: %v", err)
	}

	db = testDB
	// 重置懒建列标记：包级标记跨测试残留会导致新临时库跳过列扩展
	backupToolColumnsEnsured = false
	if err := AutoMigrate(); err != nil {
		t.Fatalf("临时库建表失败: %v", err)
	}
	t.Cleanup(func() {
		db = origDB
		_ = testDB.Close()
		_, _ = root.Exec("DROP DATABASE " + backupTestDBName)
		_ = root.Close()
	})
}

// rootBackupTestDSN 将 DSN 指向备份测试临时库（user:pass@tcp(host:port)/[db][?params]）
func rootBackupTestDSN(dsn string) string {
	base := dsn
	params := ""
	if i := strings.Index(dsn, "?"); i >= 0 {
		base, params = dsn[:i], dsn[i+1:]
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + backupTestDBName + "?" + params
}

func TestEnsureBackupToolColumns_Idempotent(t *testing.T) {
	setupBackupTestDB(t)

	// 首次执行：AutoMigrate 建表（无新列）后补列
	if err := EnsureBackupToolColumns(); err != nil {
		t.Fatalf("首次列扩展失败: %v", err)
	}
	assertBackupToolColumnsExist(t)

	// 重复执行幂等
	if err := EnsureBackupToolColumns(); err != nil {
		t.Fatalf("重复列扩展失败: %v", err)
	}
	assertBackupToolColumnsExist(t)

	// 懒加载入口重复调用
	if err := ensureBackupToolColumns(); err != nil {
		t.Fatalf("懒加载列扩展失败: %v", err)
	}
}

func TestBackupConfigToolColumnsRoundTrip(t *testing.T) {
	setupBackupTestDB(t)
	if err := EnsureBackupToolColumns(); err != nil {
		t.Fatalf("列扩展失败: %v", err)
	}

	in := &models.BackupConfig{
		Name:          "mysql-nightly",
		DbType:        "mysql",
		InstanceID:    "1",
		BackupType:    "full",
		ScheduleCron:  "0 2 * * *",
		RetentionDays: 7,
		StoragePath:   "/backup/archive",
		Method:        "physical",
		Tool:          "xtrabackup",
		BackupDir:     "/data/backup",
		Remark:        "F1 往返",
	}
	id, err := CreateBackupConfig(in)
	if err != nil {
		t.Fatalf("创建备份配置失败: %v", err)
	}

	out, err := GetBackupConfigByID(id)
	if err != nil {
		t.Fatalf("查询备份配置失败: %v", err)
	}
	if out.Method != "physical" || out.Tool != "xtrabackup" || out.BackupDir != "/data/backup" {
		t.Fatalf("新列往返不符: method=%s tool=%s backup_dir=%s", out.Method, out.Tool, out.BackupDir)
	}

	// 更新路径同样覆盖新列
	in.Method = "logical"
	in.Tool = "mysqldump"
	in.BackupDir = "/data/backup2"
	if err := UpdateBackupConfig(id, in); err != nil {
		t.Fatalf("更新备份配置失败: %v", err)
	}
	out, err = GetBackupConfigByID(id)
	if err != nil {
		t.Fatalf("查询更新结果失败: %v", err)
	}
	if out.Method != "logical" || out.Tool != "mysqldump" || out.BackupDir != "/data/backup2" {
		t.Fatalf("更新后新列不符: method=%s tool=%s backup_dir=%s", out.Method, out.Tool, out.BackupDir)
	}

	// List 路径含新列
	list, err := GetBackupConfigs("mysql")
	if err != nil || len(list) != 1 {
		t.Fatalf("列表查询失败: n=%d err=%v", len(list), err)
	}
	if list[0].Tool != "mysqldump" {
		t.Fatalf("列表新列不符: tool=%s", list[0].Tool)
	}
}

func TestBackupRecordToolColumnsRoundTrip(t *testing.T) {
	setupBackupTestDB(t)
	if err := EnsureBackupToolColumns(); err != nil {
		t.Fatalf("列扩展失败: %v", err)
	}

	id, err := CreateBackupRecord(&models.BackupRecord{
		TaskID:     1,
		Tool:       "mysqldump",
		BackupPath: "/data/backup/app_20261220.sql",
		SizeBytes:  12345,
	})
	if err != nil {
		t.Fatalf("创建备份记录失败: %v", err)
	}

	list, err := GetBackupRecords(1)
	if err != nil || len(list) != 1 {
		t.Fatalf("查询备份记录失败: n=%d err=%v", len(list), err)
	}
	rec := list[0]
	if rec.ID != id || rec.Tool != "mysqldump" || rec.BackupPath != "/data/backup/app_20261220.sql" || rec.SizeBytes != 12345 {
		t.Fatalf("记录新列往返不符: tool=%s backup_path=%s size_bytes=%d", rec.Tool, rec.BackupPath, rec.SizeBytes)
	}

	// 终态回填
	if err := FinishBackupRecord(id, "success", "dump ok", "/data/backup/app_20261220.sql", 54321); err != nil {
		t.Fatalf("回填终态失败: %v", err)
	}
	recs, err := GetBackupRecords(1)
	if err != nil || len(recs) != 1 {
		t.Fatalf("查询终态记录失败: %v", err)
	}
	if recs[0].Status != "success" || recs[0].SizeBytes != 54321 || recs[0].FinishedAt == nil {
		t.Fatalf("终态回填不符: status=%s size=%d finished=%v", recs[0].Status, recs[0].SizeBytes, recs[0].FinishedAt)
	}
}

// ---------- 工具矩阵校验（纯函数，离线） ----------

func TestValidateBackupMethodToolMatrix(t *testing.T) {
	cases := []struct {
		name   string
		dbType string
		method string
		tool   string
		ok     bool
	}{
		{"mysql+logical+mysqldump", "mysql", "logical", "mysqldump", true},
		{"mysql+physical+xtrabackup", "mysql", "physical", "xtrabackup", true},
		{"mysql+physical+mysqldump 不匹配", "mysql", "physical", "mysqldump", false},
		{"mysql+logical+xtrabackup 不匹配", "mysql", "logical", "xtrabackup", false},
		{"tidb+physical+br", "tidb", "physical", "br", true},
		{"tidb+logical+dumpling", "tidb", "logical", "dumpling", true},
		// mysqldump 对 TiDB 兼容性存疑，矩阵中禁用
		{"tidb+logical+mysqldump 禁用", "tidb", "logical", "mysqldump", false},
		{"tidb+physical+dumpling 不匹配", "tidb", "physical", "dumpling", false},
		{"redis+physical+bgsave", "redis", "physical", "bgsave", true},
		{"redis+logical 无逻辑备份", "redis", "logical", "bgsave", false},
		{"redis+logical+mysqldump", "redis", "logical", "mysqldump", false},
		{"doris 走原生 SQL 适配器", "doris", "logical", "dumpling", false},
		{"clickhouse 本期不做", "clickhouse", "physical", "bgsave", false},
		{"大小写混写", "MySQL", "Physical", "XtraBackup", true},
		{"method 为空", "mysql", "", "mysqldump", false},
		{"tool 为空", "mysql", "logical", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := models.ValidateBackupMethodTool(c.dbType, c.method, c.tool)
			if c.ok && err != nil {
				t.Fatalf("应通过校验, got err=%v", err)
			}
			if !c.ok && err == nil {
				t.Fatalf("应拒绝, 但校验通过")
			}
		})
	}
}

func TestNormalizeBackupMethodTool(t *testing.T) {
	cases := []struct {
		name           string
		dbType, method string
		tool           string
		wantMethod     string
		wantTool       string
		wantErr        bool
	}{
		{"mysql 全空补默认", "mysql", "", "", "logical", "mysqldump", false},
		{"mysql 只补 tool", "mysql", "physical", "", "physical", "xtrabackup", false},
		{"tidb 全空补默认", "tidb", "", "", "logical", "dumpling", false},
		{"tidb physical 补 br", "tidb", "physical", "", "physical", "br", false},
		{"redis 全空补 physical+bgsave", "redis", "", "", "physical", "bgsave", false},
		{"redis logical 无默认工具报错", "redis", "logical", "", "logical", "", true},
		{"mysql 显式错误组合报错", "mysql", "physical", "br", "physical", "br", true},
		{"tidb 显式 mysqldump 报错", "tidb", "logical", "mysqldump", "logical", "mysqldump", true},
		{"doris 空值放行", "doris", "", "", "", "", false},
		{"doris 显式 method 报错", "doris", "logical", "", "logical", "", true},
		{"clickhouse 空值放行", "clickhouse", "", "", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, tl, err := models.NormalizeBackupMethodTool(c.dbType, c.method, c.tool)
			if (err != nil) != c.wantErr {
				t.Fatalf("wantErr=%v, got err=%v", c.wantErr, err)
			}
			if err == nil && (m != c.wantMethod || tl != c.wantTool) {
				t.Fatalf("规范化结果不符: got (%s,%s), want (%s,%s)", m, tl, c.wantMethod, c.wantTool)
			}
		})
	}
}

// assertBackupToolColumnsExist 断言六条新列全部存在
func assertBackupToolColumnsExist(t *testing.T) {
	t.Helper()
	for _, c := range backupToolColumnDDLs {
		var n int64
		if err := db.Get(&n,
			`SELECT COUNT(*) FROM information_schema.COLUMNS
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
			c.table, c.column); err != nil || n != 1 {
			t.Fatalf("列 %s.%s 应存在: n=%d err=%v", c.table, c.column, n, err)
		}
	}
}
