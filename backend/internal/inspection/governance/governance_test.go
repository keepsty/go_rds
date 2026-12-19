package governance

import (
	"context"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/inspection/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// ---------- Fingerprint 编码三路径 ----------

func TestFingerprint(t *testing.T) {
	// 路径 1：已是 32-hex → 原样保留（SQL DIGEST / cw_digest）。
	digest := "0123456789abcdef0123456789abcdef"
	if got := Fingerprint(digest); got != digest {
		t.Errorf("32-hex 应原样保留: got %q", got)
	}
	// 大写 hex 也原样（保留输入形态，不做大小写归一——digest 来源侧
	// 已保证一致性，二次改写反而破坏与慢查询模块的对齐）。
	upper := "0123456789ABCDEF0123456789ABCDEF"
	if got := Fingerprint(upper); got != upper {
		t.Errorf("大写 32-hex 应原样保留: got %q", got)
	}

	// 路径 2：明文实体标识 → md5 32-hex 小写。
	got := Fingerprint("db1.orders")
	if len(got) != 32 {
		t.Fatalf("md5 指纹长度 = %d, 期望 32", len(got))
	}
	want := Fingerprint("db1.orders")
	if got != want || got == "db1.orders" {
		t.Fatalf("明文编码不确定或未编码: %q", got)
	}
	// 确定性：同输入同输出（三处一致原则），不同输入不同指纹。
	if Fingerprint("db2.orders") == got {
		t.Error("不同 FindingKey 不应得到相同指纹")
	}

	// 路径 3：空 → ""（不参与治理）。
	if got := Fingerprint(""); got != "" {
		t.Errorf("空 FindingKey 应返回空串, got %q", got)
	}

	// 非 hex 的 32 字符串必须走 md5（长度恰好但内容非法）。
	notHex := "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	if Fingerprint(notHex) == notHex {
		t.Error("非 hex 32 字符串不应原样保留")
	}
	// 31 位 hex 不是 32-hex，走 md5。
	if Fingerprint("0123456789abcdef0123456789abcde") == "0123456789abcdef0123456789abcde" {
		t.Error("31 位 hex 不应原样保留")
	}
}

// ---------- 五档状态与覆盖值校验 ----------

func TestValidStatus(t *testing.T) {
	for _, s := range []string{StatusOpen, StatusProcessing, StatusResolved, StatusFalsePositive, StatusReviewedSafe} {
		if !ValidStatus(s) {
			t.Errorf("ValidStatus(%q) = false, 期望 true", s)
		}
	}
	for _, s := range []string{"", "OPEN", "closed", "done"} {
		if ValidStatus(s) {
			t.Errorf("ValidStatus(%q) = true, 期望 false", s)
		}
	}
}

func TestValidSeverityOverride(t *testing.T) {
	for _, s := range []string{OverrideEmpty, OverrideCritical, OverrideWarning, OverrideInfo} {
		if !ValidSeverityOverride(s) {
			t.Errorf("ValidSeverityOverride(%q) = false, 期望 true", s)
		}
	}
	for _, s := range []string{"unknown", "ok", "high", "not_applicable"} {
		if ValidSeverityOverride(s) {
			t.Errorf("ValidSeverityOverride(%q) = true, 期望 false", s)
		}
	}
}

// ---------- EffectiveSeverity 矩阵 ----------

func TestEffectiveSeverityMatrix(t *testing.T) {
	// 五态 original × 四种 override 的全矩阵。
	five := []string{
		models.SeverityOK, models.SeverityWarning, models.SeverityCritical,
		models.SeverityUnknown, models.SeverityNotApplicable,
	}
	overrides := []string{OverrideEmpty, OverrideCritical, OverrideWarning, OverrideInfo, "bogus"}

	for _, orig := range five {
		for _, ov := range overrides {
			got := EffectiveSeverity(orig, ov)

			// 非 override 路径（空/非法 override）：ok→info 映射，
			// 其余五态原样；unknown/not_applicable 不做治理映射拦截
			//（original 合法即透传，参与过滤由调用方负责）。
			if ov == OverrideEmpty || ov == "bogus" {
				want := orig
				if orig == models.SeverityOK {
					want = SeverityInfo
				}
				if got != want {
					t.Errorf("EffectiveSeverity(%q, %q) = %q, 期望 %q", orig, ov, got, want)
				}
				continue
			}

			// 合法 override：全部生效（warning 可升 critical 也可降 info，
			// ok 也可被升为 critical——双向升降级 §17.2）。
			if got != ov {
				t.Errorf("EffectiveSeverity(%q, %q) = %q, 期望 override 生效 %q", orig, ov, got, ov)
			}
		}
	}

	// 非法 original → ""（不猜语义，fail-closed）。
	if got := EffectiveSeverity("green", OverrideCritical); got != "" {
		t.Errorf("非法 original 应返回空串, got %q", got)
	}
}

