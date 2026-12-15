package encrypt

import (
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	b, err := New("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef") // hex 32B
	if err != nil {
		t.Fatal(err)
	}
	plain := "张三 北京市朝阳区 13800138000"
	ct := b.Encrypt(plain)
	if !strings.HasPrefix(ct, "enc:v1:") {
		t.Fatalf("密文应带前缀: %s", ct)
	}
	if strings.Contains(ct, "张三") {
		t.Fatal("密文不应包含明文")
	}
	got, err := b.Decrypt(ct)
	if err != nil || got != plain {
		t.Fatalf("解密失败: %q err=%v", got, err)
	}
}

func TestDecryptPassesPlaintextThrough(t *testing.T) {
	b, _ := New("k")
	if got, err := b.Decrypt("plain text"); err != nil || got != "plain text" {
		t.Fatalf("无前缀值应按明文返回: %q err=%v", got, err)
	}
}

func TestWrongKeyFails(t *testing.T) {
	b1, _ := New("key-one")
	b2, _ := New("key-two")
	ct := b1.Encrypt("secret")
	if _, err := b2.Decrypt(ct); err == nil {
		t.Fatal("换密钥应解密失败")
	}
}

func TestDefaultNil(t *testing.T) {
	SetDefault(nil)
	if got := Encrypt("x"); got != "x" {
		t.Fatal("Default 为 nil 时不加密")
	}
	if got, err := Decrypt("x"); err != nil || got != "x" {
		t.Fatal("无前缀应原样返回")
	}
	if _, err := Decrypt("enc:v1:AAAA"); err == nil {
		t.Fatal("有密文但无密钥应报错")
	}
}
