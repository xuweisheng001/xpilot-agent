// Command migrate 执行数据库迁移并退出（幂等）。k8s 里作为发布前的 Job 运行。
//
// 正常启动 api/worker 也会自动迁移，但多实例并发启动时会竞争 schema_migrations；
// 独立 Job 先跑一遍，滚动更新时可以保证"迁移完成 → 再切流量"。
//
// 用法：go run ./cmd/migrate   （读 DB_PATH / DB_DRIVER+DB_DSN，与 api/worker 一致）
package main

import (
	"context"
	"fmt"
	"os"

	"xtool/agent-mvp/internal/app"
)

func main() {
	st, err := app.OpenStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开数据库失败:", err)
		os.Exit(1)
	}
	defer st.Close()

	v, err := st.SchemaVersion(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取 schema 版本失败:", err)
		os.Exit(1)
	}
	fmt.Printf("migrations applied, schema version = %d\n", v)
}
