package services

import (
	"fmt"

	alarmServices "github.com/keepsty/go_rds/internal/alarm/services"
	"github.com/keepsty/go_rds/internal/cluster/dao/mysql"
	"github.com/keepsty/go_rds/internal/cluster/forms"
	"github.com/keepsty/go_rds/internal/cluster/models"
	"github.com/keepsty/go_rds/internal/global"
)

func GetClusters(pl *forms.ParamClusterList) (data []*models.ServiceGroupList, err error) {
	data, err = mysql.GetClusters(pl)
	return
}

func GetClusterByID(id int64) (data []*models.ServiceGroupDetail, err error) {
	data, err = mysql.GetClusterByID(id)
	return
}

func GetClusterInsByID(id int64) (data []*models.ServiceGroupInsDetail, err error) {
	data, err = mysql.GetClusterInsByID(id)
	if err != nil {
		return
	}
	fillInsightInstanceID(data)
	return
}

// fillInsightInstanceID 为集群实例列表填充平台实例 ID（insight_instances.id）。
// 集群实例（database_instance+hosts，sqlx 体系）与慢查询 v2 数据（按
// insight_instances.id 记录）是两套 ID 体系，这里按 hostname（回退 ip）+ port
// 一次性批量 IN 查询平台实例后内存配对；匹配不到填 0（前端按"未接入平台"降级）。
// 映射查询失败仅记日志并保持 0，不影响实例列表主流程。
func fillInsightInstanceID(data []*models.ServiceGroupInsDetail) {
	if len(data) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(data)*2)
	hosts := make([]string, 0, len(data)*2)
	for _, row := range data {
		for _, h := range []string{row.Hostname, row.IP} {
			if h == "" {
				continue
			}
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			hosts = append(hosts, h)
		}
	}
	insRefs, err := mysql.GetInsightInstancesByHostnames(hosts)
	if err != nil {
		global.App.Log.Errorf("查询平台实例映射失败，集群实例将标记为未接入: %v", err)
		return
	}
	for _, row := range data {
		row.InsightInstanceID = matchInsightInstanceID(row.Hostname, row.IP, row.Port, insRefs)
	}
}

// matchInsightInstanceID 按 hostname 优先、ip 回退 + port 精确匹配平台实例 ID，
// 未命中返回 0。port 两端口语义一致：均为数据库服务端口。
func matchInsightInstanceID(hostname, ip string, port int64, candidates []mysql.InsightInstanceRef) uint64 {
	byHost := make(map[string][]mysql.InsightInstanceRef, len(candidates))
	for _, c := range candidates {
		byHost[c.Hostname] = append(byHost[c.Hostname], c)
	}
	lookup := func(host string) uint64 {
		for _, c := range byHost[host] {
			if int64(c.Port) == port {
				return c.ID
			}
		}
		return 0
	}
	if hostname != "" {
		if id := lookup(hostname); id != 0 {
			return id
		}
	}
	if ip != "" {
		return lookup(ip)
	}
	return 0
}

func GetClusterDBSByID(id int64) (data []*models.ServiceGroupDBsDetail, err error) {
	queryDbCnt := "select count(1) from database_database as db where db.servicegroup_id=?"
	cnt, err := mysql.GetDataCount(queryDbCnt, &id)
	if err != nil {
		return nil, err
	}
	DBdata := make([]*models.ServiceGroupDBsDetail, 0, cnt)
	DBdata, err = mysql.GetClusterDBsByID(id, cnt)
	if err != nil {
		return nil, err
	}
	tables, err := GetClusterTablesBySGID(id)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(DBdata); i++ {
		DBdata[i].Tables = make([]*models.ServiceGroupDBTableDetail, 0, len(tables))
		for j := 0; j < len(tables); j++ {
			if DBdata[i].ID == tables[j].DbID {
				DBdata[i].Tables = append(DBdata[i].Tables, tables[j])
			}
		}
	}
	data = DBdata
	return
}

func GetClusterTablesBySGID(id int64) (data []*models.ServiceGroupDBTableDetail, err error) {
	data, err = mysql.GetClusterTablesBySGID(id)
	return
}

func GetClusterDBDetailByID(id int64) (data []*models.ServiceGroupDBTableDetail, err error) {
	data, err = mysql.GetClusterDBDetailByID(id)
	return
}

func GetClusterProxyListByID(id int64) (data []*models.ServiceGroupProxyListDetail, err error) {
	queryDbCnt := "select count(1) from database_proxysql as dp where  dp.servicegroup_id=?"
	cnt, err := mysql.GetDataCount(queryDbCnt, &id)
	if err != nil {
		return nil, err
	}
	ProxyList := make([]*models.ServiceGroupProxyListDetail, 0, cnt)
	ProxyList, err = mysql.GetClusterProxyListByID(id, cnt)
	if err != nil {
		return nil, err
	}
	ProxyMysqlServer, err := GetClusterProxyHostInfoBySGID(id)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(ProxyList); i++ {
		ProxyList[i].ProxyMysqlServer = make([]*models.ProxyHostInfoDetail, 0, len(ProxyMysqlServer))
		for k := 0; k < len(ProxyMysqlServer); k++ {
			if ProxyList[i].ID == ProxyMysqlServer[k].ProxysqlID {
				ProxyList[i].ProxyMysqlServer = append(ProxyList[i].ProxyMysqlServer, ProxyMysqlServer[k])
			}
		}
	}
	data = ProxyList
	return
}

func GetClusterProxyDetailBySGID(id int64) (data []*models.ServiceGroupProxyDetail, err error) {
	data, err = mysql.GetClusterProxyDetailBySGID(id)
	return
}

func GetClusterProxyHostInfoBySGID(id int64) (data []*models.ProxyHostInfoDetail, err error) {
	data, err = mysql.GetClusterProxyHostInfoBySGID(id)
	return
}

func CreateCluster(c *forms.CreateClusterForm) (int64, error) {
	return mysql.CreateCluster(c)
}

func UpdateCluster(id int64, c *forms.UpdateClusterForm) error {
	return mysql.UpdateCluster(id, c)
}

func DeleteCluster(id int64) error {
	// 告警中心级联（plan/alarm_platform 3 号文档 4.5 / 基线 D012、D027 主路径）：
	// 先在事务内删除该集群的告警绑定与实例规则，再删集群记录；
	// 告警删除失败则中止集群删除（避免产生孤儿规则关系）。
	// 若后续集群删除本身失败，兜底对账会按"规则存在但集群不存在"清理。
	if err := alarmServices.DeleteAlarmDataByServiceGroup(uint64(id)); err != nil {
		return fmt.Errorf("级联删除告警规则数据失败: %w", err)
	}
	return mysql.DeleteCluster(id)
}
