package authn

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	ldap "github.com/go-ldap/ldap/v3"
)

var ErrLDAPConfig = errors.New("invalid LDAP configuration")

// LDAPConfig is the service-account + search pattern used by most directories.
// UserDNTemplate is an alternative for servers that allow direct binds without
// a search (for example uid=%s,ou=people,dc=example,dc=org).
type LDAPConfig struct {
	URL            string
	BindDN         string
	BindPassword   string
	BaseDN         string
	UserFilter     string
	UserDNTemplate string
	EmailAttr      string
	NameAttr       string
	EmailDomain    string
	StartTLS       bool
	InsecureTLS    bool
	Timeout        time.Duration
}

type ldapDirectory struct{ cfg LDAPConfig }

func NewLDAP(cfg LDAPConfig) (Directory, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, fmt.Errorf("%w: URL is required", ErrLDAPConfig)
	}
	if cfg.UserDNTemplate == "" {
		if cfg.BaseDN == "" || cfg.UserFilter == "" || !strings.Contains(cfg.UserFilter, "%s") {
			return nil, fmt.Errorf("%w: BaseDN, a UserFilter containing %%s, or UserDNTemplate is required", ErrLDAPConfig)
		}
		if cfg.BindDN == "" {
			return nil, fmt.Errorf("%w: BindDN is required when searching", ErrLDAPConfig)
		}
	} else if !strings.Contains(cfg.UserDNTemplate, "%s") {
		return nil, fmt.Errorf("%w: UserDNTemplate must contain %%s", ErrLDAPConfig)
	}
	if cfg.EmailAttr == "" {
		cfg.EmailAttr = "mail"
	}
	if cfg.NameAttr == "" {
		cfg.NameAttr = "displayName"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 6 * time.Second
	}
	return &ldapDirectory{cfg: cfg}, nil
}

func (d *ldapDirectory) connect() (*ldap.Conn, error) {
	dialer := &net.Dialer{Timeout: d.cfg.Timeout}
	opts := []ldap.DialOpt{ldap.DialWithDialer(dialer)}
	u, _ := url.Parse(d.cfg.URL)
	isLDAPS := strings.EqualFold(u.Scheme, "ldaps")
	if isLDAPS {
		opts = append(opts, ldap.DialWithTLSConfig(&tls.Config{
			ServerName: u.Hostname(), InsecureSkipVerify: d.cfg.InsecureTLS,
		}))
	}
	conn, err := ldap.DialURL(d.cfg.URL, opts...)
	if err != nil {
		return nil, err
	}
	conn.SetTimeout(d.cfg.Timeout)
	if d.cfg.StartTLS && !isLDAPS {
		if err := conn.StartTLS(&tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: d.cfg.InsecureTLS}); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func (d *ldapDirectory) Authenticate(username, password string) (Identity, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return Identity{}, ErrInvalidCredentials
	}
	conn, err := d.connect()
	if err != nil {
		return Identity{}, err
	}
	defer conn.Close()

	var entryDN string
	if d.cfg.UserDNTemplate != "" {
		entryDN = strings.ReplaceAll(d.cfg.UserDNTemplate, "%s", ldap.EscapeDN(username))
	} else {
		if err := conn.Bind(d.cfg.BindDN, d.cfg.BindPassword); err != nil {
			return Identity{}, err
		}
		filter := strings.ReplaceAll(d.cfg.UserFilter, "%s", ldap.EscapeFilter(username))
		res, err := conn.Search(&ldap.SearchRequest{
			BaseDN: d.cfg.BaseDN, Scope: ldap.ScopeWholeSubtree,
			DerefAliases: ldap.NeverDerefAliases, SizeLimit: 2, TimeLimit: 8,
			Filter: filter, Attributes: []string{d.cfg.EmailAttr, d.cfg.NameAttr, "mail", "email", "displayName", "cn", "uid", "sAMAccountName"},
		})
		if err != nil {
			return Identity{}, err
		}
		if len(res.Entries) != 1 {
			return Identity{}, ErrInvalidCredentials
		}
		entryDN = res.Entries[0].DN
	}
	if err := conn.Bind(entryDN, password); err != nil {
		return Identity{}, ErrInvalidCredentials
	}

	identity := Identity{Email: username, Name: username}
	if d.cfg.UserDNTemplate == "" {
		// The bind succeeded, so a fresh service bind can read attributes even
		// when the user cannot read the directory themselves.
		if err := conn.Bind(d.cfg.BindDN, d.cfg.BindPassword); err == nil {
			res, serr := conn.Search(&ldap.SearchRequest{
				BaseDN: entryDN, Scope: ldap.ScopeBaseObject,
				DerefAliases: ldap.NeverDerefAliases, SizeLimit: 1, TimeLimit: 8,
				Filter: "(objectClass=*)", Attributes: []string{d.cfg.EmailAttr, d.cfg.NameAttr, "mail", "email", "displayName", "cn", "uid", "sAMAccountName"},
			})
			if serr == nil && len(res.Entries) == 1 {
				identity = identityFromEntry(res.Entries[0], d.cfg, username)
			}
		}
	}
	if identity.Email != "" && !strings.Contains(identity.Email, "@") && d.cfg.EmailDomain != "" {
		identity.Email += "@" + strings.TrimPrefix(d.cfg.EmailDomain, "@")
	}
	if identity.Name == "" {
		identity.Name = username
	}
	return identity, nil
}

func identityFromEntry(e *ldap.Entry, cfg LDAPConfig, username string) Identity {
	get := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(e.GetAttributeValue(n)); v != "" {
				return v
			}
		}
		return ""
	}
	id := Identity{Email: get(cfg.EmailAttr, "mail", "email", "uid", "sAMAccountName"), Name: get(cfg.NameAttr, "displayName", "cn")}
	if id.Email == "" {
		id.Email = username
	}
	return id
}
