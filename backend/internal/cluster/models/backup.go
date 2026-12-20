package models

import (
	"fmt"
	"strings"
)

// 备份工具矩阵（用户决策，权威来源见 docs/plans/2026-12-19-phase-d-e-f-rev2-plan.md 阶段 F 节）：
//
//	MySQL  : physical → xtrabackup（需 DB 主机本地执行，本期以"本机已安装工具"为前提实现，
//	         SSH 执行器属后续演进）；logical → mysqldump（可远程）
//	TiDB   : physical → br（可远程）；logical → dumpling（可远程）
//	         mysqldump 对 TiDB 兼容性存疑（TiDB 5.0+ 官方推荐 dumpling，mysqldump 无法处理
//	         部分新语法/字符集），故禁用，不纳入 TiDB 逻辑备份矩阵；
//	Redis  : physical → bgsave（RDB，BGSAVE + 文件复制，DB 主机本地）
//	Doris  : 原生 BACKUP/EXPORT 语句，走 SQL 适配器（后续任务），不经外部工具矩阵
//	ClickHouse: 本期不做备份（待定），显式拒绝
//
// 执行位置约束：mysqldump/dumpling/br 可远程；xtrabackup/redis-bgsave 需 DB 主机本地
// （本期前提为执行机本地已安装对应工具）。
const (
	BackupMethodPhysical = "physical"
	BackupMethodLogical  = "logical"

	BackupToolXtrabackup = "xtrabackup"
	BackupToolMysqldump  = "mysqldump"
	BackupToolBr         = "br"
	BackupToolDumpling   = "dumpling"
	BackupToolBgsave     = "bgsave"
)

// backupToolMatrix db_type → method → 允许的工具集合
var backupToolMatrix = map[string]map[string][]string{
	"mysql": {
		BackupMethodPhysical: {BackupToolXtrabackup},
		BackupMethodLogical:  {BackupToolMysqldump},
	},
	"tidb": {
		BackupMethodPhysical: {BackupToolBr},
		BackupMethodLogical:  {BackupToolDumpling}, // mysqldump 兼容性存疑，禁用（见顶部注释）
	},
	"redis": {
		BackupMethodPhysical: {BackupToolBgsave},
		// Redis 无逻辑备份工具
	},
}

// DefaultBackupMethod db_type 缺省备份方式：Redis 只能物理备份，其余默认逻辑备份
func DefaultBackupMethod(dbType string) string {
	if strings.ToLower(dbType) == "redis" {
		return BackupMethodPhysical
	}
	return BackupMethodLogical
}

// DefaultBackupTool (db_type, method) 缺省工具；不在矩阵内返回空串
func DefaultBackupTool(dbType, method string) string {
	tools, ok := backupToolMatrix[strings.ToLower(dbType)][strings.ToLower(method)]
	if !ok || len(tools) == 0 {
		return ""
	}
	return tools[0]
}

// ValidateBackupMethodTool 校验 method 与 tool 匹配、db_type 与 tool 兼容（工具矩阵）。
// method/tool 允许大小写混写，统一转小写后校验。
func ValidateBackupMethodTool(dbType, method, tool string) error {
	dbType = strings.ToLower(strings.TrimSpace(dbType))
	method = strings.ToLower(strings.TrimSpace(method))
	tool = strings.ToLower(strings.TrimSpace(tool))

	if dbType == "" {
		return fmt.Errorf("db_type 不能为空")
	}

	matrix, ok := backupToolMatrix[dbType]
	if !ok {
		// Doris 走原生 BACKUP/EXPORT SQL 适配器；ClickHouse 本期不做备份
		return fmt.Errorf("db_type %s 暂不支持外部备份工具矩阵（Doris 走原生 SQL 适配器，ClickHouse 本期不做）", dbType)
	}

	if method == "" {
		return fmt.Errorf("备份方式 method 不能为空")
	}
	tools, ok := matrix[method]
	if !ok {
		return fmt.Errorf("db_type %s 不支持备份方式 %s", dbType, method)
	}
	if tool == "" {
		return fmt.Errorf("备份工具 tool 不能为空")
	}
	for _, t := range tools {
		if t == tool {
			return nil
		}
	}
	return fmt.Errorf("db_type %s + method %s 不支持工具 %s（允许: %s）",
		dbType, method, tool, strings.Join(tools, "/"))
}

