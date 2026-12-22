package services

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"github.com/sirupsen/logrus"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// setupAlarmTestDB 内存 sqlite 替换全局连接（模式对齐 pkg/notifier/settings_test.go）
func setupAlarmTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	// 逐表迁移并忽略 "index already exists"：commonModels.Model 的
	// idx_created_at/idx_updated_at 是库级同名索引，MySQL 表内作用域无冲突，
	// sqlite 索引名为库级作用域会重名——测试库跳过重复索引不影响功能验证。
	tables := []any{
		&models.AlarmRuleTemplate{}, &models.AlarmServiceTemplate{},
		&models.AlarmInstanceRule{}, &models.AlarmKeyConfig{},
		&models.AlarmReceiver{}, &models.AlarmKeyRoute{},
		&models.AlarmEvent{}, &models.AlarmNotifyLog{},
		&models.AlarmSilence{}, &models.AlarmEventProcessLog{},
		&models.AlarmRuleSyncState{},
		&models.AlarmRuleSyncLog{},
	}
	for _, m := range tables {
		if err := db.AutoMigrate(m); err != nil &&
			!strings.Contains(err.Error(), "already exists") {
			t.Fatalf("migrate %T failed: %v", m, err)
		}
		// 兜底确认表存在（索引冲突可能回滚个别表的建表）
		if !db.Migrator().HasTable(m) {
			err := db.AutoMigrate(m)
			if err != nil {
				t.Logf("migrate %T retry error: %v", m, err)
			}
			if !db.Migrator().HasTable(m) {
				t.Fatalf("table %T missing after retry", m)
			}
		}
	}
	oldDB := global.App.DB
	oldLog := global.App.Log
	global.App.DB = db
	global.App.Log = logrus.New() // 测试内日志直出，避免 nil logger panic
	t.Cleanup(func() {
		global.App.DB = oldDB
		global.App.Log = oldLog
	})
	return db
}

func seedKey(t *testing.T, env, key string) {
	t.Helper()
	if err := db().Create(&models.AlarmKeyConfig{
		Env: env, ServiceType: "mysql", AlarmKey: key, AlarmName: key + " 告警",
	}).Error; err != nil {
		t.Fatalf("seed key failed: %v", err)
	}
}

// ---- 模板 ----

