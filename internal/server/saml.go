package server

// SAML 2.0 service-provider support. The IdP owns the login UI; after a signed
// assertion arrives at /saml/acs we map the configured email attribute to a
// local account and issue the same cookie/token as a password login.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"

	"seafile-go/internal/authn"
)

// SAMLConfig is read from environment/flags at startup. KeyFile+CertFile are
// optional: when omitted a stable self-signed SP key is generated under DataDir.
type SAMLConfig struct {
	RootURL        string
	IdPMetadataURL string
	IdPMetadataXML string
	EntityID       string
	DataDir        string
	KeyFile        string
	CertFile       string
	EmailAttr      string
	NameAttr       string
	AutoCreate     bool
	InsecureTLS    bool
}

type samlProvider struct {
	sp         *samlsp.Middleware
	emailAttr  string
	nameAttr   string
	autoCreate bool
	root       string
}

func (s *Server) SetupSAML(cfg SAMLConfig) error {
	root, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.RootURL), "/"))
	if err != nil || root.Scheme == "" || root.Host == "" {
		return errors.New("SAML root URL must be an absolute http(s) URL")
	}
	key, cert, err := loadOrCreateSPKey(cfg)
	if err != nil {
		return err
	}
	meta, err := loadIdPMetadata(cfg)
	if err != nil {
		return err
	}
	if cfg.EmailAttr == "" {
		cfg.EmailAttr = "email"
	}
	if cfg.NameAttr == "" {
		cfg.NameAttr = "displayName"
	}
	entityID := cfg.EntityID
	if entityID == "" {
		entityID = root.String() + "/saml/metadata"
	}
	opts := samlsp.Options{
		EntityID:           entityID,
		URL:                *root,
		Key:                key,
		Certificate:        cert,
		IDPMetadata:        meta,
		AllowIDPInitiated:  true,
		DefaultRedirectURI: root.String() + "/seafile/",
		MetadataPath:       "/saml/metadata",
		AcsPath:            "/saml/acs",
		SloPath:            "/saml/slo",
	}
	sp, err := samlsp.New(opts)
	if err != nil {
		return fmt.Errorf("create SAML service provider: %w", err)
	}
	s.saml = &samlProvider{sp: sp, emailAttr: cfg.EmailAttr, nameAttr: cfg.NameAttr,
		autoCreate: cfg.AutoCreate, root: root.String()}
	s.Log.Info("SAML SSO enabled", "entity", entityID, "acs", sp.ServiceProvider.AcsURL.String())
	return nil
}

func (s *Server) mountSAML(mux *http.ServeMux) {
	if s.saml == nil {
		return
	}
	mux.Handle("/saml/metadata", s.saml.sp)
	mux.Handle("/saml/acs", s.saml.sp)
	mux.Handle("/saml/slo", s.saml.sp)
	mux.HandleFunc("/saml/login", s.handleSAMLLogin)
	mux.HandleFunc("/saml/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "seafile_token", Value: "", Path: "/", MaxAge: -1})
		s.saml.sp.HandleStartLogout(w, r)
	})
}

func (s *Server) handleSAMLLogin(w http.ResponseWriter, r *http.Request) {
	p := s.saml
	session, err := p.sp.Session.GetSession(r)
	if err != nil || session == nil {
		p.sp.HandleStartAuthFlow(w, r)
		return
	}
	email, name := samlIdentity(p, session)
	if email == "" {
		http.Error(w, "SAML assertion did not contain a usable email attribute", http.StatusForbidden)
		return
	}
	// SAML assertions are authoritative, but the account still has to exist
	// locally unless auto-provisioning was explicitly enabled.
	u, err := s.auth.ExternalIdentity(authn.Identity{Email: email, Name: name}, p.autoCreate)
	if err != nil {
		s.Log.Warn("SAML identity rejected", "email", email, "err", err)
		http.Error(w, "SAML account is not provisioned: "+email, http.StatusForbidden)
		return
	}
	if _, ok := s.beginSession(w, r, u); !ok {
		return
	}
	http.Redirect(w, r, p.root+"/seafile/", http.StatusFound)
}

