package services

// 备份工具矩阵执行器（阶段 F2，对齐 gh-ost 受控模式）。
//
// 设计要点：
//   1. 白名单红线：binary 路径只来自 config.BackupTools 注册项（key → tool 配置），
//      不接受请求/DB 传入的命令或路径，杜绝命令注入；
//   2. 命令模板：config 中 args 模板含占位符（{host} {port} {user} {db} {backup_dir}
//      {date} {password}），执行时替换；{date} 由执行器生成（20060102_150405）；
//   3. 凭据不落日志红线：统一经环境变量 MYSQL_PWD 注入（mysqldump/xtrabackup 基于
//      libmysqlclient 原生读取）；dumpling/br 为 Go 实现不读 MYSQL_PWD，模板用
//      {password} 占位注入参数——日志渲染（MaskBackupCommand）与采集输出（scrub）
//      均做密码擦除，选型论证见 config.BackupTools 注释；
//   4. 超时：ctx + context.WithTimeout，timeout_seconds 可配，缺省 7200（2h）；
//   5. 输出流采集：对齐 internal/orders/api/base.Command（gh-ost ExecuteCommand 底层）
//      的 channel 日志流模式。不直接复用 base.Command 的原因：它不支持 cmd.Env 注入
//      （凭据需走环境变量），且避免 cluster → orders 模块耦合；
//   6. 产物校验：执行成功后扫描 backup_dir 中开始时间之后新产出的文件，
//      存在且非空才记 success，并回填 size_bytes；
//   7. Redis BGSAVE 特例：不经外部命令，go-redis 协议触发 BGSAVE + 轮询
//      rdb_last_bgsave_status；RDB 文件在 DB 主机本地，本期无 SSH 执行器，
//      backup_path 按 config redis_data_dir/dump.rdb 记录，size_bytes 暂记 0
//      （SSH 执行器属后续演进，届时补齐本地文件校验）；
//   8. Doris（原生 BACKUP/EXPORT SQL 走适配器）与 ClickHouse（本期不做）不经本执行器，
//      见 models.backupToolMatrix 注释。

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/keepsty/go_rds/internal/cluster/models"
	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/global"
)

const (
	defaultBackupTimeoutSeconds = 7200 // 2h

	placeholderHost      = "{host}"
	placeholderPort      = "{port}"
	placeholderUser      = "{user}"
	placeholderDB        = "{db}"
	placeholderBackupDir = "{backup_dir}"
	placeholderDate      = "{date}"
	placeholderPassword  = "{password}"

	backupDateLayout     = "20060102_150405"
	redisDumpFileDefault = "dump.rdb"
)

// BackupExecParams 一次备份执行的参数（由上层从实例/配置装配，密码不持久化）
type BackupExecParams struct {
	DbType    string // mysql/tidb（redis 走 RunRedisBackup）
	Method    string // physical/logical
	Tool      string // xtrabackup/mysqldump/br/dumpling
	Host      string
	Port      int
	User      string
	Password  string
	Database  string
	BackupDir string
}

// BackupRunResult 一次备份执行的结果元数据
type BackupRunResult struct {
	Tool        string
	BackupPath  string   // 产出文件/目录路径
	SizeBytes   int64    // 产出物总大小（字节）；Redis BGSAVE 本期记 0（远端文件，见注释）
	OutputLines []string // 已脱敏的工具输出（密码擦除）
	Duration    time.Duration
}

// BackupExecutor 备份工具执行器；cfg 由调用方注入（生产走 global，测试可注入假工具配置）
type BackupExecutor struct {
	cfg    config.BackupTools
	now    func() time.Time                         // seam：测试可固定 {date} 与产物时间基准
	logger func(format string, args ...interface{}) // seam：nil 时静默；生产接 global.App.Log.Infof
}

// NewBackupExecutor 使用全局配置构造执行器（生产入口）
func NewBackupExecutor() *BackupExecutor {
	e := NewBackupExecutorWithConfig(global.App.Config.BackupTools)
	e.now = time.Now
	e.logger = global.App.Log.Infof
	return e
}

