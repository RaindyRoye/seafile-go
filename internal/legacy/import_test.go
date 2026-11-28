package legacy

// The importer is the part of a migration that can silently do the wrong
// thing: a misread head pointer turns a whole library into "no such commit".
// These tests build a fixture that looks like the official seafile_db, import
// it, then walk the imported head to prove the pointer really resolves.

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"seafile-go/internal/repoenc"
	"strconv"
	"strings"
	"testing"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

const officialFixture = `
CREATE TABLE Repo (repo_id TEXT PRIMARY KEY);
CREATE TABLE RepoOwner (repo_id TEXT PRIMARY KEY, owner_id TEXT);
CREATE TABLE Branch (name TEXT, repo_id TEXT, commit_id TEXT);
CREATE TABLE RepoHead (repo_id TEXT PRIMARY KEY, branch_name TEXT);
CREATE TABLE RepoInfo (repo_id TEXT PRIMARY KEY, name TEXT, update_time INTEGER,
                       version INTEGER, is_encrypted INTEGER, last_modifier TEXT);
CREATE TABLE RepoSize (repo_id TEXT PRIMARY KEY, size INTEGER, head_id TEXT);
CREATE TABLE RepoFileCount (repo_id TEXT PRIMARY KEY, file_count INTEGER);
`

