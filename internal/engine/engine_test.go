package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/luthorwa/walrus/internal/scenario"
	"github.com/luthorwa/walrus/internal/store"
)

// ---------------------------------------------------------------------------
// Моки: ручные структуры с полями-функциями, без моккинг-библиотек.
// ---------------------------------------------------------------------------

type mockExecutor struct {
	mu     sync.Mutex
	calls  []scenario.Step
	failOn int // индекс вызова (с нуля), на котором вернуть ошибку; -1 = никогда
	err    error
}

func newMockExecutor() *mockExecutor { return &mockExecutor{failOn: -1} }

func (m *mockExecutor) RunStep(ctx context.Context, step scenario.Step) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := len(m.calls)
	m.calls = append(m.calls, step)
	if m.failOn >= 0 && idx == m.failOn {
		if m.err != nil {
			return m.err
		}
		return errors.New("mock: шаг провален")
	}
	return nil
}

func (m *mockExecutor) snapshot() []scenario.Step {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]scenario.Step, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *mockExecutor) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

type mockTopo struct {
	mu    sync.Mutex
	calls int
	m     map[string]string
	err   error
}

func newMockTopo() *mockTopo {
	return &mockTopo{m: map[string]string{"primary": "walrus-pg1", "replica": "walrus-pg2"}}
}

func (t *mockTopo) Resolve(ctx context.Context, target string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	if t.err != nil {
		return "", t.err
	}
	if name, ok := t.m[target]; ok {
		return name, nil
	}
	return target, nil
}

func (t *mockTopo) callCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls
}

type checkerFunc func(ctx context.Context, d scenario.Detect, call int) (string, error)

type mockChecker struct {
	mu      sync.Mutex
	calls   map[string]int
	targets map[string]string
	fn      checkerFunc
}

func newMockChecker(fn checkerFunc) *mockChecker {
	return &mockChecker{
		calls:   map[string]int{},
		targets: map[string]string{},
		fn:      fn,
	}
}

func (c *mockChecker) Check(ctx context.Context, d scenario.Detect) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.calls[d.Query]++
	n := c.calls[d.Query]
	c.targets[d.Query] = d.Target
	c.mu.Unlock()

	if c.fn == nil {
		return "", nil
	}
	return c.fn(ctx, d, n)
}

func (c *mockChecker) callsFor(q string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[q]
}

func (c *mockChecker) targetFor(q string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.targets[q]
}

// ---------------------------------------------------------------------------
// Хелперы
// ---------------------------------------------------------------------------

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func fileStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

func strPtr(s string) *string { return &s }

// testScenario -- сценарий с одним detect, который срабатывает, когда
// Checker возвращает что-то отличное от "streaming".
func testScenario() *scenario.Scenario {
	return &scenario.Scenario{
		ID:          1,
		Title:       "replication-lag",
		Description: "Репликация отстаёт",
		Inject: []scenario.Step{
			{Type: "shell", Target: "replica", Cmd: "kill -STOP $(pgrep -f walreceiver)"},
		},
		Detect: []scenario.Detect{
			{
				Type:         "sql",
				Target:       "primary",
				Query:        "q1",
				ExpectNot:    strPtr("streaming"),
				PollInterval: 5 * time.Millisecond,
				Timeout:      2 * time.Second,
			},
		},
		Hints: []string{"Проверь pg_stat_replication", "Смотри state и write_lag"},
		Resolve: []scenario.Step{
			{Type: "shell", Target: "replica", Cmd: "kill -CONT $(pgrep -f walreceiver)"},
		},
	}
}

// alwaysBroken -- Checker, который сразу отдаёт значение, матчащее detect.
func alwaysBroken(ctx context.Context, d scenario.Detect, call int) (string, error) {
	return "stopped", nil
}

func newTestEngine(t *testing.T, st *store.Store, sc *scenario.Scenario, exec *mockExecutor, chk *mockChecker) (*Engine, *mockTopo) {
	t.Helper()
	topo := newMockTopo()
	return New(exec, chk, topo, st, sc), topo
}

