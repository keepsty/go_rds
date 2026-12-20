package config

// 备份工具矩阵配置段解析测试（阶段 F2）：
// 用 viper 解析仓库根 config.yaml，断言 backup_tools 段结构与模板占位符完整，
// 防止配置文件语法/键名回归。

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestParseBackupToolsFromYaml(t *testing.T) {
	v := viper.New()
	v.SetConfigFile("../../config.yaml")
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("解析 config.yaml 失败: %v", err)
	}
	var cfg Configuration
	if err := v.Unmarshal(&cfg); err != nil {
		t.Fatalf("反序列化配置失败: %v", err)
	}

	bt := cfg.BackupTools
	if bt.TimeoutSeconds <= 0 {
		t.Fatalf("timeout_seconds 应为正数, got %d", bt.TimeoutSeconds)
	}
	if bt.RedisDataDir == "" {
		t.Fatalf("redis_data_dir 不应为空")
	}

	registered := map[string]BackupTool{
		"mysql_mysqldump":  bt.MySQLMysqldump,
		"mysql_xtrabackup": bt.MySQLXtrabackup,
		"tidb_br":          bt.TidbBr,
		"tidb_dumpling":    bt.TidbDumpling,
	}
	for name, tool := range registered {
		if tool.Path == "" {
			t.Fatalf("%s.path 不应为空", name)
		}
		if !strings.HasPrefix(tool.Path, "/") {
			t.Fatalf("%s.path 应为绝对路径: %s", name, tool.Path)
		}
		if len(tool.Args) == 0 {
			t.Fatalf("%s.args 不应为空", name)
		}
	}

	// 关键占位符抽查
	if !containsArg(bt.MySQLMysqldump.Args, "--host={host}") {
		t.Fatalf("mysqldump 模板应含 {host} 占位: %v", bt.MySQLMysqldump.Args)
	}
	if !containsArg(bt.MySQLXtrabackup.Args, "--backup") {
		t.Fatalf("xtrabackup 模板应含 --backup: %v", bt.MySQLXtrabackup.Args)
	}
	if !containsArg(bt.TidbDumpling.Args, "--password={password}") {
		t.Fatalf("dumpling 模板应含 {password} 占位（Go 实现不读 MYSQL_PWD）: %v", bt.TidbDumpling.Args)
	}
	if !containsArg(bt.TidbBr.Args, "backup") {
		t.Fatalf("br 模板应以 backup 子命令开头: %v", bt.TidbBr.Args)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