func openSQLite(t *testing.T, path string, schema string) *sql.DB {
	t.Helper()
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if schema != "" {
		if _, err := d.Exec(schema); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// makeRepo writes a real tree into the object store and returns head + totals.
func makeRepo(t *testing.T, st store.Store, repoID string) (string, core.TreeStats) {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "docs", "b.bin"), bytesRepeat("x", 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	rootID, err := core.WriteTreeFromDisk(st, repoID, src, "tester")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	c := core.NewCommit(rootID, repoID, "tester", "tester", "init", now, "", "repo", "")
	if err := core.SaveCommit(st, c); err != nil {
		t.Fatal(err)
	}
	tr := &core.Tree{St: st, RepoID: repoID}
	stats, err := tr.Stats(rootID)
	if err != nil {
		t.Fatal(err)
	}
	return c.ComputeID(), stats
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func bytesRepeat(s string, n int) []byte {
	b := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		b = append(b, s...)
	}
	return b
}

func TestImportOfficialSchema(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)

	plainID := "11111111-1111-1111-1111-111111111111"
	head, stats := makeRepo(t, st, plainID)
	encID := "22222222-2222-2222-2222-222222222222"

	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture)
	defer src.Close()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := src.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO Repo(repo_id) VALUES(?)`, plainID)
	mustExec(`INSERT INTO RepoOwner(repo_id, owner_id) VALUES(?,?)`, plainID, "alice@test")
	mustExec(`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', ?, ?)`, plainID, head)
	mustExec(`INSERT INTO RepoHead(repo_id, branch_name) VALUES(?, 'master')`, plainID)
	mustExec(`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES(?,?,?,?,0,?)`,
		plainID, "测试库", 1700000000, 1, "alice@test")
	mustExec(`INSERT INTO RepoSize(repo_id, size, head_id) VALUES(?,?,?)`, plainID, stats.Bytes, head)
	mustExec(`INSERT INTO RepoFileCount(repo_id, file_count) VALUES(?,?)`, plainID, stats.Files)

	mustExec(`INSERT INTO Repo(repo_id) VALUES(?)`, encID)
	mustExec(`INSERT INTO RepoOwner(repo_id, owner_id) VALUES(?,?)`, encID, "alice@test")
	mustExec(`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', ?, ?)`, encID, head)
	mustExec(`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES(?,?,?,?,1,?)`,
		encID, "加密库", 1700000001, 2, "alice@test")

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, rows, err := Import(context.Background(), src, dst, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repos != 2 || len(rows) != 2 {
		t.Fatalf("expected both libraries (encrypted included by default), got %+v", res)
	}
	encRepo, err := dst.RepoByID(encID, "", true)
	if err != nil {
		t.Fatalf("encrypted library not imported: %v", err)
	}
	if !encRepo.Encrypted {
		t.Fatal("encrypted flag not carried over")
	}
	// --skip-encrypted still leaves it out, when someone wants that
	dst2, err := db.Open(filepath.Join(t.TempDir(), "meta2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst2.Close()
	res2, _, err := Import(context.Background(), src, dst2, nil, Options{SkipEncrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.EncryptedRepos == 0 || res2.Repos == 0 {
		t.Fatalf("skip-encrypted should report the skipped library: %+v", res2)
	}

	got, err := dst.RepoByID(plainID, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "测试库" || got.Head != head || got.Size != stats.Bytes || got.Files != stats.Files {
		t.Fatalf("imported row wrong: %+v", got)
	}
	if got.CTime != 1700000000 {
		t.Fatalf("update_time not carried over: %d", got.CTime)
	}
	owner, err := dst.UserByEmail("alice@test")
	if err != nil {
		t.Fatalf("owner account not created: %v", err)
	}
	if owner.ID != got.Owner {
		t.Fatalf("repo owner should be the imported account: %q vs %q", got.Owner, owner.ID)
	}

	// the imported head must actually resolve in the object store
	vstats, problems, err := VerifyHead(st, plainID, got.Head)
	if err != nil {
		t.Fatalf("head does not resolve: %v", err)
	}
	if len(problems) != 0 {
		t.Fatalf("missing blocks: %v", problems)
	}
	if vstats.Files != stats.Files || vstats.Bytes != stats.Bytes {
		t.Fatalf("tree totals differ: %+v vs %+v", vstats, stats)
	}

	// a second run must be a no-op, not a duplicate
	res2, _, err = Import(context.Background(), src, dst, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Repos != 0 || res2.Skipped < 1 {
		t.Fatalf("second import should skip everything: %+v", res2)
	}
}

func TestImportCCNetAccounts(t *testing.T) {
	dir := t.TempDir()
	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture)
	defer src.Close()
	ccnet := openSQLite(t, filepath.Join(dir, "ccnet.db"), `
		CREATE TABLE EmailUser (id TEXT PRIMARY KEY, password TEXT, is_staff INTEGER, is_active INTEGER, ctime INTEGER);
	`)
	defer ccnet.Close()
	if _, err := ccnet.Exec(`INSERT INTO EmailUser(id,password,is_staff,is_active,ctime) VALUES(?,?,?,?,?)`,
		"boss@test", "PBKDF2SHA256$whatever", 1, 1, 1700000000); err != nil {
		t.Fatal(err)
	}
	if _, err := ccnet.Exec(`INSERT INTO EmailUser(id,password,is_staff,is_active,ctime) VALUES(?,?,?,?,?)`,
		"staff@test", "PBKDF2SHA256$whatever", 0, 1, 1700000000); err != nil {
		t.Fatal(err)
	}

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, _, err := Import(context.Background(), src, dst, ccnet, Options{TempPassword: "changeme123"})
	if err != nil {
		t.Fatal(err)
	}
	if res.CreatedUsers != 2 {
		t.Fatalf("expected two accounts, got %+v", res)
	}
	boss, err := dst.UserByEmail("boss@test")
	if err != nil {
		t.Fatal(err)
	}
	if !boss.IsAdmin {
		t.Fatal("is_staff should map to admin")
	}
	if err := auth.CheckPassword(boss.Passwd, "changeme123"); err != nil {
		t.Fatalf("temp password not applied: %v", err)
	}
}

func TestImportDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	rid := "33333333-3333-3333-3333-333333333333"
	head, _ := makeRepo(t, st, rid)

	src := openSQLite(t, filepath.Join(dir, "src.db"), officialFixture)
	defer src.Close()
	src.Exec(`INSERT INTO Repo(repo_id) VALUES(?)`, rid)
	src.Exec(`INSERT INTO RepoOwner(repo_id, owner_id) VALUES(?,?)`, rid, "carol@test")
	src.Exec(`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', ?, ?)`, rid, head)
	src.Exec(`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES(?,?,?,?,0,?)`,
		rid, "dry", 1700000000, 1, "carol@test")

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, _, err := Import(context.Background(), src, dst, nil, Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repos != 1 || res.CreatedUsers != 1 {
		t.Fatalf("dry run should still report what it would do: %+v", res)
	}
	if _, err := dst.RepoByID(rid, "", true); err == nil {
		t.Fatal("dry run wrote a library")
	}
	if _, err := dst.UserByEmail("carol@test"); err == nil {
		t.Fatal("dry run wrote an account")
	}
}

// Sharing must survive the move: a library that arrives without its readers
// looks like data loss even when every byte is there.
func TestImportSharing(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)

	repoA := "44444444-4444-4444-4444-444444444444"
	repoB := "55555555-5555-5555-5555-555555555555"
	headA, statsA := makeRepo(t, st, repoA)
	headB, statsB := makeRepo(t, st, repoB)

	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture+`
		CREATE TABLE SharedRepo (repo_id TEXT, from_email TEXT, to_email TEXT, permission TEXT);
		CREATE TABLE RepoGroup (repo_id TEXT, group_id INTEGER, permission TEXT);
	`)
	defer src.Close()
	ins := func(q string, args ...any) {
		if _, err := src.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []struct {
		id   string
		name string
		head string
		size int64
		fn   int64
	}{{repoA, "共享库", headA, statsA.Bytes, statsA.Files}, {repoB, "组共享库", headB, statsB.Bytes, statsB.Files}} {
		ins(`INSERT INTO Repo(repo_id) VALUES(?)`, r.id)
		ins(`INSERT INTO RepoOwner(repo_id, owner_id) VALUES(?,?)`, r.id, "alice@test")
		ins(`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', ?, ?)`, r.id, r.head)
		ins(`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES(?,?,?,?,0,?)`,
			r.id, r.name, 1700000000, 1, "alice@test")
		ins(`INSERT INTO RepoSize(repo_id, size, head_id) VALUES(?,?,?)`, r.id, r.size, r.head)
		ins(`INSERT INTO RepoFileCount(repo_id, file_count) VALUES(?,?)`, r.id, r.fn)
	}

	ins(`INSERT INTO SharedRepo VALUES(?,?,?,?)`, repoA, "alice@test", "bob@test", "rw")
	ins(`INSERT INTO SharedRepo VALUES(?,?,?,?)`, repoA, "alice@test", "carol@test", "admin")
	ins(`INSERT INTO RepoGroup VALUES(?,?,?)`, repoB, 7, "r")

	seahub := openSQLite(t, filepath.Join(dir, "seahub.db"), `
		CREATE TABLE groups_group (id INTEGER PRIMARY KEY, name TEXT, creator TEXT);
		CREATE TABLE groups_groupmembership (group_id INTEGER, username TEXT);
		INSERT INTO groups_group VALUES(7, '结构组', 'alice@test');
		INSERT INTO groups_groupmembership VALUES(7, 'bob@test');
	`)
	defer seahub.Close()

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, _, err := Import(context.Background(), src, dst, nil, Options{SeahubDB: seahub})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repos != 2 || res.UserShares != 2 || res.GroupShares != 1 {
		t.Fatalf("share import counts wrong: %+v", res)
	}
	if res.Groups != 1 || res.Members != 1 {
		t.Fatalf("group import counts wrong: %+v", res)
	}

	bob, err := dst.UserByEmail("bob@test")
	if err != nil {
		t.Fatal(err)
	}

	// direct rw share gets bob write on repoA
	if perm, _ := dst.RepoPerm(repoA, bob.ID, false); perm != db.PermRW {
		t.Fatalf("direct share not effective: %q", perm)
	}
	// "admin" must fold to rw, with a warning
	carol, err := dst.UserByEmail("carol@test")
	if err != nil {
		t.Fatal(err)
	}
	if perm, _ := dst.RepoPerm(repoA, carol.ID, false); perm != db.PermRW {
		t.Fatalf("admin share should map to rw: %q", perm)
	}
	var sawAdminWarning bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "admin") {
			sawAdminWarning = true
		}
	}
	if !sawAdminWarning {
		t.Fatalf("admin downgrade should be reported: %v", res.Warnings)
	}

	// group share gives bob read-only on repoB, through the imported group
	gid := groupIDFor(7)
	g, err := dst.GroupByID(gid)
	if err != nil {
		t.Fatalf("group not imported: %v", err)
	}
	if g.Name != "结构组" {
		t.Fatalf("group name not carried over: %q", g.Name)
	}
	if ok, _ := dst.IsGroupMember(gid, bob.ID); !ok {
		t.Fatal("membership not imported")
	}
	if perm, _ := dst.RepoPerm(repoB, bob.ID, false); perm != db.PermRO {
		t.Fatalf("group share should be read-only: %q", perm)
	}

	// shares on a skipped library must not appear
	if _, err := dst.RepoPerm("99999999-9999-9999-9999-999999999999", bob.ID, false); err == nil {
		t.Fatal("permission resolved for a library that does not exist")
	}
}

func TestImportShareLinks(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)
	repoID := "66666666-6666-6666-6666-666666666666"
	head, stats := makeRepo(t, st, repoID)

	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture)
	defer src.Close()
	for _, q := range []string{
		`INSERT INTO Repo(repo_id) VALUES("` + repoID + `")`,
		`INSERT INTO RepoOwner(repo_id, owner_id) VALUES("` + repoID + `", "alice@test")`,
		`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', "` + repoID + `", "` + head + `")`,
		`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES("` + repoID + `", '链接库', 1700000000, 1, 0, 'alice@test')`,
		`INSERT INTO RepoSize(repo_id, size, head_id) VALUES("` + repoID + `", ` + itoa(stats.Bytes) + `, "` + head + `")`,
		`INSERT INTO RepoFileCount(repo_id, file_count) VALUES("` + repoID + `", ` + itoa(stats.Files) + `)`,
	} {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	seahub := openSQLite(t, filepath.Join(dir, "seahub.db"), `
		CREATE TABLE share_fileshare (id INTEGER PRIMARY KEY, username TEXT, repo_id TEXT, path TEXT,
			token TEXT, ctime TEXT, view_cnt INTEGER, s_type TEXT, password TEXT, expire_date TEXT,
			permission TEXT, user_scope TEXT, authed_details TEXT, description TEXT);
		INSERT INTO share_fileshare VALUES (1, 'alice@test', '`+repoID+`', '/a.txt', 'tok-open', '2024-01-01 10:00:00', 0, 'f', NULL, NULL, 'view_download', 'all_users', '', '');
		INSERT INTO share_fileshare VALUES (2, 'alice@test', '`+repoID+`', '/docs', 'tok-dir', '2024-01-02 10:00:00', 0, 'd', 'pbkdf2_sha256$1200$s4lts4lt$71ESBMvxsYPdKePHZPp2BYEod8hsD58RZE+TX7miWqw=', NULL, 'view_only', 'all_users', '', '目录');
		INSERT INTO share_fileshare VALUES (3, 'alice@test', '`+repoID+`', '/missing.txt', 'tok-gone', '2024-01-03 10:00:00', 0, 'f', NULL, NULL, 'view_download', 'all_users', '', '');
	`)
	defer seahub.Close()

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, _, err := Import(context.Background(), src, dst, nil, Options{SeahubDB: seahub})
	if err != nil {
		t.Fatal(err)
	}
	if res.Links != 3 {
		t.Fatalf("expected 3 links, got %d (%v)", res.Links, res.Warnings)
	}

	open, err := dst.LinkByToken("tok-open")
	if err != nil {
		t.Fatal(err)
	}
	if open.Kind != "f" || open.Path != "/a.txt" || open.Permission != db.PermViewDownload {
		t.Fatalf("open link mapped wrong: %+v", open)
	}

	dirLink, err := dst.LinkByToken("tok-dir")
	if err != nil {
		t.Fatal(err)
	}
	if dirLink.Kind != "d" || dirLink.Permission != db.PermViewOnly || dirLink.Passwd == "" {
		t.Fatalf("dir link mapped wrong: %+v", dirLink)
	}
	if dirLink.CTime == 0 {
		t.Fatalf("ctime was not parsed: %+v", dirLink)
	}
	if !auth.VerifyDjangoPassword(dirLink.Passwd, "LinkPass1") {
		t.Fatal("imported password hash does not verify")
	}

	// re-running the import must not duplicate links
	res2, _, err := Import(context.Background(), src, dst, nil, Options{SeahubDB: seahub})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Links != 0 {
		t.Fatalf("second run duplicated links: %+v", res2)
	}
}

func TestImportEncryptedLibraryKeepsItsHead(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)
	repoID := "77777777-7777-7777-7777-777777777777"

	// build the library the way the client does: metadata in the clear,
	// one block encrypted, its id being the SHA1 of the ciphertext
	params := repoenc.Params{Encrypted: true, Version: 2,
		Magic: "1111111111111111111111111111111111111111111111111111111111111111",
		Key:   "222222222222222222222222222222222222222222222222222222222222222222222222222222222222222222222222",
		Salt:  ""}
	_ = params // key material is only needed to produce a plausible commit here

	plain := []byte("encrypted file content")
	cipherText := append([]byte{0xde, 0xad, 0xbe, 0xef}, plain...) // stand-in ciphertext
	sum := sha1.Sum(cipherText)
	blockID := hex.EncodeToString(sum[:])
	if err := st.Put(store.Blocks, repoID, blockID, cipherText); err != nil {
		t.Fatal(err)
	}
	f := &core.File{BlockIDs: []string{blockID}, Size: int64(len(plain)), Version: 1}
	if err := core.SaveFileObject(st, repoID, f); err != nil {
		t.Fatal(err)
	}
	d := &core.Dir{Entries: []core.Dirent{{ID: f.ID(), Mode: core.ModeFile, Name: "c.bin",
		Mtime: 1700000000, Modifier: "alice@test", Size: int64(len(plain)), IsRegular: true}}, Version: 1}
	d.Sort()
	rootID, err := core.SaveDirObject(st, repoID, d)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000)
	c := core.NewCommit(rootID, repoID, "alice@test", "alice", "encrypted", now, "", "加密库", "")
	c.Encrypted = true
	c.EncVersion = 2
	c.Magic = params.Magic
	c.EncKey = params.Key
	c.CommitID = c.ComputeID()
	if err := core.SaveCommit(st, c); err != nil {
		t.Fatal(err)
	}

	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture)
	defer src.Close()
	for _, q := range []string{
		`INSERT INTO Repo(repo_id) VALUES("` + repoID + `")`,
		`INSERT INTO RepoOwner(repo_id, owner_id) VALUES("` + repoID + `", "alice@test")`,
		`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', "` + repoID + `", "` + c.CommitID + `")`,
		`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES("` + repoID + `", '加密库', 1700000000, 1, 1, 'alice@test')`,
		`INSERT INTO RepoSize(repo_id, size, head_id) VALUES("` + repoID + `", 22, "` + c.CommitID + `")`,
		`INSERT INTO RepoFileCount(repo_id, file_count) VALUES("` + repoID + `", 1)`,
	} {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	res, _, err := Import(context.Background(), src, dst, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repos != 1 {
		t.Fatalf("encrypted library should be imported by default: %+v", res)
	}
	got, err := dst.RepoByID(repoID, "", true)
	if err != nil || !got.Encrypted {
		t.Fatalf("encrypted flag lost: %+v %v", got, err)
	}
	// the head commit still carries the encryption header, which is what the
	// client reads to unlock the library
	raw, err := st.Get(store.Commits, repoID, got.Head)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := core.ParseCommit(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Encrypted || parsed.EncVersion != 2 || parsed.Magic != params.Magic || parsed.EncKey != params.Key {
		t.Fatalf("encryption header not preserved: %+v", parsed)
	}
}

func TestImportStarredItems(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)
	repoID := "33333333-3333-3333-3333-333333333333"
	head, stats := makeRepo(t, st, repoID)

	src := openSQLite(t, filepath.Join(dir, "seafile.db"), officialFixture+`
		CREATE TABLE EmailUser (id TEXT PRIMARY KEY, password TEXT, is_staff INTEGER, is_active INTEGER, ctime INTEGER);
		INSERT INTO EmailUser VALUES ('alice@test', 'x', 0, 1, 0);
	`)
	defer src.Close()
	for _, q := range []string{
		`INSERT INTO Repo(repo_id) VALUES("` + repoID + `")`,
		`INSERT INTO RepoOwner(repo_id, owner_id) VALUES("` + repoID + `", "alice@test")`,
		`INSERT INTO Branch(name, repo_id, commit_id) VALUES('master', "` + repoID + `", "` + head + `")`,
		`INSERT INTO RepoHead(repo_id, branch_name) VALUES("` + repoID + `", 'master')`,
		`INSERT INTO RepoInfo(repo_id,name,update_time,version,is_encrypted,last_modifier) VALUES("` + repoID + `", '收藏库', 1700000000, 1, 0, 'alice@test')`,
		`INSERT INTO RepoSize(repo_id, size, head_id) VALUES("` + repoID + `", ` + itoa(stats.Bytes) + `, "` + head + `")`,
		`INSERT INTO RepoFileCount(repo_id, file_count) VALUES("` + repoID + `", ` + itoa(stats.Files) + `)`,
	} {
		if _, err := src.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	seahub := openSQLite(t, filepath.Join(dir, "seahub.db"), `
		CREATE TABLE base_userstarredfiles (id INTEGER PRIMARY KEY, email TEXT, repo_id TEXT,
			path TEXT, is_dir INTEGER, org_id INTEGER);
		INSERT INTO base_userstarredfiles VALUES (1, 'alice@test', '`+repoID+`', '/a.txt', 0, -1);
		INSERT INTO base_userstarredfiles VALUES (2, 'alice@test', '`+repoID+`', 'docs', 1, -1);
		INSERT INTO base_userstarredfiles VALUES (3, 'alice@test', '`+repoID+`', '/', 1, -1);
		INSERT INTO base_userstarredfiles VALUES (4, 'alice@test', 'gone-repo', '/x.txt', 0, -1);
		INSERT INTO base_userstarredfiles VALUES (5, 'ghost@test', '`+repoID+`', '/a.txt', 0, -1);
	`)
	defer seahub.Close()

	dst, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	res, _, err := Import(context.Background(), src, dst, nil, Options{SeahubDB: seahub})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stars != 3 {
		t.Fatalf("expected 3 stars (file, dir, root), got %d (%v)", res.Stars, res.Warnings)
	}
	stars, err := dst.ListStars("alice@test")
	if err != nil {
		t.Fatal(err)
	}
	if len(stars) != 3 {
		t.Fatalf("stored stars: %+v", stars)
	}
	seen := map[string]bool{}
	for _, s := range stars {
		seen[s.Path] = true
		if s.RepoID != repoID {
			t.Fatalf("star on wrong repo: %+v", s)
		}
	}
	for _, p := range []string{"/a.txt", "/docs/", "/"} {
		if !seen[p] {
			t.Fatalf("path %q not normalised/stored: %+v", p, seen)
		}
	}
	// a directory row must survive the round trip as a directory
	if s, err := dst.StarByPath("alice@test", repoID, "/docs/"); err != nil || !s.IsDir {
		t.Fatalf("dir star: %+v %v", s, err)
	}
}