// NewBackupExecutorWithConfig 使用显式配置构造执行器（测试 seam）
func NewBackupExecutorWithConfig(cfg config.BackupTools) *BackupExecutor {
	return &BackupExecutor{
		cfg: cfg,
		now: time.Now,
	}
}

func (e *BackupExecutor) timeout() time.Duration {
	if e.cfg.TimeoutSeconds <= 0 {
		return defaultBackupTimeoutSeconds * time.Second
	}
	return time.Duration(e.cfg.TimeoutSeconds) * time.Second
}

func (e *BackupExecutor) logf(format string, args ...interface{}) {
	if e.logger != nil {
		e.logger(format, args...)
	}
}

// resolveTool 白名单解析：tool → config 注册的 binary+args 模板。
// 未注册的工具直接拒绝（binary 路径不可能来自外部输入）。
func (e *BackupExecutor) resolveTool(tool string) (config.BackupTool, error) {
	tool = strings.ToLower(strings.TrimSpace(tool))
	var t config.BackupTool
	switch tool {
	case models.BackupToolMysqldump:
		t = e.cfg.MySQLMysqldump
	case models.BackupToolXtrabackup:
		t = e.cfg.MySQLXtrabackup
	case models.BackupToolBr:
		t = e.cfg.TidbBr
	case models.BackupToolDumpling:
		t = e.cfg.TidbDumpling
	default:
		// redis bgsave 走协议触发不在此处；未注册工具一律拒绝
		return t, fmt.Errorf("备份工具 %s 未在 config backup_tools 白名单中注册", tool)
	}
	if strings.TrimSpace(t.Path) == "" {
		return t, fmt.Errorf("备份工具 %s 未配置 binary path", tool)
	}
	return t, nil
}

// RenderBackupArgs 按占位符渲染命令参数模板。
// password 占位替换为真实密码（仅用于 exec，日志必须走 MaskBackupCommand）。
// 选型：strings.Replacer 单遍替换（leftmost-first、对原文匹配不重扫）——
// 防止参数值本身含 "{date}" 等占位串被链式 ReplaceAll 二次展开。
func RenderBackupArgs(tmpl []string, p BackupExecParams, date string) []string {
	repl := strings.NewReplacer(
		placeholderHost, p.Host,
		placeholderPort, fmt.Sprintf("%d", p.Port),
		placeholderUser, p.User,
		placeholderDB, p.Database,
		placeholderBackupDir, p.BackupDir,
		placeholderDate, date,
		placeholderPassword, p.Password,
	)
	args := make([]string, 0, len(tmpl))
	for _, a := range tmpl {
		args = append(args, repl.Replace(a))
	}
	return args
}

// MaskBackupCommand 渲染脱敏命令行（日志用）：密码占位符与真实密码一律替换为 ******。
// 任何包含密码的参数整体打码，避免残余泄露。
func MaskBackupCommand(binary string, args []string, password string) string {
	masked := make([]string, 0, len(args))
	for _, a := range args {
		if strings.Contains(a, placeholderPassword) {
			a = strings.ReplaceAll(a, placeholderPassword, "******")
		}
		if password != "" && strings.Contains(a, password) {
			a = "******"
		}
		masked = append(masked, a)
	}
	return strings.TrimSpace(binary + " " + strings.Join(masked, " "))
}

// scrubPassword 对采集的工具输出做密码擦除（工具自身可能回显参数，如 --password=xxx）。
// 通用替换已覆盖 --password=xxx / -pxxx 等一切含密码子串的形态，无需按形态逐个替换。
func scrubPassword(line, password string) string {
	if password == "" {
		return line
	}
	return strings.ReplaceAll(line, password, "******")
}

