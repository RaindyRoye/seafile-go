// Package legacy pulls an existing Seafile installation's metadata into this
// server's own schema.
//
// It deliberately does not try to become the official schema: the official
// tables are internal state (the real head pointer lives in Branch.commit_id,
// RepoInfo/RepoSize/RepoFileCount are caches that must be rewritten in lockstep
// with every commit). Reading them once and writing our own rows keeps the
// production database read-only, so a mistake here cannot corrupt a live
// install, and the source can be kept as a rollback copy.
//
// The object store is not touched at all: the on-disk layout is identical
// (<root>/<blocks|fs|commits>/<repo>/<id[:2]>/<id[2:]>), so moving bytes is a
// copy, not a conversion.
package legacy

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

// Options tunes the import.
type Options struct {
	// SkipEncrypted drops encrypted libraries. They are imported by default:
	// only their blocks are encrypted (commits and directory objects stay
	// plain), so sync and listing work; see internal/repoenc.
	SkipEncrypted bool
	// TempPassword, when set, is hashed into every imported account so people
	// can log in immediately. Without it imported accounts have unusable
	// hashes: the official password format is not portable, so those users must
	// be re-provisioned.
	TempPassword string
	// DryRun reports what would happen without writing anything.
	DryRun bool
	// NoSharing skips the SharedRepo / RepoGroup import.
	NoSharing bool
	// NoLinks skips the share_fileshare import.
	NoLinks bool
	// NoStars skips the base_userstarredfiles import.
	NoStars bool
	// SeahubDB is the optional seahub database, used for group names and
	// membership. Sharing itself lives in the seafile database.
	SeahubDB *sql.DB
}

// Result summarises one run.
type Result struct {
	Repos          int
	Skipped        int
	CreatedUsers   int
	EncryptedRepos int
	UserShares     int
	GroupShares    int
	Groups         int
	Members        int
	Links          int
	Stars          int
	Warnings       []string
}

// RepoRow is one imported library, kept for reporting and for the verifier.
type RepoRow struct {
	ID      string
	Name    string
	Owner   string
	Head    string
	Size    int64
	Files   int64
	Warning string
}

// Import copies libraries (and optionally accounts) from a database that has
// the official Seafile schema into dest.
func Import(ctx context.Context, src *sql.DB, dest *db.Store, ccnet *sql.DB, opts Options) (*Result, []RepoRow, error) {
	res := &Result{}
	var rows []RepoRow

	if ccnet != nil {
		created, warnings, err := importUsers(ctx, ccnet, dest, opts)
		if err != nil {
			return res, rows, fmt.Errorf("import users: %w", err)
		}
		res.CreatedUsers = created
		res.Warnings = append(res.Warnings, warnings...)
	}

	repoIDs, err := sourceRepoIDs(ctx, src)
	if err != nil {
		return res, rows, err
	}

	for _, rid := range repoIDs {
		row, err := readRepo(ctx, src, rid)
		if err != nil {
			res.Skipped++
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %v", rid, err))
			continue
		}
		if row.Encrypted && opts.SkipEncrypted {
			res.Skipped++
			res.EncryptedRepos++
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s %q: encrypted library skipped (--skip-encrypted)", rid, row.Name))
			continue
		}

		if _, err := dest.RepoByID(rid, "", true); err == nil {
			res.Skipped++ // already imported, idempotent re-run
			continue
		}

		ownerID, created, err := ensureOwner(ctx, dest, row.OwnerEmail, opts)
		if err != nil {
			res.Skipped++
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: owner %s: %v", rid, row.OwnerEmail, err))
			continue
		}
		if created {
			res.CreatedUsers++
		}

		if !opts.DryRun {
			r := &db.Repo{
				ID: rid, Owner: ownerID, Name: row.Name,
				Head: row.Head, CTime: row.CTime, MTime: row.CTime,
				Size: row.Size, Files: row.Files, Encrypted: row.Encrypted,
			}
			if err := dest.CreateRepo(r); err != nil {
				res.Skipped++
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s: insert: %v", rid, err))
				continue
			}
		}
		res.Repos++
		rows = append(rows, RepoRow{ID: rid, Name: row.Name, Owner: row.OwnerEmail,
			Head: row.Head, Size: row.Size, Files: row.Files})
	}

	if !opts.NoLinks && opts.SeahubDB != nil {
		ls, err := ImportLinks(ctx, opts.SeahubDB, dest)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("share links: %v", err))
		} else {
			res.Links = ls.Imported
			res.Warnings = append(res.Warnings, ls.Warnings...)
		}
	}

	if !opts.NoStars && opts.SeahubDB != nil {
		ss, err := ImportStars(ctx, opts.SeahubDB, dest)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("starred items: %v", err))
		} else {
			res.Stars = ss.Imported
			res.Warnings = append(res.Warnings, ss.Warnings...)
		}
	}

	if !opts.NoSharing {
		sh, err := ImportSharing(ctx, src, opts.SeahubDB, dest, opts)
		if err != nil {
			return res, rows, fmt.Errorf("import sharing: %w", err)
		}
		res.UserShares = sh.UserShares
		res.GroupShares = sh.GroupShares
		res.Groups = sh.Groups
		res.Members = sh.Members
		res.Warnings = append(res.Warnings, sh.Warnings...)
	}
	return res, rows, nil
}