// readSessionRow читает запись сессии напрямую из файла БД: у store нет
// публичного геттера сессии, а hints_used проверить надо.
func readSessionRow(t *testing.T, dbPath string, id int64) (status string, hints int, finished bool) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	var fin sql.NullString
	row := db.QueryRow(`SELECT status, hints_used, finished_at FROM sessions WHERE id = ?`, id)
	if err := row.Scan(&status, &hints, &fin); err != nil {
		t.Fatalf("чтение sessions.id=%d: %v", id, err)
	}
	return status, hints, fin.Valid
}

// ---------------------------------------------------------------------------
// Run
// ---------------------------------------------------------------------------

func TestRun_HappyPath(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	// Первый Check -- симптома ещё нет, второй -- уже есть.
	chk := newMockChecker(func(ctx context.Context, d scenario.Detect, call int) (string, error) {
		if call == 1 {
			return "streaming", nil
		}
		return "stopped", nil
	})
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := e.State(); got != StateDiagnosing {
		t.Fatalf("состояние после Run: %q, ожидалось %q", got, StateDiagnosing)
	}

	// inject выполнен ровно один раз и с резолвнутым таргетом
	calls := exec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("executor вызван %d раз, ожидался 1", len(calls))
	}
	if calls[0].Target != "walrus-pg2" {
		t.Fatalf("inject передан с Target=%q, ожидалось %q", calls[0].Target, "walrus-pg2")
	}

	// оригинальный scenario.Step не мутирован
	if sc.Inject[0].Target != "replica" {
		t.Fatalf("scenario.Inject[0].Target мутирован: %q", sc.Inject[0].Target)
	}

	// Checker получил резолвнутый Detect
	if got := chk.targetFor("q1"); got != "walrus-pg1" {
		t.Fatalf("Checker получил Target=%q, ожидалось %q", got, "walrus-pg1")
	}

	// сессия активна
	active, err := st.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil {
		t.Fatal("после Run должна быть активная сессия")
	}
	if active.ScenarioID != sc.StorageKey() {
		t.Fatalf("ScenarioID=%q, ожидалось %q", active.ScenarioID, sc.StorageKey())
	}
}

func TestRun_SecondDetectWinsAndFirstIsCanceled(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	sc.Detect = []scenario.Detect{
		{Type: "sql", Target: "primary", Query: "q1",
			ExpectNot: strPtr("streaming"), PollInterval: 5 * time.Millisecond, Timeout: 2 * time.Second},
		{Type: "sql", Target: "replica", Query: "q2",
			Expect: strPtr("stopped"), PollInterval: 5 * time.Millisecond, Timeout: 2 * time.Second},
	}
	exec := newMockExecutor()
	chk := newMockChecker(func(ctx context.Context, d scenario.Detect, call int) (string, error) {
		if d.Query == "q2" && call >= 2 {
			return "stopped", nil
		}
		return "streaming", nil
	})
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	q1AfterRun := chk.callsFor("q1")
	if q1AfterRun == 0 {
		t.Fatal("detect q1 ни разу не проверялся")
	}

	// Первый detect не сработал и должен быть отменён вторым.
	time.Sleep(60 * time.Millisecond)
	if got := chk.callsFor("q1"); got != q1AfterRun {
		t.Fatalf("горутина detect q1 продолжила поллинг после отмены: %d -> %d вызовов", q1AfterRun, got)
	}
}

func TestRun_ContextCanceledBeforeSymptom(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	chk := newMockChecker(func(ctx context.Context, d scenario.Detect, call int) (string, error) {
		return "streaming", nil // симптома нет никогда
	})
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	err := e.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run вернул %v, ожидалось context.Canceled", err)
	}
	if e.State() == StateDiagnosing {
		t.Fatal("после отмены состояние не должно быть Diagnosing")
	}
}

func TestRun_InjectStepFails(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	exec.failOn = 0
	exec.err = errors.New("docker недоступен")
	chk := newMockChecker(alwaysBroken)
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := e.Run(ctx)
	if err == nil {
		t.Fatal("Run должен вернуть ошибку inject-шага")
	}
	if !strings.Contains(err.Error(), "docker недоступен") {
		t.Fatalf("ошибка потеряла исходную причину: %v", err)
	}
	if got := e.State(); got != StateInjecting {
		t.Fatalf("состояние %q, ожидалось %q (Detecting не должен начинаться)", got, StateInjecting)
	}

	// Сессия осталась in_progress -- CLI предложит continue/reset.
	active, err := st.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil {
		t.Fatal("сессия должна остаться активной после падения inject-шага")
	}
}

