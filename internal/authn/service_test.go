package authn

import (
	"errors"
	"path/filepath"
	"testing"

	"seafile-go/internal/db"
)

type stubDir struct {
	identity Identity
	err      error
	calls    int
}

func (s *stubDir) Authenticate(user, pass string) (Identity, error) {
	s.calls++
	if s.err != nil {
		return Identity{}, s.err
	}
	return s.identity, nil
}

func testMeta(t *testing.T) *db.Store {
	t.Helper()
	meta, err := db.Open(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { meta.Close() })
	return meta
}

func TestRegisterAndLocalLogin(t *testing.T) {
	meta := testMeta(t)
	svc := New(meta, Config{AllowSignup: true})

	if _, err := svc.Register("New.User@Example.COM", "pass1234", "新用户"); err != nil {
		t.Fatal(err)
	}
	u, err := svc.Authenticate("new.user@example.com", "pass1234")
	if err != nil || u.Email != "new.user@example.com" || u.Name != "新用户" {
		t.Fatalf("login: %+v %v", u, err)
	}
	if _, err := svc.Register("new.user@example.com", "pass1234", ""); !errors.Is(err, ErrUserExists) {
		t.Fatalf("duplicate register: %v", err)
	}
}

func TestSignupDisabledAndWeakPassword(t *testing.T) {
	meta := testMeta(t)
	svc := New(meta, Config{})
	if _, err := svc.Register("a@b.com", "pass1234", "a"); !errors.Is(err, ErrSignupDisabled) {
		t.Fatalf("disabled signup: %v", err)
	}
	svc.Config.AllowSignup = true
	if _, err := svc.Register("a@b.com", "short", "a"); err == nil {
		t.Fatal("weak password accepted")
	}
}

func TestLDAPAutoProvisionsOnce(t *testing.T) {
	meta := testMeta(t)
	dir := &stubDir{identity: Identity{Email: "Ldap.User@Example.com", Name: "LDAP 用户"}}
	svc := New(meta, Config{AllowSignup: true, LDAP: dir, LDAPAutoCreate: true})

	u, err := svc.Authenticate("ldap.user", "secret")
	if err != nil || u.Email != "ldap.user@example.com" || u.Passwd != "" {
		t.Fatalf("ldap provision: %+v %v", u, err)
	}
	again, err := svc.Authenticate("ldap.user", "secret")
	if err != nil || again.ID != u.ID {
		t.Fatalf("second ldap login: %+v %v", again, err)
	}
	if dir.calls != 2 {
		t.Fatalf("directory calls = %d", dir.calls)
	}
}

func TestLDAPWithoutAutoCreate(t *testing.T) {
	meta := testMeta(t)
	dir := &stubDir{identity: Identity{Email: "x@y.com", Name: "X"}}
	svc := New(meta, Config{LDAP: dir})
	if _, err := svc.Authenticate("x", "secret"); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("expected no account: %v", err)
	}
}
