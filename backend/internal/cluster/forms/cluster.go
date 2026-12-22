package forms

// ParamClusterList 集群列表查询参数
type ParamClusterList struct {
	Page         int `json:"page" form:"page"`
	Size         int `json:"size" form:"size"`
	ProductionID int `json:"production_id"`
}

// InstanceDetail 实例状态更新参数
type InstanceDetail struct {
	ID             int64  `json:"id" form:"id"`
	Status         int64  `json:"status" form:"status"`
	HostId         int64  `json:"host_id" form:"host_id"`
	ServiceGroupID int64  `json:"servicegroup_id" form:"servicegroup_id"`
	Port           int64  `json:"port" form:"port"`
	Role           int64  `json:"role" form:"role"`
	Purpose        string `json:"purpose" form:"purpose"`
	MysqlVersion   string `json:"mysql_version" form:"mysql_version"`
}

// CreateClusterForm 创建集群
type CreateClusterForm struct {
	ProdID             int    `json:"prod_id" binding:"required"`
	Name               string `json:"name" binding:"required,min=2,max=128"`
	DBAUser            string `json:"dba_user" binding:"required,max=64"`
	RDOwner            string `json:"rd_owner" binding:"required,max=64"`
	ServiceLevel       int8   `json:"service_level"`
	Environment        int8   `json:"environment"`
	HAType             int8   `json:"ha_type"`
	Middleware         int8   `json:"middleware"`
	DBType             string `json:"db_type" binding:"omitempty,max=32"`
	DnsName            string `json:"dns_name" binding:"max=128"`
	Vip                string `json:"vip" binding:"max=64"`
	ClusterDescription string `json:"cluster_description" binding:"max=512"`
	PeakTime           string `json:"peak_time" binding:"max=64"`
}

// UpdateClusterForm 更新集群
type UpdateClusterForm struct {
	ProdID             int    `json:"prod_id" binding:"required"`
	Name               string `json:"name" binding:"required,min=2,max=128"`
	DBAUser            string `json:"dba_user" binding:"required,max=64"`
	RDOwner            string `json:"rd_owner" binding:"required,max=64"`
	ServiceLevel       int8   `json:"service_level"`
	Environment        int8   `json:"environment"`
	HAType             int8   `json:"ha_type"`
	Middleware         int8   `json:"middleware"`
	DBType             string `json:"db_type" binding:"omitempty,max=32"`
	DnsName            string `json:"dns_name" binding:"max=128"`
	Vip                string `json:"vip" binding:"max=64"`
	ClusterDescription string `json:"cluster_description" binding:"max=512"`
	PeakTime           string `json:"peak_time" binding:"max=64"`
}