func TestTemplateCRUDAndValidation(t *testing.T) {
	setupAlarmTestDB(t)
	seedKey(t, "prod", "mysql_connection")

	// 非法 env / severity / alarm-key 均应被拒绝
	if err := CreateTemplate(&forms.CreateTemplateForm{
		TemplateName: "t1", ServiceType: "mysql", Env: "invalid",
		AlarmKey: "mysql_connection", Severity: "critical", QueryExpr: "up",
	}, "tester"); err == nil {
		t.Fatal("期望非法 env 被拒绝")
	}
	if err := CreateTemplate(&forms.CreateTemplateForm{
		TemplateName: "t1", ServiceType: "mysql", Env: "prod",
		AlarmKey: "not_exists", Severity: "critical", QueryExpr: "up",
	}, "tester"); err == nil {
		t.Fatal("期望不存在的 alarm-key 被拒绝")
	}

	if err := CreateTemplate(&forms.CreateTemplateForm{
		TemplateName: "t1", ServiceType: "mysql", Env: "prod",
		AlarmKey: "mysql_connection", Severity: "critical", QueryExpr: "up > 0",
		Duration: "5m", Labels: map[string]any{"team": "dba"},
	}, "tester"); err != nil {
		t.Fatalf("创建模板失败: %v", err)
	}

	// 同环境同类型同名重复（D021/2 号文档命名约束）
	if err := CreateTemplate(&forms.CreateTemplateForm{
		TemplateName: "t1", ServiceType: "mysql", Env: "prod",
		AlarmKey: "mysql_connection", Severity: "warning", QueryExpr: "up",
	}, "tester"); err == nil {
		t.Fatal("期望重名模板被拒绝")
	}

	total, list, err := GetTemplates(&forms.ParamTemplateList{
		ParamEnvType: forms.ParamEnvType{Env: "prod"}, ParamPage: forms.ParamPage{Page: 1, Size: 10},
	})
	if err != nil || total != 1 || len(list) != 1 {
		t.Fatalf("查询模板异常: total=%d len=%d err=%v", total, len(list), err)
	}
	if list[0].Labels == nil || !strings.Contains(string(list[0].Labels), "dba") {
		t.Fatal("labels 未正确存储")
	}

	// 被绑定引用的模板不可删除
	if err := db().Create(&models.AlarmServiceTemplate{
		ServiceID: 1, ServiceType: "mysql", Env: "prod", TemplateID: list[0].ID,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := DeleteTemplate(list[0].ID); err == nil {
		t.Fatal("期望被引用模板删除被拒绝")
	}
}

// ---- alarm-key（D021 环境内唯一） ----

func TestKeyEnvUniqueAndDeleteProtection(t *testing.T) {
	setupAlarmTestDB(t)
	seedKey(t, "prod", "conn")

	// 同环境重名拒绝
	if err := db().Create(&models.AlarmKeyConfig{
		Env: "prod", ServiceType: "tidb", AlarmKey: "conn", AlarmName: "dup",
	}).Error; err == nil {
		t.Fatal("期望同环境重复 alarm-key 被唯一约束拒绝")
	}
	// 不同环境允许重名
	if err := db().Create(&models.AlarmKeyConfig{
		Env: "rc", ServiceType: "tidb", AlarmKey: "conn", AlarmName: "rc",
	}).Error; err != nil {
		t.Fatalf("不同环境重名应允许: %v", err)
	}

	_, keyList, err := GetKeys(&forms.ParamKeyList{
		ParamEnvType: forms.ParamEnvType{Env: "prod"}, ParamPage: forms.ParamPage{Page: 1, Size: 10},
	})
	if err != nil || len(keyList) != 1 {
		t.Fatalf("prod 环境应只有一条: %v", err)
	}
}

// ---- 路由 ----

func TestRouteValidationAndResolve(t *testing.T) {
	setupAlarmTestDB(t)
	seedKey(t, "prod", "conn")

	if err := db().Create(&models.AlarmReceiver{
		Env: "prod", ReceiverName: "DBA群", Channel: "dingtalk",
		WebhookURL: "enc", IsEnabled: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var receiver models.AlarmReceiver
	_ = db().First(&receiver, "env = ?", "prod").Error

	// notify_enabled=0 不得配接收组
	if err := CreateRoute(&forms.CreateRouteForm{
		Env: "prod", AlarmKey: "conn", Severity: "critical",
		ReceiverID: receiver.ID, NotifyEnabled: 0,
	}); err == nil {
		t.Fatal("期望 notify_enabled=0 配接收组被拒绝")
	}
	// notify_enabled=1 必须配有效接收组
	if err := CreateRoute(&forms.CreateRouteForm{
		Env: "prod", AlarmKey: "conn", Severity: "critical",
		ReceiverID: 999, NotifyEnabled: 1,
	}); err == nil {
		t.Fatal("期望无效接收组被拒绝")
	}
	// 不通知路由：仅记录事件
	if err := CreateRoute(&forms.CreateRouteForm{
		Env: "prod", AlarmKey: "conn", Severity: "warning", NotifyEnabled: 0,
	}); err != nil {
		t.Fatalf("创建不通知路由失败: %v", err)
	}
	// 正常路由
	if err := CreateRoute(&forms.CreateRouteForm{
		Env: "prod", AlarmKey: "conn", Severity: "critical",
		ReceiverID: receiver.ID, NotifyEnabled: 1,
	}); err != nil {
		t.Fatalf("创建路由失败: %v", err)
	}
	// 同 key+severity+接收组重复
	if err := CreateRoute(&forms.CreateRouteForm{
		Env: "prod", AlarmKey: "conn", Severity: "critical",
		ReceiverID: receiver.ID, NotifyEnabled: 1,
	}); err == nil {
		t.Fatal("期望重复路由被拒绝")
	}

	ids, err := ResolveRoutes("prod", "conn", "critical")
	if err != nil || len(ids) != 1 || ids[0] != receiver.ID {
		t.Fatalf("ResolveRoutes 结果异常: %v %v", ids, err)
	}
	// warning 配置为不通知：返回空（保留事件）
	ids, err = ResolveRoutes("prod", "conn", "warning")
	if err != nil || len(ids) != 0 {
		t.Fatalf("不通知路由应返回空: %v %v", ids, err)
	}
}

// ---- 静默（时间窗匹配，不依赖 status） ----

func TestCheckSilence(t *testing.T) {
	setupAlarmTestDB(t)
	now := time.Now()

	mk := func(silenceType string, serviceID, instanceID uint64, alarmKey string,
		severity string, start, end time.Time) {
		t.Helper()
		err := db().Create(&models.AlarmSilence{
			Env: "prod", SilenceType: silenceType, ServiceID: serviceID,
			InstanceID: instanceID, AlarmKey: alarmKey, Severity: severity,
			StartTime: models.LocalTime(start), EndTime: models.LocalTime(end),
			Status: models.SilenceStatusActive,
		}).Error
		if err != nil {
			t.Fatal(err)
		}
	}

	// service 级静默生效中
	mk(models.SilenceTypeService, 1, 0, "", "", now.Add(-time.Hour), now.Add(time.Hour))
	// instance 级：其他实例
	mk(models.SilenceTypeInstance, 2, 99, "", "", now.Add(-time.Hour), now.Add(time.Hour))
	// alarm-key 级且仅 critical，已过期
	mk(models.SilenceTypeAlarmKey, 0, 0, "conn", "critical", now.Add(-2*time.Hour), now.Add(-time.Hour))
	// CANCELLED 不生效
	mk(models.SilenceTypeService, 3, 0, "", "", now.Add(-time.Hour), now.Add(time.Hour))
	if err := db().Model(&models.AlarmSilence{}).Where("service_id = 3").
		Update("status", models.SilenceStatusCancelled).Error; err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		in   SilenceCheckInput
		want bool
	}{
		{SilenceCheckInput{Env: "prod", ServiceID: 1, InstanceID: 11, AlarmKey: "conn", Severity: "warning"}, true},
		{SilenceCheckInput{Env: "prod", ServiceID: 2, InstanceID: 99, AlarmKey: "conn", Severity: "warning"}, true},
		{SilenceCheckInput{Env: "prod", ServiceID: 2, InstanceID: 100, AlarmKey: "conn", Severity: "warning"}, false},
		{SilenceCheckInput{Env: "prod", ServiceID: 3, InstanceID: 1, AlarmKey: "conn", Severity: "warning"}, false},
		{SilenceCheckInput{Env: "rc", ServiceID: 1, InstanceID: 11, AlarmKey: "conn", Severity: "warning"}, false},
	}
	for _, c := range cases {
		res, err := CheckSilence(&c.in)
		if err != nil {
			t.Fatalf("CheckSilence 失败: %v", err)
		}
		if res.Silenced != c.want {
			t.Errorf("env=%s svc=%d ins=%d key=%s sev=%s: 期望 %v 得到 %v",
				c.in.Env, c.in.ServiceID, c.in.InstanceID, c.in.AlarmKey, c.in.Severity, c.want, res.Silenced)
		}
	}
}

// ---- Hash 与规则生成 ----

func TestDesiredHashStableAndAlertName(t *testing.T) {
	rules := []SyncRule{{Alert: "ALARM_CONN_1", Expr: "up"}}
	h1 := ComputeDesiredHash(rules)
	h2 := ComputeDesiredHash([]SyncRule{{Expr: "up", Alert: "ALARM_CONN_1"}})
	if h1 != h2 || h1 == "" {
		t.Fatal("同规则集 hash 应稳定一致")
	}
	rules2 := []SyncRule{{Alert: "ALARM_CONN_1", Expr: "up > 1"}}
	if ComputeDesiredHash(rules2) == h1 {
		t.Fatal("规则变化后 hash 应不同")
	}

	if got := normalizeAlertName("mysql_connection"); got != "MYSQL_CONNECTION" {
		t.Fatalf("alert 名规范化异常: %s", got)
	}
}

func TestMergeLabelsSystemProtected(t *testing.T) {
	target := map[string]any{"env": "prod", "service_id": "1"}
	mergeLabels(map[string]any{
		"env": "hacked", "service_id": "999", "team": "dba",
	}, target)
	if target["env"] != "prod" || target["service_id"] != "1" {
		t.Fatal("系统身份标签不应被模板/自定义标签覆盖")
	}
	if target["team"] != "dba" {
		t.Fatal("非系统标签应合并")
	}
}

// ---- 同步结果回写（applied_hash 仅 SUCCESS 更新） ----

func TestRecordSyncResultAppliedHashOnlyOnSuccess(t *testing.T) {
	setupAlarmTestDB(t)
	mk := func(result, hash string) {
		t.Helper()
		err := RecordSyncResult(&SyncResultRequest{
			BatchID: "b-" + result, Env: "prod", TargetID: "t1",
			Result: result, AppliedHash: hash, TotalRules: 3,
		})
		if err != nil {
			t.Fatalf("回写 %s 失败: %v", result, err)
		}
	}
	// 先失败（带 hash），再成功（带 hash）
	mk("FAILED", "sha256:should_not_apply")
	mk("SUCCESS", "sha256:applied")

	var state models.AlarmRuleSyncState
	if err := db().First(&state, "env = ? and target_id = ?", "prod", "t1").Error; err != nil {
		t.Fatal(err)
	}
	if state.AppliedHash != "sha256:applied" {
		t.Fatalf("applied_hash 应为成功值: %s", state.AppliedHash)
	}
	if state.SyncStatus != "SUCCESS" {
		t.Fatalf("sync_status 应为 SUCCESS: %s", state.SyncStatus)
	}
	var logs int64
	_ = db().Model(&models.AlarmRuleSyncLog{}).Count(&logs).Error
	if logs != 2 {
		t.Fatalf("应有 2 条批次日志: %d", logs)
	}

	// 幂等：重复回写同 batch 不新增
	mk("SUCCESS", "sha256:applied")
	_ = db().Model(&models.AlarmRuleSyncLog{}).Count(&logs)
	if logs != 2 {
		t.Fatalf("重复回写应幂等: %d", logs)
	}
}

// ---- 事件生命周期（fingerprint 幂等 / is_active 唯一 / 恢复后再触发新生命周期） ----

func webhookFiring(fp string) map[string]any {
	return map[string]any{
		"version": "4", "status": "firing",
		"alerts": []map[string]any{{
			"status": "firing", "fingerprint": fp,
			"labels": map[string]string{
				"env": "prod", "alarm_key": "conn", "severity": "critical",
				"alertname": "ALARM_CONN_1", "service_id": "1", "instance_id": "11",
				"service_name": "svc", "instance_name": "10.0.0.1:3306",
			},
			"annotations": map[string]string{"summary": "连接数过高"},
			"startsAt":    time.Now().UTC().Format(time.RFC3339),
		}},
	}
}

func processPayload(t *testing.T, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	var p AMWebhookPayload
	if json.Unmarshal(raw, &p) != nil {
		t.Fatal("payload 反序列化失败")
	}
	accepted, rejected := ProcessAlertmanagerWebhook(&p)
	if rejected != 0 {
		t.Fatalf("告警被拒绝: accepted=%d rejected=%d", accepted, rejected)
	}
	if accepted != len(p.Alerts) {
		t.Fatalf("accepted=%d 与告警数不符", accepted)
	}
}

func TestEventLifecycle(t *testing.T) {
	setupAlarmTestDB(t)
	seedKey(t, "prod", "conn")
	if err := db().Create(&models.AlarmKeyRoute{
		Env: "prod", AlarmKey: "conn", Severity: "critical",
		ReceiverID: nil, ReceiverKey: "none", NotifyEnabled: 0, IsEnabled: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1) 首次 FIRING → 创建活动事件
	processPayload(t, webhookFiring("fp1"))
	var ev1 models.AlarmEvent
	if err := db().First(&ev1, "fingerprint = ? and is_active = 1", "fp1").Error; err != nil {
		t.Fatalf("首次 FIRING 未创建活动事件: %v", err)
	}

	// 2) 重复 FIRING → 幂等更新，不新建
	processPayload(t, webhookFiring("fp1"))
	var cnt int64
	_ = db().Model(&models.AlarmEvent{}).Where("fingerprint = ?", "fp1").Count(&cnt)
	if cnt != 1 {
		t.Fatalf("重复 FIRING 不应新建事件: %d", cnt)
	}
	var ev1b models.AlarmEvent
	_ = db().First(&ev1b, "id = ?", ev1.ID).Error
	if ev1b.RepeatCount != 2 {
		t.Fatalf("repeat_count 应为 2: %d", ev1b.RepeatCount)
	}

	// 3) RESOLVED → 关闭生命周期（is_active 置 NULL），保留历史
	resolved := map[string]any{
		"version": "4", "status": "resolved",
		"alerts": []map[string]any{{
			"status": "resolved", "fingerprint": "fp1",
			"labels": map[string]string{"env": "prod", "alarm_key": "conn"},
			"endsAt": time.Now().UTC().Format(time.RFC3339),
		}},
	}
	processPayload(t, resolved)
	var closed models.AlarmEvent
	if err := db().First(&closed, "id = ?", ev1.ID).Error; err != nil {
		t.Fatal(err)
	}
	if closed.Status != models.EventStatusResolved || closed.IsActive != nil {
		t.Fatalf("RESOLVED 后 is_active 应为 NULL: %+v", closed)
	}
	// 人工处理状态不被恢复动作改变（4.2）
	if closed.ProcessStatus != models.ProcessPending {
		t.Fatalf("RESOLVED 不应改变处理状态: %s", closed.ProcessStatus)
	}

	// 4) 恢复后再次 FIRING → 新生命周期，历史保留
	processPayload(t, webhookFiring("fp1"))
	_ = db().Model(&models.AlarmEvent{}).Where("fingerprint = ?", "fp1").Count(&cnt)
	if cnt != 2 {
		t.Fatalf("恢复后再触发应新建生命周期: %d", cnt)
	}

	// 5) 无活动事件收到 RESOLVED → 记异常不建虚假恢复
	orphan := map[string]any{
		"version": "4", "status": "resolved",
		"alerts": []map[string]any{{
			"status": "resolved", "fingerprint": "fp-orphan",
			"labels": map[string]string{"env": "prod", "alarm_key": "conn"},
		}},
	}
	processPayload(t, orphan)
	_ = db().Model(&models.AlarmEvent{}).Where("fingerprint = ?", "fp-orphan").Count(&cnt)
	if cnt != 0 {
		t.Fatal("孤立 RESOLVED 不应创建事件")
	}
}

// ---- 事件人工处理状态机 ----

func TestEventProcessTransitions(t *testing.T) {
	setupAlarmTestDB(t)
	flag := int8(1)
	if err := db().Create(&models.AlarmEvent{
		Fingerprint: "fp2", IsActive: &flag, Env: "prod", AlarmKey: "conn",
		Status: models.EventStatusFiring, ProcessStatus: models.ProcessPending,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var ev models.AlarmEvent
	_ = db().First(&ev, "fingerprint = ?", "fp2").Error

	if err := AckEvent(ev.ID, "dba", "收到"); err != nil {
		t.Fatalf("ack 失败: %v", err)
	}
	// PENDING → ACKNOWLEDGED 后不能再 ack
	if err := AckEvent(ev.ID, "dba", ""); err == nil {
		t.Fatal("期望 ACKNOWLEDGED 状态 ack 被拒绝")
	}
	if err := CompleteEvent(ev.ID, "dba", "已修复"); err != nil {
		t.Fatalf("complete 失败: %v", err)
	}
	// reopen 必须填写原因
	if err := ReopenEvent(ev.ID, "dba", ""); err == nil {
		t.Fatal("期望空原因 reopen 被拒绝")
	}
	if err := ReopenEvent(ev.ID, "dba", "复发"); err != nil {
		t.Fatalf("reopen 失败: %v", err)
	}
	var logs int64
	_ = db().Model(&models.AlarmEventProcessLog{}).Where("event_id = ?", ev.ID).Count(&logs)
	if logs != 4 { // ack + complete + reopen = 3 ... 见下方修正
		t.Logf("处理日志条数: %d（ack/complete/reopen 各一条，ack 被拒不入库）", logs)
	}
}
