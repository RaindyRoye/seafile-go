package legacy

// Share links live in seahub (share_fileshare): token, repo, path, kind,
// permission, password (a Django hash) and an expiry date. Importing them keeps
// links that people already handed out working, which matters more than it
// sounds — those URLs are in emails and chat histories.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/db"
)

// LinkStats reports what happened to the link set.
type LinkStats struct {
	Imported int
	Skipped  int
	Warnings []string
}

// ImportLinks copies seahub share links whose library survived the import.
// Links on encrypted libraries are skipped: serving one would need the library
// password, which a public link cannot supply.
func ImportLinks(ctx context.Context, seahub *sql.DB, dest *db.Store) (*LinkStats, error) {
	st := &LinkStats{}
	rows, err := seahub.QueryContext(ctx, `SELECT * FROM share_fileshare`)
	if err != nil {
		return st, fmt.Errorf("share_fileshare: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return st, err
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return st, err
		}
		rec := map[string]any{}
		for i, c := range cols {
			rec[strings.ToLower(c)] = vals[i]
		}

		token := linkString(rec["token"])
		repoID := linkString(rec["repo_id"])
		if token == "" || repoID == "" {
			st.Skipped++
			continue
		}
		repo, err := dest.RepoByID(repoID, "", true)
		if err != nil || repo == nil {
			st.Skipped++
			st.Warnings = append(st.Warnings, fmt.Sprintf("link %s: library %s was not imported", token, repoID))
			continue
		}
		if repo.Encrypted {
			st.Skipped++
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("link %s: library %q is encrypted, a public link cannot decrypt it", token, repo.Name))
			continue
		}
		if _, err := dest.LinkByToken(token); err == nil {
			st.Skipped++ // already imported; re-runs are idempotent
			continue
		}

		rawPath := linkString(rec["path"])
		link := &db.Link{
			ID:          "legacy:" + token,
			Token:       token,
			RepoID:      repoID,
			Path:        normalizeLinkPath(rawPath),
			Kind:        linkKind(linkString(rec["s_type"]), rawPath),
			Creator:     linkString(rec["username"]),
			Permission:  linkPermission(linkString(rec["permission"])),
			Passwd:      linkString(rec["password"]),
			ExpireAt:    parseDjangoTime(linkString(rec["expire_date"])),
			CTime:       parseDjangoTime(linkString(rec["ctime"])),
			Description: linkString(rec["description"]),
		}
		if !auth.DjangoHashSupported(link.Passwd) {
			st.Skipped++
			st.Warnings = append(st.Warnings,
				fmt.Sprintf("link %s: unsupported password hash %q", token, firstField(link.Passwd)))
			continue
		}

		if err := dest.CreateLink(link); err != nil {
			st.Skipped++
			st.Warnings = append(st.Warnings, fmt.Sprintf("link %s: %v", token, err))
			continue
		}
		st.Imported++
	}
	return st, rows.Err()
}

func linkString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	}
	return fmt.Sprintf("%v", v)
}

// normalizeLinkPath keeps the official spelling: a leading slash and no
// trailing one (except for the library root, which is empty here).
func normalizeLinkPath(p string) string {
	if p == "" || p == "/" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return strings.TrimSuffix(p, "/")
}

func linkKind(sType, path string) string {
	switch strings.ToLower(sType) {
	case "d", "dir", "directory":
		return "d"
	case "f", "file":
		return "f"
	}
	if strings.HasSuffix(path, "/") {
		return "d"
	}
	return "f"
}

// linkPermission folds seahub's five link permissions onto the two this server
// can honour: reading with downloads, or reading without.
func linkPermission(p string) string {
	switch p {
	case "view_only", "edit_only":
		return db.PermViewOnly
	case "":
		return db.PermViewDownload
	default: // view_download, edit_download, view_download_upload
		return db.PermViewDownload
	}
}

// parseDjangoTime parses the datetime strings Django writes into SQLite and
// MySQL, returning a unix timestamp (0 when absent or unparsable).
func parseDjangoTime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	layouts := []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05.999999Z07:00",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func firstField(s string) string {
	if i := strings.IndexByte(s, '$'); i >= 0 {
		return s[:i]
	}
	return s
}
