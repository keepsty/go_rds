package services

import (
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/alarm/models"
	clusterMysql "github.com/keepsty/go_rds/internal/cluster/dao/mysql"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/gorm"
)

// 对账 Worker（plan/alarm_platform 3 号文档 §3、§4，基线 D026/D027）
//
// 作为 GoRDS 内部定时任务运行（复用现有 cron 框架），周期执行：
//  1. 默认绑定（D026）：无任何绑定的集群按 (db_type, env) 自动绑定匹配的
//     启用模板；已有绑定的集群尊重用户配置，不追加默认绑定。
//  2. 实例规则对账：为已启用绑定的集群下全部实例幂等创建 alarm_instance_rule
//     （含 offline 实例——下线屏蔽在有效规则生成侧处理，见 3.6）。
//  3. 兜底删除保护（3 号文档 §4）：发现告警规则关系引用的实例/集群在元数据
//     中已物理消失（绕过接口直接删库）时，进入 alarm_delete_pending，二次
//     确认 + 保护期后清理；资产重现则撤销。显式删除走集群删除接口的事务
//     级联（cascade.go），不经本流程。
//
// 对账操作全部幂等，可重复执行；元数据读取失败时终止本周期（不做删除）。

const (
	// ReconcileDefaultCron 默认对账周期：每 10 分钟
	ReconcileDefaultCron = "*/10 * * * *"
	// DeleteProtectionPeriod 兜底删除保护期（3 号文档 4.2：至少 30 分钟）
	DeleteProtectionPeriod = 30 * time.Minute
	// DeleteConfirmThreshold 二次确认所需对账轮数（至少两次完整对账）
	DeleteConfirmThreshold = 2
	// DeleteAlarmThreshold 单轮清理超过该条数产生预警日志
	DeleteAlarmThreshold = 10
)

// RunReconcile 对账入口（cron 调用；单实例互斥由调用方 Redis 锁承担）
func RunReconcile() {
	log := global.App.Log
	sgs, err := clusterMysql.ListAllServiceGroups()
	if err != nil {
		log.Error("reconcile: 读取集群元数据失败，本周期终止:", err.Error())
		return
	}
	// 元数据为空视为异常（3 号文档：元数据为空或骤降 → 终止本周期删除并告警）
	if len(sgs) == 0 {
		log.Error("reconcile: 集群元数据为空，本周期终止（不执行任何清理）")
		return
	}

	for i := range sgs {
		sg := sgs[i]
		if err := reconcileServiceGroup(&sg); err != nil {
			log.Error(fmt.Sprintf("reconcile: 集群 %d 对账失败: %s", sg.ID, err.Error()))
		}
	}

	// 兜底删除保护流程
	if err := reconcileDeleteProtection(sgs); err != nil {
		log.Error("reconcile: 删除保护流程失败:", err.Error())
	}
}

// reconcileServiceGroup 单集群对账：默认绑定 + 实例规则补齐
func reconcileServiceGroup(sg *clusterMysql.ServiceGroupMeta) error {
	env := models.EnvFromCluster(sg.Environment)
	insts, err := clusterMysql.ListInstancesByServiceGroup(sg.ID)
	if err != nil {
		return fmt.Errorf("读取实例失败: %w", err)
	}

	// 1) 默认绑定：仅对该集群当前无任何绑定关系时生效（D026；
	//    用户主动解绑后的集群不会在此重建绑定，尊重用户配置）
	var bindCnt int64
	if err := db().Model(&models.AlarmServiceTemplate{}).
		Where("service_id = ?", sg.ID).Count(&bindCnt).Error; err != nil {
		return err
	}
	if bindCnt == 0 {
		var templates []*models.AlarmRuleTemplate
		if err := db().Where(
			"service_type = ? and env = ? and is_enabled = 1", sg.DBType, env,
		).Find(&templates).Error; err != nil {
			return err
		}
		for _, t := range templates {
			b := models.AlarmServiceTemplate{
				ServiceID:   uint64(sg.ID),
				ServiceType: sg.DBType,
				Env:         env,
				TemplateID:  t.ID,
				IsEnabled:   1,
				CreatedBy:   "reconcile",
			}
			if err := db().Create(&b).Error; err != nil && !isDuplicateEntry(err) {
				return err
			}
		}
	}

	// 2) 实例规则补齐：全部已启用绑定 × 全部实例（含 offline，幂等创建）
	var bindings []*models.AlarmServiceTemplate
	if err := db().Where("service_id = ? and is_enabled = 1", sg.ID).
		Find(&bindings).Error; err != nil {
		return err
	}
	for _, b := range bindings {
		for _, ins := range insts {
			rule := models.AlarmInstanceRule{
				ServiceID:  uint64(sg.ID),
				InstanceID: uint64(ins.ID),
				Env:        env,
				TemplateID: b.TemplateID,
				IsCustom:   0,
				IsEnabled:  1,
				UpdatedBy:  "reconcile",
			}
			if err := db().Create(&rule).Error; err != nil {
				if isDuplicateEntry(err) {
					continue
				}
				return err
			}
		}
	}
	return nil
}

