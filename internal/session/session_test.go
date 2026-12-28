package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// memStore 是 Store 的内存测试替身，记录调用次数并支持注入加载/保存错误。
type memStore struct {
	mu        sync.Mutex
	state     StateFile
	loadErr   error
	saveErr   error
	loadCalls int
	saveCalls int
	saved     []StateFile
}

func (s *memStore) LoadState() (StateFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls++
	if s.loadErr != nil {
		return StateFile{}, s.loadErr
	}
	return s.state, nil
}

func (s *memStore) SaveState(state StateFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveCalls++
	if s.saveErr != nil {
		return s.saveErr
	}
	s.saved = append(s.saved, state)
	s.state = state
	s.loadErr = nil
	return nil
}

func (s *memStore) setLoadErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadErr = err
}

func (s *memStore) setSaveErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveErr = err
}

func (s *memStore) counts() (loads, saves int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadCalls, s.saveCalls
}

func (s *memStore) savedStates() []StateFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StateFile, len(s.saved))
	copy(out, s.saved)
	return out
}

func validState() StateFile {
	return StateFile{
		SchemaVersion: SchemaVersion,
		Session: Session{
			ID:            "s-existing",
			CreatedAtMs:   1766000000000,
			SchemaVersion: SchemaVersion,
		},
	}
}

