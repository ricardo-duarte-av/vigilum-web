package auth

import "testing"

func TestHashVerify(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := VerifyPassword(h, "correct horse battery"); err != nil || !ok {
		t.Fatalf("right password rejected: %v", err)
	}
	if ok, _ := VerifyPassword(h, "wrong"); ok {
		t.Fatal("wrong password accepted")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Fatal("hashes should be salted")
	}
	if _, err := VerifyPassword("nonsense", "x"); err == nil {
		t.Fatal("expected error for bad hash")
	}
}

func TestPolicy(t *testing.T) {
	if CheckPasswordPolicy("short") == nil {
		t.Error("short password accepted")
	}
	if CheckPasswordPolicy("long enough pw") != nil {
		t.Error("valid password rejected")
	}
}

func TestToken(t *testing.T) {
	tok, h := NewToken()
	if len(tok) < 40 || string(HashToken(tok)) != string(h) {
		t.Fatal("token/hash mismatch")
	}
}
