package clickstore

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

// chAvailable 探测本地 CH 容器（native 9000）是否可达：
// 可达则跑真实集成验证，不可达跳过（离线环境测试保持绿）。
func chAvailable(t *testing.T) bool {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:9000", time.Second)
	if err != nil {
		t.Skip("本地 ClickHouse 容器不可达（127.0.0.1:9000），跳过真实集成测试")
		return false
	}
	_ = conn.Close()
	return true
}

// envOr 环境变量读取（缺省回退）：本地门测凭据支持环境变量覆盖，
// 避免凭据硬编码进仓库。
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// testStore 本地容器直连（默认 DV1 验证环境 default/123123@gorods_slowquery，
// 可用 GORDS_TEST_CH_* 环境变量覆盖）。
func testStore(t *testing.T) *Store {
	t.Helper()
	chAvailable(t)
	return New(Options{
		Host:     envOr("GORDS_TEST_CH_HOST", "127.0.0.1"),
		Port:     9000,
		Database: envOr("GORDS_TEST_CH_DATABASE", testDB),
		Username: envOr("GORDS_TEST_CH_USER", "default"),
		Password: envOr("GORDS_TEST_CH_PASSWORD", "123123"),
		Timeout:  5 * time.Second,
	})
}

// TestRealCHListRecords 真实检索：mysql_slow_log 中 DV1 造的 2 行数据
// （instance_id 为 ALTER 后新增列，存量行为 0，故用 instance_id=0 过滤）。
func TestRealCHListRecords(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	now := time.Now()
	// 窗口放宽：DV1 数据由 clicktail 写入，其宿主机时区（+8）墙钟被 CH 服务器
	// （UTC）按墙钟直存，行时间相对真实时刻偏移 +8h。生产部署约定 clicktail
	// 宿主机与 CH 服务器同时区（见 shim 包注释），此处为覆盖 dev 数据放宽窗口。
	q := &RecordQuery{
		Start: now.Add(-72 * time.Hour),
		End:   now.Add(48 * time.Hour),
		Page:  1, PageSize: 10,
	}
	list, total, err := s.ListRecords(context.Background(), "mysql", q)
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if total < 1 {
		t.Skipf("mysql_slow_log 无 DV1 数据（total=%d），跳过断言", total)
	}
	// 分页语义：len(list) ≤ PageSize；共享 dev 容器可能含其他会话写入的
	// 超量数据（total > 10 时取满一页即正确）
	wantLen := int(total)
	if wantLen > 10 {
		wantLen = 10
	}
	if len(list) != wantLen {
		t.Errorf("len(list)=%d want %d (total=%d)", len(list), wantLen, total)
	}
	rec := list[0]
	if rec.Query == "" {
		t.Errorf("query empty: %+v", rec)
	}
	if rec.QueryHash == "" || len(rec.QueryHash) != 32 {
		t.Errorf("query_hash must be 32-char md5: %q", rec.QueryHash)
	}
	if rec.QueryTimeUS == 0 {
		t.Errorf("query_time_us=0（DV1 数据 SLEEP(0.5) 应>0）: %+v", rec)
	}
	t.Logf("sample record: %+v", rec)

	// digest 过滤往返：取第一条 digest 精确过滤应能命中
	dq := &RecordQuery{Start: q.Start, End: q.End, Digest: rec.Digest, Page: 1, PageSize: 10}
	dlist, dtotal, err := s.ListRecords(context.Background(), "mysql", dq)
	if err != nil {
		t.Fatalf("ListRecords(digest): %v", err)
	}
	if dtotal == 0 || len(dlist) == 0 {
		t.Errorf("digest 过滤往返未命中: digest=%q total=%d", rec.Digest, dtotal)
	}

	// keyword（≤24h 窗口）走通：窗口 [now, now+23h] 覆盖偏移后的 DV1 数据
	kq := &RecordQuery{Start: now, End: now.Add(23 * time.Hour), Keyword: "SLEEP", Page: 1, PageSize: 10}
	if _, _, err := s.ListRecords(context.Background(), "mysql", kq); err != nil {
		t.Errorf("keyword 查询失败: %v", err)
	}
	// keyword 超 24h 必须拒绝
	kq.Start = now.Add(-48 * time.Hour)
	kq.End = now.Add(48 * time.Hour)
	if _, _, err := s.ListRecords(context.Background(), "mysql", kq); err == nil {
		t.Errorf("keyword 超 24h 必须报错")
	}
	// redis 必须拒绝
	if _, _, err := s.ListRecords(context.Background(), "redis", q); err == nil {
		t.Errorf("redis 必须拒绝（api 层路由到 MySQL store）")
	}
}

