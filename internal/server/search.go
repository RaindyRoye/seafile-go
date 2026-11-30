package server

// Global search across every library the caller can see. This is deliberately
// a browser/desktop convenience layer: the official clients keep using their
// own search APIs, and this endpoint never widens the caller's permissions.

import (
	"net/http"
	"sort"
	"strings"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

const (
	searchMaxResults = 100
	searchMaxNodes   = 20000
)

type searchHit struct {
	RepoID     string `json:"repo_id"`
	RepoName   string `json:"repo_name"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	IsDir      bool   `json:"is_dir"`
	Size       int64  `json:"size"`
	MTime      int64  `json:"mtime"`
	Permission string `json:"permission"`
	Rank       int    `json:"-"`
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, u *db.User) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		fail(w, http.StatusBadRequest, "q is required")
		return
	}
	needle := strings.ToLower(q)
	var repos []*db.Repo
	var err error
	if u.IsAdmin {
		repos, err = s.Meta.ListAllRepos(u.ID)
	} else {
		repos, err = s.Meta.ListVisibleRepos(u.ID)
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not list libraries")
		return
	}

	hits := make([]searchHit, 0, searchMaxResults)
	nodes := 0
	for _, repo := range repos {
		if repo == nil || repo.Encrypted || repo.Head == "" {
			// Encrypted trees cannot be walked server-side; the desktop client
			// still searches them locally with the user's key.
			continue
		}
		root, err := s.rootID(repo.ID, repo.Head)
		if err != nil {
			continue
		}
		type queuedDir struct {
			id    string
			parts []string
		}
		queue := []queuedDir{{id: root}}
		for len(queue) > 0 {
			if err := r.Context().Err(); err != nil {
				return
			}
			cur := queue[0]
			queue = queue[1:]
			d, err := core.LoadDir(s.Obj, repo.ID, cur.id)
			if err != nil {
				continue
			}
			for _, e := range d.Entries {
				nodes++
				if nodes > searchMaxNodes {
					break
				}
				parts := append(append([]string(nil), cur.parts...), e.Name)
				full := "/" + strings.Join(parts, "/")
				if e.IsDir() {
					queue = append(queue, queuedDir{id: e.ID, parts: parts})
				}
				rank, ok := searchRank(needle, strings.ToLower(e.Name), strings.ToLower(full))
				if !ok {
					continue
				}
				hits = append(hits, searchHit{
					RepoID: repo.ID, RepoName: repo.Name, Path: full, Name: e.Name,
					IsDir: e.IsDir(), Size: e.Size, MTime: e.Mtime,
					Permission: repo.Perm, Rank: rank,
				})
				if len(hits) >= searchMaxResults {
					break
				}
			}
			if len(hits) >= searchMaxResults || nodes > searchMaxNodes {
				break
			}
		}
		if len(hits) >= searchMaxResults || nodes > searchMaxNodes {
			break
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Rank != hits[j].Rank {
			return hits[i].Rank < hits[j].Rank
		}
		if len(hits[i].Path) != len(hits[j].Path) {
			return len(hits[i].Path) < len(hits[j].Path)
		}
		if hits[i].RepoName != hits[j].RepoName {
			return hits[i].RepoName < hits[j].RepoName
		}
		return hits[i].Path < hits[j].Path
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"query":     q,
		"results":   hits,
		"truncated": len(hits) >= searchMaxResults || nodes > searchMaxNodes,
		"count":     len(hits),
	})
}

// searchRank prefers an exact filename, then a filename prefix, then a
// substring, and finally a path-only match.
func searchRank(needle, name, full string) (int, bool) {
	switch {
	case name == needle:
		return 0, true
	case strings.HasPrefix(name, needle):
		return 1, true
	case strings.Contains(name, needle):
		return 2, true
	case strings.Contains(full, needle):
		return 3, true
	default:
		return 0, false
	}
}
