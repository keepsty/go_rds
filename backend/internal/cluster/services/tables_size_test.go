package services

// 库表快照采集编排测试（离线，seam 注入，不依赖数据库/Redis）。
// DAO SQL 正确性由 dao/mysql/tables_size_test.go 门控真库覆盖；
// 单实例真实采集由 TestCollectInstanceTablesSize_RealGate 门控覆盖。

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/cluster/dao/mysql"
	"github.com/keepsty/go_rds/internal/cluster/models"
	"github.com/keepsty/go_rds/internal/config"
)

// ---------- fakes ----------

type fakeLock struct {
	setnxOK  bool
	setnxErr error
	delCalls int
}

func (f *fakeLock) SetNX(_ context.Context, _ string, _ interface{}, _ time.Duration) (bool, error) {
	if f.setnxErr != nil {
		return false, f.setnxErr
	}
	return f.setnxOK, nil
}

func (f *fakeLock) Del(_ context.Context, _ string) error {
	f.delCalls++
	return nil
}

type fakeDeps struct {
	deps        tablesSizeDeps
	lock        *fakeLock
	collectErrs map[int64]error
	upsertErr   error

	// mu 保护以下字段：采集在有界并发 goroutine 中调用 fake，
	// -race 下必须线程安全。
	mu          sync.Mutex
	collected   []*TablesSizeTarget
	upsertCalls int
	upsertRows  int
	deleteBefor []time.Time
	logs        []string
}

func (f *fakeDeps) addCollected(t *TablesSizeTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collected = append(f.collected, t)
}

func (f *fakeDeps) addLog(format string, args ...interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}

func (f *fakeDeps) addUpsert(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertCalls++
	f.upsertRows += n
}

func (f *fakeDeps) addDeleteBefore(before time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteBefor = append(f.deleteBefor, before)
}

func instRef(id, sg int64, port int64, host string) *mysql.InstanceHostRef {
	return &mysql.InstanceHostRef{ID: id, ServiceGroupID: sg, Port: port, Hostname: host, IP: host + "-ip"}
}

func newFakeDeps(instances []*mysql.InstanceHostRef, creds []mysql.InsightInstanceCred) *fakeDeps {
	f := &fakeDeps{
		lock:        &fakeLock{setnxOK: true},
		collectErrs: map[int64]error{},
	}
	f.deps = tablesSizeDeps{
		Cfg:  config.TablesSize{Enabled: true, RetentionDays: 90, TimeoutSeconds: 1},
		Lock: f.lock,
		EnsureTable: func() error {
			return nil
		},
		ListInstances: func() ([]*mysql.InstanceHostRef, error) {
			return instances, nil
		},
		ListCreds: func([]string) ([]mysql.InsightInstanceCred, error) {
			return creds, nil
		},
		Decrypt: func(s string) (string, error) {
			if s == "BAD_CIPHER" {
				return "", errors.New("decrypt failed")
			}
			return "plain-" + s, nil
		},
		Collect: func(_ context.Context, target *TablesSizeTarget, _ int) ([]*models.TableSizeSnapshot, error) {
			f.addCollected(target)
			if err, ok := f.collectErrs[target.InstanceID]; ok {
				return nil, err
			}
			return []*models.TableSizeSnapshot{{
				InstanceID:   target.InstanceID,
				TableSchema:  "app",
				TableName:    "t1",
				DataBytes:    100,
				TableRows:    10,
				SnapshotDate: time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local),
			}}, nil
		},
		Upsert: func(rows []*models.TableSizeSnapshot) error {
			f.addUpsert(len(rows))
			return f.upsertErr
		},
		DeleteBefore: func(before time.Time) (int64, error) {
			f.addDeleteBefore(before)
			return 0, nil
		},
		Log: func(format string, args ...interface{}) {
			f.addLog(format, args...)
		},
		Now: func() time.Time {
			return time.Date(2026, 12, 20, 15, 4, 5, 0, time.Local)
		},
	}
	return f
}

func runFake(t *testing.T, f *fakeDeps) {
	t.Helper()
	runTablesSizeRound(context.Background(), f.deps)
}

// ---------- 编排逻辑 ----------

func TestRunTablesSizeRound_LockNotAcquired(t *testing.T) {
	f := newFakeDeps([]*mysql.InstanceHostRef{instRef(1, 100, 3306, "127.0.0.1")}, nil)
	f.lock.setnxOK = false
	runFake(t, f)
	if len(f.collected) != 0 {
		t.Fatalf("锁未获取不应采集, got %d", len(f.collected))
	}
	if f.lock.delCalls != 0 {
		t.Fatalf("锁未获取不应释放锁, got %d", f.lock.delCalls)
	}
}

func TestRunTablesSizeRound_LockError(t *testing.T) {
	f := newFakeDeps([]*mysql.InstanceHostRef{instRef(1, 100, 3306, "127.0.0.1")}, nil)
	f.lock.setnxErr = errors.New("redis down")
	runFake(t, f)
	if len(f.collected) != 0 {
		t.Fatalf("锁异常不应采集, got %d", len(f.collected))
	}
	joined := strings.Join(f.logs, "\n")
	if !strings.Contains(joined, "锁获取失败") {
		t.Fatalf("应记录锁异常日志, logs=%v", f.logs)
	}
}