func TestJSONFieldNames(t *testing.T) {
	sess := Session{
		ID:            "s-1",
		CreatedAtMs:   1766000000000,
		SchemaVersion: SchemaVersion,
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		t.Fatalf("marshal Session: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal Session: %v", err)
	}
	for _, key := range []string{"sessionId", "createdAtMs", "schemaVersion"} {
		if _, ok := got[key]; !ok {
			t.Errorf("Session JSON missing key %q: %s", key, raw)
		}
	}
	if _, legacy := got["workspaceRoot"]; legacy {
		t.Errorf("Session JSON must not contain workspaceRoot in schema v2: %s", raw)
	}
	if len(got) != 3 {
		t.Errorf("Session JSON has %d keys, want 3: %s", len(got), raw)
	}

	stateRaw, err := json.Marshal(StateFile{SchemaVersion: SchemaVersion, Session: sess})
	if err != nil {
		t.Fatalf("marshal StateFile: %v", err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(stateRaw, &state); err != nil {
		t.Fatalf("unmarshal StateFile: %v", err)
	}
	if _, ok := state["schemaVersion"]; !ok {
		t.Errorf("StateFile JSON missing key schemaVersion: %s", stateRaw)
	}
	if _, ok := state["session"]; !ok {
		t.Errorf("StateFile JSON missing key session: %s", stateRaw)
	}
}

func TestSchemaVersionAndSentinel(t *testing.T) {
	if SchemaVersion != 2 {
		t.Errorf("SchemaVersion = %d, want 2", SchemaVersion)
	}
	if ErrStateNotFound == nil {
		t.Fatal("ErrStateNotFound is nil")
	}
}

func TestLoadOrCreateFirstRun(t *testing.T) {
	store := &memStore{loadErr: ErrStateNotFound}
	m := NewManager(store)

	if sess, ok := m.Current(); ok || sess != (Session{}) {
		t.Fatalf("Current() before load = (%+v, %v), want (zero, false)", sess, ok)
	}

	before := time.Now().UnixMilli()
	sess, err := m.LoadOrCreate(context.Background())
	after := time.Now().UnixMilli()
	if err != nil {
		t.Fatalf("LoadOrCreate() error = %v", err)
	}
	if !regexp.MustCompile(`^s-[0-9a-f]{32}$`).MatchString(sess.ID) {
		t.Errorf("sessionId = %q, want s- plus 128-bit hex", sess.ID)
	}
	if sess.CreatedAtMs < before || sess.CreatedAtMs > after {
		t.Errorf("CreatedAtMs = %d, want within [%d, %d]", sess.CreatedAtMs, before, after)
	}
	if sess.SchemaVersion != SchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", sess.SchemaVersion, SchemaVersion)
	}

	loads, saves := store.counts()
	if loads != 1 || saves != 1 {
		t.Errorf("store calls = load:%d save:%d, want load:1 save:1", loads, saves)
	}
	saved := store.savedStates()
	if len(saved) != 1 {
		t.Fatalf("saved states = %d, want 1", len(saved))
	}
	if saved[0].SchemaVersion != SchemaVersion || saved[0].Session != sess {
		t.Errorf("saved StateFile = %+v, want schema %d and session %+v", saved[0], SchemaVersion, sess)
	}
	if cur, ok := m.Current(); !ok || cur != sess {
		t.Errorf("Current() = (%+v, %v), want (%+v, true)", cur, ok, sess)
	}
}

func TestLoadOrCreateTreatsWrappedErrStateNotFoundAsFirstRun(t *testing.T) {
	store := &memStore{loadErr: fmt.Errorf("state dir missing: %w", ErrStateNotFound)}
	m := NewManager(store)

	sess, err := m.LoadOrCreate(context.Background())
	if err != nil {
		t.Fatalf("LoadOrCreate() error = %v", err)
	}
	if sess.ID == "" || sess.CreatedAtMs <= 0 || sess.SchemaVersion != SchemaVersion {
		t.Errorf("session = %+v, want created v2 session", sess)
	}
	loads, saves := store.counts()
	if loads != 1 || saves != 1 {
		t.Errorf("store calls = load:%d save:%d, want load:1 save:1", loads, saves)
	}
}

func TestLoadOrCreateLoadsExistingStateWithoutSaving(t *testing.T) {
	state := validState()
	store := &memStore{state: state}
	m := NewManager(store)

	sess, err := m.LoadOrCreate(context.Background())
	if err != nil {
		t.Fatalf("LoadOrCreate() error = %v", err)
	}
	if sess != state.Session {
		t.Errorf("Session = %+v, want %+v", sess, state.Session)
	}
	loads, saves := store.counts()
	if loads != 1 || saves != 0 {
		t.Errorf("store calls = load:%d save:%d, want load:1 save:0", loads, saves)
	}
	if cur, ok := m.Current(); !ok || cur != state.Session {
		t.Errorf("Current() = (%+v, %v), want (%+v, true)", cur, ok, state.Session)
	}
}

func TestLoadOrCreateRejectsInvalidExistingState(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*StateFile)
	}{
		{"legacy_top_schema_1", func(s *StateFile) { s.SchemaVersion = 1; s.Session.SchemaVersion = 1 }},
		{"top_schema_3", func(s *StateFile) { s.SchemaVersion = 3; s.Session.SchemaVersion = 3 }},
		{"top_schema_zero", func(s *StateFile) { s.SchemaVersion = 0; s.Session.SchemaVersion = 0 }},
		{"top_schema_3_inner_2", func(s *StateFile) { s.SchemaVersion = 3 }},
		{"inner_schema_1", func(s *StateFile) { s.Session.SchemaVersion = 1 }},
		{"inner_schema_zero", func(s *StateFile) { s.Session.SchemaVersion = 0 }},
		{"inner_schema_3", func(s *StateFile) { s.Session.SchemaVersion = 3 }},
		{"empty_session_id", func(s *StateFile) { s.Session.ID = "" }},
		{"whitespace_session_id", func(s *StateFile) { s.Session.ID = "   " }},
		{"zero_created_at", func(s *StateFile) { s.Session.CreatedAtMs = 0 }},
		{"negative_created_at", func(s *StateFile) { s.Session.CreatedAtMs = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := validState()
			tc.mutate(&state)
			store := &memStore{state: state}
			m := NewManager(store)

			sess, err := m.LoadOrCreate(context.Background())
			if err == nil {
				t.Fatalf("LoadOrCreate() = (%+v, nil), want error", sess)
			}
			if sess != (Session{}) {
				t.Errorf("LoadOrCreate() session = %+v, want zero on error", sess)
			}
			loads, saves := store.counts()
			if loads != 1 {
				t.Errorf("LoadState calls = %d, want 1", loads)
			}
			if saves != 0 {
				t.Errorf("SaveState calls = %d, want 0 (must not overwrite invalid state)", saves)
			}
			if len(store.savedStates()) != 0 {
				t.Errorf("saved states = %d, want 0", len(store.savedStates()))
			}
			if _, ok := m.Current(); ok {
				t.Error("Current() reports loaded session after validation failure")
			}
		})
	}
}

