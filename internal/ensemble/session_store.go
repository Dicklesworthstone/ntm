package ensemble

import (
	"errors"
	"fmt"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// EffectiveBudget returns the settings persisted when this session was spawned.
// Only legacy sessions without a snapshot use the caller's fallback; zero values
// in a saved snapshot are intentional and must survive later configuration changes.
func (s *EnsembleSession) EffectiveBudget(fallback BudgetConfig) BudgetConfig {
	if s != nil && s.Budget != nil {
		return *s.Budget
	}
	return fallback
}

// EffectiveSynthesis returns the saved settings, including explicit zero and false
// values. SynthesisStrategy remains authoritative when an operator chooses a new
// strategy for an existing session. Legacy sessions use the supplied fallback.
func (s *EnsembleSession) EffectiveSynthesis(fallback SynthesisConfig) SynthesisConfig {
	if s == nil {
		return fallback
	}
	if s.Synthesis != nil {
		fallback = *s.Synthesis
	}
	if s.SynthesisStrategy != "" {
		fallback.Strategy = s.SynthesisStrategy
	}
	return fallback
}

// BindStopToSession ties a stop of the ensemble persisted under sessionName to
// observed, the physical tmux session that name resolved to when the stop
// looked. The durable state is keyed by the name, which a different session
// can take over, so the first stop records observed in that state before it
// acts; a stop that is then refused or fails leaves the binding behind. A later
// stop that observes a different session under the name (renamed away and
// replaced, or a restarted server reusing the name and IDs) is refused with
// tmux.ErrSessionIdentityChanged and must not touch it: that session is not
// the one this ensemble ran in. The binding is saved with the rest of the
// state, so a new spawn under the name starts unbound.
func BindStopToSession(sessionName string, state *EnsembleSession, observed tmux.SessionLifetime) error {
	if state == nil {
		return errors.New("ensemble state is nil")
	}
	if bound := state.StopBinding; bound != nil {
		if *bound == observed {
			return nil
		}
		return fmt.Errorf("ensemble %q was bound by an earlier stop to tmux session %s (server pid %d), but the name now resolves to session %s (server pid %d); that session is not the one this ensemble ran in: %w",
			sessionName, bound.ID, bound.ServerPID, observed.ID, observed.ServerPID, tmux.ErrSessionIdentityChanged)
	}
	binding := observed
	state.StopBinding = &binding
	if err := SaveSession(sessionName, state); err != nil {
		state.StopBinding = nil
		return fmt.Errorf("record the session this stop acts on: %w", err)
	}
	return nil
}

// LoadSession loads an ensemble session state from SQLite.
func LoadSession(sessionName string) (*EnsembleSession, error) {
	if sessionName == "" {
		return nil, errors.New("session name is required")
	}

	store, err := defaultSQLiteStore()
	if err != nil {
		return nil, err
	}

	return store.Load(sessionName)
}

// ListSessions returns all persisted ensemble sessions from SQLite, newest first.
func ListSessions() ([]EnsembleSession, error) {
	store, err := defaultSQLiteStore()
	if err != nil {
		return nil, err
	}
	return store.List()
}

// SaveSession persists an ensemble session state to SQLite.
func SaveSession(sessionName string, state *EnsembleSession) error {
	if state == nil {
		return errors.New("ensemble state is nil")
	}
	if sessionName == "" {
		sessionName = state.SessionName
	}
	if sessionName == "" {
		return errors.New("session name is required")
	}

	if state.SessionName == "" {
		state.SessionName = sessionName
	}
	if state.CreatedAt.IsZero() {
		state.CreatedAt = time.Now().UTC()
	}

	store, err := defaultSQLiteStore()
	if err != nil {
		return err
	}

	if err := store.Save(state); err != nil {
		return err
	}
	return nil
}