func samlIdentity(p *samlProvider, session samlsp.Session) (string, string) {
	attrs, _ := session.(samlsp.SessionWithAttributes)
	var values samlsp.Attributes
	if attrs != nil {
		values = attrs.GetAttributes()
	}
	email := attrValue(values, p.emailAttr, "email", "mail", "urn:oid:0.9.2342.19200300.100.1.3",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress")
	name := attrValue(values, p.nameAttr, "displayName", "cn", "name",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name")
	if email == "" {
		if withNameID, ok := session.(samlsp.SessionWithNameID); ok {
			id := strings.TrimSpace(withNameID.GetNameID())
			if strings.Contains(id, "@") {
				email = id
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(email)), strings.TrimSpace(name)
}

func attrValue(attrs samlsp.Attributes, names ...string) string {
	for _, want := range names {
		for key, vals := range attrs {
			if strings.EqualFold(key, want) {
				for _, v := range vals {
					if v = strings.TrimSpace(v); v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}

func loadIdPMetadata(cfg SAMLConfig) (*saml.EntityDescriptor, error) {
	if cfg.IdPMetadataXML != "" {
		b, err := os.ReadFile(cfg.IdPMetadataXML)
		if err != nil {
			return nil, fmt.Errorf("read IdP metadata: %w", err)
		}
		m, err := samlsp.ParseMetadata(b)
		if err != nil {
			return nil, fmt.Errorf("parse IdP metadata: %w", err)
		}
		return m, nil
	}
	if cfg.IdPMetadataURL == "" {
		return nil, errors.New("SAML IdP metadata URL or XML file is required")
	}
	u, err := url.Parse(cfg.IdPMetadataURL)
	if err != nil {
		return nil, fmt.Errorf("parse IdP metadata URL: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 15 * time.Second}
	if cfg.InsecureTLS {
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	}
	m, err := samlsp.FetchMetadata(ctx, client, *u)
	if err != nil {
		return nil, fmt.Errorf("fetch IdP metadata: %w", err)
	}
	return m, nil
}

func loadOrCreateSPKey(cfg SAMLConfig) (*rsa.PrivateKey, *x509.Certificate, error) {
	if cfg.KeyFile != "" || cfg.CertFile != "" {
		if cfg.KeyFile == "" || cfg.CertFile == "" {
			return nil, nil, errors.New("SAML key and certificate must be provided together")
		}
		keyPEM, err := os.ReadFile(cfg.KeyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read SAML key: %w", err)
		}
		certPEM, err := os.ReadFile(cfg.CertFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read SAML certificate: %w", err)
		}
		kb, _ := pem.Decode(keyPEM)
		if kb == nil {
			return nil, nil, errors.New("SAML key is not PEM")
		}
		key, err := x509.ParsePKCS1PrivateKey(kb.Bytes)
		if err != nil {
			if k8, e := x509.ParsePKCS8PrivateKey(kb.Bytes); e == nil {
				if rk, ok := k8.(*rsa.PrivateKey); ok {
					key = rk
				} else {
					return nil, nil, errors.New("SAML key is not RSA")
				}
			} else {
				return nil, nil, fmt.Errorf("parse SAML key: %w", err)
			}
		}
		cb, _ := pem.Decode(certPEM)
		if cb == nil {
			return nil, nil, errors.New("SAML certificate is not PEM")
		}
		cert, err := x509.ParseCertificate(cb.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("parse SAML certificate: %w", err)
		}
		return key, cert, nil
	}

	if cfg.DataDir == "" {
		return nil, nil, errors.New("SAML data directory is required to persist the SP key")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, nil, err
	}
	keyPath := filepath.Join(cfg.DataDir, "saml-sp-key.pem")
	certPath := filepath.Join(cfg.DataDir, "saml-sp-cert.pem")
	if k, c, err := loadPEMFiles(keyPath, certPath); err == nil {
		return k, c, nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	u, _ := url.Parse(cfg.RootURL)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.Unix()),
		Subject:      pkix.Name{CommonName: "seafile-go SAML SP"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if u != nil {
		if host := u.Hostname(); host != "" {
			tmpl.DNSNames = []string{host}
			if ip := net.ParseIP(host); ip != nil {
				tmpl.IPAddresses = []net.IP{ip}
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}

func loadPEMFiles(keyPath, certPath string) (*rsa.PrivateKey, *x509.Certificate, error) {
	kb, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	cb, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	kblock, _ := pem.Decode(kb)
	cblock, _ := pem.Decode(cb)
	if kblock == nil || cblock == nil {
		return nil, nil, errors.New("invalid cached SAML PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(kblock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(cblock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}
