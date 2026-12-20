package execute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	clusterServices "github.com/keepsty/go_rds/internal/cluster/services"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/api/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/mysql"
	"github.com/keepsty/go_rds/internal/orders/api/tidb"
)

type Executor interface {
	Run() (base.ReturnData, error)
}

type ExecuteSQLAPI struct {
	*base.DBConfig
	Executor
}

func (e *ExecuteSQLAPI) Run() (data base.ReturnData, err error) {
	data, err = e.Executor.Run()
	if err != nil {
		data.Error = err.Error()
	}
	return
}

func NewExecuteSQLAPI(config *base.DBConfig) (*ExecuteSQLAPI, error) {
	switch config.DBType {
	case "MySQL":
		return &ExecuteSQLAPI{config, &MySQLExecutor{config}}, nil
	case "TiDB":
		return &ExecuteSQLAPI{config, &TiDBExecutor{config}}, nil
	case "ClickHouse":
		return &ExecuteSQLAPI{config, &ClickHouseExecutor{config}}, nil
	}
	return nil, fmt.Errorf("不支持的数据库类型：%s", config.DBType)
}

// MySQL
type MySQLExecutor struct {
	*base.DBConfig
}

func (m *MySQLExecutor) Run() (data base.ReturnData, err error) {
	switch m.SQLType {
	case "DML":
		execute := mysql.ExecuteMySQLDML{DBConfig: m.DBConfig}
		return execute.Run()
	case "DDL":
		execute := mysql.ExecuteMySQLDDL{DBConfig: m.DBConfig}
		return execute.Run()
	case "EXPORT":
		execute := mysql.ExecuteMySQLExportToFile{DBConfig: m.DBConfig}
		return execute.Run()
	case "RESTORE":
		// 恢复工单（阶段 F3）：路由到恢复执行器（mysql 客户端导入
		// mysqldump 产物，整库覆盖）。任务 SQL 为恢复元数据 JSON。
		execute := ExecuteMySQLRestore{DBConfig: m.DBConfig}
		return execute.Run()
	default:
		data.Error = fmt.Sprintf("不支持的SQL类型：%s", m.SQLType)
		err = errors.New(data.Error)
		return
	}
}

// TiDBExecutor 结构体用于执行TiDB数据库操作
type TiDBExecutor struct {
	// 继承自 DBConfig 结构体，包含数据库连接信息
	*base.DBConfig
}

// Run 方法根据 SQL 类型执行 TiDB 操作并返回结果和错误信息
func (m *TiDBExecutor) Run() (data base.ReturnData, err error) {
	switch m.SQLType {
	case "DML":
		execute := tidb.ExecuteTiDBDML{DBConfig: m.DBConfig}
		return execute.Run()
	case "DDL":
		execute := tidb.ExecuteTiDBDDL{DBConfig: m.DBConfig}
		return execute.Run()
	case "EXPORT":
		execute := tidb.ExecuteTiDBExportToFile{DBConfig: m.DBConfig}
		return execute.Run()
	case "RESTORE":
		// 恢复工单（阶段 F3）范围裁定：TiDB 逻辑恢复需将 dumpling 产物经
		// TiDB Lightning 导入，本期不做；br 物理恢复需停库，同属后续演进。
		data.Error = "TiDB 恢复本期不支持（dumpling 产物经 Lightning 导入属后续演进）"
		err = errors.New(data.Error)
		return
	default:
		data.Error = fmt.Sprintf("不支持的SQL类型：%s", m.SQLType)
		err = errors.New(data.Error)
		return
	}
}

// ClickHouseExecutor 结构体用于执行ClickHouse数据库操作：
// DML/DDL 经 internal/database/clickhouse 适配层写执行（mutation 类提交后
// 按 system.mutations 跟踪），EXPORT 走适配器只读 Query。
type ClickHouseExecutor struct {
	*base.DBConfig
}

func (m *ClickHouseExecutor) Run() (data base.ReturnData, err error) {
	switch m.SQLType {
	case "DML":
		execute := clickhouse.ExecuteClickHouseDML{DBConfig: m.DBConfig}
		return execute.Run()
	case "DDL":
		execute := clickhouse.ExecuteClickHouseDDL{DBConfig: m.DBConfig}
		return execute.Run()
	case "EXPORT":
		execute := clickhouse.ExecuteClickHouseExportToFile{DBConfig: m.DBConfig}
		return execute.Run()
	case "RESTORE":
		// 恢复工单（阶段 F3）范围裁定：ClickHouse 备份/恢复本期均不做
		//（与备份工具矩阵口径一致，见 cluster/models backupToolMatrix 注释）。
		data.Error = "ClickHouse 恢复本期不支持"
		err = errors.New(data.Error)
		return
	default:
		data.Error = fmt.Sprintf("不支持的SQL类型：%s", m.SQLType)
		err = errors.New(data.Error)
		return
	}
}