// NormalizeBackupMethodTool 校验并规范化备份配置的 method/tool：
// 空值按矩阵补默认值（method 空 → DefaultBackupMethod；tool 空 → DefaultBackupTool），
// 非空值走矩阵校验。Doris/ClickHouse 等不在矩阵内的 db_type 仅在显式传入
// method/tool 时报错，空值原样放行（兼容存量配置与后续 SQL 适配器接入）。
func NormalizeBackupMethodTool(dbType, method, tool string) (string, string, error) {
	dbType = strings.ToLower(strings.TrimSpace(dbType))
	method = strings.ToLower(strings.TrimSpace(method))
	tool = strings.ToLower(strings.TrimSpace(tool))

	if _, ok := backupToolMatrix[dbType]; !ok {
		if method != "" || tool != "" {
			return method, tool, fmt.Errorf("db_type %s 暂不支持备份工具矩阵（Doris 走原生 SQL 适配器，ClickHouse 本期不做）", dbType)
		}
		return method, tool, nil
	}
	if method == "" {
		method = DefaultBackupMethod(dbType)
	}
	if tool == "" {
		tool = DefaultBackupTool(dbType, method)
		if tool == "" {
			return method, tool, fmt.Errorf("db_type %s + method %s 无可用备份工具", dbType, method)
		}
	}
	return method, tool, ValidateBackupMethodTool(dbType, method, tool)
}

// BackupTemplate 备份模板
type BackupTemplate struct {
	ID            int64  `db:"id" json:"id"`
	Name          string `db:"name" json:"name"`
	DbType        string `db:"db_type" json:"db_type"`
	Description   string `db:"description" json:"description"`
	ConfigSchema  string `db:"config_schema" json:"config_schema"`
	DefaultConfig string `db:"default_config" json:"default_config"`
	CreateTime    string `db:"create_time" json:"create_time"`
	UpdateTime    string `db:"update_time" json:"update_time"`
}

// BackupConfig 备份配置
type BackupConfig struct {
	ID            int64  `db:"id" json:"id"`
	Name          string `db:"name" json:"name"`
	DbType        string `db:"db_type" json:"db_type"`
	InstanceID    string `db:"instance_id" json:"instance_id"`
	BackupType    string `db:"backup_type" json:"backup_type"`
	ScheduleCron  string `db:"schedule_cron" json:"schedule_cron"`
	RetentionDays int    `db:"retention_days" json:"retention_days"`
	StoragePath   string `db:"storage_path" json:"storage_path"`
	// Method 备份方式：physical(物理)/logical(逻辑)，ENUM 列（阶段 F1 工具矩阵扩展）
	Method string `db:"method" json:"method"`
	// Tool 备份工具：xtrabackup/mysqldump/br/dumpling/bgsave（阶段 F1 扩展）
	Tool string `db:"tool" json:"tool"`
	// BackupDir 备份产出目录（工具 target-dir/-o 等，区别于 storage_path 归档存储路径）
	BackupDir  string `db:"backup_dir" json:"backup_dir"`
	Status     string `db:"status" json:"status"`
	Remark     string `db:"remark" json:"remark"`
	CreateTime string `db:"create_time" json:"create_time"`
	UpdateTime string `db:"update_time" json:"update_time"`
}

// BackupTask 备份任务
type BackupTask struct {
	ID         int64   `db:"id" json:"id"`
	ConfigID   int64   `db:"config_id" json:"config_id"`
	Name       string  `db:"name" json:"name"`
	DbType     string  `db:"db_type" json:"db_type"`
	BackupType string  `db:"backup_type" json:"backup_type"`
	InstanceID string  `db:"instance_id" json:"instance_id"`
	Status     string  `db:"status" json:"status"`
	Enabled    int     `db:"enabled" json:"enabled"`
	StartedAt  *string `db:"started_at" json:"started_at"`
	FinishedAt *string `db:"finished_at" json:"finished_at"`
	CreatedBy  string  `db:"created_by" json:"created_by"`
	CreateTime string  `db:"create_time" json:"create_time"`
}

// BackupRecord 备份记录
type BackupRecord struct {
	ID       int64   `db:"id" json:"id"`
	TaskID   int64   `db:"task_id" json:"task_id"`
	FileName *string `db:"file_name" json:"file_name"`
	FileSize int64   `db:"file_size" json:"file_size"`
	FilePath *string `db:"file_path" json:"file_path"`
	// Tool 本次备份使用的工具（阶段 F1 扩展，与配置的 tool 对应）
	Tool string `db:"tool" json:"tool"`
	// BackupPath 备份工具产出的文件/目录路径（xtrabackup/br 为目录，mysqldump/dumpling 为文件或目录）
	BackupPath string `db:"backup_path" json:"backup_path"`
	// SizeBytes 产出物总大小（字节），执行器校验产物后回填
	SizeBytes  int64   `db:"size_bytes" json:"size_bytes"`
	Status     string  `db:"status" json:"status"`
	Output     *string `db:"output" json:"output"`
	StartedAt  *string `db:"started_at" json:"started_at"`
	FinishedAt *string `db:"finished_at" json:"finished_at"`
	CreateTime string  `db:"create_time" json:"create_time"`
}
