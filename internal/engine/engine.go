// Package engine реализует конечный автомат прогона одного сценария Walrus.
//
// Engine сознательно не импортирует ни Docker SDK, ни pgx: всё взаимодействие
// со стендом идёт через интерфейсы Executor / Checker / TopologyResolver.
// Поэтому весь автомат проверяется моками без поднятого кластера.
//
// Жизненный цикл:
//
//		Idle -> Injecting -> Detecting -> Diagnosing -> (Finish) -> Solved | Done
//
//	  - Injecting   -- выполняются inject-шаги сценария (стенд ломается);
//	  - Detecting   -- параллельный поллинг всех detect-условий (OR-семантика);
//	  - Diagnosing  -- симптом воспроизведён, решение за пользователем;
//	  - Resolving   -- выполнение resolve-шагов (только при исходе gave_up);
//	  - Solved/Done -- сессия закрыта в store.
//
// Ключевое правило: Engine НЕ закрывает сессию при отмене контекста. Ctrl+C
// возвращает ctx.Err() из Run, а запись в store остаётся in_progress -- решение
// "continue или reset" принимает CLI (Этап 6), который знает про прерванные сессии.
package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/luthorwa/walrus/internal/scenario"
	"github.com/luthorwa/walrus/internal/store"
)

// defaultPollInterval -- страховочный интервал, если в detect он не задан или <= 0
// (валидация сценария такое не пропускает, но Engine не должен висеть в busy-loop).
const defaultPollInterval = time.Second

// Sentinel-ошибки для errors.Is.
var (
	ErrInvalidArgument    = errors.New("engine: недопустимый аргумент")
	ErrInvalidState       = errors.New("engine: недопустимое состояние")
	ErrInvalidOutcome     = errors.New("engine: недопустимый исход сессии")
	ErrSymptomNotDetected = errors.New("engine: симптом не обнаружен")
)

// Executor выполняет один шаг сценария (shell-команду в контейнере или SQL-запрос).
// Engine передаёт Step с уже подменённым Target: реальное имя контейнера на
// текущий момент, а не "primary"/"replica".
type Executor interface {
	RunStep(ctx context.Context, step scenario.Step) error
}

// Checker возвращает фактическое значение для сравнения через scenario.Matches.
// Detect приходит с уже резолвнутым Target -- реализации не нужно знать про топологию.
type Checker interface {
	Check(ctx context.Context, d scenario.Detect) (actual string, err error)
}

// TopologyResolver переводит "primary"/"replica" в имя контейнера на ДАННЫЙ момент.
type TopologyResolver interface {
	Resolve(ctx context.Context, target string) (containerName string, err error)
}

// Logger -- минимальный интерфейс для нефатальных сообщений (ошибки Check внутри
// poll-цикла). Передаётся опцией WithLogger; по умолчанию -- no-op.
type Logger interface {
	Debugf(format string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Debugf(string, ...any) {}

// ProgressEvent сообщает CLI о смене фазы и текущем inject-шаге. Detect не
// передаёт проценты: у параллельных детекторов нет общего таймаута.
type ProgressEvent struct {
	Stage string
	Index int
	Total int
	Step  scenario.Step
}

const (
	ProgressStageInject = "inject"
	ProgressStageDetect = "detect"
)

// ProgressFunc получает события прогресса синхронно из Run.
type ProgressFunc func(ProgressEvent)

// Option -- функциональная опция конструктора.
type Option func(*Engine)

// WithLogger подключает логгер. nil игнорируется.
func WithLogger(l Logger) Option {
	return func(e *Engine) {
		if l != nil {
			e.log = l
		}
	}
}

// WithProgress подключает получателя событий прогресса. nil игнорируется.
func WithProgress(fn ProgressFunc) Option {
	return func(e *Engine) {
		if fn != nil {
			e.progress = fn
		}
	}
}

// State -- состояние конечного автомата.
type State int

const (
	StateIdle State = iota
	StateInjecting
	StateDetecting
	StateDiagnosing
	StateResolving
	StateSolved
	StateDone
)

func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateInjecting:
		return "injecting"
	case StateDetecting:
		return "detecting"
	case StateDiagnosing:
		return "diagnosing"
	case StateResolving:
		return "resolving"
	case StateSolved:
		return "solved"
	case StateDone:
		return "done"
	default:
		return fmt.Sprintf("state(%d)", int(s))
	}
}