func TestLoadOrCreatePropagatesStoreLoadErrorsWithoutSaving(t *testing.T) {
	sentinel := errors.New("corrupt state.json")
	store := &memStore{loadErr: sentinel}
	m := NewManager(store)

	sess, err := m.LoadOrCreate(context.Background())
	if err == nil {
		t.Fatalf("LoadOrCreate() = (%+v, nil), want error", sess)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("LoadOrCreate() error = %v, want errors.Is sentinel", err)
	}
	if sess != (Session{}) {
		t.Errorf("LoadOrCreate() session = %+v, want zero", sess)
	}
	loads, saves := store.counts()
	if loads != 1 || saves != 0 {
		t.Errorf("store calls = load:%d save:%d, want load:1 save:0", loads, saves)
	}
	if _, ok := m.Current(); ok {
		t.Error("Current() reports loaded session after load error")
	}
}

func TestLoadOrCreateSaveStateErrorNotCached(t *testing.T) {
	saveErr := errors.New("disk full")
	store := &memStore{loadErr: ErrStateNotFound, saveErr: saveErr}
	m := NewManager(store)

	sess, err := m.LoadOrCreate(context.Background())
	if err == nil {
		t.Fatalf("LoadOrCreate() = (%+v, nil), want error", sess)
	}
	if !errors.Is(err, saveErr) {
		t.Errorf("LoadOrCreate() error = %v, want errors.Is saveErr", err)
	}
	if sess != (Session{}) {
		t.Errorf("LoadOrCreate() session = %+v, want zero on save error", sess)
	}
	if _, ok := m.Current(); ok {
		t.Error("Current() reports loaded session after SaveState error")
	}
	loads, saves := store.counts()
	if loads != 1 || saves != 1 {
		t.Errorf("store calls = load:%d save:%d, want load:1 save:1", loads, saves)
	}
	if len(store.savedStates()) != 0 {
		t.Errorf("saved states = %d, want 0", len(store.savedStates()))
	}

	// 清除错误后重试应重新走首次创建并成功缓存。
	store.setSaveErr(nil)
	sess, err = m.LoadOrCreate(context.Background())
	if err != nil {
		t.Fatalf("LoadOrCreate() retry error = %v", err)
	}
	if sess.ID == "" || sess.SchemaVersion != SchemaVersion {
		t.Errorf("retry session = %+v", sess)
	}
	loads, saves = store.counts()
	if loads != 2 || saves != 2 {
		t.Errorf("store calls after retry = load:%d save:%d, want load:2 save:2", loads, saves)
	}
	if cur, ok := m.Current(); !ok || cur != sess {
		t.Errorf("Current() after retry = (%+v, %v), want (%+v, true)", cur, ok, sess)
	}
}