type sourceRepo struct {
	Name       string
	OwnerEmail string
	Head       string
	CTime      int64
	Size       int64
	Files      int64
	Encrypted  bool
}

func sourceRepoIDs(ctx context.Context, src *sql.DB) ([]string, error) {
	rows, err := src.QueryContext(ctx, `SELECT repo_id FROM Repo`)
	if err != nil {
		return nil, fmt.Errorf("read Repo: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, strings.TrimSpace(id))
	}
	return ids, rows.Err()
}

func readRepo(ctx context.Context, src *sql.DB, repoID string) (*sourceRepo, error) {
	r := &sourceRepo{}

	// owner
	var owner sql.NullString
	err := src.QueryRowContext(ctx,
		`SELECT owner_id FROM RepoOwner WHERE repo_id = ?`, repoID).Scan(&owner)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("read RepoOwner: %w", err)
	}
	r.OwnerEmail = strings.TrimSpace(owner.String)

	// name / update time / encryption flag
	var nameUpd sql.NullString
	var updTime sql.NullInt64
	var enc sql.NullInt64
	err = src.QueryRowContext(ctx,
		`SELECT name, update_time, is_encrypted FROM RepoInfo WHERE repo_id = ?`, repoID).
		Scan(&nameUpd, &updTime, &enc)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("read RepoInfo: %w", err)
	}
	r.Name = nameUpd.String
	r.CTime = updTime.Int64
	r.Encrypted = enc.Int64 != 0
	if r.Name == "" {
		r.Name = repoID[:8]
	}

	// head: Branch('master') is the source of truth, RepoHead only names the branch
	var head sql.NullString
	err = src.QueryRowContext(ctx,
		`SELECT commit_id FROM Branch WHERE repo_id = ? AND name = 'master'`, repoID).Scan(&head)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("read Branch: %w", err)
	}
	if !head.Valid || head.String == "" {
		var branch sql.NullString
		if e := src.QueryRowContext(ctx, `SELECT branch_name FROM RepoHead WHERE repo_id = ?`, repoID).Scan(&branch); e == nil && branch.Valid {
			_ = src.QueryRowContext(ctx,
				`SELECT commit_id FROM Branch WHERE repo_id = ? AND name = ?`, repoID, branch.String).Scan(&head)
		}
	}
	if !head.Valid || head.String == "" {
		return nil, fmt.Errorf("library has no master branch")
	}
	r.Head = strings.TrimSpace(head.String)

	var size sql.NullInt64
	if e := src.QueryRowContext(ctx, `SELECT size FROM RepoSize WHERE repo_id = ?`, repoID).Scan(&size); e == nil {
		r.Size = size.Int64
	}
	var files sql.NullInt64
	if e := src.QueryRowContext(ctx, `SELECT file_count FROM RepoFileCount WHERE repo_id = ?`, repoID).Scan(&files); e == nil {
		r.Files = files.Int64
	}
	return r, nil
}

// ensureOwner resolves the official owner (usually an email) to an account in
// our database, creating one when needed.
func ensureOwner(ctx context.Context, dest *db.Store, who string, opts Options) (string, bool, error) {
	who = strings.TrimSpace(who)
	if who == "" {
		return "", false, fmt.Errorf("no owner recorded")
	}
	if u, err := dest.UserByEmail(who); err == nil {
		return u.ID, false, nil
	}
	if u, err := dest.UserByID(who); err == nil {
		return u.ID, false, nil
	}
	if auth.ValidateEmail(who) != nil {
		return "", false, fmt.Errorf("owner %q is not usable as an account", who)
	}
	if opts.DryRun {
		return "", true, nil
	}
	uid, err := auth.NewOID()
	if err != nil {
		return "", false, err
	}
	hash, err := passwordHash(opts.TempPassword)
	if err != nil {
		return "", false, err
	}
	u := &db.User{ID: uid, Email: who, Name: nameFromEmail(who), Passwd: hash, CTime: 0}
	if err := dest.CreateUser(u); err != nil {
		return "", false, err
	}
	return uid, true, nil
}

