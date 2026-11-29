package authn

import (
	"errors"
	"testing"
)

func TestLDAPConfigValidation(t *testing.T) {
	cases := []LDAPConfig{
		{},
		{URL: "ldap://localhost", BaseDN: "dc=x", UserFilter: "(uid=x)"},
		{URL: "ldap://localhost", BindDN: "cn=svc", BaseDN: "dc=x", UserFilter: "(uid=x)"},
	}
	for _, cfg := range cases {
		if _, err := NewLDAP(cfg); !errors.Is(err, ErrLDAPConfig) {
			t.Fatalf("config %+v accepted: %v", cfg, err)
		}
	}
	if _, err := NewLDAP(LDAPConfig{
		URL: "ldap://localhost", BindDN: "cn=svc", BaseDN: "dc=x", UserFilter: "(uid=%s)",
	}); err != nil {
		t.Fatalf("valid search config rejected: %v", err)
	}
	if _, err := NewLDAP(LDAPConfig{URL: "ldap://localhost", UserDNTemplate: "uid=%s,dc=x"}); err != nil {
		t.Fatalf("valid direct-bind config rejected: %v", err)
	}
}
