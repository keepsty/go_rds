package mysql

import (
	"fmt"
	"sync"

	"github.com/keepsty/go_rds/internal/cluster/models"
)

// ---------- 备份配置列扩展（阶段 F1 工具矩阵） ----------
//
// 对齐模块 migrate 手写风格：先查 information_schema 确认列不存在再 ADD，天然幂等，
// 可重复执行。migrate.go 的 AutoMigrate 属其他会话未提交改动不在本次白名单内，
// 故列扩展收敛在本文件，由 DAO 入口懒加载触发（backupToolColumnsEnsured 只跑一次），
// 后续可在 AutoMigrate 末尾追加一行 EnsureBackupToolColumns() 提前到启动期执行。

type backupColumnDDL struct {
	table  string
	column string
	sql    string
}

var backupToolColumnDDLs = []backupColumnDDL{
	{
		table:  "database_backup_config",
		column: "method",
		sql:    `ALTER TABLE database_backup_config ADD COLUMN method ENUM('physical','logical') NOT NULL DEFAULT 'logical' COMMENT '备份方式 physical:物理 logical:逻辑' AFTER storage_path`,
	},
	{
		table:  "database_backup_config",
		column: "tool",
		sql:    `ALTER TABLE database_backup_config ADD COLUMN tool VARCHAR(32) NOT NULL DEFAULT '' COMMENT '备份工具 xtrabackup/mysqldump/br/dumpling/bgsave' AFTER method`,
	},
	{
		table:  "database_backup_config",
		column: "backup_dir",
		sql:    `ALTER TABLE database_backup_config ADD COLUMN backup_dir VARCHAR(255) NOT NULL DEFAULT '' COMMENT '备份产出目录' AFTER tool`,
	},
	{
		table:  "database_backup_record",
		column: "tool",
		sql:    `ALTER TABLE database_backup_record ADD COLUMN tool VARCHAR(32) NOT NULL DEFAULT '' COMMENT '备份工具' AFTER file_path`,
	},
	{
		table:  "database_backup_record",
		column: "backup_path",
		sql:    `ALTER TABLE database_backup_record ADD COLUMN backup_path VARCHAR(255) NOT NULL DEFAULT '' COMMENT '备份产出文件/目录路径' AFTER tool`,
	},
	{
		table:  "database_backup_record",
		column: "size_bytes",
		sql:    `ALTER TABLE database_backup_record ADD COLUMN size_bytes BIGINT NOT NULL DEFAULT 0 COMMENT '备份产出大小(字节)' AFTER backup_path`,
	},
}

var (
	// backupToolColumnsMu 同时保护懒加载标记 backupToolColumnsEnsured：
	// 读侧与写侧同锁（修复点：原实现读侧无锁，并发首调会被 race detector
	// 判定 data race）。未选 sync.Once 的原因：Once 会缓存失败结果永不重试。
	backupToolColumnsMu      sync.Mutex
	backupToolColumnsEnsured bool
)

// EnsureBackupToolColumns 幂等执行备份配置/记录表的新列扩展。
// 每个列先查 information_schema.COLUMNS，不存在才 ADD；重复调用安全。
// 供 DAO 懒加载（ensureBackupToolColumns）与后续 AutoMigrate 接线直接调用。
func EnsureBackupToolColumns() error {
	backupToolColumnsMu.Lock()
	defer backupToolColumnsMu.Unlock()
	return ensureLocked()
}

// ensureBackupToolColumns 懒加载入口：标记读写均在 backupToolColumnsMu 内，
// 并发首调安全；失败不置位（下次调用重试）。测试换库后可直接置
// backupToolColumnsEnsured=false（同包测试，配合 db 句柄接管）。
func ensureBackupToolColumns() error {
	backupToolColumnsMu.Lock()
	defer backupToolColumnsMu.Unlock()
	if backupToolColumnsEnsured {
		return nil
	}
	if err := ensureLocked(); err != nil {
		return err
	}
	backupToolColumnsEnsured = true
	return nil
}

