package redis

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/models"
)

// fakeSlowLogClient 测试假客户端：返回预置条目（或注入错误）并记录拉取参数。
type fakeSlowLogClient struct {
	entries []goredis.SlowLog
	err     error
	gotNum  int64
	closed  bool
}

func (f *fakeSlowLogClient) SlowLogGet(ctx context.Context, num int64) *goredis.SlowLogCmd {
	f.gotNum = num
	cmd := goredis.NewSlowLogCmd(ctx)
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	cmd.SetVal(f.entries)
	return cmd
}

func (f *fakeSlowLogClient) Close() error {
	f.closed = true
	return nil
}

// withFakeClient 临时替换建连函数为假实现，返回还原函数。
func withFakeClient(t *testing.T, fake *fakeSlowLogClient) {
	t.Helper()
	orig := newClient
	newClient = func(cfg database.ConnectionConfig, dbIndex int) slowLogClient {
		return fake
	}
	t.Cleanup(func() { newClient = orig })
}

func TestParseCursor(t *testing.T) {
	cases := []struct {
		name    string
		cursor  string
		wantID  uint64
		wantErr bool
	}{
		{"空游标=首次采集从0开始", "", 0, false},
		{"合法数字游标", "42", 42, false},
		{"0游标合法", "0", 0, false},
		{"int64上限大ID游标", "9223372036854775807", 9223372036854775807, false},
		{"非法字符串", "abc", 0, true},
		{"负数非法", "-1", 0, true},
		// ParseUint64 的既定容忍规则：小数形式向下取整（游标恒由
		// FormatUint 自产，实际不会出现该形态，容忍无害）。
		{"小数形式向下取整", "1.5", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := parseCursor(tc.cursor)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望错误，得到 id=%d, err=nil", id)
				}
				return
			}
			if err != nil {
				t.Fatalf("期望成功，得到 err=%v", err)
			}
			if id != tc.wantID {
				t.Fatalf("id = %d, 期望 %d", id, tc.wantID)
			}
		})
	}
}

func TestDBIndexFromSchema(t *testing.T) {
	cases := []struct {
		name    string
		schema  string
		want    int
		wantErr bool
	}{
		{"空串=0号库", "", 0, false},
		{"纯空白=0号库", "  ", 0, false},
		{"数字字符串", "3", 3, false},
		{"带前后空白", " 2 ", 2, false},
		{"0号库显式", "0", 0, false},
		{"非数字", "db1", 0, true},
		{"负数", "-1", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, err := dbIndexFromSchema(tc.schema)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望错误，得到 idx=%d, err=nil", idx)
				}
				return
			}
			if err != nil {
				t.Fatalf("期望成功，得到 err=%v", err)
			}
			if idx != tc.want {
				t.Fatalf("idx = %d, 期望 %d", idx, tc.want)
			}
		})
	}
}

func TestBuildFingerprint(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"无参数防御兜底", nil, "UNKNOWN"},
		{"单token命令", []string{"PING"}, "PING"},
		{"两参数命令", []string{"GET", "user:1"}, "GET ?"},
		{"三参数命令", []string{"SET", "key", "value"}, "SET ? ?"},
		{"命令名小写归一大写", []string{"set", "k", "v"}, "SET ? ?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildFingerprint(tc.args)
			if got != tc.want {
				t.Fatalf("fingerprint = %q, 期望 %q", got, tc.want)
			}
		})
	}

	// 核心归一性质：同命令不同参数 → 同指纹（不同 key、不同 value、
	// 大小写差异的参数内容均不影响）。
	fp1 := buildFingerprint([]string{"SET", "k1", "v1"})
	fp2 := buildFingerprint([]string{"SET", "k2", "v2"})
	if fp1 != fp2 {
		t.Fatalf("同命令不同参数指纹应相同：%q != %q", fp1, fp2)
	}

	// 不同 arity → 不同指纹。
	if buildFingerprint([]string{"GET", "k"}) == buildFingerprint([]string{"GET", "k", "extra"}) {
		t.Fatal("不同参数个数的命令指纹应不同")
	}
}

