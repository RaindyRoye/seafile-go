package repoenc

import "testing"

func TestGenerateRoundTrip(t *testing.T) {
	p, c, err := Generate("repo-x", "s3cret", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Key) != 96 {
		t.Fatalf("repo key should be 96 hex chars, got %d", len(p.Key))
	}
	got, err := p.Unlock("repo-x", "s3cret")
	if err != nil {
		t.Fatalf("生成的口令不能解锁自己: %v", err)
	}
	ct, err := got.EncryptBlock([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	back, err := c.DecryptBlock(ct)
	if err != nil || string(back) != "hello" {
		t.Fatalf("块加解密不一致: %q %v", back, err)
	}
	if _, err := p.Unlock("repo-x", "wrong"); err == nil {
		t.Fatal("错误口令被接受")
	}
}
