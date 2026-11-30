package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/luthorwa/walrus/internal/docker"
	"github.com/luthorwa/walrus/internal/engine"
	"github.com/luthorwa/walrus/internal/scenario"
	"github.com/luthorwa/walrus/internal/store"
)

const (
	// finishTimeout ограничивает Finish, который вызывается ПОСЛЕ отмены ctx:
	// resolve-шаги должны успеть отработать, но не подвесить CLI.
	finishTimeout = 10 * time.Second

	// recheckTimeout - "короткий разовый таймаут" для Recheck перед solved.
	recheckTimeout = 5 * time.Second

	// scenarioFileExt / scenarioFileAltExt - расширения, которые понимает
	// scenario.LoadDir; поиск файла по id идёт по обоим.
	scenarioFileExt    = ".yaml"
	scenarioFileAltExt = ".yml"
)

// -----------------------------------------------------------------------------
// list
// -----------------------------------------------------------------------------

func newListCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "Показать сценарии и лучшие результаты",
		Long: "Читает все сценарии из --scenarios-dir и показывает таблицу:\n" +
			"ID, название, лучшее время прохождения.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runList(cmd, opts)
		},
	}
}

func runList(cmd *cobra.Command, opts *options) error {
	out := cmd.OutOrStdout()

	scenarios, err := scenario.LoadDir(opts.scenariosDir)
	if err != nil {
		return fmt.Errorf("загрузка сценариев из %s: %w", opts.scenariosDir, err)
	}
	if len(scenarios) == 0 {
		fmt.Fprintf(out, "В каталоге %s сценариев не найдено.\n", opts.scenariosDir)
		return nil
	}

	st, err := openStore(opts.stateDB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tНАЗВАНИЕ\tЛУЧШЕЕ ВРЕМЯ")
	for _, sc := range scenarios {
		best := "—"
		bt, err := st.GetBestTime(sc.ID)
		if err != nil {
			return fmt.Errorf("лучшее время для %s: %w", sc.ID, err)
		}
		if bt != nil {
			best = formatBestTime(bt)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", sc.ID, sc.Title, best)
	}
	return tw.Flush()
}

// formatBestTime - чистая функция, покрыта юнит-тестом.
func formatBestTime(bt *store.BestTime) string {
	if bt == nil {
		return "—"
	}
	s := formatSeconds(bt.BestSeconds)
	if bt.HintsUsed > 0 {
		s += fmt.Sprintf(" (%s)", pluralHints(bt.HintsUsed))
	}
	return s
}

// pluralHints - "1 подсказка / 2 подсказки / 5 подсказок".
func pluralHints(n int) string {
	switch {
	case n%10 == 1 && n%100 != 11:
		return fmt.Sprintf("%d подсказка", n)
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		return fmt.Sprintf("%d подсказки", n)
	default:
		return fmt.Sprintf("%d подсказок", n)
	}
}

// formatSeconds - секунды в компактный вид: 45s, 2m30s, 1h02m.
func formatSeconds(total int) string {
	if total < 0 {
		total = 0
	}
	h, rem := total/3600, total%3600
	m, s := rem/60, rem%60

	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// formatDuration - то же, но из time.Duration (для "начало N назад").
func formatDuration(d time.Duration) string {
	return formatSeconds(int(d.Round(time.Second).Seconds()))
}

// -----------------------------------------------------------------------------
// run
// -----------------------------------------------------------------------------

func newRunCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "run <scenario-id>",
		Short: "Запустить сценарий: сломать стенд и попытаться починить",
		Long: "Внедряет сбой в лабораторный стенд, ждёт появления симптома,\n" +
			"затем даёт подсказки и принимает решение о завершении сессии.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScenario(cmd, opts, args[0])
		},
	}
}