// TestRealCHDetail 真实三元组定位：从列表取一条，按 event_time+digest+
// query_hash 精确回查。
func TestRealCHDetail(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	now := time.Now()
	q := &RecordQuery{Start: now.Add(-72 * time.Hour), End: now.Add(48 * time.Hour), Page: 1, PageSize: 1}
	list, total, err := s.ListRecords(context.Background(), "mysql", q)
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if total < 1 {
		t.Skip("无数据，跳过")
	}
	rec := list[0]

	detail, err := s.GetDetail(context.Background(), "mysql", rec.EventTime, rec.Digest, rec.QueryHash)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if detail == nil {
		t.Fatalf("三元组定位未命中: %+v", rec)
	}
	if detail.Query != rec.Query || detail.QueryTimeUS != rec.QueryTimeUS {
		t.Errorf("detail 与列表记录不一致:\nlist  : %+v\ndetail: %+v", rec, *detail)
	}
}

// TestRealCHTopAndTrend 真实排行/趋势/占比聚合。
func TestRealCHTopAndTrend(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	now := time.Now()
	top, err := s.TopDigests(context.Background(), "mysql", &TopQuery{
		Start: now.Add(-72 * time.Hour), End: now.Add(48 * time.Hour),
		Metric: "total_time", MinCount: 1, Limit: 20,
	})
	if err != nil {
		t.Fatalf("TopDigests: %v", err)
	}
	if top.TotalTimeUS == 0 {
		t.Errorf("total_time_us=0: %+v", top)
	}
	for _, item := range top.Items {
		if item.TimeShare <= 0 || item.TimeShare > 1 {
			t.Errorf("time_share 越界: %+v", item)
		}
		if len(item.QueryHash) != 32 {
			t.Errorf("排行样例 query_hash 必须为 32 位: %+v", item)
		}
	}
	t.Logf("top: %+v", top)

	points, err := s.Trend(context.Background(), "mysql", now.Add(-72*time.Hour), now.Add(48*time.Hour), 3600, nil)
	if err != nil {
		t.Fatalf("Trend: %v", err)
	}
	var sum uint64
	for _, p := range points {
		sum += p.Count
	}
	t.Logf("trend points=%d sum=%d", len(points), sum)

	// 非法 granularity 必须拒绝
	if _, err := s.Trend(context.Background(), "mysql", now.Add(-time.Hour), now, 777, nil); err == nil {
		t.Errorf("非法 granularity 必须报错")
	}
}

// TestRealCHCollectStatus 真实采集状态快照（system.parts modification_time）。
func TestRealCHCollectStatus(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	snap, err := s.CollectStatus(context.Background())
	if err != nil {
		t.Fatalf("CollectStatus: %v", err)
	}
	lw, ok := snap.LastWrite[mysqlTable]
	if !ok {
		t.Fatalf("mysql_slow_log 无 system.parts 记录")
	}
	t.Logf("last_write=%s parts=%v instances=%d",
		lw.Format(tsLayout), snap.HasParts[mysqlTable], len(snap.Instances[mysqlTable]))

	status := StatusOf(time.Now(), lw, 0)
	if status != StatusNormal && status != StatusDelayed {
		t.Errorf("持续写入或短滞后的容器状态应为 normal/delayed，got %s", status)
	}
	// 断言：24h 无写入 → 中断；120s 滞后 → 延迟
	if StatusOf(time.Now(), time.Now().Add(-25*time.Hour), 10) != StatusInterrupted {
		t.Errorf("24h 无写入应判中断")
	}
	if StatusOf(time.Now(), time.Now().Add(-3*time.Minute), 10) != StatusDelayed {
		t.Errorf("滞后 3min 应判延迟")
	}
	// 空窗聚合不炸（占比自检已在 TestRealCHTopAndTrend 覆盖）
	if _, err := s.TopDigests(context.Background(), "mysql", &TopQuery{
		Start: time.Now().Add(-time.Minute), End: time.Now(),
		Metric: "count", MinCount: 1, Limit: 10,
	}); err != nil {
		t.Errorf("空窗聚合不应报错: %v", err)
	}
}