// Engine -- автомат одного прогона. Поля неэкспортируемы; состояние под мьютексом,
// потому что CLI читает State() и HintsUsed() из другой горутины (UI).
type Engine struct {
	exec     Executor
	check    Checker
	topo     TopologyResolver
	store    *store.Store
	scenario *scenario.Scenario
	log      Logger
	progress ProgressFunc

	mu            sync.Mutex
	sessionID     int64
	state         State
	hintsRevealed int
	startedAt     time.Time
	finished      bool
}

// New собирает движок. opts опциональны: сигнатура совместима с вызовом
// New(exec, check, topo, store, sc) из ТЗ.
func New(exec Executor, check Checker, topo TopologyResolver, st *store.Store, sc *scenario.Scenario, opts ...Option) *Engine {
	e := &Engine{
		exec:     exec,
		check:    check,
		topo:     topo,
		store:    st,
		scenario: sc,
		log:      nopLogger{},
		state:    StateIdle,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// State возвращает текущее состояние.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state
}

func (e *Engine) setState(s State) {
	e.mu.Lock()
	e.state = s
	e.mu.Unlock()
}

// validate проверяет обязательные зависимости. topo может быть nil --
// тогда Target передаётся исполнителю как есть (полезно в простых тестах).
func (e *Engine) validate() error {
	var errs []error
	if e.scenario == nil {
		errs = append(errs, fmt.Errorf("%w: сценарий не задан", ErrInvalidArgument))
	}
	if e.store == nil {
		errs = append(errs, fmt.Errorf("%w: store не задан", ErrInvalidArgument))
	}
	if e.exec == nil {
		errs = append(errs, fmt.Errorf("%w: executor не задан", ErrInvalidArgument))
	}
	if e.check == nil {
		errs = append(errs, fmt.Errorf("%w: checker не задан", ErrInvalidArgument))
	}
	return errors.Join(errs...)
}

// Run ломает стенд и ждёт появления симптома.
//
// Возвращает nil, когда симптом обнаружен (состояние Diagnosing). Возвращает
// ctx.Err(), если контекст отменён извне; ошибку шага inject, если стенд сломать
// не удалось. Сессию в store Run НЕ закрывает ни в одном из ошибочных случаев.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	e.mu.Lock()
	if e.state != StateIdle {
		st := e.state
		e.mu.Unlock()
		return fmt.Errorf("%w: Run вызван повторно (состояние %q)", ErrInvalidState, st)
	}
	e.mu.Unlock()

	e.setState(StateInjecting)

	// Сессия пишется ДО inject: если шаг упадёт или пользователь нажмёт Ctrl+C,
	// запись останется in_progress -- это и есть "прерванная сессия" для CLI.
	sessionID, err := e.store.StartSession(e.scenario.StorageKey())
	if err != nil {
		e.setState(StateIdle)
		return fmt.Errorf("engine: старт сессии %q: %w", e.scenario.StorageKey(), err)
	}

	e.mu.Lock()
	e.sessionID = sessionID
	e.startedAt = time.Now()
	e.mu.Unlock()

	e.log.Debugf("engine: сессия %d сценария %q начата", sessionID, e.scenario.StorageKey())

	if err := e.runInjectSteps(ctx); err != nil {
		// Состояние остаётся Injecting: перехода в Detecting не было.
		return err
	}

	e.setState(StateDetecting)
	if e.progress != nil {
		e.progress(ProgressEvent{Stage: ProgressStageDetect})
	}
	triggered, err := e.waitForSymptom(ctx)
	if err != nil {
		// Отмена извне: сессию не закрываем, оставляем in_progress.
		return err
	}
	if !triggered {
		// Все detect исчерпали свои Timeout, ни один не сработал.
		return fmt.Errorf("%w: %q", ErrSymptomNotDetected, e.scenario.StorageKey())
	}

	e.setState(StateDiagnosing)
	return nil
}

// runStep резолвит Target и выполняет шаг. Копия Step -- оригинал в scenario
// не мутируется никогда.
func (e *Engine) runStep(ctx context.Context, step scenario.Step) error {
	resolved := step
	if e.topo != nil && resolved.Target != "" {
		name, err := e.topo.Resolve(ctx, resolved.Target)
		if err != nil {
			return fmt.Errorf("резолвинг target %q: %w", step.Target, err)
		}
		if name == "" {
			return fmt.Errorf("резолвинг target %q: пустое имя контейнера", step.Target)
		}
		resolved.Target = name
	}
	if err := e.exec.RunStep(ctx, resolved); err != nil {
		return fmt.Errorf("шаг %s -> %s: %w", resolved.Type, resolved.Target, err)
	}
	return nil
}