func TestGovernanceSeverity(t *testing.T) {
	cases := map[string]string{
		models.SeverityCritical:      "critical",
		models.SeverityWarning:       "warning",
		models.SeverityOK:            "info",
		models.SeverityUnknown:       "",
		models.SeverityNotApplicable: "",
	}
	for in, want := range cases {
		if got := GovernanceSeverity(in); got != want {
			t.Errorf("GovernanceSeverity(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

// ---------- ExtractFindings ----------

func mkResult(instanceID uint, startedAt time.Time, itemsJSON string) models.InspectionResult {
	return models.InspectionResult{
		InstanceID: instanceID,
		Status:     models.StatusCompleted,
		StartedAt:  startedAt,
		ItemsJSON:  itemsJSON,
	}
}

func TestExtractFindings(t *testing.T) {
	day := func(offset int) time.Time {
		// 固定基准日期避免月末/年末边界：2026-06-15 + offset 天。
		return time.Date(2026, 6, 15, 10, 0, 0, 0, time.Local).AddDate(0, 0, offset)
	}

	results := []models.InspectionResult{
		// 正常拆平：warning + FindingKey。
		mkResult(1, day(-3), `[{"rule_id":"R1","severity":"warning","category":"slow_queries","finding_key":"db1.orders","detail":"慢"},{"rule_id":"R2","severity":"ok","category":"connections","finding_key":"max_conn","detail":"正常"}]`),
		// 空指纹过滤 + unknown/not_applicable 过滤 + Category 归 general。
		mkResult(1, day(-2), `[{"rule_id":"R3","severity":"critical","finding_key":"","detail":"无实体"},{"rule_id":"R4","severity":"unknown","finding_key":"x","detail":"失败"},{"rule_id":"R5","severity":"not_applicable","finding_key":"y","detail":"不适用"},{"rule_id":"R6","severity":"critical","finding_key":"lock_wait","detail":"锁等待"}]`),
		// ItemsJSON 损坏 → 整条跳过。
		mkResult(1, day(-1), `[{"rule_id":broken}`),
		// 另一实例。
		mkResult(2, day(-1), `[{"rule_id":"R7","severity":"warning","finding_key":"0123456789abcdef0123456789abcdef","detail":"digest 型"}]`),
	}

	records := ExtractFindings(results)
	if len(records) != 4 {
		t.Fatalf("拆平条数 = %d, 期望 4: %+v", len(records), records)
	}

	byDetail := map[string]FindingRecord{}
	for _, r := range records {
		byDetail[r.Detail] = r
	}

	slow := byDetail["慢"]
	if slow.Category != "slow_queries" || slow.InstanceID != 1 ||
		slow.Severity != "warning" || slow.Date != "2026-06-12" {
		t.Errorf("拆平字段不符: %+v", slow)
	}
	if slow.Fingerprint != Fingerprint("db1.orders") || len(slow.Fingerprint) != 32 {
		t.Errorf("指纹编码不符: %q", slow.Fingerprint)
	}

	// ok → info（治理口径映射）。
	if okRec := byDetail["正常"]; okRec.Severity != SeverityInfo {
		t.Errorf("ok 应映射 info, got %q", okRec.Severity)
	}
	// 空 Category → general。
	if lockRec := byDetail["锁等待"]; lockRec.Category != models.GeneralCategory || lockRec.Severity != "critical" {
		t.Errorf("归一不符: %+v", lockRec)
	}
	// 32-hex digest 原样。
	if dig := byDetail["digest 型"]; dig.Fingerprint != "0123456789abcdef0123456789abcdef" {
		t.Errorf("digest 型指纹应原样: %q", dig.Fingerprint)
	}
	// "无实体"/"失败"/"不适用" 均不应出现。
	for _, absent := range []string{"无实体", "失败", "不适用"} {
		if _, ok := byDetail[absent]; ok {
			t.Errorf("%q 不应产出 FindingRecord", absent)
		}
	}

	// 空输入与损坏 JSON。
	if got := ExtractFindings(nil); len(got) != 0 {
		t.Errorf("nil 输入应返回空切片")
	}
	if got := ExtractFindings([]models.InspectionResult{mkResult(1, day(0), "not-json")}); len(got) != 0 {
		t.Errorf("损坏 JSON 应整条跳过")
	}
}

// ---------- CountNew / CountFixed ----------

func rec(instanceID uint, date, category, fp string) FindingRecord {
	return FindingRecord{InstanceID: instanceID, Category: category, Fingerprint: fp, Severity: "warning", Date: date}
}

func TestCountNew(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.Local)
	// 窗口 30 天（6,16 → 5,16），近 7 天（6,9 → 6,15）。
	records := []FindingRecord{
		rec(1, "2026-06-14", "locks", "fp-new1"),    // 首现近 7 天 → new
		rec(1, "2026-06-10", "locks", "fp-new2"),    // 首现近 7 天 → new
		rec(1, "2026-06-01", "locks", "fp-old"),     // 首现 > 7 天前 → 不计
		rec(2, "2026-06-13", "memory", "fp-inst2"),  // 实例 2
		rec(1, "2026-04-01", "locks", "fp-ancient"), // 窗口外（且首现在窗口外）→ 不计
	}

	if got := CountNew(records, 1, now, 30, 7); got != 2 {
		t.Errorf("CountNew(instance=1) = %d, 期望 2", got)
	}
	if got := CountNew(records, 2, now, 30, 7); got != 1 {
		t.Errorf("CountNew(instance=2) = %d, 期望 1", got)
	}
	if got := CountNew(records, 0, now, 30, 7); got != 3 {
		t.Errorf("CountNew(全局) = %d, 期望 3", got)
	}
	// newDays=0：仅首现日期=今天算 new（新增 fp-today 于 2026-06-15）。
	records = append(records, rec(1, "2026-06-15", "locks", "fp-today"))
	if got := CountNew(records, 1, now, 30, 0); got != 1 {
		t.Errorf("CountNew(newDays=0) = %d, 期望 1（仅 fp-today）", got)
	}
}

func TestCountFixed(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.Local)
	// 窗口 30 天，静默期 7 天（最后出现 < 6,9 即算 fixed）。
	records := []FindingRecord{
		rec(1, "2026-05-20", "locks", "fp-fixed"),   // 5,20 出现，未复现 → fixed
		rec(1, "2026-06-14", "locks", "fp-active"),  // 最近仍复现 → 不计
		rec(1, "2026-05-18", "locks", "fp-fixed"),   // fp-fixed 的早期出现（不影响最后出现判定）
		rec(2, "2026-05-21", "memory", "fp-fixed2"), // 实例 2
		rec(1, "2026-04-01", "locks", "fp-ancient"), // 窗口外 → 不计
	}

	if got := CountFixed(records, 1, now, 30, 7); got != 1 {
		t.Errorf("CountFixed(instance=1) = %d, 期望 1", got)
	}
	if got := CountFixed(records, 0, now, 30, 7); got != 2 {
		t.Errorf("CountFixed(全局) = %d, 期望 2", got)
	}
	// 静默期 0：所有窗口内有记录且最后出现 < 当天即 fixed（最后出现
	// 日期 < 6,15）。
	if got := CountFixed(records, 1, now, 30, 0); got != 2 {
		t.Errorf("CountFixed(quietDays=0) = %d, 期望 2（fp-fixed 与 fp-active）", got)
	}
}

// ---------- RepeatDays ----------

func TestRepeatDays(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.Local)
	records := []FindingRecord{
		rec(1, "2026-06-15", "locks", "fp-a"),
		rec(1, "2026-06-15", "locks", "fp-a"), // 同日重复 → 仍 1 天
		rec(1, "2026-06-10", "locks", "fp-a"),
		rec(1, "2026-05-20", "locks", "fp-a"),  // 26 天前，窗口内
		rec(1, "2026-04-01", "locks", "fp-a"),  // 窗口外
		rec(2, "2026-06-14", "locks", "fp-a"),  // 其他实例
		rec(1, "2026-06-14", "memory", "fp-a"), // 其他分类
		rec(1, "2026-06-14", "locks", "fp-b"),  // 其他指纹
	}

	if got := RepeatDays(records, 1, "locks", "fp-a", now, 30); got != 3 {
		t.Errorf("RepeatDays = %d, 期望 3（6-15/6-10/5-20）", got)
	}
	// 7 天窗口只剩 2 天。
	if got := RepeatDays(records, 1, "locks", "fp-a", now, 7); got != 2 {
		t.Errorf("RepeatDays(7d) = %d, 期望 2", got)
	}
	// 未出现 → 0。
	if got := RepeatDays(records, 1, "locks", "fp-missing", now, 30); got != 0 {
		t.Errorf("未出现应返回 0, got %d", got)
	}
}

// ---------- SummarizeFindingStatuses ----------

func TestSummarizeFindingStatuses(t *testing.T) {
	rows := []FindingStatus{
		{Status: StatusOpen},
		{Status: StatusOpen},
		{Status: StatusProcessing},
		{Status: StatusResolved},
		{Status: StatusFalsePositive},
		{Status: StatusReviewedSafe},
		{Status: "bogus"}, // 未知状态不计入（防御）
	}
	s := SummarizeFindingStatuses(rows)
	if s.Open != 2 || s.Processing != 1 || s.Resolved != 1 || s.Dismissed != 2 {
		t.Fatalf("分布不符: %+v", s)
	}
	if empty := SummarizeFindingStatuses(nil); empty != (GovernanceSummary{}) {
		t.Fatalf("空输入应为零值: %+v", empty)
	}
}

// ---------- FindingStatus 访问函数（内存 SQLite） ----------

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开内存库失败: %v", err)
	}
	if err := db.AutoMigrate(&FindingStatus{}); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return db
}

