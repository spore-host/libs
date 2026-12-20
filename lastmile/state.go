package lastmile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spore-host/libs/lifecycle"
)

// stateVersion is the version of the state file format.
const stateVersion = 1

// maxStateSize caps how much of the state file is read. A file larger than
// this is not one Run wrote, and is reset.
const maxStateSize = 1 << 20

// state is the content of the state file.
type state struct {
	Version int `json:"version"`
	// Runs is keyed by stateKey(tool, account, scope).
	Runs map[string]scopeState `json:"runs"`
}

// scopeState is the rate-limit record of one tool, account and scope.
type scopeState struct {
	// LastRun is when a run last checked the scope to the end. Zero if never.
	LastRun time.Time `json:"last_run,omitzero"`
	// LastAttempt is when a run last started on the scope.
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	// Incomplete says why the last attempt did not finish; empty if it did.
	Incomplete string `json:"incomplete,omitempty"`
}

// stateKey is the key of a scope's record in state.Runs.
func stateKey(tool, account, scope string) string {
	return tool + "/" + account + "/" + scope
}

// DefaultStatePath is ~/.spore-host/lifecycle.json.
func DefaultStatePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("lastmile: home directory: %w", err)
	}
	return filepath.Join(home, ".spore-host", "lifecycle.json"), nil
}

// loadState reads the state file at path. A missing file is an empty state
// and no error. A file that cannot be read or parsed, or has another
// version, is also returned as an empty state, with an error saying why it
// was reset.
func loadState(path string) (*state, error) {
	empty := &state{Version: stateVersion, Runs: map[string]scopeState{}}
	f, err := os.Open(path) // #nosec G304 -- the caller's own state file
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("lastmile: state file %s unreadable, reset: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxStateSize+1))
	if err != nil {
		return empty, fmt.Errorf("lastmile: state file %s unreadable, reset: %w", path, err)
	}
	if len(b) > maxStateSize {
		return empty, fmt.Errorf("lastmile: state file %s is over %d bytes, reset", path, maxStateSize)
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return empty, fmt.Errorf("lastmile: state file %s is corrupt, reset: %w", path, err)
	}
	if s.Version != stateVersion {
		return empty, fmt.Errorf("lastmile: state file %s has version %d, this build reads %d; reset", path, s.Version, stateVersion)
	}
	if s.Runs == nil {
		s.Runs = map[string]scopeState{}
	}
	return &s, nil
}

// saveState writes s to path atomically: to a temporary file in the same
// directory, synced and renamed over path, so a reader sees the old file or
// the new one and never a partial write. The file is mode 0600; its directory
// is created 0700 if missing.
func saveState(path string, s *state) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("lastmile: state directory %s: %w", dir, err)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("lastmile: encode state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".lifecycle-*.json.tmp")
	if err != nil {
		return fmt.Errorf("lastmile: state file: %w", err)
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("lastmile: state file: %w", err)
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("lastmile: write state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("lastmile: sync state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("lastmile: close state file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("lastmile: replace state file %s: %w", path, err)
	}
	return nil
}

// due reports whether a scope last run at last is due again at now.
func due(last, now time.Time, minInterval time.Duration) bool {
	return last.IsZero() || last.After(now) || now.Sub(last) >= minInterval
}

// backoff reports whether a run for tool in account backs off, and why: a run
// the budget cut off (a scope of theirs marked incomplete) whose attempt was
// less than retryAfter ago. An attempt in the future (a clock change) does
// not count. Without it a scope the budget cuts off would be due again on the
// very next invocation, so an account whose check never fits the budget
// would hold every command for the whole budget; with it, one command an
// hour at most.
func (s *state) backoff(tool, account string, now time.Time, retryAfter time.Duration) (string, bool) {
	prefix := stateKey(tool, account, "")
	var latest time.Time
	var scope string
	for key, rec := range s.Runs {
		if !strings.HasPrefix(key, prefix) || rec.Incomplete == "" || rec.LastAttempt.After(now) || now.Sub(rec.LastAttempt) >= retryAfter {
			continue
		}
		if rec.LastAttempt.After(latest) || (rec.LastAttempt.Equal(latest) && strings.TrimPrefix(key, prefix) < scope) {
			latest, scope = rec.LastAttempt, strings.TrimPrefix(key, prefix)
		}
	}
	if latest.IsZero() {
		return "", false
	}
	return fmt.Sprintf("backing off: the run at %s stopped at %s (%s); next try at %s",
		latest.Format(time.RFC3339), scope, s.Runs[prefix+scope].Incomplete, latest.Add(retryAfter).Format(time.RFC3339)), true
}

// dueScopes returns which of scopes are due at now, and when the first of
// the others falls due.
func (s *state) dueScopes(tool, account string, scopes []string, now time.Time, minInterval time.Duration) (dueOnes []string, next time.Time) {
	for _, sc := range scopes {
		last := s.Runs[stateKey(tool, account, sc)].LastRun
		if due(last, now, minInterval) {
			dueOnes = append(dueOnes, sc)
		} else if n := last.Add(minInterval); next.IsZero() || n.Before(next) {
			next = n
		}
	}
	return dueOnes, next
}

// Due reports whether Run, given o, has anything to check now, from the state
// file alone: it makes no AWS call, so a tool can call it before it builds
// Regions or a lifecycle Client, and skip both when the last mile is not due.
// why says why not.
//
// It is false when o.Mode is ModeOff, when Tool or Account is missing (Run
// would skip too), while Run backs off after a run its budget cut off
// (Options.RetryAfter), and when no scope is due (Options.MinInterval).
// Which scopes: with Regions, o's scopes exactly as Run takes them (the
// global scope only with o.Lifecycle's ControlRegion); without, the global
// scope alone, which every run checks last, so a run that checked it to the
// end within MinInterval finished every scope then (a region that falls due
// before it waits at most until then). A state file it cannot read is due:
// Run then makes the exact decision.
func Due(o Options) (bool, string) {
	if o.Mode == ModeOff {
		return false, "disabled (" + EnvVar + "=off)"
	}
	if missing := defaults(&o); len(missing) > 0 {
		return false, "not configured: " + strings.Join(missing, ", ") + " missing"
	}
	path := o.StatePath
	if path == "" {
		p, err := DefaultStatePath()
		if err != nil {
			return true, err.Error()
		}
		path = p
	}
	st, err := loadState(path)
	if err != nil {
		return true, err.Error()
	}
	now := time.Now().UTC()
	if o.Now != nil {
		now = o.Now().UTC()
	}
	if why, backingOff := st.backoff(string(o.Tool), o.Account, now, o.RetryAfter); backingOff {
		return false, why
	}
	scopes := []string{lifecycle.ScopeGlobal}
	if len(o.Regions) > 0 {
		scopes, _ = scopesOf(o)
	}
	dueOnes, next := st.dueScopes(string(o.Tool), o.Account, scopes, now, o.MinInterval)
	if len(dueOnes) > 0 {
		return true, ""
	}
	return false, fmt.Sprintf("rate-limited: checked within %s; next due %s", o.MinInterval, next.Format(time.RFC3339))
}