func runScenario(cmd *cobra.Command, opts *options, scenarioID string) error {
	out := cmd.OutOrStdout()
	p := newPrompter(cmd.InOrStdin(), out)

	// 1. Сценарий грузим ПЕРВЫМ: неверный id должен падать до того, как мы
	//    тронем существующую сессию и подключимся к Docker.
	path, err := findScenarioFile(opts.scenariosDir, scenarioID)
	if err != nil {
		return err
	}
	sc, err := scenario.Load(path)
	if err != nil {
		return fmt.Errorf("загрузка сценария %s: %w", path, err)
	}

	// 2. Состояние.
	st, err := openStore(opts.stateDB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	if err := handleActiveSession(p, st, out); err != nil {
		return err
	}

	// 3. Docker.
	client, err := docker.NewClient()
	if err != nil {
		return fmt.Errorf("подключение к Docker (стенд поднят?): %w", err)
	}
	defer func() { _ = client.Close() }()

	if err := client.Ping(cmd.Context()); err != nil {
		return fmt.Errorf("Docker не отвечает (запустите `walrus reset`): %w", err)
	}

	topo := NewTopology(opts.nodes)
	eng := engine.New(
		&stepExecutor{client: client, topo: topo},
		&detectChecker{client: client, topo: topo},
		&topologyResolver{client: client, topo: topo},
		st, sc,
		engine.WithLogger(debugLogger{w: out, enabled: opts.verbose}),
	)

	// 4. Прогон. SIGINT отменяет ctx, движок возвращает ctx.Err() быстро
	//    и НЕ закрывает сессию - решение остаётся за CLI.
	ctx, stop := signalContext(cmd.Context())
	defer stop()

	fmt.Fprintf(out, "\nСценарий: %s — %s\n", sc.ID, sc.Title)
	fmt.Fprintln(out, "Внедряю сбой и жду появления симптома...")

	if err := eng.Run(ctx); err != nil {
		if isContextErr(err) {
			return abortAfterInterrupt(p, eng, out)
		}
		return fmt.Errorf("внедрение сбоя: %w", err)
	}

	fmt.Fprintf(out, "\n⚠ Обнаружена проблема: %s\n", sc.Title)

	// 5. Цикл решения.
	return solverLoop(ctx, p, eng, st, sc, out)
}

// handleActiveSession отрабатывает сценарий "прошлый запуск прерван".
//
// Полноценного continue нет и не будет: движок хранит hintsRevealed и прочее
// только в памяти, а в store такого состояния нет (см. NOTES). Поэтому
// единственный осмысленный выбор - закрыть старую запись и начать заново.
func handleActiveSession(p *prompter, st *store.Store, out io.Writer) error {
	active, err := st.GetActiveSession()
	if err != nil {
		return fmt.Errorf("поиск активной сессии: %w", err)
	}
	if active == nil {
		return nil
	}

	fmt.Fprintf(out, "\nНайдена незавершённая сессия: сценарий %q, начата %s (%s назад).\n",
		active.ScenarioID,
		active.StartedAt.Format(time.RFC3339),
		formatDuration(time.Since(active.StartedAt)),
	)
	if active.ScenarioID != "" {
		fmt.Fprintf(out, "Она относится к сценарию %q; текущий запуск - другой прогон.\n", active.ScenarioID)
	}
	fmt.Fprintln(out, "Продолжить её нельзя: состояние движка (подсказки, счётчики) живёт в памяти процесса,")
	fmt.Fprintln(out, "в базе его нет. Остаётся закрыть старую запись как reset и начать заново.")

	ok, err := p.Confirm("Закрыть незавершённую сессию (reset) и продолжить?", true)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: сначала закройте её через `walrus reset`", ErrActiveSession)
	}

	if err := st.FinishSession(active.ID, store.StatusReset, 0); err != nil {
		return fmt.Errorf("закрытие сессии %d: %w", active.ID, err)
	}
	fmt.Fprintln(out, "Старая сессия закрыта (reset).")
	return nil
}

// abortAfterInterrupt - ветка "ctx умер до того, как пользователь выбрал исход".
//
// Сессию в in_progress без согласия пользователя не закрываем: движок именно
// так и задуман, а решение - прерогатива CLI (Этап 6). Но стенд, скорее всего,
// остался сломанным, поэтому предлагаем восстановить его СЕЙЧАС, использовав
// для Finish свежий контекст: с отменённым ctx resolve-шаги упадут мгновенно.
func abortAfterInterrupt(p *prompter, eng *engine.Engine, out io.Writer) error {
	fmt.Fprintln(out, "\nПрогон прерван (Ctrl+C). Сессия останется незавершённой, стенд - сломанным.")
	fmt.Fprintln(out, "При следующем `walrus run` незавершённая сессия будет предложена к reset.")

	ok, err := p.Confirm("Восстановить стенд сейчас и закрыть сессию как «сдался»?", false)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintln(out, "Стенд не тронут. Отдельно: `walrus reset` пересоздаст его с нуля.")
		return nil
	}

	if _, err := finishEngine(eng, context.Background(), store.StatusGaveUp); err != nil {
		return fmt.Errorf("восстановление стенда: %w", err)
	}
	fmt.Fprintln(out, "Решения выполнены, сессия закрыта (gave_up).")
	return nil
}

