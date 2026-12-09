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
// can take over. Whenever NTM creates the ensemble's tmux session (spawn,
// resume, rerun) it binds the ensemble to that session; an ensemble saved
// before bindings were recorded at creation is bound by its first stop to
// the session that stop observed. A stop that observes any other session
// under the name (renamed away and replaced, or a restarted server reusing
// the name and IDs) is refused with tmux.ErrSessionIdentityChanged and must
// not touch it: that session is not the one this ensemble ran in.
//
// The check and the write are one conditional UPDATE in the state store, not
// a test of state.StopBinding: that copy may have been loaded before another
// stop or a new creation recorded a binding. state.StopBinding is refreshed
// to the stored binding.
func BindStopToSession(sessionName string, state *EnsembleSession, observed tmux.SessionLifetime) error {
	if state == nil {
		return errors.New("ensemble state is nil")
	}
	store, err := defaultSQLiteStore()
	if err != nil {
		return fmt.Errorf("record the session this stop acts on: %w", err)
	}
	bound, err := store.bindStop(sessionName, observed)
	if err != nil {
		return fmt.Errorf("record the session this stop acts on: %w", err)
	}
	if bound == nil {
		return errors.New("record the session this stop acts on: the state store kept no binding")
	}
	state.StopBinding = bound
	return checkBoundSession(sessionName, *bound, observed)
}

// checkBoundSession returns nil if observed, the session sessionName resolves
// to, is bound, the session the ensemble is bound to, and otherwise an error
// naming both that wraps tmux.ErrSessionIdentityChanged.
func checkBoundSession(sessionName string, bound, observed tmux.SessionLifetime) error {
	switch {
	case bound == observed:
		return nil
	case bound.ID == "":
		return fmt.Errorf("ensemble %q has no record of the tmux session NTM created for it (creating it failed or did not finish), so the session the name now resolves to (%s, server pid %d) is not one this ensemble ran in: %w",
			sessionName, observed.ID, observed.ServerPID, tmux.ErrSessionIdentityChanged)
	default:
		return fmt.Errorf("ensemble %q is bound to tmux session %s (server pid %d), which NTM created for it or an earlier stop observed, but the name now resolves to session %s (server pid %d); that session is not the one this ensemble ran in: %w",
			sessionName, bound.ID, bound.ServerPID, observed.ID, observed.ServerPID, tmux.ErrSessionIdentityChanged)
	}
}

// recordSessionCreationPending prepares the stops of the ensemble saved under
// sessionName for NTM's attempt to create the ensemble's tmux session.
//
// An ensemble that is already bound keeps its binding. A stop acts only on
// exactly that physical session, so it reaches neither a session this
// attempt creates before the attempt records it nor other work that holds
// the name; and when the attempt creates nothing (the name is already held,
// or tmux could not be asked), the ensemble's own session stays stoppable.
// Only an unbound ensemble, whose first stop would bind whatever holds the
// name, is bound to no session at all until the creation is recorded, so
// after a failed creation no stop acts on whatever holds the name.
//
// The write is the conditional UPDATE of BindStopToSession, so a binding
// recorded concurrently is never replaced, and nothing has to be restored
// after a failed attempt: concurrent attempts under the name cannot undo each
// other. Only recordCreatedSession replaces a binding.
func recordSessionCreationPending(sessionName string) error {
	store, err := defaultSQLiteStore()
	if err != nil {
		return err
	}
	// A lifetime with only a name fails every identity comparison and every
	// guarded tmux operation.
	_, err = store.bindStop(sessionName, tmux.SessionLifetime{Name: sessionName})
	return err
}

// recordCreatedSession binds the stops of the ensemble saved under
// sessionName to created, the tmux session NTM has just created for it,
// replacing any earlier binding: a session from an earlier spawn, resume or
// rerun under the same name is gone, and created is the only one the
// ensemble now runs in.
func recordCreatedSession(sessionName string, created tmux.SessionLifetime) error {
	store, err := defaultSQLiteStore()
	if err != nil {
		return err
	}
	return store.setStopBinding(sessionName, created)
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
