package server

// Registration, LDAP and SAML must share one identity model: every method
// ultimately yields the same local user and the same session cookie.

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewjam/saml/samlsp"

	"seafile-go/internal/authn"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

type testDirectory struct{ id authn.Identity }

func (d testDirectory) Authenticate(user, pass string) (authn.Identity, error) {
	if pass != "ldap-secret" {
		return authn.Identity{}, authn.ErrInvalidCredentials
	}
	return d.id, nil
}

func newAuthServer(t *testing.T, cfg authn.Config) (http.Handler, *db.Store) {
	t.Helper()
	dir := t.TempDir()
	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { meta.Close() })
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(meta, obj, http.NotFoundHandler(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv.SetAuthService(authn.New(meta, cfg))
	if err := EnsureAdmin(meta, "admin@test", "admin1234", "管理员"); err != nil {
		t.Fatal(err)
	}
	return srv.Routes(), meta
}

func TestLocalRegistrationFlow(t *testing.T) {
	h, _ := newAuthServer(t, authn.Config{AllowSignup: true})
	body := `{"email":"new@test","password":"pass1234","name":"新同事"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", bytes.NewBufferString(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
		User  struct {
			Email string `json:"email"`
			Name  string `json:"name"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Token == "" || out.User.Email != "new@test" {
		t.Fatalf("register response: %s (%v)", rec.Body.String(), err)
	}
	cookies := rec.Result().Cookies()
	found := false
	for _, c := range cookies {
		if c.Name == "seafile_token" && c.Value != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("registration did not set the session cookie")
	}

	// The new account can immediately log in through the official api2 path.
	form := "username=new%40test&password=pass1234"
	rec = httptest.NewRecorder()
	reqForm := httptest.NewRequest(http.MethodPost, "/api2/auth-token/", strings.NewReader(form))
	reqForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(rec, reqForm)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"token"`) {
		t.Fatalf("api2 login after register: %d %s", rec.Code, rec.Body.String())
	}

	info := httptest.NewRecorder()
	h.ServeHTTP(info, httptest.NewRequest(http.MethodGet, "/api/v1/server-info", nil))
	if !strings.Contains(info.Body.String(), `"registration":true`) {
		t.Fatalf("server-info should advertise registration: %s", info.Body.String())
	}
}

func TestRegistrationDisabled(t *testing.T) {
	h, _ := newAuthServer(t, authn.Config{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/register",
		bytes.NewBufferString(`{"email":"x@test","password":"pass1234"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled registration: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLDAPLoginThroughWebAndApi2(t *testing.T) {
	cfg := authn.Config{LDAP: testDirectory{id: authn.Identity{Email: "ldap@test", Name: "目录用户"}}, LDAPAutoCreate: true}
	h, meta := newAuthServer(t, cfg)

	body := `{"email":"directory-user","password":"ldap-secret"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ldap@test") {
		t.Fatalf("web LDAP login: %d %s", rec.Code, rec.Body.String())
	}
	u, err := meta.UserByEmail("ldap@test")
	if err != nil || u == nil || u.Passwd != "" {
		t.Fatalf("LDAP account not provisioned: %+v %v", u, err)
	}

	rec = httptest.NewRecorder()
	reqForm := httptest.NewRequest(http.MethodPost, "/api2/auth-token/",
		strings.NewReader("username=ldap%40test&password=ldap-secret"))
	reqForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	h.ServeHTTP(rec, reqForm)
	if rec.Code != http.StatusOK {
		t.Fatalf("api2 LDAP login: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSAMLMetadataAndLoginRedirect(t *testing.T) {
	metaXML := `<?xml version="1.0"?>
<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.test/metadata">
 <IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
  <SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.test/sso"/>
 </IDPSSODescriptor>
</EntityDescriptor>`
	dir := t.TempDir()
	metaFile := filepath.Join(dir, "idp.xml")
	if err := os.WriteFile(metaFile, []byte(metaXML), 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { meta.Close() })
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(meta, obj, http.NotFoundHandler(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := srv.SetupSAML(SAMLConfig{
		RootURL: "https://files.test", IdPMetadataXML: metaFile, DataDir: dir,
		EmailAttr: "email", NameAttr: "displayName", AutoCreate: true,
	}); err != nil {
		t.Fatalf("setup SAML: %v", err)
	}
	h := srv.Routes()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/saml/metadata", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://files.test/saml/metadata") {
		t.Fatalf("metadata: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/saml/login", nil))
	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
		t.Fatalf("login redirect: %d %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "https://idp.test/sso") || !strings.Contains(loc, "SAMLRequest=") {
		t.Fatalf("unexpected IdP redirect: %s", loc)
	}
}

type fakeSAMLSession struct {
	attrs  samlsp.Attributes
	nameID string
}

func (f fakeSAMLSession) GetAttributes() samlsp.Attributes { return f.attrs }
func (f fakeSAMLSession) GetNameID() string                { return f.nameID }

func TestSAMLIdentityAttributeMapping(t *testing.T) {
	p := &samlProvider{emailAttr: "email", nameAttr: "displayName"}
	s := fakeSAMLSession{
		nameID: "fallback@test",
		attrs: samlsp.Attributes{
			"EMAIL":       {"Mixed.Case@Test"},
			"displayname": {"目录姓名"},
		},
	}
	email, name := samlIdentity(p, s)
	if email != "mixed.case@test" || name != "目录姓名" {
		t.Fatalf("mapped %q/%q", email, name)
	}
	// NameID is the fallback when no configured email attribute exists.
	email, _ = samlIdentity(&samlProvider{emailAttr: "missing"}, fakeSAMLSession{nameID: "fallback@test"})
	if email != "fallback@test" {
		t.Fatalf("nameID fallback = %q", email)
	}
}