func TestUpsertAndGetFindingStatus(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	// nil db / nil 行 / 空 指纹 / 非法状态 / 非法 override 全拒绝。
	if err := UpsertFindingStatus(ctx, nil, &FindingStatus{}); err != gorm.ErrInvalidDB {
		t.Errorf("nil db 应 ErrInvalidDB, got %v", err)
	}
	if err := UpsertFindingStatus(ctx, db, nil); err != gorm.ErrInvalidData {
		t.Errorf("nil 行应 ErrInvalidData, got %v", err)
	}
	badFp := &FindingStatus{InstanceID: 1, Category: "locks", Fingerprint: "", Status: StatusOpen}
	if err := UpsertFindingStatus(ctx, db, badFp); err != gorm.ErrInvalidData {
		t.Errorf("空指纹应拒绝, got %v", err)
	}
	badStatus := &FindingStatus{InstanceID: 1, Category: "locks", Fingerprint: "fp", Status: "closed"}
	if err := UpsertFindingStatus(ctx, db, badStatus); err != gorm.ErrInvalidData {
		t.Errorf("非法状态应拒绝, got %v", err)
	}
	badOv := &FindingStatus{InstanceID: 1, Category: "locks", Fingerprint: "fp", Status: StatusOpen, SeverityOverride: "unknown"}
	if err := UpsertFindingStatus(ctx, db, badOv); err != gorm.ErrInvalidData {
		t.Errorf("非法 override 应拒绝, got %v", err)
	}

	fs := &FindingStatus{
		InstanceID: 1, Category: "locks", Fingerprint: Fingerprint("db1.orders"),
		Status: StatusOpen, Operator: "admin",
	}
	if err := UpsertFindingStatus(ctx, db, fs); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}

	// 唯一键：重复 upsert 更新而非新增（uk_fs 三列唯一）。
	fs2 := &FindingStatus{
		InstanceID: 1, Category: "locks", Fingerprint: Fingerprint("db1.orders"),
		Status: StatusProcessing, SeverityOverride: OverrideCritical,
		Operator: "yang", Remark: "升级处理",
	}
	if err := UpsertFindingStatus(ctx, db, fs2); err != nil {
		t.Fatalf("upsert 失败: %v", err)
	}

	var count int64
	db.Model(&FindingStatus{}).Count(&count)
	if count != 1 {
		t.Fatalf("行数 = %d, 期望 1（唯一键去重）", count)
	}

	got, err := GetFindingStatus(ctx, db, 1, "locks", Fingerprint("db1.orders"))
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got.Status != StatusProcessing || got.SeverityOverride != OverrideCritical || got.Operator != "yang" {
		t.Fatalf("upsert 覆盖不符: %+v", got)
	}

	// 未命中 → ErrRecordNotFound；nil db → ErrInvalidDB。
	if _, err := GetFindingStatus(ctx, db, 1, "locks", "missing"); err != gorm.ErrRecordNotFound {
		t.Errorf("未命中应 ErrRecordNotFound, got %v", err)
	}
	if _, err := GetFindingStatus(ctx, nil, 1, "locks", "fp"); err != gorm.ErrInvalidDB {
		t.Errorf("nil db 应 ErrInvalidDB, got %v", err)
	}
}