// Run 执行一次外部工具备份：矩阵校验 → 白名单解析 → 模板渲染 → 命令执行
// （超时控制 + 输出流采集 + 凭据脱敏）→ 产物校验。
func (e *BackupExecutor) Run(ctx context.Context, p BackupExecParams) (*BackupRunResult, error) {
	// 1. 工具矩阵校验（method/tool 匹配 + db_type 兼容）
	if err := models.ValidateBackupMethodTool(p.DbType, p.Method, p.Tool); err != nil {
		return nil, err
	}
	// 2. 白名单解析
	toolCfg, err := e.resolveTool(p.Tool)
	if err != nil {
		return nil, err
	}
	// 3. 输入防注入：backup_dir 禁路径穿越；{db} 会被拼进模板参数
	//（如 --result-file={backup_dir}/{db}_{date}.sql、--databases {db}），
	// db 含路径分隔符可借 {db} 实现路径穿越，故拒绝。
	// 注：本执行器为受控内部调用，db/backup_dir 的源头校验（白名单实例/库名）
	// 属 F3/F4 接线层责任，此处为最后一道防御。
	if strings.Contains(p.BackupDir, "..") {
		return nil, fmt.Errorf("backup_dir 非法（禁止路径穿越）: %s", p.BackupDir)
	}
	if strings.ContainsAny(p.Database, "/\\") || strings.Contains(p.Database, "..") {
		return nil, fmt.Errorf("database 名称非法（禁止含路径分隔符/..）: %s", p.Database)
	}
	if err := os.MkdirAll(p.BackupDir, 0o750); err != nil {
		return nil, fmt.Errorf("创建备份产出目录失败: %w", err)
	}

	date := e.now().Format(backupDateLayout)
	args := RenderBackupArgs(toolCfg.Args, p, date)

	ctx, cancel := context.WithTimeout(ctx, e.timeout())
	defer cancel()

	printCMD := MaskBackupCommand(toolCfg.Path, args, p.Password)
	startedAt := e.now()
	e.logf("执行备份命令：%s（超时 %s）", printCMD, e.timeout())

	// 4. 执行（输出流采集，对齐 base.Command 模式，支持环境变量凭据注入）
	lines, err := execBackupCommand(ctx, toolCfg.Path, args, p.Password)
	duration := e.now().Sub(startedAt)
	if err != nil {
		return nil, fmt.Errorf("备份命令执行失败: %w", err)
	}
	// 凭据不落日志红线：输出统一擦除密码
	for i, l := range lines {
		lines[i] = scrubPassword(l, p.Password)
	}
	e.logf("备份命令执行完成，耗时 %s，输出 %d 行", duration, len(lines))

	// 5. 产物校验：backup_dir 中开始时间之后新产出的文件，存在且非空。
	// 校验失败时仍返回部分结果（含已采集输出），供上层落库排查。
	path, size, err := validateBackupArtifacts(p.BackupDir, startedAt)
	partial := &BackupRunResult{
		Tool:        strings.ToLower(strings.TrimSpace(p.Tool)),
		BackupPath:  p.BackupDir,
		OutputLines: lines,
		Duration:    duration,
	}
	if err != nil {
		return partial, fmt.Errorf("备份产物校验失败: %w", err)
	}
	partial.BackupPath = path
	partial.SizeBytes = size
	return partial, nil
}

// execBackupCommand 受控执行外部命令，采集 stdout/stderr 行流。
// 密码经环境变量 MYSQL_PWD 注入（对 libmysqlclient 系工具生效；模板中含
// {password} 占位的工具为参数注入，靠 MaskBackupCommand/scrubPassword 脱敏）。
// 输出经 mutex 收集（无界），避免有界 channel 在输出量大时阻塞死锁。
// 备份类命令无 stdin，转发至 execCommandWithStdin（恢复执行器复用同一
// 受控执行骨架，stdin 供 mysql 客户端导入备份产物）。
func execBackupCommand(ctx context.Context, binary string, args []string, password string) ([]string, error) {
	return execCommandWithStdin(ctx, binary, args, password, nil)
}

