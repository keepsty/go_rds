package services

import (
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/internal/global"

	"gorm.io/gorm"
)

// 集群删除级联（plan/alarm_platform 3 号文档 4.5、基线 D012/D027 主路径）
//
// 由 cluster services.DeleteCluster 在删除集群前调用：
// 同一 GORM 事务内删除该集群的绑定关系与全部实例规则（含自定义快照）；
// Prometheus 侧规则由 desired_hash 变化经 Rule Sync 下轮发布删除。
//
// 时序与降级：本函数先提交（告警数据先删），随后集群记录才被删除；
// 若集群删除失败，兜底对账会把"规则关系存在但集群不存在"作为消失资产
// 走删除保护状态机（不会造成规则残留）。

// DeleteAlarmDataByServiceGroup 集群级联删除告警规则数据（事务）
func DeleteAlarmDataByServiceGroup(serviceID uint64) error {
	return db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("service_id = ?", serviceID).
			Delete(&models.AlarmInstanceRule{}).Error; err != nil {
			return err
		}
		if err := tx.Where("service_id = ?", serviceID).
			Delete(&models.AlarmServiceTemplate{}).Error; err != nil {
			return err
		}
		// 兜底保护表中可能存在的残留记录一并清理
		if err := tx.Where("service_id = ?", serviceID).
			Delete(&models.AlarmDeletePending{}).Error; err != nil {
			return err
		}
		return nil
	})
}

// DeleteAlarmDataByInstance 实例级联删除告警规则数据（事务；实例删除入口确认后接入）
func DeleteAlarmDataByInstance(serviceID, instanceID uint64) error {
	global.App.Log.Info("delete alarm data for instance:",
		serviceID, instanceID)
	return db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("service_id = ? and instance_id = ?", serviceID, instanceID).
			Delete(&models.AlarmInstanceRule{}).Error; err != nil {
			return err
		}
		return tx.Where("scope = ? and service_id = ? and instance_id = ?", "instance", serviceID, instanceID).
			Delete(&models.AlarmDeletePending{}).Error
	})
}