func TestBuildUserHost(t *testing.T) {
	cases := []struct {
		name string
		addr string
		cn   string
		want string
	}{
		{"两者齐全", "127.0.0.1:5000", "worker-1", "127.0.0.1:5000/worker-1"},
		{"缺name", "127.0.0.1:5000", "", "127.0.0.1:5000"},
		{"缺addr退化name", "", "worker-1", "worker-1"},
		{"两者皆缺留空", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildUserHost(tc.addr, tc.cn)
			if got != tc.want {
				t.Fatalf("userHost = %q, 期望 %q", got, tc.want)
			}
		})
	}
}

func TestSelectEntries(t *testing.T) {
	// SLOWLOG GET 实际返回为新→旧（ID 降序）顺序，用例按此构造乱序输入。
	mk := func(id int64) goredis.SlowLog {
		return goredis.SlowLog{ID: id, Args: []string{"GET", "k"}}
	}

	t.Run("游标推进_仅保留大于游标的条目", func(t *testing.T) {
		entries := []goredis.SlowLog{mk(5), mk(4), mk(3)}
		kept := selectEntries(entries, 3, 100)
		if len(kept) != 2 {
			t.Fatalf("期望保留 2 条，得到 %d 条", len(kept))
		}
		// 升序：3 之后是 4、5。
		if kept[0].ID != 4 || kept[1].ID != 5 {
			t.Fatalf("期望升序 [4 5]，得到 [%d %d]", kept[0].ID, kept[1].ID)
		}
	})

	t.Run("无新条目_返回空且不误保留", func(t *testing.T) {
		entries := []goredis.SlowLog{mk(5), mk(4)}
		kept := selectEntries(entries, 5, 100)
		if len(kept) != 0 {
			t.Fatalf("期望 0 条，得到 %d 条", len(kept))
		}
	})

	t.Run("乱序输入_输出按ID升序且最大ID在末尾", func(t *testing.T) {
		entries := []goredis.SlowLog{mk(9), mk(2), mk(7), mk(4)}
		kept := selectEntries(entries, 1, 100)
		if len(kept) != 4 {
			t.Fatalf("期望保留 4 条，得到 %d 条", len(kept))
		}
		for i, id := range []int64{2, 4, 7, 9} {
			if kept[i].ID != id {
				t.Fatalf("位置 %d 期望 ID %d，得到 %d", i, id, kept[i].ID)
			}
		}
		if kept[len(kept)-1].ID != 9 {
			t.Fatal("排序后最大 ID 应在末尾（游标推进取最大 ID 的依据）")
		}
	})

	t.Run("超出batchLimit_保留ID最小的前N条", func(t *testing.T) {
		entries := []goredis.SlowLog{mk(6), mk(2), mk(8), mk(4)}
		kept := selectEntries(entries, 1, 2)
		if len(kept) != 2 {
			t.Fatalf("期望保留 2 条，得到 %d 条", len(kept))
		}
		if kept[0].ID != 2 || kept[1].ID != 4 {
			t.Fatalf("期望保留 ID 最小的 [2 4]，得到 [%d %d]", kept[0].ID, kept[1].ID)
		}
	})

	t.Run("负ID条目跳过_不污染游标", func(t *testing.T) {
		// 防御：负 ID 经 uint64 转换会得到极大值，若不过滤会把游标推到
		// 极大值导致此后所有真实条目静默永久漏采。
		entries := []goredis.SlowLog{mk(-1), mk(3)}
		kept := selectEntries(entries, 1, 100)
		if len(kept) != 1 || kept[0].ID != 3 {
			t.Fatalf("期望仅保留 ID 3（负 ID 跳过），得到 %d 条", len(kept))
		}
	})
}