func TestListFindingStatus(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	if _, _, err := ListFindingStatus(ctx, nil, 0, "", "", 0, 0); err != gorm.ErrInvalidDB {
		t.Fatalf("nil db 应 ErrInvalidDB, got %v", err)
	}

	rows := []FindingStatus{
		{InstanceID: 1, Category: "locks", Fingerprint: "fp1", Status: StatusOpen},
		{InstanceID: 1, Category: "memory", Fingerprint: "fp2", Status: StatusResolved},
		{InstanceID: 2, Category: "locks", Fingerprint: "fp3", Status: StatusOpen},
	}
	for i := range rows {
		if err := UpsertFindingStatus(ctx, db, &rows[i]); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	// 全量。
	got, total, err := ListFindingStatus(ctx, db, 0, "", "", 0, 0)
	if err != nil || total != 3 || len(got) != 3 {
		t.Fatalf("全量列表不符: total=%d len=%d err=%v", total, len(got), err)
	}
	// 按实例过滤。
	_, total, err = ListFindingStatus(ctx, db, 1, "", "", 0, 0)
	if err != nil || total != 2 {
		t.Fatalf("实例过滤不符: total=%d err=%v", total, err)
	}
	// 按分类过滤。
	_, total, err = ListFindingStatus(ctx, db, 0, "locks", "", 0, 0)
	if err != nil || total != 2 {
		t.Fatalf("分类过滤不符: total=%d err=%v", total, err)
	}
	// 按状态过滤。
	_, total, err = ListFindingStatus(ctx, db, 0, "", StatusOpen, 0, 0)
	if err != nil || total != 2 {
		t.Fatalf("状态过滤不符: total=%d err=%v", total, err)
	}
	// 分页。
	got, total, err = ListFindingStatus(ctx, db, 0, "", "", 1, 2)
	if err != nil || total != 3 || len(got) != 2 {
		t.Fatalf("分页不符: total=%d len=%d err=%v", total, len(got), err)
	}
}

func TestBatchGetByFingerprints(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()

	if _, err := BatchGetByFingerprints(ctx, nil, nil); err != gorm.ErrInvalidDB {
		t.Fatalf("nil db 应 ErrInvalidDB, got %v", err)
	}
	// 空 keys → 空结果非错误。
	got, err := BatchGetByFingerprints(ctx, db, nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("空 keys 应返回空 map, got %v err=%v", got, err)
	}

	rows := []FindingStatus{
		{InstanceID: 1, Category: "locks", Fingerprint: "fp1", Status: StatusOpen, SeverityOverride: OverrideInfo},
		{InstanceID: 1, Category: "locks", Fingerprint: "fp2", Status: StatusResolved},
		{InstanceID: 2, Category: "memory", Fingerprint: "fp1", Status: StatusProcessing},
	}
	for i := range rows {
		if err := UpsertFindingStatus(ctx, db, &rows[i]); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	keys := []FingerprintKey{
		{1, "locks", "fp1"},
		{1, "locks", "fp2"},
		{2, "memory", "fp1"},
		{9, "other", "fpx"}, // 未命中
	}
	got, err = BatchGetByFingerprints(ctx, db, keys)
	if err != nil {
		t.Fatalf("批量查询失败: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("命中数 = %d, 期望 3: %+v", len(got), got)
	}
	if row, ok := got[FingerprintKey{1, "locks", "fp1"}]; !ok || row.Status != StatusOpen || row.SeverityOverride != OverrideInfo {
		t.Errorf("元组 (1,locks,fp1) 不符: %+v", row)
	}
	if row, ok := got[FingerprintKey{2, "memory", "fp1"}]; !ok || row.Status != StatusProcessing {
		t.Errorf("同指纹不同实例不应混淆: %+v", row)
	}
	if _, ok := got[FingerprintKey{9, "other", "fpx"}]; ok {
		t.Error("未命中 key 不应出现在结果中")
	}
}
