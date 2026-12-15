// Package encrypt 提供存储层的字段级加密（AES-256-GCM）。
//
// 用在可能含 PII 的列上（case_memory 的 description / resolution）：
// 落库是密文，读出来才解密。密文带 "enc:v1:" 前缀，读到没有前缀的值
// 按明文处理——兼容开启加密之前写入的老数据。
//
// 密钥来源：DATA_ENCRYPTION_KEY（hex 64 字符或 base64，32 字节）。
// 未配置时 Default 为 nil，读写均为明文（本地开发）；生产必须配置。
package encrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

const prefix = "enc:v1:"

// Default 是进程级 Box；nil 表示不加密。
var Default *Box

// Box 是 AES-GCM 加解密器。
type Box struct {
	aead cipher.AEAD
}

// New 用给定密钥构造。key 支持 hex（64 字符）或 base64（32 字节）。
func New(key string) (*Box, error) {
	raw, err := parseKey(key)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func parseKey(key string) ([]byte, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, errors.New("encrypt: 空密钥")
	}
	if b, err := hex.DecodeString(k); err == nil && len(b) == 32 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(k); err == nil && len(b) == 32 {
		return b, nil
	}
	// 任意长度字符串 → SHA-256 派生 32 字节，便于开发环境随手配
	sum := sha256.Sum256([]byte(k))
	return sum[:], nil
}

// SetDefault 设置全局 Box。
func SetDefault(b *Box) { Default = b }

// Encrypt 加密字符串，返回带前缀的密文。Box 为 nil 或明文为空时原样返回。
func (b *Box) Encrypt(plain string) string {
	if b == nil || plain == "" {
		return plain
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return plain
	}
	ct := b.aead.Seal(nonce, nonce, []byte(plain), nil)
	return prefix + base64.StdEncoding.EncodeToString(ct)
}

// Decrypt 解密 Encrypt 的输出；没有前缀的值按明文原样返回。
func (b *Box) Decrypt(s string) (string, error) {
	if s == "" || !strings.HasPrefix(s, prefix) {
		return s, nil
	}
	if b == nil {
		return "", errors.New("encrypt: 数据已加密但未配置密钥")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, prefix))
	if err != nil {
		return "", fmt.Errorf("encrypt: 密文解码失败: %w", err)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("encrypt: 密文太短")
	}
	plain, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("encrypt: 解密失败（密钥不对或数据被改）: %w", err)
	}
	return string(plain), nil
}

// Encrypt 用 Default 加密（nil 时原样返回）。
func Encrypt(plain string) string {
	if Default == nil {
		return plain
	}
	return Default.Encrypt(plain)
}

// Decrypt 用 Default 解密（nil 时：有前缀报错，无前缀原样返回）。
func Decrypt(s string) (string, error) {
	if Default == nil {
		if strings.HasPrefix(s, prefix) {
			return "", errors.New("encrypt: 数据已加密但未配置 DATA_ENCRYPTION_KEY")
		}
		return s, nil
	}
	return Default.Decrypt(s)
}