func TestFetchCursorSemantics(t *testing.T) {
	mk := func(id int64, cmd string) goredis.SlowLog {
		return goredis.SlowLog{
			ID:         id,
			Time:       time.Unix(1700000000+id, 0),
			Duration:   time.Duration(1500) * time.Microsecond,
			Args:       []string{cmd, "k"},
			ClientAddr: "10.0.0.1:6379",
			ClientName: "app",
		}
	}

	t.Run("首采空游标_全量返回并推进游标到最大ID", func(t *testing.T) {
		fake := &fakeSlowLogClient{entries: []goredis.SlowLog{mk(3, "GET"), mk(1, "SET")}}
		withFakeClient(t, fake)

		events, next, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7, Host: "fake", Port: 6379}, "", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("期望 2 条事件，得到 %d 条", len(events))
		}
		if next != "3" {
			t.Fatalf("nextCursor = %q, 期望最大 ID \"3\"", next)
		}
		if fake.gotNum != 400 { // batchLimit=100 → 拉取 100*4=400
			t.Fatalf("SLOWLOG GET num = %d, 期望 400", fake.gotNum)
		}
	})

	t.Run("无新条目_游标保持原值", func(t *testing.T) {
		fake := &fakeSlowLogClient{entries: []goredis.SlowLog{mk(3, "GET"), mk(1, "SET")}}
		withFakeClient(t, fake)

		events, next, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7}, "5", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("期望 0 条事件，得到 %d 条", len(events))
		}
		if next != "5" {
			t.Fatalf("无新条目时游标应保持原值 \"5\"，得到 %q", next)
		}
	})

	t.Run("乱序输入_nextCursor取本批最大ID", func(t *testing.T) {
		fake := &fakeSlowLogClient{entries: []goredis.SlowLog{mk(9, "GET"), mk(2, "SET"), mk(7, "GET")}}
		withFakeClient(t, fake)

		events, next, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7}, "1", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if len(events) != 3 {
			t.Fatalf("期望 3 条事件，得到 %d 条", len(events))
		}
		if next != "9" {
			t.Fatalf("nextCursor = %q, 期望最大 ID \"9\"", next)
		}
		// 返回事件按 ID 升序。
		if events[0].SourceID != "2" || events[2].SourceID != "9" {
			t.Fatalf("事件应按 ID 升序返回，得到首末 SourceID %q/%q",
				events[0].SourceID, events[2].SourceID)
		}
	})

	t.Run("非法游标_报错且不发命令", func(t *testing.T) {
		fake := &fakeSlowLogClient{}
		withFakeClient(t, fake)

		_, _, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7}, "not-a-number", 100)
		if err == nil {
			t.Fatal("非法游标应报错")
		}
		if fake.gotNum != 0 {
			t.Fatal("游标解析失败不应发起 SLOWLOG GET")
		}
	})

	t.Run("batchLimit缺省_按默认值兜底", func(t *testing.T) {
		fake := &fakeSlowLogClient{}
		withFakeClient(t, fake)

		// batchLimit<=0 → defaultBatchLimit(100) → 拉取 100*4=400。
		_, _, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7}, "", 0)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if fake.gotNum != 400 {
			t.Fatalf("batchLimit=0 时 SLOWLOG GET num = %d, 期望 400", fake.gotNum)
		}
	})

	t.Run("用后即关_客户端必须被关闭", func(t *testing.T) {
		fake := &fakeSlowLogClient{}
		withFakeClient(t, fake)

		_, _, err := New().Fetch(context.Background(),
			database.ConnectionConfig{InstanceID: 7}, "", 100)
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if !fake.closed {
			t.Fatal("Fetch 结束后客户端应被关闭（无状态用后即关约定）")
		}
	})
}

