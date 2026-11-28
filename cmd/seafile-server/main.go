package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"seafile-go/internal/chunker"
	"seafile-go/internal/core"
	"seafile-go/internal/store"
)

func usage() {
	fmt.Fprintf(os.Stderr, `seafile-go — Seafile server rewritten in Go

usage: seafile-server <command> [flags]

commands:
  init     create a local object store
  chunk    show content-defined blocks of a file
  commit   build a directory tree + commit from a local folder
  export   materialise a commit into a folder
  fsck     verify reachability of a repository
  useradd  create an account
  serve    start the HTTP server (web UI + REST API)
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "chunk":
		err = cmdChunk(os.Args[2:])
	case "commit":
		err = cmdCommit(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "fsck":
		err = cmdFsck(os.Args[2:])
	case "useradd":
		err = cmdUserAdd(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	dir := fs.String("store", "", "store root directory")
	fs.Parse(args)
	st, err := store.NewLocal(*dir)
	if err != nil {
		return err
	}
	fmt.Printf("store ready: %s\n", st.Root())
	return nil
}

func cmdChunk(args []string) error {
	fs := flag.NewFlagSet("chunk", flag.ExitOnError)
	file := fs.String("file", "", "file to split")
	fs.Parse(args)
	if *file == "" {
		return fmt.Errorf("--file is required")
	}
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer f.Close()
	res, err := chunker.Split(f, nil)
	if err != nil {
		return err
	}
	fmt.Printf("size=%d blocks=%d fileid=%x\n", res.Size, res.Blocks, res.FileSum)
	for _, id := range res.BlockIDs {
		fmt.Println(id)
	}
	return nil
}

func openStore(dir string) (*store.Local, error) {
	if dir == "" {
		return nil, fmt.Errorf("--store is required")
	}
	return store.NewLocal(dir)
}

func cmdCommit(args []string) error {
	fs := flag.NewFlagSet("commit", flag.ExitOnError)
	dir := fs.String("store", "", "store root")
	repoID := fs.String("repo-id", "", "repository id (36-char uuid)")
	src := fs.String("dir", "", "local folder to commit")
	creator := fs.String("creator", "", "creator id (40-hex)")
	creatorName := fs.String("creator-name", "", "creator display name")
	desc := fs.String("desc", "", "commit description")
	repoName := fs.String("repo-name", "", "repository name")
	repoDesc := fs.String("repo-desc", "", "repository description")
	parent := fs.String("parent", "", "parent commit id")
	fs.Parse(args)
	if *src == "" || *repoID == "" || *creator == "" {
		return fmt.Errorf("--store, --repo-id, --dir and --creator are required")
	}
	st, err := openStore(*dir)
	if err != nil {
		return err
	}
	// Bulk import: skip per-object fsync, flush once before writing the commit.
	if os.Getenv("SEAFILE_NO_BATCH") == "" {
		st.SetRelaxed(true)
	}
	rootID, err := core.WriteTreeFromDisk(st, *repoID, *src, *creatorName)
	if err != nil {
		return err
	}
	if err := st.Sync(); err != nil {
		return err
	}
	c := core.NewCommit(rootID, *repoID, *creator, *creatorName, *desc, core.NowUnix(), *parent, *repoName, *repoDesc)
	if err := core.SaveCommit(st, c); err != nil {
		return err
	}
	fmt.Printf("root_id   %s\ncommit_id %s\n", c.RootID, c.CommitID)
	rep, err := core.Fsck(st, *repoID, c.CommitID)
	if err == nil {
		fmt.Printf("objects   commits=%d dirs=%d files=%d blocks=%d bytes=%d\n",
			rep.Commits, rep.Dirs, rep.Files, rep.Blocks, rep.Bytes)
	}
	return nil
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	dir := fs.String("store", "", "store root")
	repoID := fs.String("repo-id", "", "repository id")
	commit := fs.String("commit", "", "commit id")
	dest := fs.String("dest", "", "destination folder")
	fs.Parse(args)
	if *dir == "" || *repoID == "" || *commit == "" || *dest == "" {
		return fmt.Errorf("--store, --repo-id, --commit and --dest are required")
	}
	st, err := openStore(*dir)
	if err != nil {
		return err
	}
	if err := core.Export(st, *repoID, *commit, *dest); err != nil {
		return err
	}
	fmt.Printf("exported %s -> %s\n", *commit, *dest)
	return nil
}

func cmdFsck(args []string) error {
	fs := flag.NewFlagSet("fsck", flag.ExitOnError)
	dir := fs.String("store", "", "store root")
	repoID := fs.String("repo-id", "", "repository id")
	commit := fs.String("commit", "", "head commit id")
	fs.Parse(args)
	if *dir == "" || *repoID == "" || *commit == "" {
		return fmt.Errorf("--store, --repo-id and --commit are required")
	}
	st, err := openStore(*dir)
	if err != nil {
		return err
	}
	rep, err := core.Fsck(st, *repoID, *commit)
	if err != nil {
		return err
	}
	fmt.Printf("commits=%d dirs=%d files=%d blocks=%d bytes=%d\n",
		rep.Commits, rep.Dirs, rep.Files, rep.Blocks, rep.Bytes)
	if len(rep.Missing) > 0 {
		fmt.Printf("missing objects: %d\n", len(rep.Missing))
		for _, m := range rep.Missing {
			fmt.Println("  MISSING", m)
		}
	}
	if len(rep.Orphans) > 0 {
		fmt.Printf("orphan objects: %d\n", len(rep.Orphans))
		for _, o := range rep.Orphans {
			fmt.Println("  ORPHAN", o)
		}
	}
	if len(rep.Missing) > 0 {
		return fmt.Errorf("repository has missing objects")
	}
	return nil
}