func TestRunTablesSizeRound_TargetMappingAndSkip(t *testing.T) {
	// inst1: hostname+port 命中凭据 → 采集
	// inst2: 同 host 不同 port 无凭据 → 跳过（映射不到）
	// inst3: 凭据存在但解密失败 → 跳过
	instances := []*mysql.InstanceHostRef{
		instRef(1, 100, 3306, "127.0.0.1"),
		instRef(2, 100, 3307, "127.0.0.1"),
		instRef(3, 200, 3306, "mysql-03"),
	}
	creds := []mysql.InsightInstanceCred{
		{ID: 1, Hostname: "127.0.0.1", Port: 3306, User: "go_rds_rw", Password: "CIPHER1"},
		{ID: 3, Hostname: "mysql-03", Port: 3306, User: "u3", Password: "BAD_CIPHER"},
	}
	f := newFakeDeps(instances, creds)
	runFake(t, f)

	if len(f.collected) != 1 {
		t.Fatalf("应只采集 1 个实例（其余映射/解密失败跳过）, got %d: %+v", len(f.collected), f.collected)
	}
	got := f.collected[0]
	if got.InstanceID != 1 || got.User != "go_rds_rw" || got.Password != "plain-CIPHER1" {
		t.Fatalf("采集目标凭据不符: %+v", got)
	}
	joined := strings.Join(f.logs, "\n")
	if !strings.Contains(joined, "instance_id=2") || !strings.Contains(joined, "未接入平台") {
		t.Fatalf("未映射实例应记日志跳过, logs=%v", f.logs)
	}
	if !strings.Contains(joined, "instance_id=3") || !strings.Contains(joined, "解密失败") {
		t.Fatalf("解密失败实例应记日志跳过, logs=%v", f.logs)
	}

	// 落库与清理
	if f.upsertCalls != 1 || f.upsertRows != 1 {
		t.Fatalf("UPSERT 应执行 1 次共 1 行, calls=%d rows=%d", f.upsertCalls, f.upsertRows)
	}
	if len(f.deleteBefor) != 1 {
		t.Fatalf("过期清理应执行 1 次, got %d", len(f.deleteBefor))
	}
	wantBefore := time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local).AddDate(0, 0, -90)
	if !f.deleteBefor[0].Equal(wantBefore) {
		t.Fatalf("清理边界应为快照日-90天: got %s want %s", f.deleteBefor[0], wantBefore)
	}
	// 锁最终释放
	if f.lock.delCalls != 1 {
		t.Fatalf("锁应被释放, delCalls=%d", f.lock.delCalls)
	}
}

func TestRunTablesSizeRound_HostFallbackToIP(t *testing.T) {
	// 边界锁定：hostname 为空、凭据经 IP 匹配成功时，采集连接地址必须回退
	// 为 IP（否则 target.Host 为空串，go-sql-driver DSN 必连接失败）。
	instances := []*mysql.InstanceHostRef{
		{ID: 7, ServiceGroupID: 300, Port: 3306, Hostname: "", IP: "10.0.0.7"},
	}
	creds := []mysql.InsightInstanceCred{
		{ID: 7, Hostname: "10.0.0.7", Port: 3306, User: "u7", Password: "C7"},
	}
	f := newFakeDeps(instances, creds)
	runFake(t, f)

	if len(f.collected) != 1 {
		t.Fatalf("IP 匹配的实例应被采集, got %d", len(f.collected))
	}
	if got := f.collected[0]; got.Host != "10.0.0.7" {
		t.Fatalf("Host 为空时应回退 IP: got %q, want %q", got.Host, "10.0.0.7")
	}
	if f.upsertCalls != 1 {
		t.Fatalf("回退 IP 后应正常落库, upsertCalls=%d", f.upsertCalls)
	}
}

func TestRunTablesSizeRound_CollectFailContinue(t *testing.T) {
	instances := []*mysql.InstanceHostRef{
		instRef(1, 100, 3306, "127.0.0.1"),
		instRef(3, 200, 3306, "mysql-03"),
	}
	creds := []mysql.InsightInstanceCred{
		{ID: 1, Hostname: "127.0.0.1", Port: 3306, User: "u1", Password: "C1"},
		{ID: 3, Hostname: "mysql-03", Port: 3306, User: "u3", Password: "C3"},
	}
	f := newFakeDeps(instances, creds)
	f.collectErrs[1] = errors.New("connection refused")
	runFake(t, f)

	if len(f.collected) != 2 {
		t.Fatalf("失败不应中断其他实例采集, got %d", len(f.collected))
	}
	if f.upsertCalls != 1 || f.upsertRows != 1 {
		t.Fatalf("仅成功实例落库: calls=%d rows=%d", f.upsertCalls, f.upsertRows)
	}
	if !strings.Contains(strings.Join(f.logs, "\n"), "instance_id=1") {
		t.Fatalf("失败实例应记日志, logs=%v", f.logs)
	}
}

