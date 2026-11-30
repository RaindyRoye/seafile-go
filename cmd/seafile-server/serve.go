package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/authn"
	"seafile-go/internal/db"
	"seafile-go/internal/server"
	"seafile-go/internal/store"
	"seafile-go/internal/web"
)

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dataDir := fs.String("data", "", "data directory (object store + metadata)")
	dbDSN := fs.String("db", "", "metadata DSN: mysql://user:pass@tcp(host:3306)/seafile_go (default <data>/meta.db)")
	addr := fs.String("addr", "127.0.0.1:8082", "listen address")
	adminEmail := fs.String("admin-email", "", "create this admin account on first run")
	adminPass := fs.String("admin-password", "", "password for the first admin account")
	adminName := fs.String("admin-name", "admin", "display name for the first admin")
	seadocKey := fs.String("seadoc-key", os.Getenv("SEADOC_PRIVATE_KEY"), "shared SeaDoc JWT key (enables /api/v2.1/seadoc/*)")
	seadocURL := fs.String("seadoc-url", os.Getenv("SEADOC_SERVER_URL"), "public /sdoc-server URL handed to the editor page")
	wopiURL := fs.String("wopi-url", os.Getenv("WOPI_SERVER_URL"), "Collabora/ONLYOFFICE base URL for WOPI editing")
	wopiDiscoveryURL := fs.String("wopi-discovery-url", os.Getenv("WOPI_DISCOVERY_URL"), "where to fetch /hosting/discovery (defaults to --wopi-url)")
	publicURL := fs.String("public-url", os.Getenv("SEAFILE_PUBLIC_URL"), "scheme+host used in wopi_src when the editor cannot reach the browser's host")
	registration := fs.Bool("registration", envBool("SEAFILE_ENABLE_SIGNUP", false), "allow local self-registration")
	ldapURL := fs.String("ldap-url", os.Getenv("SEAFILE_LDAP_URL"), "LDAP URL, e.g. ldaps://ldap.example.com:636")
	ldapBindDN := fs.String("ldap-bind-dn", os.Getenv("SEAFILE_LDAP_BIND_DN"), "service account DN used to search users")
	ldapBindPassword := fs.String("ldap-bind-password", os.Getenv("SEAFILE_LDAP_BIND_PASSWORD"), "service account password")
	ldapBaseDN := fs.String("ldap-base-dn", os.Getenv("SEAFILE_LDAP_BASE_DN"), "search base DN")
	ldapFilter := fs.String("ldap-user-filter", envDefault("SEAFILE_LDAP_USER_FILTER", "(uid=%s)"), "user search filter containing %s")
	ldapDNTemplate := fs.String("ldap-user-dn-template", os.Getenv("SEAFILE_LDAP_USER_DN_TEMPLATE"), "direct-bind DN template containing %s (skips search)")
	ldapEmailAttr := fs.String("ldap-email-attr", envDefault("SEAFILE_LDAP_EMAIL_ATTR", "mail"), "LDAP email attribute")
	ldapNameAttr := fs.String("ldap-name-attr", envDefault("SEAFILE_LDAP_NAME_ATTR", "displayName"), "LDAP display-name attribute")
	ldapEmailDomain := fs.String("ldap-email-domain", os.Getenv("SEAFILE_LDAP_EMAIL_DOMAIN"), "append this domain when LDAP returns a bare username")
	ldapStartTLS := fs.Bool("ldap-starttls", envBool("SEAFILE_LDAP_STARTTLS", false), "upgrade ldap:// to TLS with StartTLS")
	ldapInsecure := fs.Bool("ldap-insecure", envBool("SEAFILE_LDAP_INSECURE_TLS", false), "skip LDAP TLS certificate verification")
	ldapAutoCreate := fs.Bool("ldap-auto-create", envBool("SEAFILE_LDAP_AUTO_CREATE", true), "create a local account on first LDAP login")
	samlRoot := fs.String("saml-root-url", os.Getenv("SEAFILE_SAML_ROOT_URL"), "public scheme+host used in SAML ACS/metadata URLs")
	samlMetadataURL := fs.String("saml-idp-metadata-url", os.Getenv("SEAFILE_SAML_IDP_METADATA_URL"), "IdP metadata URL")
	samlMetadataXML := fs.String("saml-idp-metadata-xml", os.Getenv("SEAFILE_SAML_IDP_METADATA_XML"), "local IdP metadata XML file")
	samlEntityID := fs.String("saml-entity-id", os.Getenv("SEAFILE_SAML_ENTITY_ID"), "SP entity id (default: <root>/saml/metadata)")
	samlKey := fs.String("saml-key", os.Getenv("SEAFILE_SAML_KEY"), "SP private key PEM (generated when omitted)")
	samlCert := fs.String("saml-cert", os.Getenv("SEAFILE_SAML_CERT"), "SP certificate PEM (generated when omitted)")
	samlEmailAttr := fs.String("saml-email-attr", envDefault("SEAFILE_SAML_EMAIL_ATTR", "email"), "SAML attribute carrying the email")
	samlNameAttr := fs.String("saml-name-attr", envDefault("SEAFILE_SAML_NAME_ATTR", "displayName"), "SAML attribute carrying the display name")
	samlAutoCreate := fs.Bool("saml-auto-create", envBool("SEAFILE_SAML_AUTO_CREATE", true), "create a local account on first SAML login")
	fs.Parse(args)
	if *dataDir == "" {
		return errors.New("--data is required")
	}

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		return err
	}
	obj, err := store.NewLocal(filepath.Join(*dataDir, "objects"))
	if err != nil {
		return err
	}
	// Bulk uploads batch durability: objects are written atomically without
	// per-object fsync, then flushed once before each commit.
	obj.SetRelaxed(true)

	metaPath := *dbDSN
	if metaPath == "" {
		metaPath = filepath.Join(*dataDir, "meta.db")
	}
	meta, err := db.OpenDSN(metaPath)
	if err != nil {
		return fmt.Errorf("open metadata database: %w", err)
	}
	defer meta.Close()

	if *adminEmail != "" {
		if err := server.EnsureAdmin(meta, *adminEmail, *adminPass, *adminName); err != nil {
			fmt.Fprintf(os.Stderr, "admin setup: %v\n", err)
		}
	} else {
		n, _ := meta.CountUsers()
		if n == 0 {
			fmt.Fprintf(os.Stderr,
				"warning: no accounts yet, run with --admin-email and --admin-password to create the first one\n")
		}
	}

	assets, err := web.Handler()
	if err != nil {
		return fmt.Errorf("load web assets: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := server.New(meta, obj, assets, logger)

	authCfg := authn.Config{AllowSignup: *registration, LDAPAutoCreate: *ldapAutoCreate}
	if *ldapURL != "" {
		dir, err := authn.NewLDAP(authn.LDAPConfig{
			URL: *ldapURL, BindDN: *ldapBindDN, BindPassword: *ldapBindPassword,
			BaseDN: *ldapBaseDN, UserFilter: *ldapFilter, UserDNTemplate: *ldapDNTemplate,
			EmailAttr: *ldapEmailAttr, NameAttr: *ldapNameAttr, EmailDomain: *ldapEmailDomain,
			StartTLS: *ldapStartTLS, InsecureTLS: *ldapInsecure,
		})
		if err != nil {
			return fmt.Errorf("LDAP configuration: %w", err)
		}
		authCfg.LDAP = dir
		logger.Info("LDAP login enabled", "url", *ldapURL, "auto_create", *ldapAutoCreate)
	}
	srv.SetAuthService(authn.New(meta, authCfg))
	if *registration {
		logger.Info("local registration enabled")
	}
	if *seadocKey != "" {
		srv.SetSeadocKey(*seadocKey)
		srv.SetSeadocURL(*seadocURL)
		logger.Info("seadoc bridge enabled", "editor", *seadocURL)
	}
	if *samlRoot != "" || *samlMetadataURL != "" || *samlMetadataXML != "" {
		if *samlRoot == "" {
			return errors.New("--saml-root-url is required when SAML is configured")
		}
		if err := srv.SetupSAML(server.SAMLConfig{
			RootURL: *samlRoot, IdPMetadataURL: *samlMetadataURL, IdPMetadataXML: *samlMetadataXML,
			EntityID: *samlEntityID, DataDir: *dataDir, KeyFile: *samlKey, CertFile: *samlCert,
			EmailAttr: *samlEmailAttr, NameAttr: *samlNameAttr, AutoCreate: *samlAutoCreate,
		}); err != nil {
			return fmt.Errorf("SAML configuration: %w", err)
		}
	}
	if *wopiURL != "" {
		srv.SetWopiURL(*wopiURL)
		srv.SetWopiDiscoveryURL(*wopiDiscoveryURL)
		srv.SetPublicURL(*publicURL)
		logger.Info("wopi editor enabled", "url", *wopiURL, "discovery", *wopiDiscoveryURL, "public", *publicURL)
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Minute,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		WriteTimeout:      0, // large downloads and media ranges must not be cut off
	}

	go func() {
		logger.Info("listening", "addr", *addr, "data", *dataDir)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server stopped", "err", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// retention sweeper: expired recycle-bin rows go now, then every six hours.
	// The bytes they pointed at are reclaimed by the gc command, not here.
	srv.StartTrashSweeper(ctx)
	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

func envDefault(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func envBool(name string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func cmdUserAdd(args []string) error {
	fs := flag.NewFlagSet("useradd", flag.ExitOnError)
	dataDir := fs.String("data", "", "data directory")
	email := fs.String("email", "", "account email")
	passwd := fs.String("password", "", "password (>=8 chars, letter + digit)")
	name := fs.String("name", "", "display name")
	admin := fs.Bool("admin", false, "grant admin rights")
	fs.Parse(args)
	if *dataDir == "" || *email == "" || *passwd == "" {
		return errors.New("--data, --email and --password are required")
	}
	if err := auth.ValidateEmail(*email); err != nil {
		return err
	}
	if err := auth.ValidatePassword(*passwd); err != nil {
		return err
	}
	meta, err := db.Open(filepath.Join(*dataDir, "meta.db"))
	if err != nil {
		return err
	}
	defer meta.Close()

	hash, err := auth.HashPassword(*passwd)
	if err != nil {
		return err
	}
	id, err := auth.NewOID()
	if err != nil {
		return err
	}
	u := &db.User{
		ID: id, Email: strings.ToLower(*email), Name: *name, Passwd: hash,
		IsAdmin: *admin, CTime: time.Now().Unix(),
	}
	if err := meta.CreateUser(u); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("account %s already exists", *email)
		}
		return err
	}
	fmt.Printf("created user %s (%s)\n", id, u.Email)
	return nil
}
