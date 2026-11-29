package db

// The metadata layer talks to two dialects. SQLite is the default because a
// self-hosted instance should be one binary and one file, but MySQL is also
// supported: it is what an existing Seafile install already uses, and it is
// the natural target when the importer pulls a production library list across.

import (
	"strings"
)

const schemaSQLite = `
CREATE TABLE IF NOT EXISTS users (
  id        TEXT PRIMARY KEY,
  email     TEXT NOT NULL UNIQUE,
  name      TEXT NOT NULL DEFAULT '',
  passwd    TEXT NOT NULL,
  is_admin  INTEGER NOT NULL DEFAULT 0,
  ctime     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens (
  token     TEXT PRIMARY KEY,
  user_id   TEXT NOT NULL,
  device    TEXT NOT NULL DEFAULT '',
  ctime     INTEGER NOT NULL,
  expires   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS repos (
  id        TEXT PRIMARY KEY,
  owner     TEXT NOT NULL,
  name      TEXT NOT NULL,
  desc      TEXT NOT NULL DEFAULT '',
  head      TEXT NOT NULL DEFAULT '',
  ctime     INTEGER NOT NULL,
  mtime     INTEGER NOT NULL,
  size      INTEGER NOT NULL DEFAULT 0,
  files     INTEGER NOT NULL DEFAULT 0,
  encrypted INTEGER NOT NULL DEFAULT 0,
  group_id  TEXT NOT NULL DEFAULT '',
  group_perm TEXT NOT NULL DEFAULT 'rw',
  UNIQUE(owner, name)
);
CREATE TABLE IF NOT EXISTS repo_log (
  repo_id   TEXT NOT NULL,
  commit_id TEXT NOT NULL,
  user_id   TEXT NOT NULL,
  ctime     INTEGER NOT NULL,
  PRIMARY KEY (repo_id, commit_id)
);
CREATE INDEX IF NOT EXISTS idx_repo_log_time ON repo_log(repo_id, ctime DESC);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON tokens(user_id);
CREATE TABLE IF NOT EXISTS repo_tokens (
  token   TEXT PRIMARY KEY,
  repo_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  ctime   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_repo_tokens_repo ON repo_tokens(repo_id);
CREATE TABLE IF NOT EXISTS trash (
  id         TEXT PRIMARY KEY,
  repo_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  name       TEXT NOT NULL,
  kind       TEXT NOT NULL,
  obj_id     TEXT NOT NULL,
  size       INTEGER NOT NULL DEFAULT 0,
  mtime      INTEGER NOT NULL DEFAULT 0,
  deleted_at INTEGER NOT NULL,
  deleted_by TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_trash_repo ON trash(repo_id, deleted_at DESC);
CREATE TABLE IF NOT EXISTS groups (
  id         TEXT PRIMARY KEY,
  seq        INTEGER NOT NULL DEFAULT 0,
  name       TEXT NOT NULL,
  creator    TEXT NOT NULL,
  parent_group_id INTEGER NOT NULL DEFAULT 0,
  wiki_enabled INTEGER NOT NULL DEFAULT 0,
  ctime      INTEGER NOT NULL,
  mtime      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_groups_creator ON groups(creator);
CREATE TABLE IF NOT EXISTS group_members (
  group_id   TEXT NOT NULL,
  user_id    TEXT NOT NULL,
  is_staff   INTEGER NOT NULL DEFAULT 0,
  ctime      INTEGER NOT NULL,
  PRIMARY KEY (group_id, user_id)
);
CREATE TABLE IF NOT EXISTS starred (
  email      TEXT NOT NULL,
  repo_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  is_dir     INTEGER NOT NULL DEFAULT 0,
  org_id     INTEGER NOT NULL DEFAULT -1,
  ctime      INTEGER NOT NULL,
  PRIMARY KEY (email, repo_id, path)
);
CREATE INDEX IF NOT EXISTS idx_starred_email ON starred(email, ctime DESC);
CREATE TABLE IF NOT EXISTS file_uuid_map (
  uuid        TEXT PRIMARY KEY,
  repo_id     TEXT NOT NULL,
  parent_path TEXT NOT NULL,
  filename    TEXT NOT NULL,
  is_dir      INTEGER NOT NULL DEFAULT 0,
  path_md5    TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_file_uuid_path ON file_uuid_map(path_md5, filename, is_dir);

CREATE TABLE IF NOT EXISTS repo_shares (
  repo_id    TEXT NOT NULL,
  share_type TEXT NOT NULL,          -- 'user' or 'group'
  target_id  TEXT NOT NULL,          -- user id or group id
  permission TEXT NOT NULL,          -- 'rw' or 'r'
  ctime      INTEGER NOT NULL,
  PRIMARY KEY (repo_id, share_type, target_id)
);
CREATE INDEX IF NOT EXISTS idx_repo_shares_target ON repo_shares(share_type, target_id);
CREATE TABLE IF NOT EXISTS share_links (
  id         TEXT PRIMARY KEY,
  token      TEXT NOT NULL UNIQUE,
  repo_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  kind       TEXT NOT NULL,          -- 'f' or 'd'
  creator    TEXT NOT NULL,
  permission TEXT NOT NULL,          -- 'view_download' | 'view_only'
  passwd     TEXT NOT NULL DEFAULT '', -- Django password hash, '' when open
  expire_at  INTEGER NOT NULL DEFAULT 0,
  view_cnt   INTEGER NOT NULL DEFAULT 0,
  ctime      INTEGER NOT NULL,
  description TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_share_links_repo ON share_links(repo_id);
`

