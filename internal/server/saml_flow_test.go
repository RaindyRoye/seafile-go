package server

// End-to-end SAML: a real IdP (crewjam/samlidp) issues a signed assertion,
// our SP verifies it at /saml/acs, provisions the account and leaves the same
// seafile_token cookie the password form uses.

import (
	"bytes"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/crewjam/saml/samlidp"

	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

func TestSAMLFullAssertionFlow(t *testing.T) {
	dir := t.TempDir()
	idpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer idpLn.Close()
	idpURL := "http://" + idpLn.Addr().String()
	key, cert, err := loadOrCreateSPKey(SAMLConfig{RootURL: idpURL, DataDir: filepath.Join(dir, "idp")})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(idpURL)
	idpStore := &samlidp.MemoryStore{}
	idp, err := samlidp.New(samlidp.Options{URL: *u, Key: key, Certificate: cert, Store: idpStore})
	if err != nil {
		t.Fatal(err)
	}
	go http.Serve(idpLn, idp)

	userJSON := `{"name":"alice","password":"saml-secret","email":"alice@test","common_name":"Alice"}`
	req, _ := http.NewRequest(http.MethodPut, idpURL+"/users/alice", strings.NewReader(userJSON))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("create IdP user: %d", resp.StatusCode)
	}

	spLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer spLn.Close()
	spURL := "http://" + spLn.Addr().String()

	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	srv := New(meta, obj, http.NotFoundHandler(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := srv.SetupSAML(SAMLConfig{
		RootURL: spURL, IdPMetadataURL: idpURL + "/metadata", DataDir: filepath.Join(dir, "sp"),
		EmailAttr: "email", NameAttr: "displayName", AutoCreate: true,
	}); err != nil {
		t.Fatalf("setup SP: %v", err)
	}
	go http.Serve(spLn, srv.Routes())

	// Register the SP metadata with the IdP.
	spMeta, err := http.Get(spURL + "/saml/metadata")
	if err != nil {
		t.Fatal(err)
	}
	metaXML, _ := io.ReadAll(spMeta.Body)
	spMeta.Body.Close()
	req, _ = http.NewRequest(http.MethodPut, idpURL+"/services/sp", bytes.NewReader(metaXML))
	req.Header.Set("Content-Type", "application/xml")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("register SP metadata: %d", resp.StatusCode)
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// 1. SP starts the flow and sets its request tracker cookie.
	resp, err = client.Get(spURL + "/saml/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusFound {
		t.Fatalf("start flow: %d", resp.StatusCode)
	}
	// 2. IdP renders its login form.
	resp, err = client.Get(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	loginHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	action, fields := parseHTMLForm(t, string(loginHTML))
	// 3. Submit directory credentials to the IdP SSO endpoint.
	fields.Set("user", "alice")
	fields.Set("password", "saml-secret")
	resp, err = client.PostForm(action, fields)
	if err != nil {
		t.Fatal(err)
	}
	responseHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// 4. The IdP's auto-post form carries the signed assertion to our ACS.
	acs, assertion := parseHTMLForm(t, string(responseHTML))
	resp, err = client.PostForm(acs, assertion)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "/saml/login") {
		t.Fatalf("ACS did not redirect back to SP login: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	// 5. SP login now sees the SAML session and issues the app cookie.
	next := resp.Header.Get("Location")
	if strings.HasPrefix(next, "/") {
		next = spURL + next
	}
	resp, err = client.Get(next)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasSuffix(resp.Header.Get("Location"), "/seafile/") {
		t.Fatalf("SSO completion redirect: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	var appCookie bool
	for _, c := range resp.Cookies() {
		if c.Name == "seafile_token" && c.Value != "" {
			appCookie = true
		}
	}
	if !appCookie {
		t.Fatal("SAML completion did not set seafile_token")
	}

	// The app session endpoint must resolve the provisioned local user.
	resp, err = client.Get(spURL + "/api/v1/auth/session")
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		User *struct {
			Email string `json:"email"`
		} `json:"user"`
	}
	json.NewDecoder(resp.Body).Decode(&sess)
	resp.Body.Close()
	if sess.User == nil || sess.User.Email != "alice@test" {
		t.Fatalf("session after SAML = %+v", sess)
	}
	if u, err := meta.UserByEmail("alice@test"); err != nil || u == nil {
		t.Fatalf("SAML user not provisioned: %v", err)
	}
}

var inputRe = regexp.MustCompile(`<input[^>]*name="([^"]+)"[^>]*value="([^"]*)"`)
var formRe = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)

func parseHTMLForm(t *testing.T, page string) (string, url.Values) {
	t.Helper()
	m := formRe.FindStringSubmatch(page)
	if len(m) < 2 {
		t.Fatalf("no form in %s", page)
	}
	vals := url.Values{}
	for _, match := range inputRe.FindAllStringSubmatch(page, -1) {
		vals.Set(match[1], html.UnescapeString(match[2]))
	}
	return html.UnescapeString(m[1]), vals
}
