package services

// 备份工具矩阵执行器测试（阶段 F2，离线，不依赖真实备份工具）。
//
// 真实工具（xtrabackup/br/dumpling）不要求安装：命令执行路径用无害假工具
// （/bin/echo、/bin/true、临时目录 shell 脚本）覆盖模板替换/白名单/凭据脱敏/
// 超时/产物校验；Redis BGSAVE 仅在显式门控（GORDS_TEST_REDIS_ADDR）下对
// 真实实例执行。

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/keepsty/go_rds/internal/config"
)

const testBackupPassword = "S3cr3t-Pass!2026"

func newTestBackupExecutor(t *testing.T, cfg config.BackupTools) *BackupExecutor {
	t.Helper()
	e := NewBackupExecutorWithConfig(cfg)
	e.now = time.Now // 真实时钟（产物校验依赖文件 mtime）
	return e
}

func toolConfig(path string, args []string) config.BackupTools {
	tool := config.BackupTool{Path: path, Args: args}
	return config.BackupTools{
		TimeoutSeconds:  30,
		RedisDataDir:    "/var/lib/redis",
		MySQLMysqldump:  tool,
		MySQLXtrabackup: tool,
		TidbBr:          tool,
		TidbDumpling:    tool,
	}
}

// ---------- 命令模板 ----------

func TestRenderBackupArgs(t *testing.T) {
	tmpl := []string{
		"--host={host}", "--port={port}", "--user={user}",
		"--databases", "{db}",
		"--result-file={backup_dir}/{db}_{date}.sql",
		"--password={password}",
	}
	p := BackupExecParams{
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: "/data/backup", Method: "logical", Tool: "mysqldump",
	}
	args := RenderBackupArgs(tmpl, p, "20261220_120000")

	want := []string{
		"--host=10.0.0.8", "--port=3306", "--user=dba",
		"--databases", "app",
		"--result-file=/data/backup/app_20261220_120000.sql",
		"--password=" + testBackupPassword,
	}
	if len(args) != len(want) {
		t.Fatalf("渲染参数数量不符: %d", len(args))
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("参数[%d]不符: got %q want %q", i, args[i], want[i])
		}
	}

	// 未识别的占位符原样保留（不吞掉用户数据）
	kept := RenderBackupArgs([]string{"--x={unknown}"}, p, "d")
	if kept[0] != "--x={unknown}" {
		t.Fatalf("未知占位符应原样保留: %q", kept[0])
	}

	// 单遍替换回归：值本身含占位串（如 backup_dir 内嵌 "{date}"）不得被二次展开
	p2 := p
	p2.BackupDir = "/data/{date}"
	rendered := RenderBackupArgs([]string{"--result-file={backup_dir}/{db}_{date}.sql"}, p2, "20261220")
	want2 := "--result-file=/data/{date}/app_20261220.sql"
	if rendered[0] != want2 {
		t.Fatalf("值内占位串应保留原样（单遍替换）: got %q want %q", rendered[0], want2)
	}
}

func TestMaskBackupCommand_NoPasswordLeak(t *testing.T) {
	args := []string{"--host=10.0.0.8", "--password={password}", "--extra"}
	masked := MaskBackupCommand("/usr/bin/dumpling", args, testBackupPassword)
	if strings.Contains(masked, testBackupPassword) {
		t.Fatalf("脱敏命令行泄漏密码: %s", masked)
	}
	if !strings.Contains(masked, "******") {
		t.Fatalf("脱敏命令行应含打码标记: %s", masked)
	}

	// 真实密码已渲染进参数的场景（占位替换后误用）也应整体打码
	rendered := RenderBackupArgs(args, BackupExecParams{Password: testBackupPassword}, "d")
	masked2 := MaskBackupCommand("/usr/bin/dumpling", rendered, testBackupPassword)
	if strings.Contains(masked2, testBackupPassword) {
		t.Fatalf("真实密码未被打码: %s", masked2)
	}
}

func TestScrubPassword_OutputLines(t *testing.T) {
	lines := []string{
		"dumping table t1",
		"running: --password=" + testBackupPassword,
		"-p" + testBackupPassword,
	}
	for i, l := range lines {
		scrubbed := scrubPassword(l, testBackupPassword)
		if strings.Contains(scrubbed, testBackupPassword) {
			t.Fatalf("输出行[%d]泄漏密码: %s", i, scrubbed)
		}
	}
}