func TestRun_ResolveFailureOnInject(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	chk := newMockChecker(alwaysBroken)
	topo := newMockTopo()
	topo.err = errors.New("кластер не найден")
	e := New(exec, chk, topo, st, sc)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := e.Run(ctx)
	if err == nil {
		t.Fatal("Run должен вернуть ошибку резолвинга")
	}
	if !strings.Contains(err.Error(), "кластер не найден") {
		t.Fatalf("ошибка потеряла исходную причину: %v", err)
	}
	if exec.count() != 0 {
		t.Fatalf("executor не должен вызываться: %d вызовов", exec.count())
	}
}

func TestRun_RejectsSecondCall(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	chk := newMockChecker(alwaysBroken)
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("первый Run: %v", err)
	}
	if err := e.Run(ctx); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("второй Run вернул %v, ожидалось ErrInvalidState", err)
	}
}

// ---------------------------------------------------------------------------
// NextHint
// ---------------------------------------------------------------------------

func TestNextHint(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	if e.HintsUsed() != 0 {
		t.Fatalf("HintsUsed до первой подсказки = %d", e.HintsUsed())
	}

	for i, want := range sc.Hints {
		got, ok := e.NextHint()
		if !ok {
			t.Fatalf("подсказка %d: ok=false, ожидалось true", i)
		}
		if got != want {
			t.Fatalf("подсказка %d: %q, ожидалось %q", i, got, want)
		}
		if e.HintsUsed() != i+1 {
			t.Fatalf("HintsUsed=%d, ожидалось %d", e.HintsUsed(), i+1)
		}
	}

	if hint, ok := e.NextHint(); ok || hint != "" {
		t.Fatalf("после исчерпания вернулось (%q, %v), ожидалось (\"\", false)", hint, ok)
	}
	if e.HintsUsed() != len(sc.Hints) {
		t.Fatalf("HintsUsed=%d, ожидалось %d", e.HintsUsed(), len(sc.Hints))
	}
}

func TestNextHint_NoHints(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	sc.Hints = nil
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	if hint, ok := e.NextHint(); ok || hint != "" {
		t.Fatalf("без подсказок вернулось (%q, %v)", hint, ok)
	}
}

// ---------------------------------------------------------------------------
// Finish
// ---------------------------------------------------------------------------

func TestFinish_GaveUp_RunsResolveAndRecordsHints(t *testing.T) {
	st, dbPath := fileStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	chk := newMockChecker(alwaysBroken)
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Пользователь посмотрел обе подсказки и сдался.
	e.NextHint()
	e.NextHint()

	active, err := st.GetActiveSession()
	if err != nil || active == nil {
		t.Fatalf("нет активной сессии: %v", err)
	}
	sessionID := active.ID

	before := exec.count()
	improved, err := e.Finish(ctx, store.StatusGaveUp)
	if err != nil {
		t.Fatalf("Finish(gave_up): %v", err)
	}
	if improved {
		t.Fatal("gave_up не может улучшить рекорд")
	}

	// resolve-шаг выполнился ровно один раз и с резолвнутым таргетом
	calls := exec.snapshot()
	if len(calls) != before+1 {
		t.Fatalf("executor вызван %d раз, ожидалось %d (inject + resolve)", len(calls), before+1)
	}
	if last := calls[len(calls)-1]; last.Target != "walrus-pg2" {
		t.Fatalf("resolve передан с Target=%q, ожидалось %q", last.Target, "walrus-pg2")
	}

	// Запись в store: статус и hints_used
	status, hints, finished := readSessionRow(t, dbPath, sessionID)
	if status != store.StatusGaveUp {
		t.Fatalf("status=%q, ожидалось %q", status, store.StatusGaveUp)
	}
	if hints != 2 {
		t.Fatalf("hints_used=%d, ожидалось 2", hints)
	}
	if !finished {
		t.Fatal("finished_at должен быть заполнен")
	}

	// Активной сессии больше нет
	if active, err := st.GetActiveSession(); err != nil || active != nil {
		t.Fatalf("активная сессия осталась: %+v, err=%v", active, err)
	}

	if got := e.State(); got != StateDone {
		t.Fatalf("состояние %q, ожидалось %q", got, StateDone)
	}
}