func importUsers(ctx context.Context, ccnet *sql.DB, dest *db.Store, opts Options) (int, []string, error) {
	cols, err := tableColumns(ctx, ccnet, "EmailUser")
	if err != nil {
		return 0, nil, err
	}
	pwdCol := "password"
	if !cols["password"] && cols["passwd"] {
		pwdCol = "passwd"
	}
	q := fmt.Sprintf(`SELECT id, %s, is_staff FROM EmailUser`, pwdCol)
	rows, err := ccnet.QueryContext(ctx, q)
	if err != nil {
		return 0, nil, fmt.Errorf("read EmailUser: %w", err)
	}
	defer rows.Close()

	var created int
	var warnings []string
	for rows.Next() {
		var id, pwd string
		var staff sql.NullInt64
		if err := rows.Scan(&id, &pwd, &staff); err != nil {
			return created, warnings, err
		}
		email := strings.TrimSpace(id)
		if email == "" || auth.ValidateEmail(email) != nil {
			continue
		}
		if _, err := dest.UserByEmail(email); err == nil {
			continue
		}
		if opts.DryRun {
			created++
			continue
		}
		uid, err := auth.NewOID()
		if err != nil {
			return created, warnings, err
		}
		hash := strings.TrimSpace(pwd)
		if opts.TempPassword != "" {
			hash, err = passwordHash(opts.TempPassword)
			if err != nil {
				return created, warnings, err
			}
		} else if !auth.OfficialHashUsable(hash) {
			// keep the official value (usually "!") rather than inventing a
			// hash: an unusable marker is honest, a fake one is a lie
			hash = "!"
			warnings = append(warnings, fmt.Sprintf("%s: stored password is not a recognised hash; account needs a reset", email))
		}
		u := &db.User{ID: uid, Email: email, Name: nameFromEmail(email),
			Passwd: hash, IsAdmin: staff.Int64 != 0}
		if err := dest.CreateUser(u); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", email, err))
			continue
		}
		created++
	}
	if opts.TempPassword == "" && created > 0 {
		warnings = append(warnings, fmt.Sprintf("%d accounts keep their own password hashes (legacy ones are upgraded to bcrypt on first login)", created))
	}
	return created, warnings, rows.Err()
}

func tableColumns(ctx context.Context, d *sql.DB, table string) (map[string]bool, error) {
	rows, err := d.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		// MySQL-style fallback for a ccnet DB served from MySQL
		rows, err = d.QueryContext(ctx, `SHOW COLUMNS FROM `+table)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return out, rows.Err()
}

// passwordHash prepares the password for accounts that have none of their own
// (library owners created during import, share targets). Without --temp-password
// the account gets the official unusable marker instead of a guessable hash.
func passwordHash(temp string) (string, error) {
	if temp == "" {
		return "!", nil
	}
	return auth.HashPassword(temp)
}

func nameFromEmail(email string) string {
	if i := strings.Index(email, "@"); i > 0 {
		return email[:i]
	}
	return email
}

// VerifyHead walks a library's head and reports what the object store is
// missing plus the totals it actually sees, so an import can be checked against
// the source's RepoSize/RepoFileCount.
func VerifyHead(st store.Store, repoID, head string) (core.TreeStats, []string, error) {
	var stats core.TreeStats
	var problems []string

	data, err := st.Get(store.Commits, repoID, head)
	if err != nil {
		return stats, nil, fmt.Errorf("head commit %s: %w", head, err)
	}
	c, err := core.ParseCommit(data)
	if err != nil {
		return stats, nil, fmt.Errorf("parse commit %s: %w", head, err)
	}
	tr := &core.Tree{St: st, RepoID: repoID}
	stats, err = tr.Stats(c.RootID)
	if err != nil {
		return stats, nil, fmt.Errorf("walk tree: %w", err)
	}
	missing, err := missingBlocks(st, repoID, tr, c.RootID)
	if err != nil {
		return stats, nil, err
	}
	problems = append(problems, missing...)
	return stats, problems, nil
}

func missingBlocks(st store.Store, repoID string, tr *core.Tree, rootID string) ([]string, error) {
	var missing []string
	var walk func(dirID string) error
	walk = func(dirID string) error {
		d, err := core.LoadDir(st, repoID, dirID)
		if err != nil {
			return err
		}
		for _, e := range d.Entries {
			if e.IsDir() {
				if err := walk(e.ID); err != nil {
					return err
				}
				continue
			}
			f, err := core.LoadFile(st, repoID, e.ID)
			if err != nil {
				return err
			}
			for _, bid := range f.BlockIDs {
				ok, err := st.Has(store.Blocks, repoID, bid)
				if err != nil {
					return err
				}
				if !ok {
					missing = append(missing, fmt.Sprintf("%s/%s block %s", dirID, e.Name, bid))
				}
			}
		}
		return nil
	}
	if err := walk(rootID); err != nil {
		return nil, err
	}
	return missing, nil
}
