package services

// 恢复工具执行器（阶段 F3，对齐 backup_exec 受控模式与 plan.md 10.4 恢复安全）。
//
// 本期范围裁定（逻辑恢复 only）：
//   - MySQL：mysqldump 逻辑备份产物 → mysql 客户端导入（本执行器）。
//     backup_file 取 BackupRecord.backup_path（本机路径）——执行机与备份产物
//     同机是本期前提（无 SSH 执行器，与 backup_exec 同约束，属后续演进）。
//   - TiDB：dumpling 产物导入需 TiDB Lightning，本期不做（显式拒绝，见
//     RunMySQLLogicalRestore 的 db_type 校验与恢复工单创建校验）；
//     br 物理恢复同理。
//   - Redis：RDB 恢复需停库替换 dump 文件并重启实例，本期不做（恢复工单
//     创建校验直接拒绝，仅允许记录申请的路径不存在）。
//   - 物理恢复（xtrabackup --copy-back / br restore）涉及停库，本期不做。
//
// 安全设计对齐 backup_exec：
//   1. 白名单红线：binary 路径只来自 config.RestoreTools 注册项（MySQLClient），
//      不接受请求/DB 传入的命令或路径，杜绝命令注入；
//   2. 凭据不落日志红线：密码经环境变量 MYSQL_PWD 注入（mysql 客户端基于
//      libmysqlclient 原生读取）；采集输出统一 scrubPassword 擦除；
//   3. 超时：ctx + context.WithTimeout，RestoreTools.TimeoutSeconds 可配，
//      缺省 14400（4h）；
//   4. 恢复前安全检查：备份产物文件存在、为常规文件且非空；目标库名防注入；
//      目标实例 TCP 连通性预检（恢复是整库覆盖操作，连通性失败即中止）；
//   5. 输出流采集：复用 execCommandWithStdin（备份执行器同一受控执行骨架）；
//   6. 影响范围声明：恢复为整库覆盖操作，目标实例/恢复范围/恢复点由恢复
//      工单 Content 元数据与审批流承载（10.4：生产恢复人工批准走工单审批），
//      工单执行链路（orders execute → 本执行器）不做隐式重试。

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/global"
)

const (
	defaultRestoreTimeoutSeconds = 14400 // 4h
	restoreDialTimeout           = 5 * time.Second
)

// RestoreExecParams 一次恢复执行的参数（由上层从工单元数据/实例装配，密码不持久化）
type RestoreExecParams struct {
	DbType     string // 本期仅 mysql（tidb/redis/物理恢复显式拒绝）
	Host       string
	Port       int
	User       string
	Password   string
	Database   string // 目标库：出厂模板不带 {db}（mysqldump --databases 产物含 USE 语句，客户端自动选库），标准用法为空串；非空供未来指定库场景，仍防注入
	BackupFile string // 备份产物路径（BackupRecord.backup_path，本机路径）
}

// RestoreRunResult 一次恢复执行的结果
type RestoreRunResult struct {
	OutputLines []string // 已脱敏的客户端输出（密码擦除）
	Duration    time.Duration
}

// RestoreExecutor 恢复工具执行器；cfg 由调用方注入（生产走 global，测试可注入假工具配置）
type RestoreExecutor struct {
	cfg    config.RestoreTools
	logger func(format string, args ...interface{}) // seam：nil 时静默；生产接 global.App.Log.Infof
}

// NewRestoreExecutor 使用全局配置构造执行器（生产入口）
func NewRestoreExecutor() *RestoreExecutor {
	e := NewRestoreExecutorWithConfig(global.App.Config.RestoreTools)
	e.logger = global.App.Log.Infof
	return e
}

// NewRestoreExecutorWithConfig 使用显式配置构造执行器（测试 seam）
func NewRestoreExecutorWithConfig(cfg config.RestoreTools) *RestoreExecutor {
	return &RestoreExecutor{cfg: cfg}
}

func (e *RestoreExecutor) timeout() time.Duration {
	if e.cfg.TimeoutSeconds <= 0 {
		return defaultRestoreTimeoutSeconds * time.Second
	}
	return time.Duration(e.cfg.TimeoutSeconds) * time.Second
}

func (e *RestoreExecutor) logf(format string, args ...interface{}) {
	if e.logger != nil {
		e.logger(format, args...)
	}
}

// resolveMySQLClient 白名单解析：mysql 客户端 → config 注册的 binary+args 模板。
func (e *RestoreExecutor) resolveMySQLClient() (config.BackupTool, error) {
	t := e.cfg.MySQLClient
	if strings.TrimSpace(t.Path) == "" {
		return t, fmt.Errorf("恢复工具 mysql_client 未配置 binary path（config restore_tools）")
	}
	return t, nil
}