// execCommandWithStdin 受控执行外部命令（可注入 stdin），采集 stdout/stderr 行流。
// 执行语义与 execBackupCommand 一致：超时/取消经 ctx 控制；密码经 MYSQL_PWD
// 环境变量注入；stdin 非空时接入命令标准输入（恢复执行器用于导入备份产物）。
func execCommandWithStdin(ctx context.Context, binary string, args []string, password string, stdin io.Reader) ([]string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+password)
	if stdin != nil {
		cmd.Stdin = stdin
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	var mu sync.Mutex
	var lines []string
	var scanErr error
	collect := func(r io.Reader) {
		// Scanner 会交付无换行符的最后一行；超长单行上限 1MB 兼容大体量输出
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, 256*1024), 1024*1024)
		for scanner.Scan() {
			mu.Lock()
			lines = append(lines, scanner.Text())
			mu.Unlock()
		}
		if err := scanner.Err(); err != nil {
			mu.Lock()
			scanErr = err
			mu.Unlock()
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		collect(stdout)
	}()
	go func() {
		defer wg.Done()
		collect(stderr)
	}()

	if err := cmd.Start(); err != nil {
		wg.Wait()
		return nil, err
	}
	wg.Wait() // 进程退出、管道读尽后返回

	mu.Lock()
	out := append([]string(nil), lines...)
	sErr := scanErr
	mu.Unlock()

	// 输出流读取异常（含超长行截断）透出，避免静默丢输出误判成功；
	// 但 ctx 已超时/取消时管道被强制关闭属预期，优先按超时路径处理
	if sErr != nil && ctx.Err() == nil {
		return out, fmt.Errorf("读取备份工具输出流失败: %w", sErr)
	}

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return out, fmt.Errorf("命令超时或被取消: %w", ctx.Err())
		}
		return out, fmt.Errorf("cmd exit: %w", err)
	}
	return out, nil
}

// scannerTextRemainder 已移除：bufio.Scanner 自身会交付无换行符的最后一行

// validateBackupArtifacts 产物校验：遍历 root，统计 since 之后新产出的文件总大小。
// 全部工具统一口径（mysqldump/dumpling 单文件/目录、xtrabackup/br 目录），
// 存在且非空才算成功。返回最新产物路径（单文件返回文件路径，多文件返回目录）与总字节。
func validateBackupArtifacts(root string, since time.Time) (string, int64, error) {
	var total int64
	var newest string
	var newestMod time.Time
	var fileCount int

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(since.Add(-time.Second)) {
			return nil // 忽略执行前已存在的旧文件
		}
		total += info.Size()
		fileCount++
		if info.ModTime().After(newestMod) {
			newestMod = info.ModTime()
			newest = path
		}
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if fileCount == 0 || total == 0 {
		return "", 0, errors.New("backup_dir 中未发现新产出的非空文件")
	}
	if fileCount == 1 {
		return newest, total, nil
	}
	return root, total, nil
}

// ---------- Redis BGSAVE 特例 ----------

