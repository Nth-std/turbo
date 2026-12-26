// Package cache implements a URL-keyed on-disk store used by the turbo
// daemon to make repeated downloads instant.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Store is a content-addressed on-disk cache keyed by URL.
type Store struct {
	Dir string
	TTL time.Duration
}

// Entry describes one cached URL.
type Entry struct {
	URL     string    `json:"url"`
	Size    int64     `json:"size"`
	SavedAt time.Time `json:"saved_at"`
}

type entryMeta struct {
	URL     string    `json:"url"`
	ETag    string    `json:"etag,omitempty"`
	Size    int64     `json:"size"`
	SavedAt time.Time `json:"saved_at"`
}

// DefaultDir returns the OS cache location for turbo (<cache>/turbo).
func DefaultDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "turbo"), nil
}

func (s *Store) key(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *Store) dataPath(k string) string { return filepath.Join(s.Dir, k + ".data") }
func (s *Store) metaPath(k string) string { return filepath.Join(s.Dir, k + ".meta") }

// PathFor returns the data file path for a URL (valid after Adopt).
func (s *Store) PathFor(raw string) string { return s.dataPath(s.key(raw)) }

// Get returns the cached data path when a fresh entry exists.
func (s *Store) Get(raw string) (path string, size int64, ok bool) {
	k := s.key(raw)
	b, err := os.ReadFile(s.metaPath(k))
	if err != nil {
		return "", 0, false
	}
	var m entryMeta
	if json.Unmarshal(b, &m) != nil {
		return "", 0, false
	}
	if s.TTL > 0 && time.Since(m.SavedAt) > s.TTL {
		return "", 0, false
	}
	st, err := os.Stat(s.dataPath(k))
	if err != nil || st.Size() != m.Size {
		return "", 0, false
	}
	return s.dataPath(k), m.Size, true
}
// GetStale returns a cached path even when past TTL, together with its
// ETag, so callers can revalidate with If-None-Match.
func (s *Store) GetStale(raw string) (path string, etag string, ok bool) {
	k := s.key(raw)
	b, err := os.ReadFile(s.metaPath(k))
	if err != nil {
		return "", "", false
	}
	var m entryMeta
	if json.Unmarshal(b, &m) != nil {
		return "", "", false
	}
	st, err := os.Stat(s.dataPath(k))
	if err != nil || st.Size() != m.Size {
		return "", "", false
	}
	return s.dataPath(k), m.ETag, true
}

// Touch refreshes SavedAt after a successful revalidation.
func (s *Store) Touch(raw string) {
	k := s.key(raw)
	b, err := os.ReadFile(s.metaPath(k))
	if err != nil {
		return
	}
	var m entryMeta
	if json.Unmarshal(b, &m) != nil {
		return
	}
	m.SavedAt = time.Now()
	if nb, err := json.Marshal(m); err == nil {
		os.WriteFile(s.metaPath(k), nb, 0o644)
	}
}
func (s *Store) Adopt(raw, src, etag string) error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	k := s.key(raw)
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.Rename(src, s.dataPath(k)); err != nil {
		return err
	}
	m := entryMeta{URL: raw, ETag: etag, Size: st.Size(), SavedAt: time.Now()}
	b, _ := json.Marshal(m)
	return os.WriteFile(s.metaPath(k), b, 0o644)
}

// List returns all entries, newest first.
func (s *Store) List() ([]Entry, error) {
	files, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Entry
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".meta") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Dir, f.Name()))
		if err != nil {
			continue
		}
		var m entryMeta
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		out = append(out, Entry{URL: m.URL, Size: m.Size, SavedAt: m.SavedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SavedAt.After(out[j].SavedAt) })
	return out, nil
}

// Clear removes every entry in the store.
func (s *Store) Clear() error {
	if err := os.RemoveAll(s.Dir); err != nil {
		return err
	}
	return os.MkdirAll(s.Dir, 0o755)
}
