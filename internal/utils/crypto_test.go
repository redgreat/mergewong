package utils

import "testing"

func TestNewMCPKey(t *testing.T) {
	key, err := NewMCPKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("len=%d", len(key))
	}
	other, err := NewMCPKey()
	if err != nil {
		t.Fatal(err)
	}
	if key == other {
		t.Fatal("两次生成的密钥不应相同")
	}
}

func TestHashMCPKey(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef"
	if !IsMCPKeyFormat(key) {
		t.Fatal("测试密钥格式应有效")
	}
	hash := HashMCPKey(key)
	if len(hash) != 64 || hash == key {
		t.Fatalf("hash=%q", hash)
	}
	if HashMCPKey(key) != hash {
		t.Fatal("相同密钥哈希应稳定")
	}
	if IsMCPKeyFormat(hash) {
		t.Fatal("64 位哈希不应被误认为明文密钥")
	}
}
