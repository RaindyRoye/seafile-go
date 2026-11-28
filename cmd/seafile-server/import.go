package main

// Two commands that make a migration from an existing Seafile install
// verifiable instead of hopeful:
//
//   import  reads the official metadata database and writes our own rows
//   verify  walks every library's head and checks the objects are all there
//
// The object store itself is never rewritten: both layouts are
// <root>/<blocks|fs|commits>/<repo>/<id[:2]>/<id[2:]>, so it is a plain copy.

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"seafile-go/internal/db"
	"seafile-go/internal/legacy"
	"seafile-go/internal/store"
)

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	from := fs.String("from", "", "official metadata DSN: mysql://user:pass@tcp(host:3306)/seafile_db or a sqlite file")
	to := fs.String("db", "", "target metadata: a sqlite path or mysql:// DSN")
	ccnetPath := fs.String("ccnet", "", "optional path to ccnet.db (accounts)")
	seahubDSN := fs.String("seahub", "", "optional seahub metadata DSN (group names + membership)")
	noShares := fs.Bool("no-shares", false, "skip importing user/group shares")
	noLinks := fs.Bool("no-links", false, "skip importing public share links")
	tempPw := fs.String("temp-password", "", "set this password on every imported account (otherwise they cannot log in)")
	skipEnc := fs.Bool("skip-encrypted", false, "leave encrypted libraries out (they sync fine otherwise; only blocks are encrypted)")
	dryRun := fs.Bool("dry-run", false, "report only, write nothing")
	fs.Parse(args)
	if *from == "" || *to == "" {
		return fmt.Errorf("--from and --db are required")
	}

	src, err := openMetaDSN(*from)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()

	dst, err := db.OpenDSN(*to)
	if err != nil {
		return fmt.Errorf("open target: %w", err)
	}
	defer dst.Close()

	var ccnet *sql.DB
	if *ccnetPath != "" {
		ccnet, err = sql.Open("sqlite", *ccnetPath+"?_pragma=busy_timeout(5000)")
		if err != nil {
			return fmt.Errorf("open ccnet: %w", err)
		}
		defer ccnet.Close()
	}

	var seahub *sql.DB
	if *seahubDSN != "" {
		seahub, err = openMetaDSN(*seahubDSN)
		if err != nil {
			return fmt.Errorf("open seahub: %w", err)
		}
		defer seahub.Close()
	}

	res, rows, err := legacy.Import(context.Background(), src, dst, ccnet, legacy.Options{
		SkipEncrypted: *skipEnc,
		TempPassword:  *tempPw,
		DryRun:        *dryRun,
		NoSharing:     *noShares,
		NoLinks:       *noLinks,
		SeahubDB:      seahub,
	})
	if err != nil {
		return err
	}
	fmt.Printf("imported %d libraries, skipped %d, created %d accounts\n", res.Repos, res.Skipped, res.CreatedUsers)
	fmt.Printf("shares: %d user, %d group (%d groups, %d members), %d links, %d starred\n",
		res.UserShares, res.GroupShares, res.Groups, res.Members, res.Links, res.Stars)
	if len(rows) > 0 {
		fmt.Printf("%-38s %-10s %-8s %s\n", "repo", "files", "size", "name")
		for _, r := range rows {
			fmt.Printf("%-38s %-10d %-8d %s\n", r.ID, r.Files, r.Size, r.Name)
		}
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	if *dryRun {
		fmt.Println("dry run: nothing written")
	}
	return nil
}

func openMetaDSN(dsn string) (*sql.DB, error) {
	if strings.HasPrefix(dsn, "mysql://") {
		d, err := sql.Open("mysql", strings.TrimPrefix(dsn, "mysql://"))
		if err != nil {
			return nil, err
		}
		if err := d.Ping(); err != nil {
			d.Close()
			return nil, err
		}
		return d, nil
	}
	d, err := sql.Open("sqlite", dsn+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if err := d.Ping(); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	dataDir := fs.String("data", "", "data directory (objects live in <data>/objects)")
	dbFlag := fs.String("db", "", "metadata DSN (default <data>/meta.db)")
	fs.Parse(args)
	if *dataDir == "" {
		return fmt.Errorf("--data is required")
	}

	st, err := openStore(filepath.Join(*dataDir, "objects"))
	if err != nil {
		return err
	}
	metaPath := *dbFlag
	if metaPath == "" {
		metaPath = filepath.Join(*dataDir, "meta.db")
	}
	meta, err := db.OpenDSN(metaPath)
	if err != nil {
		return err
	}
	defer meta.Close()

	repos, err := meta.ListRepos("", true)
	if err != nil {
		return err
	}

	var bad int
	for _, r := range repos {
		if r.Head == "" {
			fmt.Printf("FAIL %s %q: empty head\n", r.ID, r.Name)
			bad++
			continue
		}
		stats, problems, err := legacy.VerifyHead(st, r.ID, r.Head)
		if err != nil {
			fmt.Printf("FAIL %s %q: %v\n", r.ID, r.Name, err)
			bad++
			continue
		}
		if len(problems) > 0 {
			fmt.Printf("FAIL %s %q: %d missing blocks (first: %s)\n", r.ID, r.Name, len(problems), problems[0])
			bad++
			continue
		}
		if r.Size != stats.Bytes || r.Files != stats.Files {
			// the cached numbers in the source database disagree with the tree:
			// the tree wins, but say so instead of silently trusting either.
			fmt.Printf("MISMATCH %s %q: db %d files/%d B, tree %d files/%d B\n",
				r.ID, r.Name, r.Files, r.Size, stats.Files, stats.Bytes)
			bad++
			continue
		}
		_ = store.Blocks
		fmt.Printf("ok   %s %q %d files %d B\n", r.ID, r.Name, stats.Files, stats.Bytes)
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d libraries failed verification", bad, len(repos))
	}
	fmt.Printf("verified %d libraries\n", len(repos))
	return nil
}
