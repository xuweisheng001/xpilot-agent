// Package secret 是密钥读取的抽象层。
//
// 现在从环境变量读；生产可以换成 Vault / KMS / 配置中心——实现 Provider 接口
// 再调 SetDefault 即可，调用方一行不用改。
//
// 为什么要有这层：密钥散落在 os.Getenv 里时，"改用 KMS" 会变成全仓搜索；
// 而且 env 读法没法做轮换、审计、按租户隔离。
package secret

import (
	"context"
	"os"
)

// Provider 是密钥来源。
type Provider interface {
	Get(ctx context.Context, key string) (string, error)
}

// Env 是默认实现：从环境变量读。缺失返回空串（调用方按"未配置"处理）。
type Env struct{}

// Get 实现 Provider。
func (Env) Get(_ context.Context, key string) (string, error) { return os.Getenv(key), nil }

// VaultProvider 是预留的扩展点：实现 Provider 后 SetDefault 即可。
//   type VaultProvider struct { c *vault.Client; path string }
//   func (v VaultProvider) Get(ctx, key) (string, error) { ... }
//
// 同理，KMS 解密型（密文放 env、运行时解密）也可以在这里包一层。

var defaultProvider Provider = Env{}

// SetDefault 替换全局 Provider（测试或接入 Vault/KMS 时用）。
func SetDefault(p Provider) {
	if p == nil {
		defaultProvider = Env{}
		return
	}
	defaultProvider = p
}

// Get 读取密钥；失败返回空串（密钥缺失按"未配置"走降级路径）。
func Get(ctx context.Context, key string) string {
	v, err := defaultProvider.Get(ctx, key)
	if err != nil {
		return ""
	}
	return v
}

// String 是 Get 的 context.Background 便捷版，给不关心取消的场景用。
func String(key string) string { return Get(context.Background(), key) }