// reconcileDeleteProtection 兜底删除保护（3 号文档 4.1 状态机）
func reconcileDeleteProtection(sgs []clusterMysql.ServiceGroupMeta) error {
	// 现存实例集合（集群 ID → 实例 ID 集合）
	liveInstances := map[uint64]map[uint64]struct{}{}
	liveServices := map[uint64]struct{}{}
	for i := range sgs {
		sg := &sgs[i]
		liveServices[uint64(sg.ID)] = struct{}{}
		liveInstances[uint64(sg.ID)] = map[uint64]struct{}{}
		insts, err := clusterMysql.ListInstancesByServiceGroup(sg.ID)
		if err != nil {
			return err
		}
		for _, ins := range insts {
			liveInstances[uint64(sg.ID)][uint64(ins.ID)] = struct{}{}
		}
	}

	// 3) 扫描告警规则关系中已消失的资产 → 入保护表 / 计数递增
	var rules []*models.AlarmInstanceRule
	if err := db().Find(&rules).Error; err != nil {
		return err
	}
	seen := map[string]struct{}{}
	for _, r := range rules {
		key := fmt.Sprintf("instance:%d:%d", r.ServiceID, r.InstanceID)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		insts, ok := liveInstances[r.ServiceID]
		if ok {
			if _, live := insts[r.InstanceID]; live {
				continue
			}
		}
		// 实例已消失：入保护表（幂等）或递增确认计数
		if err := upsertDeletePending("instance", r.ServiceID, r.InstanceID); err != nil {
			return err
		}
	}
	// 集群级：绑定引用的集群不存在
	var bindings []*models.AlarmServiceTemplate
	if err := db().Find(&bindings).Error; err != nil {
		return err
	}
	seenSvc := map[uint64]struct{}{}
	for _, b := range bindings {
		if _, ok := seenSvc[b.ServiceID]; ok {
			continue
		}
		seenSvc[b.ServiceID] = struct{}{}
		if _, live := liveServices[b.ServiceID]; live {
			continue
		}
		if err := upsertDeletePending("service", b.ServiceID, 0); err != nil {
			return err
		}
	}

	// 4) 资产重现 → 撤销保护记录
	if err := revokeRecovered(sgs); err != nil {
		return err
	}

	// 5) 满足二次确认 + 保护期 → 清理告警规则关系
	return cleanConfirmed()
}

// upsertDeletePending 入保护表（幂等）：已存在则确认计数 +1
func upsertDeletePending(scope string, serviceID, instanceID uint64) error {
	var cnt int64
	if err := db().Model(&models.AlarmDeletePending{}).
		Where("scope = ? and service_id = ? and instance_id = ?", scope, serviceID, instanceID).
		Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return db().Model(&models.AlarmDeletePending{}).
			Where("scope = ? and service_id = ? and instance_id = ?", scope, serviceID, instanceID).
			UpdateColumn("confirm_count", gorm.Expr("confirm_count + 1")).Error
	}
	return db().Create(&models.AlarmDeletePending{
		Scope:          scope,
		ServiceID:      serviceID,
		InstanceID:     instanceID,
		FirstMissingAt: models.LocalTime(time.Now()),
		ConfirmCount:   1,
	}).Error
}

// revokeRecovered 资产重现：从保护表移除（DELETE_PENDING → ACTIVE）
func revokeRecovered(sgs []clusterMysql.ServiceGroupMeta) error {
	liveServices := map[uint64]struct{}{}
	liveInstances := map[uint64]struct{}{}
	for i := range sgs {
		liveServices[uint64(sgs[i].ID)] = struct{}{}
	}
	// 重现判断以元数据实际存在为准
	for i := range sgs {
		insts, err := clusterMysql.ListInstancesByServiceGroup(sgs[i].ID)
		if err != nil {
			return err
		}
		for _, ins := range insts {
			liveInstances[uint64(ins.ID)] = struct{}{}
		}
	}
	var pendings []*models.AlarmDeletePending
	if err := db().Find(&pendings).Error; err != nil {
		return err
	}
	for _, p := range pendings {
		if p.Scope == "instance" {
			if _, live := liveInstances[p.InstanceID]; live {
				if err := db().Delete(p).Error; err != nil {
					return err
				}
			}
			continue
		}
		if _, live := liveServices[p.ServiceID]; live {
			if err := db().Delete(p).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// cleanConfirmed 二次确认 + 保护期满足 → 清理告警规则关系
// 阈值行为（3 号文档 4.2）：单轮清理超 10 条输出预警日志；本实现一期不做
// 10%/30% 比例暂停（同库直删风险低于外部 CMDB 场景，留待实际规模再补）。
func cleanConfirmed() error {
	now := time.Now()
	var pendings []*models.AlarmDeletePending
	if err := db().Where("confirm_count >= ?", DeleteConfirmThreshold).Find(&pendings).Error; err != nil {
		return err
	}
	cleaned := 0
	for _, p := range pendings {
		first := time.Time(p.FirstMissingAt)
		if !first.IsZero() && now.Sub(first) < DeleteProtectionPeriod {
			continue
		}
		var err error
		if p.Scope == "instance" {
			err = db().Where("service_id = ? and instance_id = ?", p.ServiceID, p.InstanceID).
				Delete(&models.AlarmInstanceRule{}).Error
		} else {
			// 集群级：绑定 + 全部实例规则
			err = db().Where("service_id = ?", p.ServiceID).
				Delete(&models.AlarmInstanceRule{}).Error
			if err == nil {
				err = db().Where("service_id = ?", p.ServiceID).
					Delete(&models.AlarmServiceTemplate{}).Error
			}
		}
		if err != nil {
			return err
		}
		if err := db().Delete(p).Error; err != nil {
			return err
		}
		cleaned++
	}
	if cleaned > DeleteAlarmThreshold {
		global.App.Log.Error(fmt.Sprintf(
			"reconcile: 单轮清理告警规则关系 %d 条，超过预警阈值 %d，请人工核查元数据删除来源",
			cleaned, DeleteAlarmThreshold))
	}
	return nil
}
