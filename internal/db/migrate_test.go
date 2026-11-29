package db

import (
	"database/sql"
	_ "modernc.org/sqlite"
	"path/filepath"
	"testing"
)

// An instance created before the official group API has no seq and no
// is_staff. Opening it must add both columns, assign stable numeric ids and
// keep the existing memberships usable.
func TestMigrateLegacyGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE groups (
		id TEXT PRIMARY KEY, name TEXT NOT NULL, creator TEXT NOT NULL,
		ctime INTEGER NOT NULL, mtime INTEGER NOT NULL);
		CREATE TABLE group_members (
		group_id TEXT NOT NULL, user_id TEXT NOT NULL, ctime INTEGER NOT NULL,
		PRIMARY KEY (group_id, user_id));
		CREATE TABLE repos (
		id TEXT PRIMARY KEY, owner TEXT NOT NULL, name TEXT NOT NULL, desc TEXT NOT NULL DEFAULT '',
		head TEXT NOT NULL DEFAULT '', ctime INTEGER NOT NULL, mtime INTEGER NOT NULL,
		size INTEGER NOT NULL DEFAULT 0, files INTEGER NOT NULL DEFAULT 0,
		encrypted INTEGER NOT NULL DEFAULT 0, UNIQUE(owner,name));
		INSERT INTO repos VALUES ('r1','u1','旧库','', '', 100, 100, 0, 0, 0);
		INSERT INTO groups VALUES ('a1','旧组','u1',100,100);
		INSERT INTO groups VALUES ('b2','二组','u2',200,200);
		INSERT INTO group_members VALUES ('a1','u1',100);`)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer s.Close()

	g1, err := s.GroupBySeq(1)
	if err != nil || g1.ID != "a1" || g1.Name != "旧组" {
		t.Fatalf("seq 1 = %+v, %v", g1, err)
	}
	g2, err := s.GroupBySeq(2)
	if err != nil || g2.ID != "b2" {
		t.Fatalf("seq 2 = %+v, %v", g2, err)
	}
	r, err := s.RepoByID("r1", "u1", false)
	if err != nil || r.Name != "旧库" || r.GroupID != "" || r.GroupPerm != "rw" {
		t.Fatalf("legacy repo migration: %+v, %v", r, err)
	}
	if member, staff, err := s.GroupRole("a1", "u1"); err != nil || !member || staff {
		t.Fatalf("legacy member role: member=%v staff=%v err=%v", member, staff, err)
	}
	// A new group must not collide with the backfilled ids.
	g3 := &Group{ID: "c3", Name: "三组", Creator: "u1"}
	if err := s.CreateGroup(g3); err != nil {
		t.Fatal(err)
	}
	if g3.Seq != 3 {
		t.Fatalf("new group seq = %d, want 3", g3.Seq)
	}
}
