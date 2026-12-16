// Package dbtesting 提供数据库适配器的契约测试骨架（Wave 2 使用）。
//
// 各驱动子包（tidb/clickhouse/doris/redis）在自己的测试中调用
// RunAdapterContract(t, adapter)（定义于 contract.go，可跨包导入），
// 断言适配器满足 Adapter 基线契约：Type()/Capabilities() 的基本不变量，
// 以及 Ping 对不可达配置的错误行为。
//
// 本阶段为纯内存断言骨架；真实驱动的契约验证由 Wave 2 各适配器测试
// 自行提供 DSN/连接后扩展。
package dbtesting