// TestRealCHExport 真实导出链路：limit 截断判定。
func TestRealCHExport(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	now := time.Now()
	q := &RecordQuery{Start: now.Add(-72 * time.Hour), End: now.Add(48 * time.Hour)}
	// limit=1 + 数据 ≥2 → 必然截断
	list, truncated, err := s.ListExport(context.Background(), "mysql", q, 1)
	if err != nil {
		t.Fatalf("ListExport: %v", err)
	}
	if !truncated {
		fmt.Println("note: 当前数据量不足以触发截断（跳过截断断言）")
	}
	if len(list) > 1 {
		t.Errorf("导出行数超上限: %d", len(list))
	}
	if len(list) == 0 {
		t.Skip("无数据")
	}
}

// TestRealCHInstanceIDsFilter 真实集群过滤（instance_ids）：临时库造两实例
// 数据 → 单实例过滤只返回该实例行、IN 多实例返回并集、排行/趋势/导出同口径。
// 共享 dev 容器主表不写入测试数据：临时库建/查/删自持，结束即回收。
func TestRealCHInstanceIDsFilter(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	ctx := context.Background()

	conn, err := s.getConn(ctx)
	if err != nil {
		t.Fatalf("getConn: %v", err)
	}
	tmpDB := fmt.Sprintf("gorods_slowquery_inst_test_%d", time.Now().UnixNano()%1000000)
	cleanup := func() { _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+tmpDB) }
	defer cleanup()
	if err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+tmpDB); err != nil {
		t.Fatalf("drop stale tmp db: %v", err)
	}
	if err := conn.Exec(ctx, "CREATE DATABASE "+tmpDB); err != nil {
		t.Fatalf("create tmp db: %v", err)
	}
	create := fmt.Sprintf(`CREATE TABLE %s.mysql_slow_log (
		_time DateTime,
		instance_id UInt32,
		database String,
		user String,
		query_time Float32,
		rows_examined UInt32,
		rows_sent UInt32,
		normalized_query String,
		query String
	) ENGINE = ReplacingMergeTree ORDER BY (_time, instance_id, normalized_query)`, tmpDB)
	if err := conn.Exec(ctx, create); err != nil {
		t.Fatalf("create tmp table: %v", err)
	}

	const instA = uint32(990001)
	const instB = uint32(990002)
	insert := func(inst uint32, sqlText string) {
		t.Helper()
		q := `INSERT INTO ` + tmpDB + `.mysql_slow_log
			(_time, instance_id, database, user, query_time, rows_examined, rows_sent, normalized_query, query)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
		if err := conn.Exec(ctx, q, time.Now().Truncate(time.Second), inst,
			"orders", "ops", 0.5, 100, 10, sqlText, sqlText); err != nil {
			t.Fatalf("insert instance %d: %v", inst, err)
		}
	}
	insert(instA, "SELECT SLEEP(0.5) /* inst_a_1 */")
	insert(instA, "SELECT SLEEP(0.6) /* inst_a_2 */")
	insert(instB, "SELECT SLEEP(0.7) /* inst_b_1 */")

	// 独立 Store 指向临时库（同连接凭据，Database 换成临时库名）
	ts := New(Options{
		Host:     envOr("GORDS_TEST_CH_HOST", "127.0.0.1"),
		Port:     9000,
		Database: tmpDB,
		Username: envOr("GORDS_TEST_CH_USER", "default"),
		Password: envOr("GORDS_TEST_CH_PASSWORD", "123123"),
		Timeout:  5 * time.Second,
	})
	defer ts.Close()

	now := time.Now()
	window := func() *RecordQuery {
		return &RecordQuery{Start: now.Add(-time.Hour), End: now.Add(time.Hour)}
	}
	instIn := func(recs []Record, ids ...uint32) bool {
		for _, r := range recs {
			ok := false
			for _, id := range ids {
				if r.InstanceID == id {
					ok = true
					break
				}
			}
			if !ok {
				return false
			}
		}
		return true
	}

	// 单实例：只返回该实例的行
	single, stotal, err := ts.ListRecords(ctx, "mysql", func() *RecordQuery {
		q := window()
		q.InstanceIDs = []uint32{instA}
		q.Page, q.PageSize = 1, 10
		return q
	}())
	if err != nil {
		t.Fatalf("ListRecords(instance_ids=%d): %v", instA, err)
	}
	if stotal != 2 || len(single) != 2 {
		t.Errorf("单实例过滤 total=%d len=%d, want 2/2", stotal, len(single))
	}
	if !instIn(single, instA) {
		t.Errorf("单实例过滤混入其他实例行: %+v", single)
	}

	// IN 多实例：并集
	multi, mtotal, err := ts.ListRecords(ctx, "mysql", func() *RecordQuery {
		q := window()
		q.InstanceIDs = []uint32{instA, instB}
		q.Page, q.PageSize = 1, 10
		return q
	}())
	if err != nil {
		t.Fatalf("ListRecords(instance_ids=IN): %v", err)
	}
	if mtotal != 3 || len(multi) != 3 {
		t.Errorf("IN 多实例并集 total=%d len=%d, want 3/3", mtotal, len(multi))
	}
	if !instIn(multi, instA, instB) {
		t.Errorf("IN 并集混入集合外实例行: %+v", multi)
	}

	// 不存在的实例：结果自然为空（与 db_type 不做强校验的口径验证）
	ghost, gtotal, err := ts.ListRecords(ctx, "mysql", func() *RecordQuery {
		q := window()
		q.InstanceIDs = []uint32{999999}
		q.Page, q.PageSize = 1, 10
		return q
	}())
	if err != nil || gtotal != 0 || len(ghost) != 0 {
		t.Errorf("不存在实例应自然为空: total=%d len=%d err=%v", gtotal, len(ghost), err)
	}

	// 排行同口径：只统计该实例
	top, err := ts.TopDigests(ctx, "mysql", &TopQuery{
		Start: window().Start, End: window().End,
		Metric: "count", MinCount: 1, Limit: 10,
		InstanceIDs: []uint32{instA},
	})
	if err != nil {
		t.Fatalf("TopDigests(instance_ids): %v", err)
	}
	var topCnt uint64
	for _, item := range top.Items {
		topCnt += item.Count
	}
	if topCnt != 2 {
		t.Errorf("排行应只含实例 %d 的 2 条, got %d: %+v", instA, topCnt, top.Items)
	}

	// 趋势同口径
	points, err := ts.Trend(ctx, "mysql", window().Start, window().End, 3600, []uint32{instB})
	if err != nil {
		t.Fatalf("Trend(instance_ids): %v", err)
	}
	var trendCnt uint64
	for _, p := range points {
		trendCnt += p.Count
	}
	if trendCnt != 1 {
		t.Errorf("趋势应只含实例 %d 的 1 条, got %d: %+v", instB, trendCnt, points)
	}

	// 导出同口径（limit+1 探测：3 行 < 100 上限不截断）
	exported, truncated, err := ts.ListExport(ctx, "mysql", func() *RecordQuery {
		q := window()
		q.InstanceIDs = []uint32{instA, instB}
		return q
	}(), 100)
	if err != nil {
		t.Fatalf("ListExport(instance_ids): %v", err)
	}
	if truncated || len(exported) != 3 || !instIn(exported, instA, instB) {
		t.Errorf("导出应含并集 3 行且不截断: len=%d truncated=%v", len(exported), truncated)
	}
}
