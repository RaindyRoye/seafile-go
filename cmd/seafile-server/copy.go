package main

// copy-objects moves the object store between a Seafile install and this
// server (in either direction) without touching bytes.
//
// Both layouts are <root>/<blocks|fs|commits>/<repo>/<id[:2]>/<id[2:]>, and ids
// are content hashes, so a file that already exists at the destination with the
// same size is the same object. That makes the copy idempotent: run it once to
// warm, again after freezing writes to pick up the delta, and as many times as
// needed after an interruption.

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type copyStats struct {
	files   atomic.Int64
	skipped atomic.Int64
	bytes   atomic.Int64
	failed  atomic.Int64
}

func cmdCopyObjects(args []string) error {
	fs := flag.NewFlagSet("copy-objects", flag.ExitOnError)
	from := fs.String("from", "", "source: a seafile-data directory (with storage/) or an objects directory")
	to := fs.String("to", "", "destination objects directory")
	kinds := fs.String("kinds", "blocks,fs,commits", "comma separated object classes")
	jobs := fs.Int("jobs", 4, "parallel repositories")
	dryRun := fs.Bool("dry-run", false, "report what would be copied, write nothing")
	fs.Parse(args)
	if *from == "" || *to == "" {
		return fmt.Errorf("--from and --to are required")
	}

	src := *from
	// accept three spellings: an official seafile-data (storage/ inside), this
	// server's data dir (objects/ inside), or the objects root itself
	if _, err := os.Stat(filepath.Join(src, "storage")); err == nil {
		src = filepath.Join(src, "storage")
	} else if _, err := os.Stat(filepath.Join(src, "objects")); err == nil {
		src = filepath.Join(src, "objects")
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("source %s: %w", src, err)
	}
	if err := os.MkdirAll(*to, 0o755); err != nil {
		return err
	}

	var st copyStats
	start := time.Now()
	stop := make(chan struct{})
	var reporter sync.WaitGroup
	reporter.Add(1)
	go func() {
		defer reporter.Done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				fmt.Fprintf(os.Stderr, "copied %d files (%s), skipped %d, failed %d, %.1fs\n",
					st.files.Load(), humanBytes(st.bytes.Load()), st.skipped.Load(), st.failed.Load(),
					time.Since(start).Seconds())
			}
		}
	}()

	var repos []string
	for _, kind := range strings.Split(*kinds, ",") {
		kind = strings.TrimSpace(kind)
		if kind == "" {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(src, kind))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			close(stop)
			reporter.Wait()
			return fmt.Errorf("read %s: %w", kind, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				repos = append(repos, filepath.Join(kind, e.Name()))
			}
		}
	}

	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < *jobs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rel := range work {
				if err := copyOneRepo(src, *to, rel, &st, *dryRun); err != nil {
					st.failed.Add(1)
					fmt.Fprintf(os.Stderr, "error: %v\n", err)
				}
			}
		}()
	}
	for _, rel := range repos {
		work <- rel
	}
	close(work)
	wg.Wait()

	close(stop)
	reporter.Wait()

	fmt.Printf("copied %d files (%s), skipped %d, failed %d in %.1fs\n",
		st.files.Load(), humanBytes(st.bytes.Load()), st.skipped.Load(), st.failed.Load(),
		time.Since(start).Seconds())
	if *dryRun {
		fmt.Println("dry run: nothing written")
	}
	if st.failed.Load() > 0 {
		return fmt.Errorf("%d objects failed", st.failed.Load())
	}
	return nil
}

// copyOneRepo mirrors one repository across, object by object.
func copyOneRepo(srcRoot, dstRoot, rel string, st *copyStats, dryRun bool) error {
	return filepath.WalkDir(filepath.Join(srcRoot, rel), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		// rel is <kind>/<repo>; keep the remaining two levels as they are
		sub, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, sub)

		info, err := d.Info()
		if err != nil {
			return err
		}
		if existing, err := os.Stat(dst); err == nil && existing.Size() == info.Size() {
			st.skipped.Add(1)
			return nil
		}
		if dryRun {
			st.files.Add(1)
			st.bytes.Add(info.Size())
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFile(path, dst, info.Size()); err != nil {
			return fmt.Errorf("%s: %w", sub, err)
		}
		st.files.Add(1)
		st.bytes.Add(info.Size())
		return nil
	})
}

func copyFile(src, dst string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// write to a temp name then rename: an interrupted copy must not leave a
	// short object behind, because the next run would skip it on id alone
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if n != size {
		os.Remove(tmp)
		return fmt.Errorf("short copy: %d of %d bytes", n, size)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
