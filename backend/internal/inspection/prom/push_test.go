package prom

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testDBSeq 测试库序号（命名共享内存库，理由见 api 包同型注释）。
var testDBSeq int

func newTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	testDBSeq++
	dsn := fmt.Sprintf("file:prom_test_db_%d?mode=memory&cache=shared", testDBSeq)
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&PushState{}))
	return db
}

// fakeClient HTTP 客户端假实现：记录请求，按预设返回。
type fakeClient struct {
	status int
	err    error
	reqs   []*http.Request
	bodies []string
}

func (f *fakeClient) Do(req *http.Request) (*http.Response, error) {
	f.reqs = append(f.reqs, req)
	body, _ := io.ReadAll(req.Body)
	f.bodies = append(f.bodies, string(body))
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func newTestPusher(url, job string, client *fakeClient) *Pusher {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	return &Pusher{URL: url, Job: job, now: func() time.Time { return now }, client: client}
}

func TestRenderMetricsSnapshot(t *testing.T) {
	active := []RiskFinding{
		{Component: "MySQL", Category: "slow_queries", Fingerprint: "abc", Name: "MYSQL-SLOW-002", Severity: "critical"},
		{Component: "MySQL", Category: "locks", Fingerprint: "def", Name: "MYSQL-LOCK-004", Severity: "critical"},
	}
	cleared := []RiskFinding{
		{Component: "MySQL", Category: "connections", Fingerprint: "ghi", Name: "MYSQL-CONN-001", Severity: "critical"},
	}
	body := RenderMetrics("mysql-1", active, cleared)

	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	require.Len(t, lines, 4) // TYPE 头 + 2 条活跃(1) + 1 条消失(0)
	assert.Equal(t, "# TYPE db_inspector_risk_finding gauge", lines[0])
	assert.Contains(t, body, `db_inspector_risk_finding{instance="mysql-1",component="MySQL",category="slow_queries",name="MYSQL-SLOW-002",severity="critical"} 1`)
	assert.Contains(t, body, `db_inspector_risk_finding{instance="mysql-1",component="MySQL",category="locks",name="MYSQL-LOCK-004",severity="critical"} 1`)
	// 消失项推 0 清除。
	assert.Contains(t, body, `db_inspector_risk_finding{instance="mysql-1",component="MySQL",category="connections",name="MYSQL-CONN-001",severity="critical"} 0`)

	// 幂等：同输入字节级一致。
	assert.Equal(t, body, RenderMetrics("mysql-1", active, cleared))
}

func TestRenderMetricsLabelEscape(t *testing.T) {
	active := []RiskFinding{
		{Component: "My\\SQL", Category: "cat\"egory", Fingerprint: "fp", Name: "R\n1", Severity: "critical"},
	}
	body := RenderMetrics(`host"1\2`, active, nil)
	// 反斜杠/引号/换行按 exposition 规范转义。
	assert.Contains(t, body, `instance="host\"1\\2"`)
	assert.Contains(t, body, `component="My\\SQL"`)
	assert.Contains(t, body, `category="cat\"egory"`)
	assert.Contains(t, body, `name="R\n1"`)
}

func TestRenderMetricsEmpty(t *testing.T) {
	body := RenderMetrics("h", nil, nil)
	assert.Equal(t, "# TYPE db_inspector_risk_finding gauge\n", body)
}

func TestPushDisabledWhenURLEmpty(t *testing.T) {
	db := newTestDB(t)
	client := &fakeClient{status: 200}
	p := newTestPusher("", "db_inspector", client) // URL 空 = 禁用

	err := PushRiskFindings(context.Background(), db, p, 1, "h", "MySQL", []RiskFinding{
		{Component: "MySQL", Category: "c", Fingerprint: "f", Name: "R", Severity: "critical"},
	})
	require.NoError(t, err)
	assert.Empty(t, client.reqs) // 不发请求

	var count int64
	require.NoError(t, db.Model(&PushState{}).Count(&count).Error)
	assert.Equal(t, int64(0), count) // 不写状态
}

func TestPushActiveThenClear(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	client := &fakeClient{status: 200}
	p := newTestPusher("http://pg:9091", "db_inspector", client)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)

	active := []RiskFinding{
		{Component: "MySQL", Category: "slow_queries", Fingerprint: "fp1", Name: "MYSQL-SLOW-002", Severity: "critical"},
	}

	// 第一轮：推送 1，状态落库。
	require.NoError(t, PushRiskFindings(ctx, db, p, 1, "mysql-1", "MySQL", active))
	require.Len(t, client.reqs, 1)
	assert.Equal(t, "PUT", client.reqs[0].Method)
	assert.Equal(t, "http://pg:9091/metrics/job/db_inspector/instance/mysql-1", client.reqs[0].URL.String())
	assert.Contains(t, client.bodies[0], "category=\"slow_queries\"")

	var row PushState
	require.NoError(t, db.Where("instance_id = ?", 1).First(&row).Error)
	assert.Equal(t, "fp1", row.Fingerprint)
	assert.Equal(t, "MYSQL-SLOW-002", row.RuleID)
	// SQLite 往返丢失时区 Location，用 Equal（比较时刻值）而非 ==。
	assert.True(t, now.Equal(row.LastSeenAt))
	assert.True(t, now.Equal(row.LastPushedAt))

	// 第二轮：finding 消失 → 状态行集合差得 cleared，推 0，状态行删除。
	require.NoError(t, PushRiskFindings(ctx, db, p, 1, "mysql-1", "MySQL", nil))
	require.Len(t, client.reqs, 2)
	assert.Contains(t, client.bodies[1], "category=\"slow_queries\"")
	assert.Contains(t, client.bodies[1], "} 0")

	var count int64
	require.NoError(t, db.Model(&PushState{}).Where("instance_id = ?", 1).Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestPushStateUpsertRoundTrip(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	client := &fakeClient{status: 200}
	p := newTestPusher("http://pg:9091", "", client)

	active := []RiskFinding{
		{Component: "TiDB", Category: "ddl", Fingerprint: "fp9", Name: "TIDB-DDL-001", Severity: "critical"},
	}
	require.NoError(t, PushRiskFindings(ctx, db, p, 3, "tidb-1", "TiDB", active))

	// 重复推送同键 → UPSERT 不新增行，rule_id/db_type 刷新。
	active[0].Name = "TIDB-DDL-001-RENAMED"
	require.NoError(t, PushRiskFindings(ctx, db, p, 3, "tidb-1", "TiDB", active))

	var rows []PushState
	require.NoError(t, db.Where("instance_id = ?", 3).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "TIDB-DDL-001-RENAMED", rows[0].RuleID)
	assert.Equal(t, "TiDB", rows[0].DBType)
}

func TestPushFailureKeepsState(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)

	active := []RiskFinding{
		{Component: "MySQL", Category: "c", Fingerprint: "fp1", Name: "R1", Severity: "critical"},
	}

	// 第一轮成功落状态。
	okClient := &fakeClient{status: 200}
	p1 := &Pusher{URL: "http://pg:9091", Job: "j", now: func() time.Time { return now }, client: okClient}
	require.NoError(t, PushRiskFindings(ctx, db, p1, 1, "h", "MySQL", active))

	// 第二轮推送失败（5xx）：返回错误且状态不动。
	failClient := &fakeClient{status: 500}
	p2 := &Pusher{URL: "http://pg:9091", Job: "j", now: func() time.Time { return now }, client: failClient}
	assert.Error(t, PushRiskFindings(ctx, db, p2, 1, "h", "MySQL", nil))

	var rows []PushState
	require.NoError(t, db.Where("instance_id = ?", 1).Find(&rows).Error)
	require.Len(t, rows, 1) // 状态行未删除，下轮按原集合差重试
	assert.Equal(t, "fp1", rows[0].Fingerprint)

	// 网络错误同样保留状态。
	netClient := &fakeClient{err: fmt.Errorf("connection refused")}
	p3 := &Pusher{URL: "http://pg:9091", Job: "j", now: func() time.Time { return now }, client: netClient}
	assert.Error(t, PushRiskFindings(ctx, db, p3, 1, "h", "MySQL", nil))
	require.Len(t, dbWhere(t, db, 1), 1)
}

func dbWhere(t *testing.T, db *gorm.DB, id uint) []PushState {
	t.Helper()
	rows := make([]PushState, 0)
	require.NoError(t, db.Where("instance_id = ?", id).Find(&rows).Error)
	return rows
}

func TestPushNilDB(t *testing.T) {
	p := newTestPusher("http://pg:9091", "j", &fakeClient{status: 200})
	assert.Error(t, PushRiskFindings(context.Background(), nil, p, 1, "h", "MySQL", nil))
	assert.NoError(t, PushRiskFindings(context.Background(), newTestDB(t), nil, 1, "h", "MySQL", nil))
}