// finishEngine вызывает Finish так, чтобы он отработал даже при мёртвом ctx.
// Живой ctx дополнительно ограничивается finishTimeout - resolve-шаги не
// должны подвешивать CLI.
func finishEngine(eng *engine.Engine, ctx context.Context, outcome string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	c, cancel := context.WithTimeout(ctx, finishTimeout)
	defer cancel()
	return eng.Finish(c, outcome)
}

// solverLoop - интерактивный цикл hint / done / giveup.
func solverLoop(
	ctx context.Context,
	p *prompter,
	eng *engine.Engine,
	st *store.Store,
	sc *scenario.Scenario,
	out io.Writer,
) error {
	lines := p.Lines()

	for {
		fmt.Fprint(out, "\n[hint] подсказка   [done] я починил   [giveup] сдаюсь\n> ")

		select {
		case <-ctx.Done():
			return abortAfterInterrupt(p, eng, out)

		case ln, ok := <-lines:
			if !ok || errors.Is(ln.err, io.EOF) {
				// Ctrl+D или закрытый stdin: считаем это отказом от продолжения.
				fmt.Fprintln(out)
				return abortAfterInterrupt(p, eng, out)
			}
			if ln.err != nil {
				return fmt.Errorf("чтение ввода: %w", ln.err)
			}

			action, known := parseSolverCommand(ln.text)
			if !known {
				if ln.text == "" {
					continue // просто Enter
				}
				fmt.Fprintf(out, "Не понял %q. Доступно: hint, done, giveup.\n", ln.text)
				continue
			}

			switch action {
			case actionHint:
				hint, has := eng.NextHint()
				if !has {
					fmt.Fprintln(out, "Подсказок больше нет.")
					continue
				}
				fmt.Fprintf(out, "Подсказка %d: %s\n", eng.HintsUsed(), hint)

			case actionDone:
				finished, err := trySolve(ctx, p, eng, st, sc, out)
				if err != nil {
					if isContextErr(err) {
						return abortAfterInterrupt(p, eng, out)
					}
					return err
				}
				if finished {
					return nil
				}
				// Пользователь передумал - возвращаемся в цикл.

			case actionGiveUp:
				if _, err := finishEngine(eng, ctx, store.StatusGaveUp); err != nil {
					if isContextErr(err) {
						return abortAfterInterrupt(p, eng, out)
					}
					return fmt.Errorf("завершение сессии: %w", err)
				}
				fmt.Fprintln(out, "Решения выполнены, стенд восстановлен. Сессия закрыта (gave_up).")
				return nil
			}
		}
	}
}

// trySolve - обработка "done": Recheck, подтверждение при всё ещё живом
// симптоме, затем Finish(solved). Возвращает finished=false, если
// пользователь отказался засчитывать результат.
func trySolve(
	ctx context.Context,
	p *prompter,
	eng *engine.Engine,
	st *store.Store,
	sc *scenario.Scenario,
	out io.Writer,
) (bool, error) {
	fmt.Fprintln(out, "Проверяю, воспроизводится ли ещё проблема...")

	stillBroken, err := eng.Recheck(ctx, recheckTimeout)
	if err != nil {
		return false, err
	}

	if stillBroken {
		fmt.Fprintln(out, "⚠ Проблема всё ещё воспроизводится: детектор сценария по-прежнему срабатывает.")
		ok, err := p.Confirm("Всё равно засчитать как решённое?", false)
		if err != nil {
			return false, err
		}
		if !ok {
			fmt.Fprintln(out, "Возвращаюсь в режим диагностики.")
			return false, nil
		}
	}

	improved, err := finishEngine(eng, ctx, store.StatusSolved)
	if err != nil {
		return false, fmt.Errorf("завершение сессии: %w", err)
	}
	reportSolved(out, st, sc, improved)
	return true, nil
}

