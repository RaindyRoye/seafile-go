package db

// Seafile installs predate the group API work: a database created by an
// earlier build has groups and group_members but no numeric group id and no
// group-admin flag. CREATE TABLE IF NOT EXISTS cannot add columns, so every
// upgrade has to patch the two tables in place. The migration is deliberately
// additive and idempotent — it runs on every start and is a no-op afterwards.

import (
	"database/sql"
	"fmt"
	"strings"
)

func (s *Store) hasColumn(table, column string) (bool, error) {
	if s.drv == "mysql" {
		var n int
		err := s.db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			table, column).Scan(&n)
		return n > 0, err
	}
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) addColumn(table, column, sqliteDef, mysqlDef string) error {
	ok, err := s.hasColumn(table, column)
	if err != nil || ok {
		return err
	}
	def := sqliteDef
	if s.drv == "mysql" {
		def = mysqlDef
	}
	_, err = s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, def))
	return err
}

func (s *Store) migrate() error {
	for _, c := range []struct{ table, column, sqliteDef, mysqlDef string }{
		{"groups", "seq", "INTEGER NOT NULL DEFAULT 0", "BIGINT NOT NULL DEFAULT 0"},
		{"groups", "parent_group_id", "INTEGER NOT NULL DEFAULT 0", "BIGINT NOT NULL DEFAULT 0"},
		{"groups", "wiki_enabled", "INTEGER NOT NULL DEFAULT 0", "TINYINT NOT NULL DEFAULT 0"},
		{"group_members", "is_staff", "INTEGER NOT NULL DEFAULT 0", "TINYINT NOT NULL DEFAULT 0"},
		{"repos", "group_id", "TEXT NOT NULL DEFAULT ''", "VARCHAR(64) NOT NULL DEFAULT ''"},
		{"repos", "group_perm", "TEXT NOT NULL DEFAULT 'rw'", "VARCHAR(8) NOT NULL DEFAULT 'rw'"},
	} {
		if err := s.addColumn(c.table, c.column, c.sqliteDef, c.mysqlDef); err != nil {
			return fmt.Errorf("migrate %s.%s: %w", c.table, c.column, err)
		}
	}

	// Give every pre-existing group the stable numeric id the official
	// /api2 and /api/v2.1 endpoints use. The text id stays the internal key,
	// so repo_shares rows keep working untouched.
	var maxSeq int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM groups`).Scan(&maxSeq); err != nil {
		return err
	}
	rows, err := s.db.Query(`SELECT id FROM groups WHERE seq = 0 ORDER BY ctime`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		maxSeq++
		if _, err := s.db.Exec(`UPDATE groups SET seq = ? WHERE id = ?`, maxSeq, id); err != nil {
			return err
		}
	}

	if s.drv == "mysql" {
		var ni int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = 'repos' AND index_name = 'idx_repos_group'`).Scan(&ni); err != nil {
			return err
		}
		if ni == 0 {
			if _, err := s.db.Exec(`ALTER TABLE repos ADD KEY idx_repos_group (group_id)`); err != nil {
				return err
			}
		}
		// The fresh schema already has this key; an upgraded one needs it.
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema = DATABASE() AND table_name = 'groups' AND index_name = 'idx_groups_seq'`).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.Exec(`ALTER TABLE groups ADD UNIQUE KEY idx_groups_seq (seq)`); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_repos_group ON repos(group_id)`); err != nil {
		return err
	}
	_, err = s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_groups_seq ON groups(seq)`)
	return err
}