// ---------- 白名单 ----------

func TestResolveToolWhitelist(t *testing.T) {
	cfg := config.BackupTools{
		MySQLMysqldump:  config.BackupTool{Path: "/usr/bin/mysqldump", Args: []string{"--host={host}"}},
		MySQLXtrabackup: config.BackupTool{Path: "/usr/bin/xtrabackup"},
		TidbBr:          config.BackupTool{Path: "/usr/local/bin/br"},
		TidbDumpling:    config.BackupTool{Path: "/usr/local/bin/dumpling"},
	}
	e := newTestBackupExecutor(t, cfg)

	for _, tool := range []string{"mysqldump", "xtrabackup", "br", "dumpling"} {
		if _, err := e.resolveTool(tool); err != nil {
			t.Fatalf("白名单工具 %s 应可用: %v", tool, err)
		}
	}
	// 未注册工具拒绝（含 bgsave——走协议触发不经此路径；含任意外部输入）
	for _, tool := range []string{"bgsave", "rm", "/bin/sh", "echo", ""} {
		if _, err := e.resolveTool(tool); err == nil {
			t.Fatalf("非白名单工具 %q 应被拒绝", tool)
		}
	}

	// 注册了 key 但未配 path 同样拒绝
	e2 := newTestBackupExecutor(t, config.BackupTools{})
	if _, err := e2.resolveTool("mysqldump"); err == nil {
		t.Fatalf("未配置 path 的工具应被拒绝")
	}
}

// ---------- 执行路径（假工具） ----------

func TestRunBackupTool_TemplateAndCredentialRedLine(t *testing.T) {
	echoBin, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("本机无 /bin/echo")
	}
	backupDir := t.TempDir()
	cfg := toolConfig(echoBin, []string{
		"--host={host}", "--port={port}", "--user={user}", "--db={db}",
		"--backup-dir={backup_dir}/{date}",
	})
	e := newTestBackupExecutor(t, cfg)

	// echo 不落盘 → 产物校验失败，但返回部分结果（含已采集输出）供断言
	res, err := e.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: backupDir,
	})
	if err == nil || !strings.Contains(err.Error(), "产物校验失败") {
		t.Fatalf("echo 不落盘应产物校验失败: %v", err)
	}
	if res == nil {
		t.Fatalf("产物校验失败应返回部分结果")
	}
	joined := strings.Join(res.OutputLines, "\n")
	for _, want := range []string{"--host=10.0.0.8", "--port=3306", "--user=dba", "--db=app", backupDir} {
		if !strings.Contains(joined, want) {
			t.Fatalf("输出应含渲染后的参数 %q: %s", want, joined)
		}
	}
	// 凭据不落日志红线：密码经 MYSQL_PWD 环境变量注入，模板与输出均不含密码
	if strings.Contains(joined, testBackupPassword) {
		t.Fatalf("捕获输出含密码，违反红线: %s", joined)
	}
}

func TestRunBackupTool_PasswordPlaceholderMaskedInCapture(t *testing.T) {
	echoBin, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("本机无 /bin/echo")
	}
	cfg := toolConfig(echoBin, []string{"--password={password}", "backup-done"})
	e := newTestBackupExecutor(t, cfg)

	// dumpling/br 类工具：模板含 {password} 占位（Go 实现不读 MYSQL_PWD）
	res, err := e.Run(context.Background(), BackupExecParams{
		DbType: "tidb", Method: "logical", Tool: "dumpling",
		Host: "10.0.0.9", Port: 4000, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "产物校验失败") {
		t.Fatalf("echo 不落盘应产物校验失败: %v", err)
	}
	if res == nil {
		t.Fatalf("产物校验失败应返回部分结果")
	}
	// 红线断言：采集输出（已擦除密码）不得含密码
	joined := strings.Join(res.OutputLines, "\n")
	if strings.Contains(joined, testBackupPassword) {
		t.Fatalf("采集输出含密码，违反红线: %s", joined)
	}
	if !strings.Contains(joined, "--password=******") {
		t.Fatalf("密码参数应被擦除为 ******: %s", joined)
	}
}

