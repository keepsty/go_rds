package services

// 恢复工具执行器测试（阶段 F3，离线，不依赖真实 mysql 客户端）。
//
// 命令执行路径用无害假工具（临时目录 shell 脚本）覆盖模板替换/白名单/
// 凭据注入（MYSQL_PWD）/输出脱敏/超时/产物文件检查/连通性预检；
// TiDB/Redis/物理恢复的范围裁定拒绝分支直接覆盖。

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/config"
)

const testRestorePassword = "R3store-Pass!2026"

func newTestRestoreExecutor(cfg config.RestoreTools) *RestoreExecutor {
	return NewRestoreExecutorWithConfig(cfg)
}

func restoreToolConfig(path string, args []string) config.RestoreTools {
	return config.RestoreTools{
		TimeoutSeconds: 30,
		MySQLClient:    config.BackupTool{Path: path, Args: args},
	}
}

func restoreParams(backupFile string) RestoreExecParams {
	return RestoreExecParams{
		DbType:     "mysql",
		Host:       "10.0.0.8",
		Port:       3307,
		User:       "dba",
		Password:   testRestorePassword,
		Database:   "app",
		BackupFile: backupFile,
	}
}

// startFakeTarget 启动一个本机假 TCP 监听（通过连通性预检，不响应协议——
// 假工具不真正连接目标实例）。
func startFakeTarget(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("start fake target failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
}

func writeRestoreScript(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "fake_mysql.sh")
	script := "#!/bin/sh\n" + body + "\necho restore-ok\n"
	if err := os.WriteFile(path, []byte(script), 0o750); err != nil {
		t.Fatalf("write fake tool failed: %v", err)
	}
	return path
}

func writeBackupFile(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "app_20261220.sql")
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatalf("write backup file failed: %v", err)
	}
	return path
}

// ---------- 范围裁定（db_type 白名单） ----------

func TestRestoreRejectsUnsupportedDbType(t *testing.T) {
	e := newTestRestoreExecutor(restoreToolConfig("/bin/true", nil))
	for _, dbType := range []string{"TiDB", "tidb", "Redis", "ClickHouse", "Doris", ""} {
		_, err := e.RunMySQLLogicalRestore(context.Background(), RestoreExecParams{DbType: dbType})
		if err == nil {
			t.Errorf("db_type %s 应被拒绝（本期仅支持 mysql 逻辑恢复）", dbType)
			continue
		}
		if !strings.Contains(err.Error(), "本期不支持") {
			t.Errorf("db_type %s 错误信息应声明本期不支持，实际 %q", dbType, err.Error())
		}
	}
}

// ---------- 白名单解析 ----------

func TestRestoreRejectsUnconfiguredTool(t *testing.T) {
	e := newTestRestoreExecutor(config.RestoreTools{TimeoutSeconds: 30})
	dir := t.TempDir()
	backup := writeBackupFile(t, dir, "-- dump")
	// 前置检查（产物/连通性）以合法最小值通过，验证白名单红线：
	// 未配置 mysql_client 的 binary path 必须拒绝
	host, port := startFakeTarget(t)
	p := restoreParams(backup)
	p.Host = host
	p.Port = port
	_, err := e.RunMySQLLogicalRestore(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "mysql_client 未配置") {
		t.Fatalf("未配置 mysql_client 应拒绝，实际 %v", err)
	}
}

// ---------- 产物文件检查 ----------

func TestValidateRestoreBackupFile(t *testing.T) {
	dir := t.TempDir()

	emptyFile := filepath.Join(dir, "empty.sql")
	if err := os.WriteFile(emptyFile, nil, 0o640); err != nil {
		t.Fatalf("write empty file failed: %v", err)
	}

	cases := []struct {
		name    string
		path    string
		wantErr string
	}{
		{"路径为空", "", "路径为空"},
		{"路径穿越", dir + "/../escape.sql", "路径穿越"},
		{"文件不存在", filepath.Join(dir, "missing.sql"), "不存在"},
		{"目录产物", dir, "常规文件"},
		{"空文件", emptyFile, "空文件"},
	}
	for _, c := range cases {
		err := validateRestoreBackupFile(c.path)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: 期望错误含 %q，实际 %v", c.name, c.wantErr, err)
		}
	}

	okFile := writeBackupFile(t, dir, "-- dump")
	if err := validateRestoreBackupFile(okFile); err != nil {
		t.Errorf("合法产物不应报错，实际 %v", err)
	}
}

// ---------- 目标库名防注入 ----------

func TestRestoreRejectsDbNameInjection(t *testing.T) {
	dir := t.TempDir()
	script := writeRestoreScript(t, dir, "true")
	backup := writeBackupFile(t, dir, "-- dump")
	cfg := restoreToolConfig(script, []string{"--host={host}", "--port={port}", "--user={user}", "{db}"})
	e := newTestRestoreExecutor(cfg)
	host, port := startFakeTarget(t)

	for _, db := range []string{"a/b", `a\b`, "a..b", "../etc"} {
		p := restoreParams(backup)
		p.Host = host
		p.Port = port
		p.Database = db
		_, err := e.RunMySQLLogicalRestore(context.Background(), p)
		if err == nil || !strings.Contains(err.Error(), "非法") {
			t.Errorf("目标库名 %q 应被拒绝，实际 %v", db, err)
		}
	}
}

// ---------- 连通性预检 ----------

func TestRestoreTargetUnreachable(t *testing.T) {
	dir := t.TempDir()
	script := writeRestoreScript(t, dir, "true")
	backup := writeBackupFile(t, dir, "-- dump")
	cfg := restoreToolConfig(script, []string{"--host={host}"})
	e := newTestRestoreExecutor(cfg)

	// 127.0.0.1:1 本机保留端口（无监听），连接应快速被拒绝
	p := restoreParams(backup)
	p.Host = "127.0.0.1"
	p.Port = 1
	_, err := e.RunMySQLLogicalRestore(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "连通性预检失败") {
		t.Fatalf("目标不可达应中止于连通性预检，实际 %v", err)
	}
}

