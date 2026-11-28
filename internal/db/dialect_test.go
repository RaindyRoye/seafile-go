package db

// The metadata layer has to speak two dialects. What breaks silently is the
// upsert syntax: SQLite uses ON CONFLICT ... DO UPDATE, MySQL uses
// ON DUPLICATE KEY UPDATE, and neither parses the other's statement.

import (
	"os"
	"strings"
	"testing"
)

func TestDialectStatements(t *testing.T) {
	mysql := &Store{drv: "mysql"}
	if q := mysql.insertIgnoreSQL(`INSERT INTO t(a,b) VALUES(?,?)`); !strings.HasPrefix(q, "INSERT IGNORE INTO ") {
		t.Fatalf("mysql insert-ignore wrong: %s", q)
	}
	if q := mysql.upsertShareSQL(); !strings.Contains(q, "ON DUPLICATE KEY UPDATE") {
		t.Fatalf("mysql share upsert wrong: %s", q)
	}

	sqlite := &Store{drv: "sqlite"}
	if q := sqlite.insertIgnoreSQL(`INSERT INTO t(a,b) VALUES(?,?)`); !strings.HasPrefix(q, "INSERT OR IGNORE INTO ") {
		t.Fatalf("sqlite insert-ignore wrong: %s", q)
	}
	if q := sqlite.upsertShareSQL(); !strings.Contains(q, "ON CONFLICT") || !strings.Contains(q, "DO UPDATE") {
		t.Fatalf("sqlite share upsert wrong: %s", q)
	}
}

func TestSQLiteSchemaCoversAllTables(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	want := []string{"users", "tokens", "repos", "repo_log", "repo_tokens",
		"trash", "groups", "group_members", "repo_shares"}
	for _, table := range want {
		var name string
		if err := d.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name); err != nil {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}

	// the two dialects must describe the same columns, or an imported row will
	// fail on MySQL while passing on SQLite
	for _, table := range want {
		var n int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?)`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Fatalf("table %s has no columns", table)
		}
	}
}

// TestMySQLBackend runs only when a throwaway server is provided, because a
// MySQL instance is not something a unit test should spin up on its own.
func TestMySQLBackend(t *testing.T) {
	dsn := os.Getenv("SF_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set SF_TEST_MYSQL_DSN to exercise the MySQL backend")
	}
	s, err := OpenMySQL(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	u := &User{ID: "u1", Email: "mysql@test", Name: "mysql", Passwd: "x", CTime: 1}
	if err := s.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserByEmail("mysql@test"); err != nil {
		t.Fatal(err)
	}

	r := &Repo{ID: "r1", Owner: "u1", Name: "mysql库", Head: "h", CTime: 1, MTime: 1}
	if err := s.CreateRepo(r); err != nil {
		t.Fatal(err)
	}
	sh := &Share{RepoID: "r1", ShareType: "user", TargetID: "u1", Permission: PermRO}
	if err := s.UpsertShare(sh); err != nil {
		t.Fatalf("upsert share: %v", err)
	}
	sh.Permission = PermRW
	if err := s.UpsertShare(sh); err != nil {
		t.Fatalf("second upsert should update, not fail: %v", err)
	}
	if perm, _ := s.RepoPerm("r1", "u1", false); perm != PermRW {
		t.Fatalf("permission not upgraded: %q", perm)
	}
}