func TestRunBackupTool_Timeout(t *testing.T) {
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("本机无 sleep")
	}
	cfg := toolConfig(sleepBin, []string{"30"})
	cfg.TimeoutSeconds = 1
	e := newTestBackupExecutor(t, cfg)

	start := time.Now()
	_, err = e.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: t.TempDir(),
	})
	if err == nil {
		t.Fatalf("超时应返回错误")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("错误应标明超时: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("超时未及时终止命令: %s", elapsed)
	}
}

func TestRunBackupTool_ArtifactValidation(t *testing.T) {
	backupDir := t.TempDir()
	script := filepath.Join(t.TempDir(), "fake_xtrabackup.sh")
	// 假工具：在 backup_dir 写两个非空文件
	content := "#!/bin/sh\nprintf 'backup-data-001' > \"$1/backup-mydata.cnf\"\nprintf 'ibdata-002' > \"$1/ibdata1\"\n"
	if err := os.WriteFile(script, []byte(content), 0o750); err != nil {
		t.Fatalf("写假工具失败: %v", err)
	}
	cfg := toolConfig(script, []string{"{backup_dir}"})
	e := newTestBackupExecutor(t, cfg)

	res, err := e.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "physical", Tool: "xtrabackup",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, BackupDir: backupDir,
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if res.SizeBytes != int64(len("backup-data-001")+len("ibdata-002")) {
		t.Fatalf("产物大小不符: got %d", res.SizeBytes)
	}
	if res.BackupPath != backupDir {
		t.Fatalf("多文件产物应返回目录: %s", res.BackupPath)
	}

	// 单文件产物（backup_dir 内仅一个新文件）返回文件路径
	script2 := filepath.Join(t.TempDir(), "fake_mysqldump.sh")
	content2 := "#!/bin/sh\nprintf 'CREATE TABLE t;' > \"$1/dump.sql\"\n"
	if err := os.WriteFile(script2, []byte(content2), 0o750); err != nil {
		t.Fatalf("写假工具失败: %v", err)
	}
	cfg2 := toolConfig(script2, []string{"{backup_dir}"})
	e2 := newTestBackupExecutor(t, cfg2)
	singleDir := t.TempDir()
	res2, err := e2.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: singleDir,
	})
	if err != nil {
		t.Fatalf("单文件产物执行失败: %v", err)
	}
	if res2.BackupPath != filepath.Join(singleDir, "dump.sql") {
		t.Fatalf("单文件产物应返回文件路径: %s", res2.BackupPath)
	}

	// 空产物（true 不写文件）应校验失败
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("本机无 true")
	}
	e3 := newTestBackupExecutor(t, toolConfig(trueBin, nil))
	_, err = e3.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password: testBackupPassword, Database: "app",
		BackupDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "产物校验失败") {
		t.Fatalf("空产物应校验失败: %v", err)
	}
}

func TestRunBackupTool_MatrixRejectBeforeExec(t *testing.T) {
	echoBin, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("本机无 echo")
	}
	// mysql physical 只允许 xtrabackup：br 即使注册成功也应在矩阵校验被拒，
	// 不进入命令执行（白名单/矩阵双闸门）
	cfg := toolConfig(echoBin, []string{"should-not-run"})
	cfg.TidbBr = config.BackupTool{Path: echoBin, Args: []string{"br-ran"}}
	e := newTestBackupExecutor(t, cfg)

	res, err := e.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "physical", Tool: "br",
		Host: "10.0.0.8", Port: 3306, User: "dba",
		Password:  testBackupPassword,
		BackupDir: t.TempDir(),
	})
	if err == nil {
		t.Fatalf("矩阵不匹配应拒绝: %+v", res)
	}
	if res != nil {
		t.Fatalf("拒绝时不应返回结果")
	}

	// 大量输出不阻塞（回归：无界收集，防有界 channel 死锁）；echo 不落盘
	// → 产物校验失败属预期，重点是执行路径不死锁
	many := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		many = append(many, "line")
	}
	e2 := newTestBackupExecutor(t, toolConfig(echoBin, many))
	_, err = e2.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: "h", Port: 3306, User: "u",
		Password: testBackupPassword, Database: "d",
		BackupDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "产物校验失败") {
		t.Fatalf("echo 不落盘应产物校验失败: %v", err)
	}
}

// ---------- {db} 占位符注入防御 ----------