// ---------- 命令构造 / 凭据注入 / 输出脱敏 / stdin 导入 ----------

func TestRestoreCommandExecution(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "captured.txt")
	script := writeRestoreScript(t, dir, `{
  printf 'pwd=%s\n' "$MYSQL_PWD"
  printf 'args=%s\n' "$*"
  cat
} > "$RESTORE_TEST_OUT" 2>&1
printf 'leak=%s\n' "$MYSQL_PWD"`)

	t.Setenv("RESTORE_TEST_OUT", outFile)
	backup := writeBackupFile(t, dir, "-- mysqldump dump\nINSERT INTO t VALUES (1);\n")

	cfg := restoreToolConfig(script, []string{
		"--host={host}", "--port={port}", "--user={user}", "{db}",
	})
	e := newTestRestoreExecutor(cfg)
	host, port := startFakeTarget(t)

	p := restoreParams(backup)
	p.Host = host
	p.Port = port
	res, err := e.RunMySQLLogicalRestore(context.Background(), p)
	if err != nil {
		t.Fatalf("恢复执行不应失败，实际 %v", err)
	}

	// 命令模板替换（读假工具捕获文件：环境变量注入与参数渲染的事实核查）
	captured, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read captured failed: %v", err)
	}
	text := string(captured)
	if !strings.Contains(text, "pwd="+testRestorePassword) {
		t.Errorf("MYSQL_PWD 应注入真实密码，捕获 %q", text)
	}
	if !strings.Contains(text, fmt.Sprintf("args=--host=%s --port=%d --user=dba app", host, port)) {
		t.Errorf("参数模板占位应全部替换，捕获 %q", text)
	}
	if !strings.Contains(text, "INSERT INTO t VALUES (1);") {
		t.Errorf("备份产物应经 stdin 导入，捕获 %q", text)
	}
	if strings.Contains(text, "{host}") || strings.Contains(text, "{db}") {
		t.Errorf("占位符不应残留在渲染后的命令中，捕获 %q", text)
	}

	// 采集输出脱敏：真实密码必须擦除为 ******
	joined := strings.Join(res.OutputLines, "\n")
	if strings.Contains(joined, testRestorePassword) {
		t.Errorf("输出中不应出现真实密码，实际 %q", joined)
	}
	if !strings.Contains(joined, "leak=******") {
		t.Errorf("密码应擦除为 ******，实际 %q", joined)
	}
	if !strings.Contains(joined, "restore-ok") {
		t.Errorf("工具正常输出应采集，实际 %q", joined)
	}
	if res.Duration <= 0 {
		t.Errorf("执行耗时应为正，实际 %s", res.Duration)
	}
}

// ---------- 出厂模板：不带 {db}（dump 含 USE 语句，客户端自动选库） ----------

func TestRestoreEmptyDatabaseWithoutDbArg(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "captured.txt")
	script := writeRestoreScript(t, dir, `printf 'args=%s\n' "$*" > "$RESTORE_TEST_OUT"
cat > /dev/null`)

	t.Setenv("RESTORE_TEST_OUT", outFile)
	backup := writeBackupFile(t, dir, "-- mysqldump dump with USE statement\nUSE `app`;\n")

	// 与 config.yaml restore_tools.mysql_client 出厂模板同构：不带 {db}
	cfg := restoreToolConfig(script, []string{
		"--host={host}", "--port={port}", "--user={user}",
		"--default-character-set=utf8mb4",
	})
	e := newTestRestoreExecutor(cfg)
	host, port := startFakeTarget(t)

	// 恢复工单不写 Schema → Database 空串（标准用法，不应报 No database selected）
	p := restoreParams(backup)
	p.Host = host
	p.Port = port
	p.Database = ""
	if _, err := e.RunMySQLLogicalRestore(context.Background(), p); err != nil {
		t.Fatalf("空 Database（出厂模板用法）不应失败，实际 %v", err)
	}

	captured, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read captured failed: %v", err)
	}
	text := string(captured)
	want := fmt.Sprintf("args=--host=%s --port=%d --user=dba --default-character-set=utf8mb4", host, port)
	if !strings.Contains(text, want) {
		t.Errorf("渲染参数应为出厂模板形态（无 {db} 残留/无空尾参数），期望含 %q，实际 %q", want, text)
	}
	if strings.Contains(text, "{db}") || strings.Contains(text, "No database selected") {
		t.Errorf("不应出现 {db} 残留或空库参数，实际 %q", text)
	}
}

// ---------- 超时 ----------

func TestRestoreTimeout(t *testing.T) {
	dir := t.TempDir()
	// exec 使 sleep 直接替换 shell 进程：ctx 超时 kill 的即 sleep 本身，
	// 输出管道不会被子进程拖住（普通 `sleep 10` 会留下孤儿进程占住管道）
	script := writeRestoreScript(t, dir, `exec sleep 10`)
	backup := writeBackupFile(t, dir, "-- dump")

	cfg := restoreToolConfig(script, []string{"--host={host}"})
	cfg.TimeoutSeconds = 1
	e := newTestRestoreExecutor(cfg)
	host, port := startFakeTarget(t)

	p := restoreParams(backup)
	p.Host = host
	p.Port = port
	start := time.Now()
	_, err := e.RunMySQLLogicalRestore(context.Background(), p)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("超时命令应报错，实际 %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("超时应在配置窗口附近触发（1s 配置），实际耗时 %s", elapsed)
	}
}