func TestRunTablesSizeRound_UpsertFailStillCleanup(t *testing.T) {
	instances := []*mysql.InstanceHostRef{instRef(1, 100, 3306, "127.0.0.1")}
	creds := []mysql.InsightInstanceCred{{ID: 1, Hostname: "127.0.0.1", Port: 3306, User: "u1", Password: "C1"}}
	f := newFakeDeps(instances, creds)
	f.upsertErr = errors.New("db write failed")
	runFake(t, f)
	if len(f.deleteBefor) != 1 {
		t.Fatalf("落库失败不应跳过过期清理, got %d", len(f.deleteBefor))
	}
	if !strings.Contains(strings.Join(f.logs, "\n"), "落库失败") {
		t.Fatalf("落库失败应记日志, logs=%v", f.logs)
	}
}

func TestRunTablesSizeRound_EmptyInstances(t *testing.T) {
	f := newFakeDeps(nil, nil)
	runFake(t, f)
	if len(f.collected) != 0 || f.upsertCalls != 0 {
		t.Fatalf("空实例清单不应采集/落库")
	}
}

func TestRunTablesSizeRound_DefaultRetentionAndTimeout(t *testing.T) {
	// RetentionDays/TimeoutSeconds 未配置（0）时取默认：90 天 / 10 秒
	instances := []*mysql.InstanceHostRef{instRef(1, 100, 3306, "127.0.0.1")}
	creds := []mysql.InsightInstanceCred{{ID: 1, Hostname: "127.0.0.1", Port: 3306, User: "u1", Password: "C1"}}
	f := newFakeDeps(instances, creds)
	f.deps.Cfg = config.TablesSize{Enabled: true}
	runFake(t, f)
	wantBefore := time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local).AddDate(0, 0, -TablesSizeDefaultRetentionDays)
	if !f.deleteBefor[0].Equal(wantBefore) {
		t.Fatalf("默认保留期应为 %d 天: got %s", TablesSizeDefaultRetentionDays, f.deleteBefor[0])
	}
}

// ---------- Grafana URL ----------

func TestBuildGrafanaURL(t *testing.T) {
	cases := []struct {
		name    string
		base    string
		cluster string
		want    string
	}{
		{
			name:    "基础拼接",
			base:    "http://grafana:3000",
			cluster: "电商-core-db",
			want:    "http://grafana:3000/d/mysql-cluster/mysql-cluster?orgId=1&var-cluster=" + url.QueryEscape("电商-core-db"),
		},
		{
			name:    "尾部斜杠去重",
			base:    "http://grafana:3000/",
			cluster: "db",
			want:    "http://grafana:3000/d/mysql-cluster/mysql-cluster?orgId=1&var-cluster=db",
		},
		{
			name:    "空 base 未配置",
			base:    "",
			cluster: "db",
			want:    "",
		},
		{
			name:    "空白 base 未配置",
			base:    "   ",
			cluster: "db",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildGrafanaURL(tc.base, tc.cluster)
			if got != tc.want {
				t.Fatalf("buildGrafanaURL(%q, %q) = %q, want %q", tc.base, tc.cluster, got, tc.want)
			}
		})
	}
}

// ---------- 真实单实例采集（门控） ----------

// TestCollectInstanceTablesSize_RealGate 对本机真实 MySQL 执行单实例采集：
// 3306 上的 go_rds 平台库自身即可采出真实快照。需 GORDS_TABLESSIZE_REAL=1。
func TestCollectInstanceTablesSize_RealGate(t *testing.T) {
	if os.Getenv("GORDS_TABLESSIZE_REAL") != "1" {
		t.Skip("需要 GORDS_TABLESSIZE_REAL=1 才执行真实采集")
	}
	target := &TablesSizeTarget{
		InstanceID:     1,
		ServiceGroupID: 1,
		Port:           3306,
		Host:           "127.0.0.1",
		User:           "go_rds_rw",
		Password:       "1234.Com!",
	}
	rows, err := collectInstanceTablesSize(context.Background(), target, 10)
	if err != nil {
		t.Fatalf("真实采集失败: %v", err)
	}
	if len(rows) == 0 {
		t.Fatalf("真实库应采出快照行")
	}
	foundGoRDS := false
	for _, r := range rows {
		if r.InstanceID != 1 || r.TableSchema == "" || r.TableName == "" || r.DataBytes < 0 {
			t.Fatalf("快照行字段异常: %+v", r)
		}
		if r.TableSchema == "go_rds" {
			foundGoRDS = true
		}
		if r.TableSchema == "information_schema" || r.TableSchema == "mysql" ||
			r.TableSchema == "performance_schema" || r.TableSchema == "sys" {
			t.Fatalf("系统库不应出现在快照中: %s", r.TableSchema)
		}
	}
	if !foundGoRDS {
		t.Fatalf("快照应包含 go_rds 库")
	}
	t.Logf("真实采集行数: %d", len(rows))
}