// RunRedisBackup Redis 物理备份（RDB）：协议触发 BGSAVE，轮询 rdb_last_bgsave_status。
// 不经外部命令，无白名单/凭据注入面（密码只进 go-redis 连接参数）。
// 本期执行机与 DB 主机同机（无 SSH 执行器），backup_path 记录
// config redis_data_dir/dump.rdb；size_bytes 记 0（远端文件无法本地 stat，
// SSH 执行器属后续演进，届时补齐文件校验）。
func (e *BackupExecutor) RunRedisBackup(ctx context.Context, host string, port int, password string) (*BackupRunResult, error) {
	startedAt := e.now()
	timeout := e.timeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := fmt.Sprintf("%s:%d", host, port)
	rdb := redis.NewClient(&redis.Options{
		Addr:        addr,
		Password:    password,
		DialTimeout: 5 * time.Second,
	})
	defer rdb.Close()

	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("连接 Redis %s 失败: %w", addr, err)
	}

	// BGSAVE 前基线：最后落盘时间（epoch 秒），用于判定本轮 BGSAVE 已完成
	before, err := rdbSaveStatus(ctx, rdb)
	if err != nil {
		return nil, fmt.Errorf("读取 BGSAVE 基线状态失败: %w", err)
	}

	e.logf("触发 Redis BGSAVE：%s", addr)
	if err := rdb.BgSave(ctx).Err(); err != nil {
		return nil, fmt.Errorf("BGSAVE 触发失败: %w", err)
	}

	// 轮询：in_progress=0 且 last_bgsave_status=ok，且"本轮保存已推进"证据成立
	//（见 bgsaveCompleted 注释：last_save_time 推进 或 脏计数归零）
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("BGSAVE 等待超时（%s）", timeout)
		case <-tick.C:
			cur, err := rdbSaveStatus(ctx, rdb)
			if err != nil {
				return nil, fmt.Errorf("轮询 BGSAVE 状态失败: %w", err)
			}
			if !cur.inProgress && cur.status == "ok" && bgsaveCompleted(before, cur) {
				dataDir := e.cfg.RedisDataDir
				if dataDir == "" {
					dataDir = "." // 未配置时退化为相对目录，仅在测试/开发场景
				}
				return &BackupRunResult{
					Tool:        models.BackupToolBgsave,
					BackupPath:  filepath.Join(dataDir, redisDumpFileDefault),
					SizeBytes:   0, // 远端文件，本地无法 stat，见函数注释
					OutputLines: []string{fmt.Sprintf("BGSAVE ok, last_save_time=%d (baseline %d, changes=%d)", cur.lastSaveTime, before.lastSaveTime, cur.changesSinceLastSave)},
					Duration:    e.now().Sub(startedAt),
				}, nil
			}
			if cur.status != "" && cur.status != "ok" && !cur.inProgress {
				return nil, fmt.Errorf("BGSAVE 失败: rdb_last_bgsave_status=%s", cur.status)
			}
		}
	}
}

type rdbSaveState struct {
	inProgress           bool   // rdb_bgsave_in_progress
	lastSaveTime         int64  // rdb_last_save_time（epoch 秒，秒粒度）
	status               string // rdb_last_bgsave_status
	changesSinceLastSave int64  // rdb_changes_since_last_save（距上次落盘的脏数据变更数）
}

// parseRdbSaveStatus 解析 INFO persistence 段（纯函数，离线单测覆盖）
func parseRdbSaveStatus(info string) rdbSaveState {
	var st rdbSaveState
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		k, v, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		switch k {
		case "rdb_bgsave_in_progress":
			st.inProgress = v == "1"
		case "rdb_last_save_time":
			st.lastSaveTime = parseInt64Safe(v)
		case "rdb_last_bgsave_status":
			st.status = v
		case "rdb_changes_since_last_save":
			st.changesSinceLastSave = parseInt64Safe(v)
		}
	}
	return st
}

// bgsaveCompleted 判定"本轮 BGSAVE 已完成落盘"。
//
// 单靠 last_save_time 推进（秒粒度）不可靠：小数据量实例上 BGSAVE 毫秒级完成，
// 若上一轮保存与本轮 BGSAVE 落在同一 epoch 秒（lastSaveTime 不变），该判据永不
// 满足 → 实际成功却挂到 2h 超时。故辅以 rdb_changes_since_last_save 归零作为
// "保存已推进"的等价证据：脏计数归零即代表自本轮保存后无未落盘变更。
//
// 边界说明（可接受的假成功窗口）：基线时脏计数已为 0 且 BGSAVE 同秒完成时，
// last_save_time 不推进、脏计数仍为 0，判据会立即视为完成——此时磁盘上 RDB
// 本就与数据集一致（无脏数据），按成功处理语义安全，不会丢备份。
func bgsaveCompleted(before, cur rdbSaveState) bool {
	return cur.lastSaveTime > before.lastSaveTime || cur.changesSinceLastSave == 0
}

func parseInt64Safe(v string) int64 {
	var n int64
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			break
		}
		n = n*10 + int64(v[i]-'0')
	}
	return n
}

// rdbSaveStatus 经 Redis 协议读取 INFO persistence 并解析
func rdbSaveStatus(ctx context.Context, rdb *redis.Client) (rdbSaveState, error) {
	info, err := rdb.Info(ctx, "persistence").Result()
	if err != nil {
		return rdbSaveState{}, err
	}
	return parseRdbSaveStatus(info), nil
}
