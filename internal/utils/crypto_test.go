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