func TestRunBackupTool_RejectsPathTraversalInDBName(t *testing.T) {
	echoBin, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("本机无 echo")
	}
	e := newTestBackupExecutor(t, toolConfig(echoBin, []string{
		"--result-file={backup_dir}/{db}_{date}.sql",
	}))
	// {db} 被拼进模板参数，含路径分隔符可借其穿越出 backup_dir，必须拒绝
	for _, bad := range []string{"../../etc/passwd", "a/b", `a\b`, ".."} {
		res, err := e.Run(context.Background(), BackupExecParams{
			DbType: "mysql", Method: "logical", Tool: "mysqldump",
			Host: "10.0.0.8", Port: 3306, User: "dba",
			Password: testBackupPassword, Database: bad,
			BackupDir: t.TempDir(),
		})
		if err == nil || !strings.Contains(err.Error(), "database 名称非法") {
			t.Fatalf("db=%q 应被拒绝: err=%v res=%+v", bad, err, res)
		}
		if res != nil {
			t.Fatalf("db=%q 拒绝时不应返回结果", bad)
		}
	}
}

func TestRunBackupTool_RejectsPathTraversalInBackupDir(t *testing.T) {
	echoBin, err := exec.LookPath("echo")
	if err != nil {
		t.Skip("本机无 echo")
	}
	e := newTestBackupExecutor(t, toolConfig(echoBin, []string{"--result-file={backup_dir}/{db}_{date}.sql"}))
	for _, bad := range []string{"/data/../etc", "backup/../../etc", ".."} {
		res, err := e.Run(context.Background(), BackupExecParams{
			DbType: "mysql", Method: "logical", Tool: "mysqldump",
			Host: "10.0.0.8", Port: 3306, User: "dba",
			Password: testBackupPassword, Database: "app",
			BackupDir: bad,
		})
		if err == nil || !strings.Contains(err.Error(), "backup_dir 非法") {
			t.Fatalf("backup_dir=%q 应被拒绝: err=%v res=%+v", bad, err, res)
		}
		if res != nil {
			t.Fatalf("backup_dir=%q 拒绝时不应返回结果", bad)
		}
	}
}

// ---------- 真实 mysqldump 门控测试 ----------
//
// 门控：GORDS_TEST_MYSQLDUMP_PATH 指向真实 mysqldump 二进制（宿主机常见无安装，
// mysqldump 多在 mysql 容器内——未设置即 Skip，不失败）。
// MySQL 连接复用 GORDS_TEST_MYSQL_DSN（缺省 root:123123@127.0.0.1:3306，与
// dao/mysql 门控测试一致）：在独立临时库建 1 张小表灌 2 行，经执行器真实执行
// 一次逻辑备份，断言产物存在非空、size_bytes>0、凭据（MYSQL_PWD 注入）不出现在
// 采集输出中。用后整库删除，不触碰真实业务库数据。

const mysqldumpTestDBName = "go_rds_backup_dump_test"

type mysqldumpConnInfo struct {
	user, pass, host string
	port             int
}

// parseTestDSN 拆门控 DSN（user:pass@tcp(host:port)/...，仅测试用，格式受限）
func parseTestDSN(dsn string) mysqldumpConnInfo {
	var info mysqldumpConnInfo
	at := strings.Index(dsn, "@")
	if at > 0 {
		cred := dsn[:at]
		if c := strings.Index(cred, ":"); c >= 0 {
			info.user, info.pass = cred[:c], cred[c+1:]
		}
	}
	if i := strings.Index(dsn, "tcp("); i >= 0 {
		hp := dsn[i+4:]
		if j := strings.Index(hp, ")"); j >= 0 {
			hp = hp[:j]
			if c := strings.LastIndex(hp, ":"); c >= 0 {
				info.host, info.port = hp[:c], atoiSafe(hp[c+1:])
			} else {
				info.host, info.port = hp, 3306
			}
		}
	}
	return info
}