// runInjectSteps -- fail-fast: если стенд сломать не удалось, остальные шаги
// не выполняем, иначе получим полуразломанный стенд с неясным состоянием.
func (e *Engine) runInjectSteps(ctx context.Context) error {
	total := len(e.scenario.Inject)
	for i, step := range e.scenario.Inject {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.progress != nil {
			e.progress(ProgressEvent{
				Stage: ProgressStageInject,
				Index: i + 1,
				Total: total,
				Step:  step,
			})
		}
		if err := e.runStep(ctx, step); err != nil {
			return fmt.Errorf("engine: inject[%d]: %w", i, err)
		}
	}
	return nil
}

// runResolveSteps -- best-effort: чистим всё, что можем, ошибки собираем.
// Стенд должен вернуться в строй, даже если отдельный шаг не удался.
func (e *Engine) runResolveSteps(ctx context.Context) error {
	var errs []error
	for i, step := range e.scenario.Resolve {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := e.runStep(ctx, step); err != nil {
			errs = append(errs, fmt.Errorf("engine: resolve[%d]: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

// waitForSymptom запускает по горутине на каждый Detect, OR-семантика.
//
// Возвращает (true, nil) как только любой Detect сматчился, (false, nil) если
// все detect исчерпали свои таймауты, и (false, err) при отмене родительского ctx.
// После выхода НИ ОДНА горутина не продолжает поллинг: wg.Wait перед возвратом.
func (e *Engine) waitForSymptom(ctx context.Context) (bool, error) {
	n := len(e.scenario.Detect)
	if n == 0 {
		return false, fmt.Errorf("%w: в сценарии %q нет detect-условий", ErrInvalidArgument, e.scenario.StorageKey())
	}

	parent := ctx
	pollCtx, cancel := context.WithCancel(parent)
	defer cancel()

	triggeredCh := make(chan int, n)
	var wg sync.WaitGroup

	for i := 0; i < n; i++ {
		d := e.scenario.Detect[i]
		wg.Add(1)
		go func(idx int, d scenario.Detect) {
			defer wg.Done()
			if e.pollDetect(pollCtx, d) {
				// Буферизованный канал: горутина никогда не блокируется,
				// даже если сработали несколько detect одновременно.
				select {
				case triggeredCh <- idx:
				default:
				}
			}
		}(i, d)
	}

	// Закрывается, когда все поллеры вышли (например, у каждого истёк Timeout).
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	var triggered bool
	select {
	case idx := <-triggeredCh:
		triggered = true
		e.log.Debugf("engine: симптом обнаружен, detect[%d] сценария %q", idx, e.scenario.StorageKey())
	case <-parent.Done():
	case <-allDone:
	}

	// Отменяем остальные поллеры в любом случае и дожидаемся их выхода,
	// чтобы после возврата из Run никто не дёргал Check.
	cancel()
	wg.Wait()

	if triggered {
		return true, nil
	}
	if err := parent.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// pollDetect поллит одно detect-условие. Таймаут -- из d.Timeout, на своём
// derived-контексте (у разных Detect они разные), родительский ctx отменяет всех.
func (e *Engine) pollDetect(ctx context.Context, d scenario.Detect) bool {
	dctx := ctx
	if d.Timeout > 0 {
		var cancel context.CancelFunc
		dctx, cancel = context.WithTimeout(ctx, d.Timeout)
		defer cancel()
	}

	interval := d.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}

	// Первая проверка сразу: не ждём первый тик, иначе Recheck("симптом уже
	// устранён") всегда занимал бы минимум один интервал.
	if e.checkOnce(dctx, d) {
		return true
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-dctx.Done():
			return false
		case <-ticker.C:
			if e.checkOnce(dctx, d) {
				return true
			}
		}
	}
}

// checkOnce -- один цикл "резолв таргета + Check + Matches".
// Транспортные ошибки Resolve/Check не фатальны: логируем и продолжаем поллинг.
func (e *Engine) checkOnce(ctx context.Context, d scenario.Detect) bool {
	if ctx.Err() != nil {
		return false
	}

	// Резолвим ПЕРЕД каждым Check: после failover "primary" уже другая нода,
	// и Detect, закэшированный один раз, проверял бы мёртвый контейнер.
	resolved := d
	if e.topo != nil && resolved.Target != "" {
		name, err := e.topo.Resolve(ctx, resolved.Target)
		if err != nil {
			if ctx.Err() == nil {
				e.log.Debugf("engine: detect(%s) резолвинг %q: %v", d.Type, d.Target, err)
			}
			return false
		}
		resolved.Target = name
	}

	if ctx.Err() != nil {
		return false
	}

	actual, err := e.check.Check(ctx, resolved)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Debugf("engine: detect(%s) -> %s: %v", d.Type, resolved.Target, err)
		}
		return false
	}

	return e.scenario.Matches(d, actual)
}

// NextHint выдаёт следующую подсказку и увеличивает счётчик использованных.
func (e *Engine) NextHint() (hint string, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.scenario == nil || e.hintsRevealed >= len(e.scenario.Hints) {
		return "", false
	}
	h := e.scenario.Hints[e.hintsRevealed]
	e.hintsRevealed++
	return h, true
}

// HintsUsed -- сколько подсказок уже показано.
func (e *Engine) HintsUsed() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hintsRevealed
}

// Elapsed -- время с начала попытки. Нужно CLI для единого итогового формата.
func (e *Engine) Elapsed() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.startedAt.IsZero() {
		return 0
	}
	return time.Since(e.startedAt)
}

