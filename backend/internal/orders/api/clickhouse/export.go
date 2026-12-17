package clickhouse

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/keepsty/go_rds/internal/database"
	dbclickhouse "github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/internal/orders/api/file"
	"github.com/keepsty/go_rds/pkg/notifier"
	"github.com/keepsty/go_rds/pkg/utils"
)

// ExecuteClickHouseExportToFile ClickHouse 数据导出执行器（SELECT → 文件）。
type ExecuteClickHouseExportToFile struct {
	*base.DBConfig
}

// filePath 导出文件目录（对齐 tidb/mysql 导出器）。
var filePath = "./media"

// Run 执行导出：适配器 Query（全量行）→ CSV/XLSX → 加密压缩 → 删除原文件。
// 与 tidb 导出器同一套文件处理链路（file.ToCSV/ToExcel + EncryptAndTarGzFiles）。
func (e *ExecuteClickHouseExportToFile) Run() (data base.ReturnData, err error) {
	startTime := time.Now()

	logger := base.NewExecuteLogger()
	publisher := base.NewRedisPublisher()

	log := func(msg string) {
		cleaned := strings.TrimSpace(msg)
		formatted := logger.Add(cleaned) + "\n"
		publisher.Publish(e.OrderID, e.TaskID, utils.RenderLogStream, formatted)
	}

	_, qa, err := newExecutors()
	if err != nil {
		log(err.Error())
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}

	connCfg := toConnectionConfig(e.DBConfig)
	ctx := context.Background()

	// 探活（适配器无状态，Ping 仅用于访问性检查与日志）
	if err := qa.Ping(ctx, connCfg); err != nil {
		log(fmt.Sprintf("访问数据库(%s:%d)失败，错误：%s", e.Hostname, e.Port, err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("连接到数据库(%s:%d)", e.Hostname, e.Port))

	// 执行 SELECT（MaxRows=0 不限制行数，全量导出）
	res, err := qa.Query(ctx, connCfg, database.QueryRequest{
		SQL:    e.SQL,
		Schema: e.Schema,
	})
	if err != nil {
		log(fmt.Sprintf("SQL执行失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log("执行SQL语句")

	columns := res.Columns

	// 行数据写入导出文件（适配器返回已字符串化的行，直接投递通道）
	g := new(errgroup.Group)

	var fileName, fullFileName string
	ch := make(chan []interface{}, 10)
	switch e.ExportFileFormat {
	case "CSV":
		fileName = fmt.Sprintf("%s.csv", e.TaskID)
		fullFileName = fmt.Sprintf("%s/%s", filePath, fileName)
		g.Go(func() error {
			return file.ToCSV(columns, ch, fullFileName)
		})
	case "XLSX":
		fileName = fmt.Sprintf("%s.xlsx", e.TaskID)
		fullFileName = fmt.Sprintf("%s/%s", filePath, fileName)
		g.Go(func() error {
			return file.ToExcel(columns, ch, fullFileName)
		})
	}

	// 投递行数据后关闭通道（对齐 tidb 导出器：主协程投递、导出协程消费）
	for _, row := range res.Rows {
		ch <- row
	}
	close(ch)

	rowCount := int64(len(res.Rows))
	if err := g.Wait(); err != nil {
		log(fmt.Sprintf("处理行数据失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log("处理行数据")

	// 加密和压缩文件
	encryptFileName := fileName + ".zip"
	encryptFilePath := fmt.Sprintf("%s/%s", filePath, encryptFileName)
	key := utils.GenerateRandomString(24)
	_ = utils.EncryptAndTarGzFiles(fileName, encryptFileName, filePath, key)
	log(fmt.Sprintf("加密和压缩文件%s -> %s", fullFileName, encryptFileName))

	// 删除原文件
	if err := os.Remove(fullFileName); err != nil {
		log(fmt.Sprintf("删除文件%s失败，错误：%s", fullFileName, err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("文件%s删除成功", fullFileName))

	executeCostTime := utils.HumanfriendlyTimeUnit(time.Since(startTime))
	log(fmt.Sprintf("执行成功，影响行数%d，执行耗时：%s", rowCount, executeCostTime))

	// 导出文件元信息
	fileSize, _ := utils.GetFileSize(encryptFilePath)
	downloadURL := fmt.Sprintf("/orders/download/exportfile/%s", encryptFileName)
	if noticeURL, noticeErr := notifier.LoadNoticeURL(); noticeErr != nil {
		log(fmt.Sprintf("加载通知地址失败，已使用相对下载地址，错误：%s", noticeErr.Error()))
	} else if noticeURL != "" {
		downloadURL = fmt.Sprintf("%s/orders/download/exportfile/%s", noticeURL, encryptFileName)
	}

	data.ExportFile = base.ExportFile{
		EncryptionKey: string(key),
		FileName:      encryptFileName,
		FilePath:      encryptFilePath,
		ContentType:   "xlsx",
		FileSize:      fileSize,
		ExportRows:    rowCount,
		DownloadUrl:   downloadURL,
	}
	data.ExecuteLog = logger.String()
	data.ExecuteCostTime = executeCostTime
	return
}

// 编译期守卫：导出走适配器只读路径，不依赖写执行能力。
var _ database.SQLAdapter = dbclickhouse.New()