// validateRestoreBackupFile 恢复前产物检查：路径禁穿越、存在、常规文件、非空。
func validateRestoreBackupFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("备份产物路径为空")
	}
	if strings.Contains(path, "..") {
		return fmt.Errorf("备份产物路径非法（禁止路径穿越）: %s", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("备份产物不存在或不可访问: %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("备份产物不是常规文件（目录/物理备份产物不支持本执行器）: %s", path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("备份产物为空文件: %s", path)
	}
	return nil
}

// checkTargetReachable 恢复前目标实例连通性预检（TCP 建连）。
// 恢复是整库覆盖操作，目标不可达时立即中止，避免执行器超时窗口内空转。
func checkTargetReachable(host string, port int) error {
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	conn, err := net.DialTimeout("tcp", addr, restoreDialTimeout)
	if err != nil {
		return fmt.Errorf("目标实例 %s 连通性预检失败: %w", addr, err)
	}
	_ = conn.Close()
	return nil
}

// RunMySQLLogicalRestore 执行 MySQL 逻辑恢复：mysql 客户端导入 mysqldump 产物。
// 前置校验：db_type 白名单（本期仅 mysql）→ 产物文件检查 → 目标连通性预检 →
// 白名单解析 → 模板渲染 → 受控执行（stdin 接入备份产物，超时 + 输出采集 + 脱敏）。
func (e *RestoreExecutor) RunMySQLLogicalRestore(ctx context.Context, p RestoreExecParams) (*RestoreRunResult, error) {
	// 1. db_type 白名单（本期范围裁定，TiDB/Redis/物理恢复显式拒绝）
	dbType := strings.ToLower(strings.TrimSpace(p.DbType))
	switch dbType {
	case "mysql":
		// 本期唯一支持的恢复路径
	default:
		return nil, fmt.Errorf("db_type %s 恢复本期不支持（TiDB 产物需 Lightning 导入、Redis 需停库替换 RDB、物理恢复需停库，均属后续演进）", p.DbType)
	}

	// 2. 产物文件检查（禁路径穿越/存在/常规文件/非空）
	if err := validateRestoreBackupFile(p.BackupFile); err != nil {
		return nil, err
	}
	// 3. 目标库名防注入（对齐 backup_exec 红线）。
	// 出厂模板不带 {db}：mysqldump --databases 产物含 USE/CREATE 语句，
	// mysql 客户端按 dump 内 USE 自动选库，Database 空串为标准用法；
	// 非空 Database（未来指定库场景）拼入模板参数时仍校验防注入。
	if strings.ContainsAny(p.Database, "/\\") || strings.Contains(p.Database, "..") {
		return nil, fmt.Errorf("目标 database 名称非法（禁止含路径分隔符/..）: %s", p.Database)
	}
	// 4. 目标实例连通性预检
	if err := checkTargetReachable(p.Host, p.Port); err != nil {
		return nil, err
	}

	// 5. 白名单解析
	toolCfg, err := e.resolveMySQLClient()
	if err != nil {
		return nil, err
	}

	// 6. 模板渲染（{date} 等占位对恢复无意义，传空串即原样剔除）
	args := RenderBackupArgs(toolCfg.Args, BackupExecParams{
		Host:     p.Host,
		Port:     p.Port,
		User:     p.User,
		Password: p.Password,
		Database: p.Database,
	}, "")

	// 7. 受控执行：备份产物经 stdin 导入；密码走 MYSQL_PWD 环境变量
	backupFile, err := os.Open(p.BackupFile)
	if err != nil {
		return nil, fmt.Errorf("打开备份产物失败: %w", err)
	}
	defer backupFile.Close()

	ctx, cancel := context.WithTimeout(ctx, e.timeout())
	defer cancel()

	printCMD := MaskBackupCommand(toolCfg.Path, args, p.Password)
	startedAt := time.Now()
	e.logf("执行恢复命令：%s（超时 %s，备份产物 %s）", printCMD, e.timeout(), p.BackupFile)

	lines, err := execCommandWithStdin(ctx, toolCfg.Path, args, p.Password, backupFile)
	duration := time.Since(startedAt)
	if err != nil {
		return nil, fmt.Errorf("恢复命令执行失败: %w", err)
	}
	// 凭据不落日志红线：输出统一擦除密码
	for i, l := range lines {
		lines[i] = scrubPassword(l, p.Password)
	}
	e.logf("恢复命令执行完成，耗时 %s，输出 %d 行", duration, len(lines))

	return &RestoreRunResult{
		OutputLines: lines,
		Duration:    duration,
	}, nil
}