// reportSolved печатает итог solved: рекорд или текущее лучшее время.
func reportSolved(out io.Writer, st *store.Store, sc *scenario.Scenario, improved bool) {
	if improved {
		fmt.Fprintf(out, "\n✔ Сценарий %q пройден — новый рекорд!\n", sc.ID)
		return
	}

	bt, err := st.GetBestTime(sc.ID)
	if err != nil || bt == nil {
		fmt.Fprintf(out, "\n✔ Сценарий %q пройден.\n", sc.ID)
		return
	}
	fmt.Fprintf(out, "\n✔ Сценарий %q пройден. Нового рекорда нет, лучшее время: %s.\n",
		sc.ID, formatBestTime(bt))
}

// -----------------------------------------------------------------------------
// reset
// -----------------------------------------------------------------------------

func newResetCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "reset",
		Short: "Пересоздать стенд с нуля (docker compose down -v && up -d)",
		Long: "Административная операция над лабораторией: удаляет тома с данными,\n" +
			"пересоздаёт кластер. Незавершённая сессия в базе закрывается как reset.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReset(cmd, opts)
		},
	}
}

func runReset(cmd *cobra.Command, opts *options) error {
	out := cmd.OutOrStdout()
	ctx := cmd.Context()

	fmt.Fprintln(out, "Останавливаю стенд и удаляю данные (docker compose down -v)...")
	if err := opts.compose(ctx, out, "down", "-v"); err != nil {
		return err
	}

	fmt.Fprintln(out, "Поднимаю стенд заново (docker compose up -d)...")
	if err := opts.compose(ctx, out, "up", "-d"); err != nil {
		return err
	}

	st, err := openStore(opts.stateDB)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	active, err := st.GetActiveSession()
	if err != nil {
		return fmt.Errorf("поиск активной сессии: %w", err)
	}
	if active == nil {
		fmt.Fprintln(out, "Стенд пересоздан. Незавершённых сессий нет.")
		return nil
	}

	// Resolve-шаги сценария здесь не выполняем: мы не знаем, какой сценарий
	// был активен, а стенд уже пересоздан с нуля - восстанавливать нечего.
	if err := st.FinishSession(active.ID, store.StatusReset, 0); err != nil {
		return fmt.Errorf("закрытие сессии %d: %w", active.ID, err)
	}
	fmt.Fprintf(out, "Стенд пересоздан. Сессия %q закрыта как reset.\n", active.ScenarioID)
	return nil
}

// compose запускает docker compose в каталоге проекта. Сознательно через
// os/exec, а не через Docker SDK: это административная операция уровня
// "починить лабораторию", а не сценарное действие.
func (o *options) compose(ctx context.Context, out io.Writer, args ...string) error {
	full := append([]string{"compose"}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Dir = o.projectDir
	cmd.Stdout = out
	cmd.Stderr = out

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: docker %s: %w", ErrComposeFailed, strings.Join(full, " "), err)
	}
	return nil
}

// -----------------------------------------------------------------------------
// вспомогательное
// -----------------------------------------------------------------------------

// openStore - единственное место, где открывается SQLite.
func openStore(dbPath string) (*store.Store, error) {
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("открытие БД состояния: %w", err)
	}
	return st, nil
}

// findScenarioFile ищет <dir>/<id>.yaml, затем <dir>/<id>.yml, а также
// принимает id с уже указанным расширением. Покрыто юнит-тестом.
func findScenarioFile(dir, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("%w: пустой id сценария", ErrScenarioNotFound)
	}

	if strings.HasSuffix(id, scenarioFileExt) || strings.HasSuffix(id, scenarioFileAltExt) {
		path := filepath.Join(dir, id)
		if fileExists(path) {
			return path, nil
		}
		return "", fmt.Errorf("%w: %s", ErrScenarioNotFound, path)
	}

	for _, ext := range []string{scenarioFileExt, scenarioFileAltExt} {
		path := filepath.Join(dir, id+ext)
		if fileExists(path) {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: %s в каталоге %s (посмотрите `walrus list`)",
		ErrScenarioNotFound, id, dir)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// parseSolverCommand - чистая функция, покрыта юнит-тестом.
func parseSolverCommand(s string) (solverAction, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "hint", "h", "подсказка", "подсказку", "?":
		return actionHint, true
	case "done", "d", "готово", "починил", "решил":
		return actionDone, true
	case "giveup", "give-up", "g", "сдаюсь", "quit", "exit", "q":
		return actionGiveUp, true
	default:
		return 0, false
	}
}

// isContextErr отвечает на вопрос "прогон прервали, а не сломались?".
func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
