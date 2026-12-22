package mysql

import "fmt"

// ServiceGroupMeta 集群元数据摘要（供告警等其他模块查询使用）
type ServiceGroupMeta struct {
	ID          int64  `db:"id" json:"id"`
	Name        string `db:"name" json:"name"`
	ProdID      int64  `db:"prod_id" json:"prod_id"`
	Environment int8   `db:"environment" json:"environment"`
	DBType      string `db:"db_type" json:"db_type"`
}

// GetServiceGroupMeta 按 ID 查询集群元数据摘要
func GetServiceGroupMeta(id int64) (*ServiceGroupMeta, error) {
	var m ServiceGroupMeta
	err := db.Get(&m,
		`select id, IFNULL(name,'') as name, IFNULL(prod_id,0) as prod_id,
			IFNULL(environment,0) as environment, IFNULL(db_type,'mysql') as db_type
		 from database_servicegroup where id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("查询集群元数据失败 [id=%d]: %w", id, err)
	}
	return &m, nil
}

// CountInstancesByServiceGroup 统计集群下实例数量
func CountInstancesByServiceGroup(servicegroupID int64) (int64, error) {
	var cnt int64
	err := db.Get(&cnt,
		`select count(1) from database_instance where servicegroup_id = ?`, servicegroupID)
	return cnt, err
}

// ListInstanceMeta 查询集群下实例元数据（对账 Worker 使用）
type InstanceMeta struct {
	ID       int64  `db:"id" json:"id"`
	Status   int    `db:"status" json:"status"`
	Role     int    `db:"role" json:"role"`
	Port     int    `db:"port" json:"port"`
	HostName string `db:"host_name" json:"host_name"`
	IP       string `db:"ip" json:"ip"`
}

// ListInstancesByServiceGroup 查询集群下全部实例及主机信息
func ListInstancesByServiceGroup(servicegroupID int64) ([]InstanceMeta, error) {
	rows := make([]InstanceMeta, 0, 8)
	err := db.Select(&rows,
		`select di.id, di.status, di.role, di.port,
			IFNULL(h.name,'') as host_name, IFNULL(h.ip,'') as ip
		 from database_instance di left join hosts h on di.host_id = h.id
		 where di.servicegroup_id = ?`, servicegroupID)
	return rows, err
}

// ListAllServiceGroups 查询全部集群元数据（对账 Worker 全量对账使用）
func ListAllServiceGroups() ([]ServiceGroupMeta, error) {
	rows := make([]ServiceGroupMeta, 0, 64)
	err := db.Select(&rows,
		`select id, IFNULL(name,'') as name, IFNULL(prod_id,0) as prod_id,
			IFNULL(environment,0) as environment, IFNULL(db_type,'mysql') as db_type
		 from database_servicegroup`)
	return rows, err
}
