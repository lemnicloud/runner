package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// state is what the runner remembers across restarts about the cells it runs, keyed by cell ID.
type state struct {
	Cells map[string]*localCell `json:"cells"`
	// Datasets of stopped jails still waiting to be destroyed.
	Garbage []string `json:"garbage"`
	// Scratch tmpfs mounts still busy after their jail was removed.
	Scratch []string `json:"scratch,omitempty"`
	// Builds in progress, by release: the address index each one holds.
	Builds map[string]int `json:"builds"`
}

type localCell struct {
	probing    bool
	Index      int       `json:"index"`      // picks the cell's /31 and its epair name
	Generation int       `json:"generation"` // bumped on every start of the cell's jail
	Service    string    `json:"service"`
	StartedAt  time.Time `json:"started_at"`
	// Stopping is a cell whose jail is being removed. It keeps its index until the removal
	// is done, and is never started or checked meanwhile. A restart finds it and stops it again.
	Stopping bool `json:"stopping,omitempty"`
}

func loadState(path string) (*state, error) {
	s := &state{Cells: map[string]*localCell{}, Builds: map[string]int{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, err
	}
	if s.Cells == nil {
		s.Cells = map[string]*localCell{}
	}
	if s.Builds == nil {
		s.Builds = map[string]int{}
	}
	return s, nil
}

func (s *state) save(path string) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Each cell gets a /31 out of the runner's /24: index n uses .2n (host) and .2n+1 (jail).
const maxJailIndex = 126

func (s *state) freeIndex() (int, bool) {
	used := map[int]bool{}
	for _, li := range s.Cells {
		used[li.Index] = true
	}
	for _, index := range s.Builds {
		used[index] = true
	}
	for n := 1; n <= maxJailIndex; n++ {
		if !used[n] {
			return n, true
		}
	}
	return 0, false
}
