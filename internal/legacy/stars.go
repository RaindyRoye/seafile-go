package legacy

// Starred items live in seahub (base_userstarredfiles): one row per
// (email, repo, path) with an is_dir flag. Losing them is not fatal, but a
// user who opens the client and finds an empty favourites list assumes the
// migration half-worked, so they are imported.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"seafile-go/internal/db"
)

// StarStats reports the outcome of the import.
type StarStats struct {
	Imported int
	Skipped  int
	Warnings []string
}

// ImportStars copies seahub starred items whose library, user and path still
// exist. Rows are skipped (with a warning) rather than imported blindly: the
// client resolves each entry when it lists them, and dangling rows only
// produce "deleted" placeholders.
func ImportStars(ctx context.Context, seahub *sql.DB, dest *db.Store) (*StarStats, error) {
	st := &StarStats{}
	if seahub == nil {
		return st, nil
	}
	rows, err := seahub.QueryContext(ctx, `SELECT * FROM base_userstarredfiles`)
	if err != nil {
		return st, fmt.Errorf("base_userstarredfiles: %w", err)
	}
	defer rows.Close()

	known, err := dest.RepoIDs()
	if err != nil {
		return st, err
	}
	have := map[string]bool{}
	for _, id := range known {
		have[id] = true
	}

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

		email := strings.TrimSpace(linkString(rec["email"]))
		repoID := strings.TrimSpace(linkString(rec["repo_id"]))
		p := linkString(rec["path"])
		isDir := starBool(rec["is_dir"])
		if email == "" || repoID == "" || p == "" {
			st.Skipped++
			continue
		}

		if u, err := dest.UserByEmail(email); err != nil || u == nil {
			st.Skipped++
			st.Warnings = append(st.Warnings, fmt.Sprintf("star %s:%s: unknown user %s", repoID, p, email))
			continue
		}
		if !have[repoID] {
			st.Skipped++
			st.Warnings = append(st.Warnings, fmt.Sprintf("star %s:%s: unknown library", repoID, p))
			continue
		}

		if p == "/" || strings.Trim(p, "/") == "" {
			p, isDir = "/", true
		} else {
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			if isDir && !strings.HasSuffix(p, "/") {
				p += "/"
			}
		}

		s := &db.Star{Email: email, RepoID: repoID, Path: p, IsDir: isDir, OrgID: -1}
		s.OrgID = starInt(rec["org_id"], -1)
		if err := dest.AddStar(s); err != nil {
			st.Skipped++
			st.Warnings = append(st.Warnings, fmt.Sprintf("star %s:%s: %v", repoID, p, err))
			continue
		}
		st.Imported++
	}
	return st, rows.Err()
}

func starBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int64:
		return t != 0
	case []byte:
		s := strings.TrimSpace(string(t))
		return s == "1" || strings.EqualFold(s, "true") || strings.EqualFold(s, "t")
	case string:
		s := strings.TrimSpace(t)
		return s == "1" || strings.EqualFold(s, "true") || strings.EqualFold(s, "t")
	case nil:
		return false
	}
	return false
}

func starInt(v any, def int) int {
	switch t := v.(type) {
	case int64:
		return int(t)
	case []byte:
		var n int
		if _, err := fmt.Sscanf(string(t), "%d", &n); err == nil {
			return n
		}
	case string:
		var n int
		if _, err := fmt.Sscanf(t, "%d", &n); err == nil {
			return n
		}
	}
	return def
}