const schemaMySQL = `
CREATE TABLE IF NOT EXISTS users (
  id        VARCHAR(64)  NOT NULL,
  email     VARCHAR(255) NOT NULL,
  name      VARCHAR(255) NOT NULL DEFAULT '',
  passwd    VARCHAR(255) NOT NULL,
  is_admin  TINYINT      NOT NULL DEFAULT 0,
  ctime     BIGINT       NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_users_email (email)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS tokens (
  token     VARCHAR(80)  NOT NULL,
  user_id   VARCHAR(64)  NOT NULL,
  device    VARCHAR(255) NOT NULL DEFAULT '',
  ctime     BIGINT       NOT NULL,
  expires   BIGINT       NOT NULL,
  PRIMARY KEY (token),
  KEY idx_tokens_user (user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS repos (
  id        VARCHAR(64)  NOT NULL,
  owner     VARCHAR(64)  NOT NULL,
  name      VARCHAR(255) NOT NULL,
  desc      TEXT         NOT NULL,
  head      VARCHAR(64)  NOT NULL DEFAULT '',
  ctime     BIGINT       NOT NULL,
  mtime     BIGINT       NOT NULL,
  size      BIGINT       NOT NULL DEFAULT 0,
  files     BIGINT       NOT NULL DEFAULT 0,
  encrypted TINYINT      NOT NULL DEFAULT 0,
  group_id  VARCHAR(64)  NOT NULL DEFAULT '',
  group_perm VARCHAR(8)  NOT NULL DEFAULT 'rw',
  PRIMARY KEY (id),
  UNIQUE KEY uq_repos_owner_name (owner, name),
  KEY idx_repos_group (group_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS repo_log (
  repo_id   VARCHAR(64) NOT NULL,
  commit_id VARCHAR(64) NOT NULL,
  user_id   VARCHAR(64) NOT NULL,
  ctime     BIGINT      NOT NULL,
  PRIMARY KEY (repo_id, commit_id),
  KEY idx_repo_log_time (repo_id, ctime)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS repo_tokens (
  token   VARCHAR(80) NOT NULL,
  repo_id VARCHAR(64) NOT NULL,
  user_id VARCHAR(64) NOT NULL,
  ctime   BIGINT      NOT NULL,
  PRIMARY KEY (token),
  KEY idx_repo_tokens_repo (repo_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS trash (
  id         VARCHAR(64)  NOT NULL,
  repo_id    VARCHAR(64)  NOT NULL,
  path       VARCHAR(1024) NOT NULL,
  name       VARCHAR(255) NOT NULL,
  kind       VARCHAR(16)  NOT NULL,
  obj_id     VARCHAR(64)  NOT NULL,
  size       BIGINT       NOT NULL DEFAULT 0,
  mtime      BIGINT       NOT NULL DEFAULT 0,
  deleted_at BIGINT       NOT NULL,
  deleted_by VARCHAR(255) NOT NULL,
  PRIMARY KEY (id),
  KEY idx_trash_repo (repo_id, deleted_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS groups (
  id         VARCHAR(64)  NOT NULL,
  seq        BIGINT       NOT NULL DEFAULT 0,
  name       VARCHAR(255) NOT NULL,
  creator    VARCHAR(64)  NOT NULL,
  parent_group_id BIGINT  NOT NULL DEFAULT 0,
  wiki_enabled TINYINT    NOT NULL DEFAULT 0,
  ctime      BIGINT       NOT NULL,
  mtime      BIGINT       NOT NULL,
  PRIMARY KEY (id),
  KEY idx_groups_creator (creator),
  UNIQUE KEY idx_groups_seq (seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS group_members (
  group_id VARCHAR(64) NOT NULL,
  user_id  VARCHAR(64) NOT NULL,
  is_staff TINYINT     NOT NULL DEFAULT 0,
  ctime    BIGINT      NOT NULL,
  PRIMARY KEY (group_id, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS starred (
  email   VARCHAR(255) NOT NULL,
  repo_id VARCHAR(64)  NOT NULL,
  path    VARCHAR(1024) NOT NULL,
  is_dir  TINYINT      NOT NULL DEFAULT 0,
  org_id  INT          NOT NULL DEFAULT -1,
  ctime   BIGINT       NOT NULL,
  PRIMARY KEY (email, repo_id, path(255)),
  KEY idx_starred_email (email, ctime)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS file_uuid_map (
  uuid        VARCHAR(36)  NOT NULL,
  repo_id     VARCHAR(64)  NOT NULL,
  parent_path TEXT         NOT NULL,
  filename    VARCHAR(1024) NOT NULL,
  is_dir      TINYINT      NOT NULL DEFAULT 0,
  path_md5    VARCHAR(64)  NOT NULL,
  PRIMARY KEY (uuid),
  UNIQUE KEY uq_file_uuid_path (path_md5, filename(200), is_dir)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS repo_shares (
  repo_id    VARCHAR(64) NOT NULL,
  share_type VARCHAR(16) NOT NULL,
  target_id  VARCHAR(64) NOT NULL,
  permission VARCHAR(8)  NOT NULL,
  ctime      BIGINT      NOT NULL,
  PRIMARY KEY (repo_id, share_type, target_id),
  KEY idx_repo_shares_target (share_type, target_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS share_links (
  id          VARCHAR(64)  NOT NULL,
  token       VARCHAR(64)  NOT NULL,
  repo_id     VARCHAR(64)  NOT NULL,
  path        TEXT         NOT NULL,
  kind        VARCHAR(1)   NOT NULL,
  creator     VARCHAR(64)  NOT NULL,
  permission  VARCHAR(32)  NOT NULL,
  passwd      VARCHAR(255) NOT NULL DEFAULT '',
  expire_at   BIGINT       NOT NULL DEFAULT 0,
  view_cnt    BIGINT       NOT NULL DEFAULT 0,
  ctime       BIGINT       NOT NULL,
  description TEXT         NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_share_links_token (token),
  KEY idx_share_links_repo (repo_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
`