func TestFinish_Solved_SkipsResolveAndRecordsBestTime(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	exec := newMockExecutor()
	chk := newMockChecker(alwaysBroken)
	e, _ := newTestEngine(t, st, sc, exec, chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	e.NextHint()

	before := exec.count()
	improved, err := e.Finish(ctx, store.StatusSolved)
	if err != nil {
		t.Fatalf("Finish(solved): %v", err)
	}
	if !improved {
		t.Fatal("первый рекорд должен считаться улучшением")
	}
	if after := exec.count(); after != before {
		t.Fatalf("при solved resolve не должен выполняться: %d -> %d вызовов", before, after)
	}

	best, err := st.GetBestTime(sc.StorageKey())
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best == nil {
		t.Fatal("рекорд не записан")
	}
	if best.ScenarioID != sc.StorageKey() {
		t.Fatalf("ScenarioID=%q, ожидалось %q", best.ScenarioID, sc.StorageKey())
	}
	if best.HintsUsed != 1 {
		t.Fatalf("HintsUsed=%d, ожидалось 1", best.HintsUsed)
	}
	if best.BestSeconds < 0 {
		t.Fatalf("BestSeconds=%d", best.BestSeconds)
	}

	if got := e.State(); got != StateSolved {
		t.Fatalf("состояние %q, ожидалось %q", got, StateSolved)
	}
}

func TestFinish_InvalidOutcome(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := e.Finish(ctx, "reset"); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("ожидалось ErrInvalidOutcome, получено %v", err)
	}
	if _, err := e.Finish(ctx, store.StatusInProgress); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("in_progress как исход должен отвергаться, получено %v", err)
	}
}

func TestFinish_WithoutRun(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := e.Finish(ctx, store.StatusSolved); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("ожидалось ErrInvalidState, получено %v", err)
	}
}

func TestFinish_TwiceRejected(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := e.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := e.Finish(ctx, store.StatusSolved); err != nil {
		t.Fatalf("первый Finish: %v", err)
	}
	if _, err := e.Finish(ctx, store.StatusSolved); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("повторный Finish: ожидалось ErrInvalidState, получено %v", err)
	}
}

// ---------------------------------------------------------------------------
// Recheck
// ---------------------------------------------------------------------------

func TestRecheck_StillBroken(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	chk := newMockChecker(alwaysBroken)
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stillBroken, err := e.Recheck(ctx, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Recheck: %v", err)
	}
	if !stillBroken {
		t.Fatal("Recheck должен вернуть stillBroken=true")
	}
}

func TestRecheck_TimeoutMeansFixed(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	chk := newMockChecker(func(ctx context.Context, d scenario.Detect, call int) (string, error) {
		return "streaming", nil // симптом устранён
	})
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), chk)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	stillBroken, err := e.Recheck(ctx, 60*time.Millisecond)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Recheck: %v", err)
	}
	if stillBroken {
		t.Fatal("Recheck должен вернуть stillBroken=false")
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("Recheck вернулся слишком рано (%v) -- таймаут не применялся", elapsed)
	}
}

func TestRecheck_RequiresPositiveTimeout(t *testing.T) {
	st := testStore(t)
	sc := testScenario()
	e, _ := newTestEngine(t, st, sc, newMockExecutor(), newMockChecker(alwaysBroken))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, err := e.Recheck(ctx, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ожидалось ErrInvalidArgument, получено %v", err)
	}
}

// ---------------------------------------------------------------------------
// NextHint + Finish: интеграция счётчика подсказок и рекорда
// ---------------------------------------------------------------------------

func TestState_String(t *testing.T) {
	cases := map[State]string{
		StateIdle:       "idle",
		StateInjecting:  "injecting",
		StateDetecting:  "detecting",
		StateDiagnosing: "diagnosing",
		StateResolving:  "resolving",
		StateSolved:     "solved",
		StateDone:       "done",
	}
	for st, want := range cases {
		if got := st.String(); got != want {
			t.Fatalf("%d.String() = %q, ожидалось %q", int(st), got, want)
		}
	}
}
