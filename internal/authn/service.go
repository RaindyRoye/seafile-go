package authn

// Authentication policy for both the web session and the official client API.
// Local passwords stay the default; LDAP and SAML only add a first step, every
// successful identity still becomes a normal row in the local users table.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/db"
)

var (
	ErrInvalidCredentials = errors.New("email or password is incorrect")
	ErrSignupDisabled     = errors.New("local registration is disabled")
	ErrUserExists         = errors.New("account already exists")
	ErrNoAccount          = errors.New("account is not provisioned locally")
)

// Identity is what an external directory proves about a user.
type Identity struct {
	Email string
	Name  string
}

// Directory is the narrow LDAP contract; tests can replace it without a server.
type Directory interface {
	Authenticate(username, password string) (Identity, error)
}

// Config controls local registration and optional LDAP.
type Config struct {
	AllowSignup    bool
	LDAP           Directory
	LDAPAutoCreate bool
}

// Service owns the authentication decisions shared by /api/v1 and /api2.
type Service struct {
	Meta   *db.Store
	Config Config
}

func New(meta *db.Store, cfg Config) *Service {
	return &Service{Meta: meta, Config: cfg}
}

// ExternalIdentity maps a trusted SAML identity to a local account. Unlike
// password signup it has an explicit auto-provision switch, because an IdP may
// serve users this deployment does not want to create.
func (s *Service) ExternalIdentity(id Identity, autoCreate bool) (*db.User, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))
	if auth.ValidateEmail(email) != nil {
		return nil, ErrInvalidCredentials
	}
	if u, err := s.Meta.UserByEmail(email); err == nil && u != nil {
		return u, nil
	}
	if !autoCreate {
		return nil, ErrNoAccount
	}
	name := strings.TrimSpace(id.Name)
	if name == "" {
		name = email
	}
	return s.create(email, name, "")
}

func (s *Service) SignupEnabled() bool { return s.Config.AllowSignup }
func (s *Service) LDAPEnabled() bool   { return s.Config.LDAP != nil }

// Authenticate verifies a local password first, then falls back to LDAP for
// externally managed accounts. A successful LDAP login auto-provisions a local
// row with an empty password, so repo ownership, shares and groups keep using
// the same user id everywhere.
func (s *Service) Authenticate(username, password string) (*db.User, error) {
	email := strings.ToLower(strings.TrimSpace(username))
	if email == "" || password == "" {
		return nil, ErrInvalidCredentials
	}

	u, err := s.Meta.UserByEmail(email)
	if err == nil && u != nil && u.Passwd != "" {
		newHash, perr := auth.CheckAndUpgrade(u.Passwd, password)
		if perr == nil {
			if newHash != "" {
				_ = s.Meta.UpdatePassword(u.ID, newHash)
			}
			return u, nil
		}
		// A local miss may still be an LDAP identity with the same address.
	}

	if s.Config.LDAP == nil {
		return nil, ErrInvalidCredentials
	}
	identity, lerr := s.Config.LDAP.Authenticate(email, password)
	if lerr != nil {
		return nil, ErrInvalidCredentials
	}
	identity.Email = strings.ToLower(strings.TrimSpace(identity.Email))
	if identity.Email == "" {
		identity.Email = email
	}
	if auth.ValidateEmail(identity.Email) != nil {
		return nil, ErrInvalidCredentials
	}
	if identity.Name == "" {
		identity.Name = identity.Email
	}

	if u != nil && u.Email == identity.Email {
		return u, nil
	}
	if found, ferr := s.Meta.UserByEmail(identity.Email); ferr == nil && found != nil {
		return found, nil
	}
	if !s.Config.LDAPAutoCreate {
		return nil, ErrNoAccount
	}
	return s.create(identity.Email, identity.Name, "")
}

// Register creates a local account when self-signup is enabled.
func (s *Service) Register(email, password, name string) (*db.User, error) {
	if !s.Config.AllowSignup {
		return nil, ErrSignupDisabled
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if err := auth.ValidateEmail(email); err != nil {
		return nil, err
	}
	if err := auth.ValidatePassword(password); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = email
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return nil, err
	}
	return s.create(email, name, hash)
}

func (s *Service) create(email, name, hash string) (*db.User, error) {
	if u, err := s.Meta.UserByEmail(email); err == nil && u != nil {
		return nil, ErrUserExists
	}
	id, err := auth.NewOID()
	if err != nil {
		return nil, fmt.Errorf("generate user id: %w", err)
	}
	u := &db.User{ID: id, Email: email, Name: name, Passwd: hash, CTime: time.Now().Unix()}
	if err := s.Meta.CreateUser(u); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, ErrUserExists
		}
		return nil, err
	}
	return u, nil
}