func TestLoadOrCreateRepeatedUsesCache(t *testing.T) {
	t.Run("existing", func(t *testing.T) {
		state := validState()
		store := &memStore{state: state}
		m := NewManager(store)

		first, err := m.LoadOrCreate(context.Background())
		if err != nil {
			t.Fatalf("first LoadOrCreate() error = %v", err)
		}
		store.setLoadErr(errors.New("should not be read again"))
		second, err := m.LoadOrCreate(context.Background())
		if err != nil {
			t.Fatalf("second LoadOrCreate() error = %v", err)
		}
		if first != second {
			t.Errorf("second session = %+v, want cached %+v", second, first)
		}
		loads, saves := store.counts()
		if loads != 1 || saves != 0 {
			t.Errorf("store calls = load:%d save:%d, want load:1 save:0", loads, saves)
		}
	})

	t.Run("created", func(t *testing.T) {
		store := &memStore{loadErr: ErrStateNotFound}
		m := NewManager(store)

		first, err := m.LoadOrCreate(context.Background())
		if err != nil {
			t.Fatalf("first LoadOrCreate() error = %v", err)
		}
		store.setLoadErr(errors.New("should not be read again"))
		second, err := m.LoadOrCreate(context.Background())
		if err != nil {
			t.Fatalf("second LoadOrCreate() error = %v", err)
		}
		if first != second {
			t.Errorf("second session = %+v, want cached %+v", second, first)
		}
		loads, saves := store.counts()
		if loads != 1 || saves != 1 {
			t.Errorf("store calls = load:%d save:%d, want load:1 save:1", loads, saves)
		}
	})
}