func TestFetchSlowLogError(t *testing.T) {
	// SLOWLOG GET 失败（网络/协议/权限等）→ Fetch 返回 wrap 错误且无事件。
	fake := &fakeSlowLogClient{err: context.DeadlineExceeded}
	withFakeClient(t, fake)

	events, next, err := New().Fetch(context.Background(),
		database.ConnectionConfig{InstanceID: 7}, "9", 100)
	if err == nil {
		t.Fatal("SLOWLOG GET 失败应返回错误")
	}
	if !strings.Contains(err.Error(), "redis slowlog") {
		t.Fatalf("错误应包含 wrap 前缀 \"redis slowlog\"，得到 %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误应可 errors.Is 定位到根因，得到 %v", err)
	}
	// 失败时无事件且不返回游标（调用方在错误分支应保持旧游标，由编排层负责）。
	if len(events) != 0 || next != "" {
		t.Fatalf("失败时不应产生事件或返回游标，得到事件 %d 条、游标 %q",
			len(events), next)
	}
}

// TestFetchCount 单次拉取条数的钳位边界。
func TestFetchCount(t *testing.T) {
	cases := []struct {
		name       string
		batchLimit int
		want       int64
	}{
		{"下限钳位_0钳到1", 0, 1},
		{"下限钳位_负数钳到1", -5, 1},
		{"最小正数", 1, 4},
		{"常规值4倍余量", 100, 400},
		{"恰好命中上限_256*4=1024", 256, 1024},
		{"超出上限钳位到1024", 1000, 1024},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fetchCount(tc.batchLimit)
			if got != tc.want {
				t.Fatalf("fetchCount(%d) = %d, 期望 %d", tc.batchLimit, got, tc.want)
			}
		})
	}
}

func TestToSlowQuery(t *testing.T) {
	cfg := database.ConnectionConfig{InstanceID: 42, Schema: "3"}
	entry := goredis.SlowLog{
		ID:         88,
		Time:       time.Unix(1700000123, 0),
		Duration:   time.Duration(2500) * time.Microsecond,
		Args:       []string{"SET", "key", "value"},
		ClientAddr: "192.168.1.5:40000",
		ClientName: "svc-a",
	}

	got := toSlowQuery(cfg, entry)

	if got.InstanceID != 42 {
		t.Errorf("InstanceID = %d, 期望 42", got.InstanceID)
	}
	if got.DBType != string(database.TypeRedis) {
		t.Errorf("DBType = %q, 期望 %q", got.DBType, database.TypeRedis)
	}
	if got.SQLText != "SET key value" {
		t.Errorf("SQLText = %q, 期望完整命令串", got.SQLText)
	}
	if got.Fingerprint != "SET ? ?" {
		t.Errorf("Fingerprint = %q, 期望命令名+arity 归一 \"SET ? ?\"", got.Fingerprint)
	}
	if got.DurationUS != 2500 {
		t.Errorf("DurationUS = %d, 期望 2500", got.DurationUS)
	}
	if !got.QueryStartTS.Equal(time.Unix(1700000123, 0)) {
		t.Errorf("QueryStartTS = %v, 期望源端时间戳", got.QueryStartTS)
	}
	if got.FirstSeenTS != 1700000123 {
		t.Errorf("FirstSeenTS = %d, 期望秒级时间戳", got.FirstSeenTS)
	}
	if got.SourceID != "88" {
		t.Errorf("SourceID = %q, 期望 \"88\"", got.SourceID)
	}
	if got.Source != "slowlog" {
		t.Errorf("Source = %q, 期望 \"slowlog\"", got.Source)
	}
	if got.UserHost != "192.168.1.5:40000/svc-a" {
		t.Errorf("UserHost = %q, 期望 addr/name 组合", got.UserHost)
	}
	if got.DBName != "" {
		t.Errorf("DBName = %q, 期望留空（Redis 无库名概念）", got.DBName)
	}
	if got.ScanRows != 0 || got.ReturnRows != 0 {
		t.Errorf("ScanRows/ReturnRows 恒为 0（Redis 无 scan 概念），得到 %d/%d",
			got.ScanRows, got.ReturnRows)
	}
	if got.ErrMsg != "" {
		t.Errorf("ErrMsg = %q, 期望留空", got.ErrMsg)
	}
}

