// slowlog-shim 慢日志单行化工具（GORDS 阶段 D-v2 / DV2a）。
//
// 读慢日志文件 → 多行记录组装 → 单行 key=value 输出，作为 clicktail
// regex parser 的输入（TiDB 链路必经；MySQL/Doris 亦可用本工具统一注入
// instance_id，见 deploy/clicktail/README.md）。输出键名与
// gorods_slowquery 两表列名一致（regex 命名捕获组=列名，见 shim 包注释）。
//
// 用法：
//
//	slowlog-shim -format tidb -file /var/log/tidb-slow.log -instance-id 3 -stdout
//	slowlog-shim -format mysql -file mysql-slow.log -instance-id 3 -out flat.log
//
// 注意：时间统一转本机时区墙钟（部署约定 go_rds 与 CH 同时区），
// 截断到秒（DateTime 列精度取舍见 shim 包注释）。
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/keepsty/go_rds/internal/slowquery/shim"
)

func main() {
	var (
		format     = flag.String("format", "tidb", "输入格式: mysql|tidb|doris（doris 走 mysql 分支）")
		file       = flag.String("file", "", "慢日志文件路径（必填）")
		instanceID = flag.Uint("instance-id", 0, "平台实例 ID（注入 instance_id 键，必填）")
		out        = flag.String("out", "", "输出文件路径；与 -stdout 二选一")
		stdout     = flag.Bool("stdout", false, "输出到标准输出")
	)
	flag.Parse()

	if *file == "" {
		fmt.Fprintln(os.Stderr, "slowlog-shim: -file 必填")
		flag.Usage()
		os.Exit(2)
	}
	if *instanceID == 0 {
		fmt.Fprintln(os.Stderr, "slowlog-shim: -instance-id 必填（平台实例 ID）")
		flag.Usage()
		os.Exit(2)
	}
	if !*stdout && *out == "" {
		fmt.Fprintln(os.Stderr, "slowlog-shim: -stdout 与 -out 二选一")
		flag.Usage()
		os.Exit(2)
	}

	content, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "slowlog-shim: 读文件失败: %v\n", err)
		os.Exit(1)
	}

	lines, skipped := shim.Flatten(string(content), shim.Options{
		Format:     *format,
		InstanceID: uint32(*instanceID),
	})

	var w io.Writer = os.Stdout
	if !*stdout {
		f, err := os.Create(*out)
		if err != nil {
			fmt.Fprintf(os.Stderr, "slowlog-shim: 创建输出文件失败: %v\n", err)
			os.Exit(1)
		}
		defer f.Close() //nolint:errcheck // 退出前进程级关闭
		w = f
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			fmt.Fprintf(os.Stderr, "slowlog-shim: 写输出失败: %v\n", err)
			os.Exit(1)
		}
	}
	// 跳过计数上报到 stderr：单行化丢数据必须可见（libclick 静默吞错的反面教训）
	fmt.Fprintf(os.Stderr, "slowlog-shim: 输出 %d 行，跳过 %d 条（无法定位时间/缺耗时/无 SQL）\n",
		len(lines), skipped)
	if len(lines) == 0 && skipped > 0 {
		os.Exit(1) // 全部跳过视为失败，避免下游误把空文件当正常
	}
}
