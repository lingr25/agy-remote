package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ReleaseFile struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256,omitempty"`
	Size     int64  `json:"size,omitempty"`
}

type ReleaseManifest struct {
	LatestVersion string                 `json:"latest_version"`
	MinVersion    string                 `json:"min_version,omitempty"`
	Notes         string                 `json:"notes,omitempty"`
	Files         map[string]ReleaseFile `json:"files,omitempty"`
}

type releaseStore struct {
	dir     string
	mu      sync.Mutex
	mtime   time.Time
	checked time.Time
	cached  ReleaseManifest
}

func newReleaseStore(dir string) *releaseStore {
	return &releaseStore{dir: dir}
}

func (r *releaseStore) Manifest() ReleaseManifest {
	if r == nil || r.dir == "" {
		return ReleaseManifest{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.checked) < 2*time.Second {
		return r.cached
	}
	r.checked = time.Now()
	p := filepath.Join(r.dir, "manifest.json")
	fi, err := os.Stat(p)
	if err != nil {
		return r.cached
	}
	if !fi.ModTime().Equal(r.mtime) {
		raw, err := os.ReadFile(p)
		if err != nil {
			return r.cached
		}
		var m ReleaseManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return r.cached
		}
		r.cached = m
		r.mtime = fi.ModTime()
	}
	return r.cached
}

func (r *releaseStore) ResolveDownload(goos, goarch string) (absPath string, rf ReleaseFile, version string, ok bool) {
	m := r.Manifest()
	if len(m.Files) == 0 {
		return "", ReleaseFile{}, "", false
	}
	key := strings.ToLower(strings.TrimSpace(goos)) + "-" + strings.ToLower(strings.TrimSpace(goarch))
	entry, exists := m.Files[key]
	if !exists || strings.TrimSpace(entry.Filename) == "" {
		return "", ReleaseFile{}, "", false
	}
	base := filepath.Base(entry.Filename)
	if base == "." || base == "/" || base == ".." || base != entry.Filename {
		return "", ReleaseFile{}, "", false
	}
	full := filepath.Join(r.dir, base)
	fi, err := os.Stat(full)
	if err != nil || fi.IsDir() {
		return "", ReleaseFile{}, "", false
	}
	return full, entry, m.LatestVersion, true
}