// TestFetchRealRedis 真库门控测试：设置 GORDS_TEST_REDIS_ADDR（如
// 127.0.0.1:6379）时真实 PING + SLOWLOG GET。全程只读（仅 SLOWLOG GET，
// 不执行 CONFIG SET 等改动 slowlog 配置的命令，不污染目标实例）。
func TestFetchRealRedis(t *testing.T) {
	addr := os.Getenv("GORDS_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("GORDS_TEST_REDIS_ADDR 未设置，跳过真库测试")
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("GORDS_TEST_REDIS_ADDR 需为 host:port 形式，得到 %q", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("GORDS_TEST_REDIS_ADDR 端口非法 %q", portStr)
	}

	// 先 PING 探活，失败则跳过（真库门控语义：环境不可用不视为用例失败）。
	probe := goredis.NewClient(&goredis.Options{
		Addr:        addr,
		DialTimeout: 3 * time.Second,
		MaxRetries:  -1,
	})
	if err := probe.Ping(context.Background()).Err(); err != nil {
		t.Skipf("目标 Redis 不可达（%s）: %v", addr, err)
	}
	_ = probe.Close()

	cfg := database.ConnectionConfig{InstanceID: 1, Host: host, Port: port}
	ctx := context.Background()
	collector := New()

	// 首采：空游标全量。
	events, cursor, err := collector.Fetch(ctx, cfg, "", 50)
	if err != nil {
		t.Fatalf("首采 Fetch: %v", err)
	}
	if len(events) > 50 {
		t.Fatalf("事件数 %d 超出 batchLimit 50", len(events))
	}
	if _, err := parseCursor(cursor); err != nil {
		t.Fatalf("首采返回游标非法 %q: %v", cursor, err)
	}

	// 二采：以首采游标续采。空闲实例上无新慢查询 → 游标保持、0 条事件；
	// 若期间恰好产生了新慢查询 → 游标推进且有新事件。两种情况均合法。
	events2, cursor2, err := collector.Fetch(ctx, cfg, cursor, 50)
	if err != nil {
		t.Fatalf("续采 Fetch: %v", err)
	}
	switch {
	case len(events2) == 0 && cursor2 == cursor:
		// 无新条目，游标保持。
	case len(events2) > 0 && cursor2 != cursor:
		// 有新条目，游标推进。
	default:
		t.Fatalf("续采结果不一致：事件 %d 条、游标 %q -> %q",
			len(events2), cursor, cursor2)
	}

	// 字段健全性抽查。
	for _, ev := range append(events, events2...) {
		if ev.DBType != string(database.TypeRedis) {
			t.Errorf("DBType = %q, 期望 %q", ev.DBType, database.TypeRedis)
		}
		if ev.Source != "slowlog" || ev.SourceID == "" {
			t.Errorf("Source/SourceID = %q/%q, 期望 slowlog/非空", ev.Source, ev.SourceID)
		}
		if ev.Fingerprint == "" {
			t.Error("Fingerprint 不应为空")
		}
	}
}

// TestToSlowQueryFingerprintTruncation 超长参数列表的指纹截断到 255 字节，
// 与 models.SlowQuery.Fingerprint 列宽一致。
func TestToSlowQueryFingerprintTruncation(t *testing.T) {
	args := make([]string, 0, 400)
	args = append(args, "MSET")
	for i := 0; i < 398; i++ {
		args = append(args, strconv.Itoa(i))
	}
	got := toSlowQuery(database.ConnectionConfig{InstanceID: 1},
		goredis.SlowLog{ID: 1, Args: args})
	if len(got.Fingerprint) > 255 {
		t.Fatalf("指纹应截断到 255 字节内，得到 %d", len(got.Fingerprint))
	}
	if got.Fingerprint != models.TruncateUTF8(buildFingerprint(args), 255) {
		t.Fatal("截断结果应与 TruncateUTF8 规则一致")
	}
}
