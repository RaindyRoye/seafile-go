package legacy

// Sharing is the part of a migration people notice first: a library that
// arrives without its readers looks like data loss even though every byte is
// present.
//
// Two tables carry it, both in the official seafile_db (not seahub_db):
//
//	SharedRepo(repo_id, from_email, to_email, permission)  -- user to user
//	RepoGroup(repo_id, group_id, permission)               -- group to library
//
// Permissions are "rw"/"r" (some installs also write "admin", which this
// server can only express as "rw" - it has no third level by design).

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"seafile-go/internal/db"
)

// ShareStats reports what happened to the sharing graph.
type ShareStats struct {
	UserShares  int
	GroupShares int
	Groups      int
	Members     int
	Skipped     int
	Warnings    []string
}

// ImportSharing copies user shares and group shares, creating the target
// accounts and groups when they are missing. seahub may be nil: then groups are
// still created (so group shares keep working once members are added) but
// membership is not imported.
func ImportSharing(ctx context.Context, seafileDB, seahub *sql.DB, dest *db.Store, opts Options) (*ShareStats, error) {
	st := &ShareStats{}

	// groups carry an integer id in the official schema; ours are opaque strings
	// that do not have to be a hash, so keep a reversible "legacy:N" form.
	groupName := map[int64]string{}
	var groupMembers map[int64][]string
	if seahub != nil {
		groupName, groupMembers = readGroups(ctx, seahub, st)
	}

	if rows, err := officialRows(ctx, seafileDB, "SharedRepo"); err == nil {
		defer rows.Close()
		for rows.Next() {
			var repoID, from, to sql.NullString
			var perm sql.NullString
			if err := rows.Scan(&repoID, &from, &to, &perm); err != nil {
				return st, err
			}
			if err := importUserShare(ctx, dest, opts, st, repoID.String, to.String, perm.String); err != nil {
				st.Warnings = append(st.Warnings, err.Error())
			}
		}
		if err := rows.Err(); err != nil {
			return st, err
		}
	}

	if rows, err := officialRows(ctx, seafileDB, "RepoGroup"); err == nil {
		defer rows.Close()
		for rows.Next() {
			var repoID, perm sql.NullString
			var gid sql.NullInt64
			if err := rows.Scan(&repoID, &gid, &perm); err != nil {
				return st, err
			}
			if err := importGroupShare(ctx, dest, opts, st, groupName, groupMembers,
				repoID.String, gid.Int64, perm.String); err != nil {
				st.Warnings = append(st.Warnings, err.Error())
			}
		}
		if err := rows.Err(); err != nil {
			return st, err
		}
	}

	st.Warnings = dedupe(st.Warnings)

	if seahub == nil && st.GroupShares > 0 {
		st.Warnings = append(st.Warnings,
			"group shares imported without members: pass --seahub to bring group membership across")
	}
	return st, nil
}

func importUserShare(ctx context.Context, dest *db.Store, opts Options, st *ShareStats,
	repoID, toEmail, permission string) error {
	if repoID == "" || toEmail == "" {
		return nil
	}
	if _, err := dest.RepoByID(repoID, "", true); err != nil {
		st.Skipped++
		return nil // library was skipped during import (encrypted, broken head...)
	}
	perm, warn := mapPermission(permission)
	if warn != "" {
		st.Warnings = append(st.Warnings, fmt.Sprintf("%s → %s: %s", repoID, toEmail, warn))
	}
	uid, created, err := ensureOwner(ctx, dest, toEmail, opts)
	if err != nil {
		return err
	}
	if created {
		st.Warnings = append(st.Warnings, fmt.Sprintf("created account %s to receive a share", toEmail))
	}
	if opts.DryRun {
		st.UserShares++
		return nil
	}
	if err := dest.UpsertShare(&db.Share{
		RepoID: repoID, ShareType: "user", TargetID: uid, Permission: perm,
	}); err != nil {
		return err
	}
	st.UserShares++
	return nil
}

