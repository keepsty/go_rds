package execute

// 恢复工单执行器分发路由测试（阶段 F3，离线）。
//
// 覆盖：
//   - DBType=MySQL + SQLType=RESTORE 分发到恢复执行器（ExecuteMySQLRestore），
//     元数据 JSON 解析失败路径（不触 DB，可离线验证路由真实性）；
//   - TiDB / ClickHouse 的 RESTORE 分支显式拒绝（本期范围裁定）。

import (
	"errors"
	"strings"
	"testing"

	"github.com/keepsty/go_rds/internal/orders/api/base"
)

func TestMySQLDispatchRestore(t *testing.T) {
	config := &base.DBConfig{
		DBType:  "MySQL",
		SQLType: "RESTORE",
		SQL:     "这不是JSON",
	}
	api, err := NewExecuteSQLAPI(config)
	if err != nil {
		t.Fatalf("MySQL+RESTORE 应成功创建执行器，实际 %v", err)
	}
	_, err = api.Run()
	if err == nil {
		t.Fatal("非法元数据 JSON 应返回错误")
	}
	if !errors.As(err, &base.SQLExecuteError{}) {
		t.Errorf("应包装为 SQLExecuteError（任务落 FAILED），实际 %T", err)
	}
	if !strings.Contains(err.Error(), "恢复元数据解析失败") {
		t.Errorf("错误应来自恢复执行器元数据解析，实际 %q", err.Error())
	}
}

func TestMySQLDispatchRestoreMissingRecordID(t *testing.T) {
	config := &base.DBConfig{
		DBType:  "MySQL",
		SQLType: "RESTORE",
		SQL:     `{"restore_scope":"无backup_record_id"}`,
	}
	api, err := NewExecuteSQLAPI(config)
	if err != nil {
		t.Fatalf("执行器创建失败: %v", err)
	}
	_, err = api.Run()
	if err == nil || !strings.Contains(err.Error(), "backup_record_id") {
		t.Fatalf("缺 backup_record_id 应拒绝，实际 %v", err)
	}
}

func TestTiDBDispatchRestoreRejected(t *testing.T) {
	config := &base.DBConfig{
		DBType:  "TiDB",
		SQLType: "RESTORE",
	}
	api, err := NewExecuteSQLAPI(config)
	if err != nil {
		t.Fatalf("执行器创建失败: %v", err)
	}
	_, err = api.Run()
	if err == nil || !strings.Contains(err.Error(), "本期不支持") {
		t.Fatalf("TiDB RESTORE 应显式拒绝（Lightning 属后续演进），实际 %v", err)
	}
}

func TestClickHouseDispatchRestoreRejected(t *testing.T) {
	config := &base.DBConfig{
		DBType:  "ClickHouse",
		SQLType: "RESTORE",
	}
	api, err := NewExecuteSQLAPI(config)
	if err != nil {
		t.Fatalf("执行器创建失败: %v", err)
	}
	_, err = api.Run()
	if err == nil || !strings.Contains(err.Error(), "本期不支持") {
		t.Fatalf("ClickHouse RESTORE 应显式拒绝，实际 %v", err)
	}
}