func TestRunBackupTool_RealMysqldump_Gate(t *testing.T) {
	dumpBin := os.Getenv("GORDS_TEST_MYSQLDUMP_PATH")
	if dumpBin == "" {
		t.Skip("需要 GORDS_TEST_MYSQLDUMP_PATH 指向真实 mysqldump 才执行")
	}
	if _, err := os.Stat(dumpBin); err != nil {
		t.Skipf("mysqldump 二进制不可访问 %s: %v", dumpBin, err)
	}

	dsn := os.Getenv("GORDS_TEST_MYSQL_DSN")
	if dsn == "" {
		dsn = "root:123123@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=True&loc=Local"
	}
	conn := parseTestDSN(dsn)
	if conn.host == "" {
		t.Fatalf("无法从 DSN 解析连接信息: %s", dsn)
	}

	// 临时库夹具：1 张小表 2 行
	root, err := sqlx.Connect("mysql", dsn)
	if err != nil {
		t.Skipf("本地 MySQL 不可用，跳过真实 mysqldump 测试: %v", err)
	}
	defer root.Close()
	if _, err := root.Exec("DROP DATABASE IF EXISTS " + mysqldumpTestDBName); err != nil {
		t.Fatalf("清理临时库失败: %v", err)
	}
	if _, err := root.Exec("CREATE DATABASE " + mysqldumpTestDBName + " CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("创建临时库失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec("DROP DATABASE " + mysqldumpTestDBName)
	})
	if _, err := root.Exec("CREATE TABLE " + mysqldumpTestDBName + ".t_small (id INT PRIMARY KEY, name VARCHAR(64))"); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := root.Exec("INSERT INTO " + mysqldumpTestDBName + ".t_small VALUES (1,'alpha'),(2,'beta')"); err != nil {
		t.Fatalf("灌数失败: %v", err)
	}

	// 经执行器真实执行逻辑备份（密码经 MYSQL_PWD 环境变量注入）
	cfg := toolConfig(dumpBin, []string{
		"--host={host}",
		"--port={port}",
		"--user={user}",
		"--single-transaction",
		"--databases",
		"{db}",
		"--result-file={backup_dir}/{db}_{date}.sql",
	})
	e := newTestBackupExecutor(t, cfg)
	backupDir := t.TempDir()
	res, err := e.Run(context.Background(), BackupExecParams{
		DbType: "mysql", Method: "logical", Tool: "mysqldump",
		Host: conn.host, Port: conn.port, User: conn.user,
		Password: conn.pass, Database: mysqldumpTestDBName,
		BackupDir: backupDir,
	})
	if err != nil {
		t.Fatalf("真实 mysqldump 备份失败: %v\n输出: %s", err, strings.Join(res.OutputLines, "\n"))
	}

	// 产物断言：存在且非空、size_bytes>0
	info, err := os.Stat(res.BackupPath)
	if err != nil {
		t.Fatalf("备份产物应存在: %v", err)
	}
	if info.Size() == 0 || res.SizeBytes == 0 {
		t.Fatalf("备份产物应非空: file=%d size_bytes=%d", info.Size(), res.SizeBytes)
	}
	if !strings.Contains(res.BackupPath, mysqldumpTestDBName) {
		t.Fatalf("产物路径应含库名: %s", res.BackupPath)
	}
	// 内容抽查：dump 应含建表语句
	content, err := os.ReadFile(res.BackupPath)
	if err != nil {
		t.Fatalf("读取产物失败: %v", err)
	}
	if !strings.Contains(string(content), "CREATE TABLE") || !strings.Contains(string(content), "t_small") {
		t.Fatalf("产物应含建表语句与表名")
	}
	// 凭据红线：真实工具输出中不得出现密码
	if strings.Contains(strings.Join(res.OutputLines, "\n"), conn.pass) {
		t.Fatalf("真实 mysqldump 采集输出含密码，违反红线")
	}
}

// ---------- Redis BGSAVE ----------

func TestParseRdbSaveStatus(t *testing.T) {
	info := "# Persistence\n" +
		"loading:0\n" +
		"rdb_changes_since_last_save:0\n" +
		"rdb_bgsave_in_progress:0\n" +
		"rdb_last_save_time:1768900000\n" +
		"rdb_last_bgsave_status:ok\n" +
		"rdb_last_bgsave_time_sec:1\n"
	st := parseRdbSaveStatus(info)
	if st.inProgress || st.lastSaveTime != 1768900000 || st.status != "ok" || st.changesSinceLastSave != 0 {
		t.Fatalf("解析不符: %+v", st)
	}

	st2 := parseRdbSaveStatus("rdb_bgsave_in_progress:1\nrdb_last_bgsave_status:ok\n")
	if !st2.inProgress {
		t.Fatalf("in_progress 应为 true: %+v", st2)
	}

	st3 := parseRdbSaveStatus("rdb_last_bgsave_status:err\nrdb_last_save_time:abc\nrdb_changes_since_last_save:7")
	if st3.status != "err" || st3.lastSaveTime != 0 || st3.changesSinceLastSave != 7 {
		t.Fatalf("异常值解析不符: %+v", st3)
	}
}