// ExecuteMySQLRestore 恢复工单执行器（阶段 F3，plan.md 10.4 恢复安全）。
//
// 归属说明：与各 DBType 分发器同置本文件（RESTORE 是 SQLType 维度分支，
// 跨 db_type 路由到 cluster 恢复执行器，不属于单一 DBType 的 mysql 包）。
//
// 链路：ExecuteTaskService（审批通过 + 认领后执行，进度状态机正常流转
// claimed→executing→completed）→ NewExecuteSQLAPI（DBType=MySQL）
// → 本执行器 → cluster/services.RestoreExecutor（受控执行 mysql 客户端导入）。
//
// 执行前二次确认（安全要求）：
//  1. 备份记录复核：重新加载 database_backup_record，状态必须仍为 success、
//     工具仍为 mysqldump、产物路径非空（不信任创建时的路径快照）；
//  2. 恢复是整库覆盖操作：影响范围已在创建时写入工单日志/元数据
//     （RestoreScope），审批通过即人工批准；
//  3. 执行器侧前置检查：产物文件存在非空、目标连通性预检、超时控制
//     （见 cluster/services/restore_exec.go）。
//
// 范围声明：TiDB（Lightning 导入）/Redis（RDB 停库替换）/物理恢复
// （copy-back）本期不支持，见上方各 DBType 分支显式拒绝。
type ExecuteMySQLRestore struct {
	*base.DBConfig
}

func (e *ExecuteMySQLRestore) Run() (data base.ReturnData, err error) {
	startedAt := time.Now()

	// 1. 解析恢复元数据（任务 SQL 字段承载的 JSON）
	var meta base.RestoreOrderMeta
	if err := json.Unmarshal([]byte(e.SQL), &meta); err != nil {
		return data, base.SQLExecuteError{Err: fmt.Errorf("恢复元数据解析失败（任务 SQL 应为恢复元数据 JSON）: %w", err)}
	}
	if meta.BackupRecordID <= 0 {
		return data, base.SQLExecuteError{Err: fmt.Errorf("恢复元数据缺少 backup_record_id")}
	}

	// 2. 备份记录复核（执行前二次确认：状态/工具/产物路径以库内最新值为准）
	src, err := base.LoadRestoreSourceRecord(meta.BackupRecordID)
	if err != nil {
		return data, base.SQLExecuteError{Err: err}
	}
	if src.Status != "success" {
		return data, base.SQLExecuteError{Err: fmt.Errorf("备份记录 #%d 状态为 %s，禁止恢复（仅 success 备份可恢复）", src.ID, src.Status)}
	}
	if strings.ToLower(strings.TrimSpace(src.Tool)) != "mysqldump" {
		return data, base.SQLExecuteError{Err: fmt.Errorf("备份记录 #%d 工具为 %s，本期仅支持 mysqldump 逻辑备份恢复", src.ID, src.Tool)}
	}
	if strings.TrimSpace(src.BackupPath) == "" {
		return data, base.SQLExecuteError{Err: fmt.Errorf("备份记录 #%d 缺少产物路径，禁止恢复", src.ID)}
	}

	// 3. 受控执行恢复（mysql 客户端导入，整库覆盖目标库；Database 走
	// e.Schema——恢复工单不写 Schema，为空串时客户端按 dump 内 USE 选库）
	executor := clusterServices.NewRestoreExecutor()
	result, err := executor.RunMySQLLogicalRestore(context.Background(), clusterServices.RestoreExecParams{
		DbType:     e.DBType,
		Host:       e.Hostname,
		Port:       int(e.Port),
		User:       e.UserName,
		Password:   e.Password,
		Database:   e.Schema,
		BackupFile: src.BackupPath,
	})
	if err != nil {
		return data, base.SQLExecuteError{Err: err}
	}

	data.AffectedRows = 0
	data.ExecuteCostTime = time.Since(startedAt).String()
	data.BackupCostTime = result.Duration.String()
	data.ExecuteLog = fmt.Sprintf("恢复完成（整库覆盖）：备份记录#%d 产物 %s 导入目标 %s:%d\n%s",
		src.ID, src.BackupPath, e.Hostname, e.Port,
		strings.Join(result.OutputLines, "\n"))
	return data, nil
}
