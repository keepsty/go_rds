package services

// 恢复工单创建服务测试（阶段 F3，离线 sqlite 内存库，不依赖 MySQL）。
//
// 覆盖校验矩阵（plan.md 10.4 恢复安全）：
//   - 备份记录不存在 / 状态非 success / 工具非本期范围（物理备份/RDB）/ 缺产物路径；
//   - 目标实例与备份源 db_type 不匹配（跨类型恢复拒绝）/ 本期仅 MySQL 可恢复；
//   - 建单链路：工单记录（SQLType=RESTORE）+ 审批流复用 + 单条执行任务 +
//     操作日志（影响范围注明）。
//
// 注意：sqlite 不强制 ENUM 校验，SQLType='RESTORE' 写入不受列扩展迁移
//（docs/migrations/2026-12-20-restore-sqltype.sql）影响，与"迁移脚本 → 新
// 代码"的部署顺序要求不冲突。

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/forms"
	"github.com/keepsty/go_rds/internal/orders/models"
	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/sirupsen/logrus"
	gormSQLite "gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// blobBindDriver 绑定参数适配器：将 string 绑定参数统一转为 []byte。
// 原因：sqlite 无 ENUM，common/models.EnumType.Scan 仅接受 []byte
// （value.([]byte) 硬断言），string 绑定/TEXT 存储会在扫描时 panic。
// 配合"枚举列声明为 BLOB（无亲和性）+ CAST 默认值"，EnumType 值落库读回
// 均为 []byte；普通 string 目标列由 database/sql convertAssign 兼容 []byte。
// 仅用于本测试文件，不影响生产链路（生产走 MySQL，EnumType.Scan 收 []byte）。
type blobBindDriver struct{ inner driver.Driver }

func (d blobBindDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return blobBindConn{inner: conn}, nil
}

func toBlobNamed(args []driver.NamedValue) []driver.NamedValue {
	for i := range args {
		if s, ok := args[i].Value.(string); ok {
			args[i].Value = []byte(s)
		}
	}
	return args
}

func toBlobLegacy(args []driver.Value) []driver.Value {
	for i := range args {
		if s, ok := args[i].(string); ok {
			args[i] = []byte(s)
		}
	}
	return args
}

type blobBindConn struct{ inner driver.Conn }

func (c blobBindConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return blobBindStmt{inner: stmt}, nil
}

func (c blobBindConn) Close() error              { return c.inner.Close() }
func (c blobBindConn) Begin() (driver.Tx, error) { return c.inner.Begin() }

type blobBindStmt struct{ inner driver.Stmt }

func (s blobBindStmt) Close() error  { return s.inner.Close() }
func (s blobBindStmt) NumInput() int { return s.inner.NumInput() }
func (s blobBindStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.inner.Exec(toBlobLegacy(args))
}
func (s blobBindStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.inner.Query(toBlobLegacy(args))
}

const restoreTestDriverName = "gorods_restore_test_blobbind"

var restoreDriverOnce sync.Once

func registerRestoreTestDriver() {
	restoreDriverOnce.Do(func() {
		sql.Register(restoreTestDriverName, blobBindDriver{inner: &sqlite3.SQLiteDriver{}})
	})
}

var (
	restoreTestDBMu   sync.Mutex
	restoreTestHandle *gorm.DB
	// restoreGlobalsOnce 仅首次注入 global（notifier 异步 goroutine 会读取
	// global.App.DB，重复换指针与 goroutine 构成 data race，故只设一次）
	restoreGlobalsOnce sync.Once
)

const testTargetInstanceUUID = "11111111-2222-3333-4444-555555555555"

func setupRestoreTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	restoreTestDBMu.Lock()
	t.Cleanup(restoreTestDBMu.Unlock)

	if restoreTestHandle != nil {
		// 复用同一 gorm.DB（同一共享内存库），仅清表；不再换 global 指针
		for _, table := range restoreTestTables {
			if err := restoreTestHandle.Exec("DELETE FROM " + table).Error; err != nil {
				t.Fatalf("clean table %s failed: %v", table, err)
			}
		}
		return restoreTestHandle
	}

	registerRestoreTestDriver()
	// 枚举类列一律 BLOB（无亲和性）：string 绑定参数已被 blobBindDriver 转
	// []byte，读回 []byte 供 EnumType/JSON/UUID 扫描；DEFAULT 用 CAST 保持
	// blob 字面量（DEFAULT 'PENDING' 会以 TEXT 落库，读回 string 触发 Scan panic）。
	// DATETIME 列保持 DATETIME 声明（mattn 按声明类型解析为 time.Time）。
	db, err := gorm.Open(gormSQLite.Dialector{
		DriverName: restoreTestDriverName,
		DSN:        "file:restore_order_test?mode=memory&cache=shared",
	}, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	// 全部按最小投影建表（不用 AutoMigrate：gorm tag 的 ENUM/default 'MySQL'
	// 等字面量在 sqlite 方言下生成非法 DDL）。列名与 gorm 字段 snake_case 对应。
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_order_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			title BLOB, order_id BLOB, hook_order_id BLOB,
			remark BLOB, is_restrict_access INTEGER DEFAULT 0,
			db_type BLOB, sql_type BLOB,
			environment BLOB, applicant BLOB,
			organization BLOB, claimer BLOB,
			claim_users BLOB, executor BLOB,
			approver BLOB, reviewer BLOB, cc BLOB,
			instance_id BLOB, "schema" BLOB,
			stage INTEGER DEFAULT 1,
			progress BLOB DEFAULT (CAST('PENDING' AS BLOB)),
			fix_version BLOB, content BLOB,
			export_file_format BLOB DEFAULT (CAST('XLSX' AS BLOB))
		)`).Error; err != nil {
		t.Fatalf("create insight_order_records failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_order_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			order_id BLOB, task_id BLOB,
			db_type BLOB, sql_type BLOB,
			executor BLOB, sql BLOB,
			progress BLOB DEFAULT (CAST('PENDING' AS BLOB)), result BLOB
		)`).Error; err != nil {
		t.Fatalf("create insight_order_tasks failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_order_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			username BLOB, order_id BLOB, msg BLOB
		)`).Error; err != nil {
		t.Fatalf("create insight_order_logs failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_approval_flow (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			approval_id BLOB, name BLOB,
			claim_users BLOB, definition BLOB
		)`).Error; err != nil {
		t.Fatalf("create insight_approval_flow failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_approval_flow_users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			username BLOB, approval_id BLOB
		)`).Error; err != nil {
		t.Fatalf("create insight_approval_flow_users failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_approval_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at DATETIME, updated_at DATETIME,
			order_id BLOB, stage INTEGER DEFAULT 1,
			stage_name BLOB, approver BLOB,
			approval_type BLOB DEFAULT (CAST('AND' AS BLOB)),
			approval_status BLOB DEFAULT (CAST('PENDING' AS BLOB)),
			approval_at DATETIME, msg BLOB
		)`).Error; err != nil {
		t.Fatalf("create insight_approval_records failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS database_backup_record (
			id INTEGER PRIMARY KEY,
			task_id INTEGER,
			tool BLOB,
			backup_path BLOB,
			status BLOB,
			size_bytes INTEGER DEFAULT 0
		)`).Error; err != nil {
		t.Fatalf("create database_backup_record failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS database_backup_task (
			id INTEGER PRIMARY KEY,
			db_type BLOB,
			instance_id BLOB
		)`).Error; err != nil {
		t.Fatalf("create database_backup_task failed: %v", err)
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS insight_instances (
			id INTEGER PRIMARY KEY,
			instance_id BLOB,
			hostname BLOB,
			port INTEGER DEFAULT 3306,
			db_type BLOB,
			environment INTEGER DEFAULT 0
		)`).Error; err != nil {
		t.Fatalf("create insight_instances failed: %v", err)
	}

	restoreGlobalsOnce.Do(func() {
		global.App.DB = db
		if global.App.Log == nil {
			global.App.Log = logrus.New()
		}
	})
	restoreTestHandle = db
	return db
}

// restoreTestTables 建表清单（setup 与跨用例清空共用）
var restoreTestTables = []string{
	"insight_order_records", "insight_order_tasks", "insight_order_logs",
	"insight_approval_flow", "insight_approval_flow_users", "insight_approval_records",
	"database_backup_record", "database_backup_task", "insight_instances",
}

// seedRestoreSource 写入备份任务 + 备份记录（恢复源）
func seedRestoreSource(t *testing.T, db *gorm.DB, recordID, taskID int64, tool, status, path, dbType string) {
	t.Helper()
	if err := db.Exec(
		"INSERT INTO database_backup_task (id, db_type, instance_id) VALUES (?, ?, ?)",
		taskID, dbType, "99999999-8888-7777-6666-555555555555",
	).Error; err != nil {
		t.Fatalf("seed backup task failed: %v", err)
	}
	if err := db.Exec(
		"INSERT INTO database_backup_record (id, task_id, tool, backup_path, status, size_bytes) VALUES (?, ?, ?, ?, ?, ?)",
		recordID, taskID, tool, path, status, 1024,
	).Error; err != nil {
		t.Fatalf("seed backup record failed: %v", err)
	}
}

func seedTargetInstance(t *testing.T, db *gorm.DB, instanceID, dbType string) {
	t.Helper()
	if err := db.Exec(
		"INSERT INTO insight_instances (instance_id, hostname, port, db_type, environment) VALUES (?, ?, ?, ?, 0)",
		instanceID, "restore-target", 3306, dbType,
	).Error; err != nil {
		t.Fatalf("seed target instance failed: %v", err)
	}
}

func seedApprovalFlow(t *testing.T, db *gorm.DB, username string) {
	t.Helper()
	flowID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := db.Exec(
		`INSERT INTO insight_approval_flow (approval_id, name, definition, claim_users) VALUES (?, '恢复审批流', ?, ?)`,
		flowID,
		`[{"type":"AND","stage":1,"stage_name":"DBA审批","approvers":["dba1"]}]`,
		`["dba1"]`,
	).Error; err != nil {
		t.Fatalf("seed approval flow failed: %v", err)
	}
	if err := db.Exec(
		"INSERT INTO insight_approval_flow_users (username, approval_id) VALUES (?, ?)",
		username, flowID,
	).Error; err != nil {
		t.Fatalf("seed approval flow user failed: %v", err)
	}
}

func newRestoreService(form forms.CreateRestoreOrderForm) *CreateRestoreOrderService {
	return &CreateRestoreOrderService{
		CreateRestoreOrderForm: &form,
		Username:               "admin",
	}
}

// ---------- 恢复源校验矩阵（离线纯函数） ----------

func TestValidateRestoreSource(t *testing.T) {
	cases := []struct {
		name    string
		src     *base.RestoreSourceRecord
		wantErr string
	}{
		{"记录为nil", nil, "不存在"},
		{"状态running", &base.RestoreSourceRecord{ID: 1, Status: "running", Tool: "mysqldump", BackupPath: "/data/a.sql"}, "仅已成功"},
		{"状态failed", &base.RestoreSourceRecord{ID: 1, Status: "failed", Tool: "mysqldump", BackupPath: "/data/a.sql"}, "仅已成功"},
		{"物理备份xtrabackup", &base.RestoreSourceRecord{ID: 1, Status: "success", Tool: "xtrabackup", BackupPath: "/data/dir"}, "本期仅支持"},
		{"Redis bgsave", &base.RestoreSourceRecord{ID: 1, Status: "success", Tool: "bgsave", BackupPath: "/var/lib/redis/dump.rdb"}, "本期仅支持"},
		{"缺产物路径", &base.RestoreSourceRecord{ID: 1, Status: "success", Tool: "mysqldump", BackupPath: ""}, "缺少产物路径"},
	}
	for _, c := range cases {
		err := validateRestoreSource(c.src)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: 期望错误含 %q，实际 %v", c.name, c.wantErr, err)
		}
	}
	if err := validateRestoreSource(&base.RestoreSourceRecord{ID: 2, Status: "success", Tool: "mysqldump", BackupPath: "/data/a.sql"}); err != nil {
		t.Errorf("合法逻辑备份不应报错，实际 %v", err)
	}
}

// ---------- 目标实例校验矩阵（离线纯函数） ----------

func TestValidateRestoreTarget(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		target  string
		wantErr string
	}{
		{"跨类型MySQL恢复TiDB", "MySQL", "TiDB", "不一致"},
		{"跨类型TiDB恢复MySQL", "TiDB", "MySQL", "不一致"},
		{"跨类型恢复Redis", "MySQL", "Redis", "不一致"},
		{"TiDB同类型本期拒绝", "TiDB", "TiDB", "本期不支持"},
		{"Redis同类型本期拒绝", "Redis", "Redis", "本期不支持"},
		{"源为空", "", "MySQL", "为空"},
		{"目标为空", "MySQL", "", "为空"},
	}
	for _, c := range cases {
		err := validateRestoreTarget(c.source, c.target)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: 期望错误含 %q，实际 %v", c.name, c.wantErr, err)
		}
	}
	if err := validateRestoreTarget("MySQL", "MySQL"); err != nil {
		t.Errorf("MySQL→MySQL 不应报错，实际 %v", err)
	}
}

// ---------- 建单链路（sqlite） ----------

func TestCreateRestoreOrder_BackupRecordNotFound(t *testing.T) {
	setupRestoreTestDB(t)
	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复工单测试",
		BackupRecordID:   404,
		TargetInstanceID: testTargetInstanceUUID,
	})
	err := svc.Run()
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("备份记录不存在应拒绝，实际 %v", err)
	}
}

func TestCreateRestoreOrder_BackupNotSuccess(t *testing.T) {
	db := setupRestoreTestDB(t)
	seedRestoreSource(t, db, 10, 1, "mysqldump", "running", "/data/app.sql", "MySQL")
	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复工单测试",
		BackupRecordID:   10,
		TargetInstanceID: testTargetInstanceUUID,
	})
	err := svc.Run()
	if err == nil || !strings.Contains(err.Error(), "仅已成功") {
		t.Fatalf("非 success 备份应拒绝，实际 %v", err)
	}
}

func TestCreateRestoreOrder_TargetDbTypeMismatch(t *testing.T) {
	db := setupRestoreTestDB(t)
	seedRestoreSource(t, db, 11, 2, "mysqldump", "success", "/data/app.sql", "TiDB")
	seedTargetInstance(t, db, testTargetInstanceUUID, "MySQL")
	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复工单测试",
		BackupRecordID:   11,
		TargetInstanceID: testTargetInstanceUUID,
	})
	err := svc.Run()
	if err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("目标 db_type 不匹配应拒绝，实际 %v", err)
	}
}

func TestCreateRestoreOrder_TargetUnsupportedDbType(t *testing.T) {
	db := setupRestoreTestDB(t)
	seedRestoreSource(t, db, 12, 3, "mysqldump", "success", "/data/app.sql", "TiDB")
	seedTargetInstance(t, db, testTargetInstanceUUID, "TiDB")
	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复工单测试",
		BackupRecordID:   12,
		TargetInstanceID: testTargetInstanceUUID,
	})
	err := svc.Run()
	if err == nil || !strings.Contains(err.Error(), "本期不支持") {
		t.Fatalf("TiDB 恢复应拒绝（本期范围裁定），实际 %v", err)
	}
}

func TestCreateRestoreOrder_TargetInstanceNotFound(t *testing.T) {
	db := setupRestoreTestDB(t)
	seedRestoreSource(t, db, 13, 4, "mysqldump", "success", "/data/app.sql", "MySQL")
	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复工单测试",
		BackupRecordID:   13,
		TargetInstanceID: testTargetInstanceUUID,
	})
	err := svc.Run()
	if err == nil || !strings.Contains(err.Error(), "目标实例") {
		t.Fatalf("目标实例不存在应拒绝，实际 %v", err)
	}
}

func TestCreateRestoreOrder_HappyPath(t *testing.T) {
	db := setupRestoreTestDB(t)
	seedRestoreSource(t, db, 20, 5, "mysqldump", "success", "/data/backup/app_20261220.sql", "MySQL")
	seedTargetInstance(t, db, testTargetInstanceUUID, "MySQL")
	seedApprovalFlow(t, db, "admin")

	svc := newRestoreService(forms.CreateRestoreOrderForm{
		Title:            "恢复 app 库至预发",
		BackupRecordID:   20,
		TargetInstanceID: testTargetInstanceUUID,
		RestoreScope:     "整库覆盖 app（演示）",
		Remark:           "例行恢复演练",
	})
	if err := svc.Run(); err != nil {
		t.Fatalf("合法恢复工单创建不应失败，实际 %v", err)
	}

	// 工单记录：SQLType=RESTORE、目标实例、元数据 JSON
	var record models.InsightOrderRecords
	if err := db.Where("applicant = ?", "admin").Take(&record).Error; err != nil {
		t.Fatalf("查询工单记录失败: %v", err)
	}
	if record.SQLType != models.SQLTypeRestore {
		t.Errorf("SQLType 应为 RESTORE，实际 %s", record.SQLType)
	}
	if record.DBType != "MySQL" {
		t.Errorf("DBType 应为目标实例 MySQL，实际 %s", record.DBType)
	}
	var meta base.RestoreOrderMeta
	if err := json.Unmarshal([]byte(record.Content), &meta); err != nil {
		t.Fatalf("Content 应为恢复元数据 JSON: %v", err)
	}
	if meta.BackupRecordID != 20 || meta.BackupPath != "/data/backup/app_20261220.sql" || meta.RestoreScope == "" {
		t.Errorf("恢复元数据不完整: %+v", meta)
	}

	// 单条执行任务（任务 SQL 承载元数据 JSON）
	var tasks []models.InsightOrderTasks
	if err := db.Where("order_id = ?", record.OrderID).Find(&tasks).Error; err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("恢复工单应生成单条任务，实际 %d 条", len(tasks))
	}
	if tasks[0].SQLType != models.SQLTypeRestore {
		t.Errorf("任务 SQLType 应为 RESTORE，实际 %s", tasks[0].SQLType)
	}

	// 审批记录（复用现有审批流绑定）；投影避开 LocalTime 列
	//（approval_at 为 NULL 时 LocalTime.Scan 报错，与被测逻辑无关）
	var approvals []struct {
		Approver       string
		ApprovalStatus string
	}
	if err := db.Table("insight_approval_records").
		Select("approver, approval_status").
		Where("order_id = ?", record.OrderID).
		Scan(&approvals).Error; err != nil {
		t.Fatalf("查询审批记录失败: %v", err)
	}
	if len(approvals) != 1 || approvals[0].Approver != "dba1" || approvals[0].ApprovalStatus != "PENDING" {
		t.Errorf("审批流复用应生成 PENDING 审批记录，实际 %+v", approvals)
	}

	// 操作日志注明影响范围（整库覆盖）
	var logs []models.InsightOrderLogs
	if err := db.Where("order_id = ?", record.OrderID).Find(&logs).Error; err != nil {
		t.Fatalf("查询工单日志失败: %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0].Msg, "整库覆盖") {
		t.Errorf("工单日志应注明整库覆盖影响范围，实际 %+v", logs)
	}
}