// TestBgsaveCompleted 同秒完成判据（小数据量实例场景）：
// BGSAVE 毫秒级完成，last_save_time 为秒粒度，与本轮同秒时旧判据永不满足 →
// 实际成功挂到 2h 超时。修复后辅以 rdb_changes_since_last_save 归零判据。
func TestBgsaveCompleted(t *testing.T) {
	// 场景 1（修复目标）：上一轮保存与本轮 BGSAVE 同 epoch 秒完成，
	// last_save_time 不推进；基线脏 3 条 → 完成后归零，应判完成
	before := rdbSaveState{inProgress: false, lastSaveTime: 1768900000, status: "ok", changesSinceLastSave: 3}
	cur := rdbSaveState{inProgress: false, lastSaveTime: 1768900000, status: "ok", changesSinceLastSave: 0}
	if !bgsaveCompleted(before, cur) {
		t.Fatalf("同秒完成+脏计数归零应判定完成（否则假超时 2h）")
	}

	// 场景 2：last_save_time 正常推进（跨秒完成），即使脏计数已又有写入也应判完成
	cur2 := rdbSaveState{inProgress: false, lastSaveTime: 1768900001, status: "ok", changesSinceLastSave: 2}
	if !bgsaveCompleted(before, cur2) {
		t.Fatalf("last_save_time 推进应判定完成")
	}

	// 场景 3：仍在进行中（in_progress=1），即使脏计数为 0 也不判完成
	cur3 := rdbSaveState{inProgress: true, lastSaveTime: before.lastSaveTime, status: "ok", changesSinceLastSave: 0}
	// bgsaveCompleted 不看 in_progress（由调用方前置检查），此处仅验证纯函数语义
	if !bgsaveCompleted(before, cur3) {
		t.Fatalf("纯函数判据与 in_progress 解耦")
	}

	// 场景 4：基线时脏计数已为 0（安静实例）且同秒完成——可接受窗口，
	// RDB 本就与数据集一致，按完成处理
	before4 := rdbSaveState{lastSaveTime: 1768900000, status: "ok", changesSinceLastSave: 0}
	cur4 := rdbSaveState{lastSaveTime: 1768900000, status: "ok", changesSinceLastSave: 0}
	if !bgsaveCompleted(before4, cur4) {
		t.Fatalf("安静实例同秒完成应判定完成（RDB 已与数据集一致）")
	}

	// 场景 5：脏计数未归零且时间未推进 → 未完成（BGSAVE 进行中）
	cur5 := rdbSaveState{lastSaveTime: before.lastSaveTime, status: "ok", changesSinceLastSave: 5}
	if bgsaveCompleted(before, cur5) {
		t.Fatalf("脏计数未归零且时间未推进不应判定完成")
	}
}

// TestRunRedisBackup_RealGate 门控真库：GORDS_TEST_REDIS_ADDR=host:port
// （可选 GORDS_TEST_REDIS_PASSWORD）时对真实 Redis 执行 BGSAVE。
func TestRunRedisBackup_RealGate(t *testing.T) {
	addr := os.Getenv("GORDS_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("需要 GORDS_TEST_REDIS_ADDR 才对真实 Redis 执行 BGSAVE")
	}
	var host string
	var port int
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host = addr[:i]
		port = atoiSafe(addr[i+1:])
	} else {
		host, port = addr, 6379
	}
	e := newTestBackupExecutor(t, config.BackupTools{TimeoutSeconds: 60, RedisDataDir: t.TempDir()})
	res, err := e.RunRedisBackup(context.Background(), host, port, os.Getenv("GORDS_TEST_REDIS_PASSWORD"))
	if err != nil {
		t.Fatalf("BGSAVE 失败: %v", err)
	}
	if res.Tool != "bgsave" || res.BackupPath == "" {
		t.Fatalf("BGSAVE 结果不符: %+v", res)
	}
	t.Logf("BGSAVE 完成: backup_path=%s", res.BackupPath)
}

func atoiSafe(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return n
		}
		n = n*10 + int(s[i]-'0')
	}
	return n
}