// ensureLocked 无锁版本，供 ensureBackupToolColumns（已持锁）复用
func ensureLocked() error {
	for _, c := range backupToolColumnDDLs {
		var n int64
		err := db.Get(&n,
			`SELECT COUNT(*) FROM information_schema.COLUMNS
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
			c.table, c.column)
		if err != nil {
			return fmt.Errorf("检查备份表列 %s.%s 失败: %w", c.table, c.column, err)
		}
		if n > 0 {
			continue
		}
		if _, err := db.Exec(c.sql); err != nil {
			return fmt.Errorf("扩展备份表列 %s.%s 失败: %w", c.table, c.column, err)
		}
	}
	return nil
}

// ---------- 备份配置 ----------

func GetBackupConfigs(dbType string) ([]models.BackupConfig, error) {
	if err := ensureBackupToolColumns(); err != nil {
		return nil, err
	}
	var list []models.BackupConfig
	query := "SELECT id, name, db_type, instance_id, backup_type, schedule_cron, retention_days, storage_path, method, tool, backup_dir, status, remark, create_time, update_time FROM database_backup_config"
	args := []interface{}{}
	if dbType != "" {
		query += " WHERE db_type = ? ORDER BY id DESC"
		args = append(args, dbType)
	} else {
		query += " ORDER BY id DESC"
	}
	err := db.Select(&list, query, args...)
	return list, err
}

func GetBackupConfigByID(id int64) (*models.BackupConfig, error) {
	if err := ensureBackupToolColumns(); err != nil {
		return nil, err
	}
	var c models.BackupConfig
	err := db.Get(&c, `SELECT id, name, db_type, instance_id, backup_type, schedule_cron, retention_days, storage_path, method, tool, backup_dir, status, remark, create_time, update_time FROM database_backup_config WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func CreateBackupConfig(c *models.BackupConfig) (int64, error) {
	if err := ensureBackupToolColumns(); err != nil {
		return 0, err
	}
	result, err := db.Exec(
		`INSERT INTO database_backup_config (name, db_type, instance_id, backup_type, schedule_cron, retention_days, storage_path, method, tool, backup_dir, status, remark)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'enabled', ?)`,
		c.Name, c.DbType, c.InstanceID, c.BackupType, c.ScheduleCron, c.RetentionDays, c.StoragePath, c.Method, c.Tool, c.BackupDir, c.Remark,
	)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("获取插入ID失败: %w", err)
	}
	return id, nil
}

func UpdateBackupConfig(id int64, c *models.BackupConfig) error {
	if err := ensureBackupToolColumns(); err != nil {
		return err
	}
	_, err := db.Exec(
		`UPDATE database_backup_config SET name=?, db_type=?, instance_id=?, backup_type=?, schedule_cron=?, retention_days=?, storage_path=?, method=?, tool=?, backup_dir=?, status=?, remark=? WHERE id=?`,
		c.Name, c.DbType, c.InstanceID, c.BackupType, c.ScheduleCron, c.RetentionDays, c.StoragePath, c.Method, c.Tool, c.BackupDir, c.Status, c.Remark, id,
	)
	return err
}

func DeleteBackupConfig(id int64) error {
	// 检查是否有未完成的任务
	var taskCount int
	err := db.Get(&taskCount, `SELECT COUNT(*) FROM database_backup_task WHERE config_id=? AND status NOT IN ('success','failed')`, id)
	if err != nil {
		return err
	}
	if taskCount > 0 {
		return fmt.Errorf("该配置下有 %d 个未完成的任务，请先处理后再删除", taskCount)
	}
	_, err = db.Exec("DELETE FROM database_backup_config WHERE id=?", id)
	return err
}

// ---------- 备份任务 ----------

func GetBackupTasks(status string) ([]models.BackupTask, error) {
	var list []models.BackupTask
	query := "SELECT id, config_id, name, db_type, backup_type, instance_id, status, enabled, started_at, finished_at, created_by, create_time FROM database_backup_task"
	args := []interface{}{}
	if status != "" {
		query += " WHERE status = ? ORDER BY id DESC"
		args = append(args, status)
	} else {
		query += " ORDER BY id DESC"
	}
	err := db.Select(&list, query, args...)
	return list, err
}

func GetBackupTaskByID(id int64) (*models.BackupTask, error) {
	var t models.BackupTask
	err := db.Get(&t, "SELECT id, config_id, name, db_type, backup_type, instance_id, status, enabled, started_at, finished_at, created_by, create_time FROM database_backup_task WHERE id=?", id)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func CreateBackupTask(t *models.BackupTask) (int64, error) {
	result, err := db.Exec(
		`INSERT INTO database_backup_task (config_id, name, db_type, backup_type, instance_id, status, enabled, created_by)
		 VALUES (?, ?, ?, ?, ?, 'pending', 1, ?)`,
		t.ConfigID, t.Name, t.DbType, t.BackupType, t.InstanceID, t.CreatedBy,
	)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("获取插入ID失败: %w", err)
	}
	return id, nil
}

func UpdateBackupTaskStatus(id int64, status string) error {
	_, err := db.Exec(
		`UPDATE database_backup_task
		 SET started_at = CASE WHEN ? = 'running' THEN NOW() ELSE started_at END,
		     finished_at = CASE WHEN ? IN ('success','failed') THEN NOW() ELSE finished_at END,
		     status = ?
		 WHERE id=?`,
		status, status, status, id,
	)
	return err
}

func UpdateBackupTaskEnabled(id int64, enabled int) error {
	_, err := db.Exec(
		"UPDATE database_backup_task SET enabled=? WHERE id=?",
		enabled, id,
	)
	return err
}

func DeleteBackupTask(id int64) error {
	// 先删除关联的记录
	_, _ = db.Exec("DELETE FROM database_backup_record WHERE task_id=?", id)
	_, err := db.Exec("DELETE FROM database_backup_task WHERE id=?", id)
	return err
}

// ---------- 备份记录 ----------

func GetBackupRecords(taskID int64) ([]models.BackupRecord, error) {
	if err := ensureBackupToolColumns(); err != nil {
		return nil, err
	}
	var list []models.BackupRecord
	query := "SELECT id, task_id, file_name, file_size, file_path, tool, backup_path, size_bytes, status, output, started_at, finished_at, create_time FROM database_backup_record"
	args := []interface{}{}
	if taskID > 0 {
		query += " WHERE task_id = ? ORDER BY id DESC"
		args = append(args, taskID)
	} else {
		query += " ORDER BY id DESC LIMIT 100"
	}
	err := db.Select(&list, query, args...)
	return list, err
}

func CreateBackupRecord(r *models.BackupRecord) (int64, error) {
	if err := ensureBackupToolColumns(); err != nil {
		return 0, err
	}
	result, err := db.Exec(
		`INSERT INTO database_backup_record (task_id, file_name, file_size, file_path, tool, backup_path, size_bytes, status, output)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'running', '')`,
		r.TaskID, r.FileName, r.FileSize, r.FilePath, r.Tool, r.BackupPath, r.SizeBytes,
	)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("获取插入ID失败: %w", err)
	}
	return id, nil
}

// FinishBackupRecord 备份执行完成后回填终态与产出元数据（工具/产出路径/大小/输出日志）
func FinishBackupRecord(id int64, status, output, backupPath string, sizeBytes int64) error {
	if err := ensureBackupToolColumns(); err != nil {
		return err
	}
	_, err := db.Exec(
		`UPDATE database_backup_record
		 SET status = ?,
		     output = ?,
		     backup_path = ?,
		     size_bytes = ?,
		     finished_at = NOW()
		 WHERE id = ?`,
		status, output, backupPath, sizeBytes, id,
	)
	return err
}

func DeleteBackupRecord(id int64) error {
	_, err := db.Exec("DELETE FROM database_backup_record WHERE id=?", id)
	return err
}

// ---------- 备份模板 ----------

func GetBackupTemplates(dbType string) ([]models.BackupTemplate, error) {
	var list []models.BackupTemplate
	query := "SELECT id, name, db_type, description, config_schema, default_config, create_time, update_time FROM database_backup_template"
	args := []interface{}{}
	if dbType != "" {
		query += " WHERE db_type = ? ORDER BY id DESC"
		args = append(args, dbType)
	} else {
		query += " ORDER BY id DESC"
	}
	err := db.Select(&list, query, args...)
	return list, err
}

func GetBackupTemplateByID(id int64) (*models.BackupTemplate, error) {
	var t models.BackupTemplate
	err := db.Get(&t, "SELECT id, name, db_type, description, config_schema, default_config, create_time, update_time FROM database_backup_template WHERE id=?", id)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func CreateBackupTemplate(t *models.BackupTemplate) (int64, error) {
	result, err := db.Exec(
		"INSERT INTO database_backup_template (name, db_type, description, config_schema, default_config) VALUES (?, ?, ?, ?, ?)",
		t.Name, t.DbType, t.Description, t.ConfigSchema, t.DefaultConfig,
	)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("获取插入ID失败: %w", err)
	}
	return id, nil
}

func UpdateBackupTemplate(id int64, t *models.BackupTemplate) error {
	_, err := db.Exec(
		"UPDATE database_backup_template SET name=?, db_type=?, description=?, config_schema=?, default_config=? WHERE id=?",
		t.Name, t.DbType, t.Description, t.ConfigSchema, t.DefaultConfig, id,
	)
	return err
}

func DeleteBackupTemplate(id int64) error {
	_, err := db.Exec("DELETE FROM database_backup_template WHERE id=?", id)
	return err
}