func importGroupShare(ctx context.Context, dest *db.Store, opts Options, st *ShareStats,
	groupName map[int64]string, members map[int64][]string,
	repoID string, gid int64, permission string) error {
	if repoID == "" || gid <= 0 {
		return nil
	}
	if _, err := dest.RepoByID(repoID, "", true); err != nil {
		st.Skipped++
		return nil
	}
	perm, warn := mapPermission(permission)
	if warn != "" {
		st.Warnings = append(st.Warnings, fmt.Sprintf("%s group %d: %s", repoID, gid, warn))
	}

	groupID := groupIDFor(gid)
	name := groupName[gid]
	if name == "" {
		name = fmt.Sprintf("组 %d", gid)
	}

	if !opts.DryRun {
		if _, err := dest.GroupByID(groupID); err != nil {
			if err := dest.CreateGroup(&db.Group{ID: groupID, Name: name}); err != nil {
				return err
			}
			st.Groups++
		}
	}
	for _, email := range members[gid] {
		uid, _, err := ensureOwner(ctx, dest, email, opts)
		if err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("group %d member %s: %v", gid, email, err))
			continue
		}
		if opts.DryRun {
			continue
		}
		if err := dest.AddGroupMember(groupID, uid); err != nil {
			return err
		}
		st.Members++
	}

	if len(members[gid]) == 0 {
		st.Warnings = append(st.Warnings, fmt.Sprintf(
			"group %d (%s) has no imported members: its shares grant nothing until members are added", gid, name))
	}

	if opts.DryRun {
		st.GroupShares++
		return nil
	}
	if err := dest.UpsertShare(&db.Share{
		RepoID: repoID, ShareType: "group", TargetID: groupID, Permission: perm,
	}); err != nil {
		return err
	}
	st.GroupShares++
	return nil
}

// mapPermission folds the official vocabulary onto the only two levels this
// server and the official clients understand.
func mapPermission(p string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "rw":
		return db.PermRW, ""
	case "r", "ro":
		return db.PermRO, ""
	case "admin":
		// Seahub can grant admin on a library; there is no third level here.
		return db.PermRW, `"admin" downgraded to "rw": this server only has rw/r`
	case "":
		return db.PermRO, ""
	}
	return db.PermRO, fmt.Sprintf("unknown permission %q treated as read-only", p)
}

// dedupe keeps the report readable: the same empty group shows up once per
// library it is shared to, which is noise rather than information.
func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, w := range in {
		if seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func groupIDFor(gid int64) string {
	return "legacy:" + strconv.FormatInt(gid, 10)
}

// readGroups pulls group names and membership when the seahub database has the
// familiar tables. Names come from groups_group; membership from
// groups_groupmembership. Missing pieces are not fatal: a group share without
// members simply grants nothing until somebody is added.
func readGroups(ctx context.Context, seahub *sql.DB, st *ShareStats) (map[int64]string, map[int64][]string) {
	names := map[int64]string{}
	members := map[int64][]string{}

	if rows, err := officialRows(ctx, seahub, "groups_group"); err == nil {
		defer rows.Close()
		for rows.Next() {
			var id sql.NullInt64
			var name, creator sql.NullString
			if err := rows.Scan(&id, &name, &creator); err != nil {
				break
			}
			if id.Valid {
				names[id.Int64] = name.String
			}
		}
	}

	if rows, err := officialRows(ctx, seahub, "groups_groupmembership"); err == nil {
		defer rows.Close()
		for rows.Next() {
			var gid sql.NullInt64
			var user sql.NullString
			if err := rows.Scan(&gid, &user); err != nil {
				break
			}
			if gid.Valid && user.String != "" {
				members[gid.Int64] = append(members[gid.Int64], user.String)
			}
		}
	} else {
		st.Warnings = append(st.Warnings, "no groups_groupmembership table found: group membership not imported")
	}
	return names, members
}

// seahubTable selects the columns sharing/groups need from a table, tolerating
// a missing one (older and newer seahub schemas differ, and a migration should
// degrade, not stop).
func officialRows(ctx context.Context, d *sql.DB, table string) (*sql.Rows, error) {
	if d == nil {
		return nil, fmt.Errorf("no seahub database configured")
	}
	var q string
	switch table {
	case "SharedRepo":
		q = `SELECT repo_id, from_email, to_email, permission FROM SharedRepo`
	case "RepoGroup":
		q = `SELECT repo_id, group_id, permission FROM RepoGroup`
	case "groups_group":
		q = `SELECT id, name, creator FROM groups_group`
	case "groups_groupmembership":
		q = `SELECT group_id, username FROM groups_groupmembership`
	default:
		return nil, fmt.Errorf("unknown table %s", table)
	}
	return d.QueryContext(ctx, q)
}