// insertIgnore renders an "insert, or do nothing when the row already exists"
// statement for the given dialect. Callers write plain INSERT text and let this
// add the dialect's conflict syntax.
func (s *Store) insertIgnoreSQL(q string) string {
	if s.drv == "mysql" {
		return strings.Replace(q, "INSERT INTO ", "INSERT IGNORE INTO ", 1)
	}
	return strings.Replace(q, "INSERT INTO ", "INSERT OR IGNORE INTO ", 1)
}

func (s *Store) insertIgnore(q string, args ...any) error {
	_, err := s.db.Exec(s.insertIgnoreSQL(q), args...)
	return err
}

func (s *Store) upsertStarSQL() string {
	if s.drv == "mysql" {
		return `INSERT INTO starred (email, repo_id, path, is_dir, org_id, ctime)
			VALUES (?,?,?,?,?,?) ON DUPLICATE KEY UPDATE ctime = VALUES(ctime)`
	}
	return `INSERT INTO starred (email, repo_id, path, is_dir, org_id, ctime)
		VALUES (?,?,?,?,?,?) ON CONFLICT(email, repo_id, path)
		DO UPDATE SET ctime = excluded.ctime`
}

// upsertShareSQL returns the dialect's "insert or update permission" statement.
func (s *Store) upsertShareSQL() string {
	if s.drv == "mysql" {
		return `INSERT INTO repo_shares (repo_id, share_type, target_id, permission, ctime)
			VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE permission = VALUES(permission)`
	}
	return `INSERT INTO repo_shares (repo_id, share_type, target_id, permission, ctime)
		VALUES (?,?,?,?,?) ON CONFLICT(repo_id, share_type, target_id)
		DO UPDATE SET permission = excluded.permission`
}