func TestLoadOrCreateRespectsContext(t *testing.T) {
	t.Run("canceled_before_first_load", func(t *testing.T) {
		store := &memStore{loadErr: ErrStateNotFound}
		m := NewManager(store)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		sess, err := m.LoadOrCreate(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("LoadOrCreate() error = %v, want context.Canceled", err)
		}
		if sess != (Session{}) {
			t.Errorf("LoadOrCreate() session = %+v, want zero", sess)
		}
		loads, saves := store.counts()
		if loads != 0 || saves != 0 {
			t.Errorf("store calls = load:%d save:%d, want 0/0", loads, saves)
		}
	})

	t.Run("canceled_after_loaded", func(t *testing.T) {
		state := validState()
		store := &memStore{state: state}
		m := NewManager(store)
		if _, err := m.LoadOrCreate(context.Background()); err != nil {
			t.Fatalf("initial LoadOrCreate() error = %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := m.LoadOrCreate(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("LoadOrCreate(canceled) error = %v, want context.Canceled", err)
		}
		if cur, ok := m.Current(); !ok || cur != state.Session {
			t.Errorf("Current() = (%+v, %v), want cached session preserved", cur, ok)
		}
		loads, saves := store.counts()
		if loads != 1 || saves != 0 {
			t.Errorf("store calls = load:%d save:%d, want load:1 save:0", loads, saves)
		}
	})

	t.Run("nil_context_is_tolerated", func(t *testing.T) {
		store := &memStore{state: validState()}
		m := NewManager(store)
		state := store.state
		if _, err := m.LoadOrCreate(nil); err != nil {
			t.Errorf("LoadOrCreate(nil) error = %v", err)
		}
		if cur, ok := m.Current(); !ok || cur != state.Session {
			t.Errorf("Current() = (%+v, %v), want state session", cur, ok)
		}
	})
}

func TestLoadOrCreateConcurrent(t *testing.T) {
	t.Run("existing_state_loaded_once", func(t *testing.T) {
		state := validState()
		store := &memStore{state: state}
		m := NewManager(store)

		const goroutines = 32
		var wg sync.WaitGroup
		results := make([]Session, goroutines)
		errs := make([]error, goroutines)
		start := make(chan struct{})
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i], errs[i] = m.LoadOrCreate(context.Background())
				if cur, ok := m.Current(); ok && cur != state.Session {
					errs[i] = fmt.Errorf("Current() = %+v, want %+v", cur, state.Session)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < goroutines; i++ {
			if errs[i] != nil {
				t.Errorf("goroutine %d error: %v", i, errs[i])
			}
			if results[i] != state.Session {
				t.Errorf("goroutine %d session = %+v, want %+v", i, results[i], state.Session)
			}
		}
		loads, saves := store.counts()
		if loads != 1 || saves != 0 {
			t.Errorf("store calls = load:%d save:%d, want load:1 save:0", loads, saves)
		}
	})

	t.Run("first_run_created_once", func(t *testing.T) {
		store := &memStore{loadErr: ErrStateNotFound}
		m := NewManager(store)

		const goroutines = 32
		var wg sync.WaitGroup
		results := make([]Session, goroutines)
		errs := make([]error, goroutines)
		start := make(chan struct{})
		for i := 0; i < goroutines; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				results[i], errs[i] = m.LoadOrCreate(context.Background())
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < goroutines; i++ {
			if errs[i] != nil {
				t.Errorf("goroutine %d error: %v", i, errs[i])
			}
			if results[i] != results[0] {
				t.Errorf("goroutine %d session = %+v, want identical %+v", i, results[i], results[0])
			}
		}
		if results[0].ID == "" || results[0].CreatedAtMs <= 0 || results[0].SchemaVersion != SchemaVersion {
			t.Errorf("created session = %+v", results[0])
		}
		loads, saves := store.counts()
		if loads != 1 || saves != 1 {
			t.Errorf("store calls = load:%d save:%d, want load:1 save:1", loads, saves)
		}
		if saved := store.savedStates(); len(saved) != 1 || saved[0].Session != results[0] {
			t.Errorf("saved states = %+v, want exactly created session %+v", saved, results[0])
		}
		if cur, ok := m.Current(); !ok || cur != results[0] {
			t.Errorf("Current() = (%+v, %v), want created session", cur, ok)
		}
	})

	t.Run("current_while_loading_is_safe", func(t *testing.T) {
		state := validState()
		store := &memStore{state: state}
		m := NewManager(store)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := 0; j < 200; j++ {
					if cur, ok := m.Current(); ok && cur != state.Session {
						t.Errorf("Current() = %+v, want %+v", cur, state.Session)
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := m.LoadOrCreate(context.Background()); err != nil {
				t.Errorf("LoadOrCreate() error = %v", err)
			}
		}()
		close(start)
		wg.Wait()
	})
}

func TestRandomSessionIDsAreUniqueAndUnguessableShape(t *testing.T) {
	const n = 64
	ids := make(map[string]struct{}, n)
	pattern := regexp.MustCompile(`^s-[0-9a-f]{32}$`)
	for i := 0; i < n; i++ {
		store := &memStore{loadErr: ErrStateNotFound}
		sess, err := NewManager(store).LoadOrCreate(context.Background())
		if err != nil {
			t.Fatalf("LoadOrCreate() #%d error = %v", i, err)
		}
		if !pattern.MatchString(sess.ID) {
			t.Errorf("session #%d ID = %q, want s- + 32 hex chars (128-bit random)", i, sess.ID)
		}
		if strings.TrimPrefix(sess.ID, "s-") == "" {
			t.Errorf("session #%d ID = %q, no random part", i, sess.ID)
		}
		if _, dup := ids[sess.ID]; dup {
			t.Fatalf("duplicate sessionId %q at iteration %d", sess.ID, i)
		}
		ids[sess.ID] = struct{}{}
	}
}

func TestNilManagerAndNilStore(t *testing.T) {
	var nilManager *Manager
	if sess, err := nilManager.LoadOrCreate(context.Background()); err == nil || sess != (Session{}) {
		t.Errorf("nil Manager.LoadOrCreate() = (%+v, %v), want error", sess, err)
	}
	if sess, ok := nilManager.Current(); ok || sess != (Session{}) {
		t.Errorf("nil Manager.Current() = (%+v, %v), want (zero, false)", sess, ok)
	}

	m := NewManager(nil)
	if sess, err := m.LoadOrCreate(context.Background()); err == nil || sess != (Session{}) {
		t.Errorf("nil store LoadOrCreate() = (%+v, %v), want error", sess, err)
	}
	if _, ok := m.Current(); ok {
		t.Error("nil store Current() reports loaded")
	}
}