// Recheck разово прогоняет waitForSymptom с коротким таймаутом: перед принятием
// "solved" надо убедиться, что симптом действительно ушёл.
//
// Таймаут -- параметр вызывающего: внутри пакета время не хардкодится.
// (false, nil) -- симптом не воспроизводится; (true, nil) -- всё ещё сломан.
func (e *Engine) Recheck(ctx context.Context, timeout time.Duration) (bool, error) {
	if err := e.validate(); err != nil {
		return false, err
	}
	if timeout <= 0 {
		return false, fmt.Errorf("%w: timeout должен быть > 0", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	recheckCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	triggered, err := e.waitForSymptom(recheckCtx)
	if err != nil {
		if ctx.Err() != nil {
			// Отменил вызывающий -- это настоящая ошибка.
			return false, err
		}
		// Истёк наш собственный timeout -- симптом не воспроизводится.
		return false, nil
	}
	return triggered, nil
}

// Finish закрывает сессию.
//
// outcome == store.StatusSolved: resolve-шаги НЕ выполняются (пользователь починил
// сам), пишется рекорд, наружу возвращается improved.
// outcome == store.StatusGaveUp: сначала best-effort resolve (стенд не должен
// остаться сломанным), затем закрытие сессии.
func (e *Engine) Finish(ctx context.Context, outcome string) (improved bool, err error) {
	if err := e.validate(); err != nil {
		return false, err
	}

	switch outcome {
	case store.StatusSolved, store.StatusGaveUp:
	default:
		return false, fmt.Errorf("%w: %q (допустимо: %q, %q)",
			ErrInvalidOutcome, outcome, store.StatusSolved, store.StatusGaveUp)
	}

	e.mu.Lock()
	if e.finished {
		e.mu.Unlock()
		return false, fmt.Errorf("%w: сессия уже завершена", ErrInvalidState)
	}
	sessionID := e.sessionID
	startedAt := e.startedAt
	e.mu.Unlock()

	if sessionID == 0 {
		return false, fmt.Errorf("%w: Run не вызывался, сессии нет", ErrInvalidState)
	}

	hints := e.HintsUsed()

	// Починка стенда -- до записи в store: даже если store упадёт, стенд цел.
	var resolveErr error
	if outcome == store.StatusGaveUp {
		e.setState(StateResolving)
		resolveErr = e.runResolveSteps(ctx)
		if resolveErr != nil {
			// Сессию всё равно закрываем: иначе она навсегда останется
			// in_progress и CLI будет предлагать её при каждом запуске.
			e.log.Debugf("engine: resolve завершился с ошибками: %v", resolveErr)
		}
	}

	var duration time.Duration
	if !startedAt.IsZero() {
		duration = time.Since(startedAt)
	}
	seconds := int(duration.Seconds())

	if err := e.store.FinishSession(sessionID, outcome, hints); err != nil {
		return false, fmt.Errorf("engine: закрытие сессии %d: %w", sessionID, err)
	}

	e.mu.Lock()
	e.finished = true
	e.mu.Unlock()

	if outcome == store.StatusSolved {
		improved, err = e.store.RecordBestTime(e.scenario.StorageKey(), seconds, hints)
		if err != nil {
			return false, errors.Join(resolveErr,
				fmt.Errorf("engine: запись рекорда %q: %w", e.scenario.StorageKey(), err))
		}
		e.setState(StateSolved)
		e.log.Debugf("engine: сценарий %q решён за %ds, improved=%v", e.scenario.StorageKey(), seconds, improved)
	} else {
		e.setState(StateDone)
		e.log.Debugf("engine: сценарий %q завершён со статусом %q за %ds", e.scenario.StorageKey(), outcome, seconds)
	}

	return improved, resolveErr
}
