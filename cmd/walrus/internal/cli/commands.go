package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/luthorwa/walrus/internal/docker"
	"github.com/luthorwa/walrus/internal/engine"
	"github.com/luthorwa/walrus/internal/scenario"
	"github.com/luthorwa/walrus/internal/store"
)

// finishTimeout - бюджет на восстановление стенда, когда внешний ctx уже
// отменён (Ctrl+C). Resolve-шаги идут последовательно по трём контейнерам
// через docker exec: 10s на нагруженной машине может не хватить, и половина
// стенда останется сломанной.
const finishTimeout = 30 * time.Second

const (
	cmdHint   = "hint"
	cmdDone   = "done"
	cmdGiveUp = "giveup"
	cmdQuit   = "quit"
)

const (
	listHeader   = "ID\tTITLE\tDESCRIPTION\tBEST"
	bestTimeDash = "-"
)

type rootOptions struct {
	scenariosDir string
	stateDB      string
	nodeSpecs    []string
	nodes        map[string]int
	in           io.Reader
	out          io.Writer
	errOut       io.Writer
}

// Execute собирает root-команду и запускает её с обработкой SIGINT.
func Execute() error {
	opts := &rootOptions{in: os.Stdin, out: os.Stdout, errOut: os.Stderr}

	root := &cobra.Command{
		Use:          "walrus",
		Short:        "Тренажёр сценариев отказа для PostgreSQL DBA",
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			nodes, err := parseNodeOverrides(opts.nodeSpecs)
			if err != nil {
				return err
			}
			opts.nodes = nodes
			opts.scenariosDir = resolveScenariosDir(opts.scenariosDir)
			return nil
		},
	}
	root.SetIn(opts.in)
	root.SetOut(opts.out)
	root.SetErr(opts.errOut)

	pf := root.PersistentFlags()
	pf.StringVar(&opts.scenariosDir, "scenarios-dir", "", "каталог со сценариями (по умолчанию ищется ./scenarios, затем рядом с бинарником и в <prefix>/share/walrus/scenarios)")
	pf.StringVar(&opts.stateDB, "state-db", "", "путь к SQLite с состоянием (по умолчанию ~/.walrus/state.db)")
	pf.StringArrayVar(&opts.nodeSpecs, "node", nil, "переопределение узла name=port (можно несколько раз)")

	root.AddCommand(
		newListCommand(opts),
		newRunCommand(opts),
		newResetCommand(opts),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return root.ExecuteContext(ctx)
}

// newListCommand печатает таблицу сценариев и лучших времён.
func newListCommand(opts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "Список сценариев и лучших времён",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			scs, err := scenario.LoadDir(opts.scenariosDir)
			if err != nil {
				return err
			}
			st, err := store.Open(opts.stateDB)
			if err != nil {
				return err
			}
			defer st.Close()

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, listHeader)
			for _, sc := range scs {
				best := bestTimeDash
				bt, err := st.GetBestTime(sc.StorageKey())
				switch {
				case err == nil && bt != nil:
					best = fmt.Sprintf("%s (%d подсказок)", formatSeconds(bt.BestSeconds), bt.HintsUsed)
				case err != nil:
					return err
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", sc.ID, sc.Title, sc.Description, best)
			}
			return tw.Flush()
		},
	}
}

// newRunCommand запускает один сценарий.
func newRunCommand(opts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "run <id|title|random>",
		Short: "Запустить сценарий по id, title или случайный",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScenario(cmd.Context(), opts, cmd.OutOrStdout(), args[0])
		},
	}
}

func runScenario(ctx context.Context, opts *rootOptions, out io.Writer, id string) error {
	sc, err := loadScenario(opts.scenariosDir, id)
	if err != nil {
		return err
	}

	st, err := store.Open(opts.stateDB)
	if err != nil {
		return err
	}
	defer st.Close()

	prompt := NewPrompter(opts.in, out)

	active, err := st.GetActiveSession()
	if err != nil {
		return err
	}
	if active != nil {
		if err := handleActiveSession(st, prompt, out, active); err != nil {
			return err
		}
	}

	client, err := docker.NewClient()
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer client.Close()

	ui := newProgressUI(out)
	debugOut := ui.LogWriter(opts.errOut)
	adapter := newDockerAdapter(client, opts.nodes, debugLogger{w: debugOut})
	progress := newRunProgress(len(sc.Inject), ui.Redraw)
	stopProgress := ui.Start(progress.Line)

	eng := engine.New(adapter, adapter, adapter, st, sc,
		engine.WithLogger(debugLogger{w: debugOut}),
		engine.WithProgress(progress.Update),
	)

	runErr := eng.Run(ctx)
	stopProgress()
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			return handleInterrupted(eng, prompt, out)
		}
		return runErr
	}

	fmt.Fprintf(out, "\n[%d] %s — обнаружена проблема: %s\n", sc.ID, sc.Title, sc.Description)
	fmt.Fprintln(out, "Разберитесь со стендом. Команды: hint | done | giveup")
	return solveLoop(ctx, eng, sc, st, prompt, out, ui)
}

// solveLoop - интерактивный цикл решения после обнаружения симптома.
func solveLoop(ctx context.Context, eng *engine.Engine, sc *scenario.Scenario,
	st *store.Store, p *Prompter, out io.Writer, ui *progressUI) error {

	for {
		if ctx.Err() != nil {
			return handleInterrupted(eng, p, out)
		}

		line, err := p.Ask("> ")
		if err != nil {
			if errors.Is(err, io.EOF) {
				return handleInterrupted(eng, p, out)
			}
			return err
		}

		switch strings.ToLower(line) {
		case "":
			continue

		case cmdHint:
			hint, ok := eng.NextHint()
			if !ok {
				fmt.Fprintln(out, "подсказок больше нет")
				continue
			}
			fmt.Fprintf(out, "[%d] %s\n", eng.HintsUsed(), hint)

		case cmdDone:
			timeout := recheckTimeout(sc)
			if !ui.Enabled() {
				fmt.Fprintf(out, "Проверяю симптом (до %s)...\n", timeout)
			}
			stopProgress := ui.Start(func(elapsed time.Duration, frame int) string {
				return recheckLine(elapsed, timeout, frame)
			})
			stillBroken, err := eng.Recheck(ctx, timeout)
			stopProgress()
			if err != nil {
				return err
			}
			if stillBroken {
				fmt.Fprintln(out, "Лёд всё ещё трещит — симптом остался.")
				force, err := p.AskYesNo("Всё равно засчитать как решённое?", false)
				if err != nil {
					return err
				}
				if !force {
					continue
				}
			} else {
				fmt.Fprintln(out, "Полынья затянулась — симптом ушёл.")
			}
			return finishSolved(ctx, eng, sc, st, out)

		case cmdGiveUp:
			printSolution(out, sc)
			fctx, cancel := finishContext(ctx)
			defer cancel()
			if _, err := eng.Finish(fctx, store.StatusGaveUp); err != nil {
				return err
			}
			fmt.Fprintln(out)
			fmt.Fprintf(out, "Стенд восстановлен, сессия закрыта как gave_up. Время попытки: %s.\n",
				formatSeconds(int(eng.Elapsed().Seconds())))
			return nil

		case cmdQuit:
			return handleInterrupted(eng, p, out)

		default:
			fmt.Fprintln(out, "Неизвестная команда. Доступно: hint | done | giveup")
		}
	}
}

// printSolution показывает всё, что было скрыто до сдачи: подсказки и шаги
// resolve. resolve-команды полезны как разбор: для большинства сценариев это
// и есть лечение (снять SIGSTOP, удалить слот, terminate backend и т.п.).
func printSolution(out io.Writer, sc *scenario.Scenario) {
	fmt.Fprintln(out, "\nРешение:")
	if len(sc.Hints) == 0 {
		fmt.Fprintln(out, "  Подсказок нет.")
	} else {
		fmt.Fprintln(out, "  Подсказки:")
		for i, hint := range sc.Hints {
			fmt.Fprintf(out, "  %d. %s\n", i+1, hint)
		}
	}

	if len(sc.Resolve) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "  Команды восстановления (resolve):")
		for i, step := range sc.Resolve {
			fmt.Fprintf(out, "  %d. %s -> %s\n", i+1, step.Type, step.Target)
			text := step.Cmd
			if step.Type == scenario.StepTypeSQL {
				text = step.Query
			}
			for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
				fmt.Fprintf(out, "     %s\n", strings.TrimSpace(line))
			}
		}
	}
	fmt.Fprintln(out)
}

func finishSolved(ctx context.Context, eng *engine.Engine, sc *scenario.Scenario,
	st *store.Store, out io.Writer) error {

	fctx, cancel := finishContext(ctx)
	defer cancel()

	improved, err := eng.Finish(fctx, store.StatusSolved)
	if err != nil {
		return err
	}
	attempt := formatSeconds(int(eng.Elapsed().Seconds()))
	fmt.Fprintln(out)
	if improved {
		fmt.Fprintf(out, "Решено. Новый рекорд! Время попытки: %s.\n", attempt)
		return nil
	}
	if bt, err := st.GetBestTime(sc.StorageKey()); err == nil && bt != nil {
		fmt.Fprintf(out, "Решено. Лучшее время: %s. Время попытки: %s.\n",
			formatSeconds(bt.BestSeconds), attempt)
		return nil
	}
	fmt.Fprintf(out, "Решено. Время попытки: %s.\n", attempt)
	return nil
}

// finishContext готовит контекст для cleanup-операций. Если внешний ctx уже
// отменён, даём свежий с коротким таймаутом: иначе resolve-шаги при giveup
// упадут мгновенно и стенд останется сломанным.
func finishContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil || parent.Err() != nil {
		return context.WithTimeout(context.Background(), finishTimeout)
	}
	return context.WithTimeout(parent, finishTimeout)
}

// handleInterrupted вызывается при Ctrl+C. Сессию без согласия пользователя
// не закрываем - это решение CLI, движок задуман именно так.
func handleInterrupted(eng *engine.Engine, p *Prompter, out io.Writer) error {
	fmt.Fprintln(out, "\nПрервано. Сессия остаётся незакрытой (in_progress).")
	restore, err := p.AskYesNo("Восстановить стенд сейчас (resolve-шаги)?", true)
	if err != nil {
		return err
	}
	if !restore {
		fmt.Fprintln(out, "Стенд не восстановлен. Разберитесь перед следующим запуском.")
		return nil
	}
	fctx, cancel := finishContext(nil)
	defer cancel()
	if _, err := eng.Finish(fctx, store.StatusGaveUp); err != nil {
		return err
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Стенд восстановлен, сессия закрыта как gave_up. Время попытки: %s.\n",
		formatSeconds(int(eng.Elapsed().Seconds())))
	return nil
}

// handleActiveSession разбирается с незакрытой сессией при старте run.
func handleActiveSession(st *store.Store, p *Prompter,
	out io.Writer, active *store.Session) error {

	fmt.Fprintf(out, "Найдена незакрытая сессия: сценарий %q, начата %s, подсказок %d.\n",
		active.ScenarioID, active.StartedAt.Format(time.RFC3339), active.HintsUsed)
	fmt.Fprintln(out, "Продолжить её нельзя: состояние прогона (сколько подсказок показано,")
	fmt.Fprintln(out, "время старта) живёт в памяти engine и в базе не сохраняется.")

	reset, err := p.AskYesNo("Закрыть её как reset и начать заново?", true)
	if err != nil {
		return err
	}
	if !reset {
		return contextf(ErrAborted, "сессия %d остаётся незакрытой", active.ID)
	}
	return st.FinishSession(active.ID, store.StatusReset, active.HintsUsed)
}

// newResetCommand пересоздаёт стенд и закрывает активную сессию.
func newResetCommand(opts *rootOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "reset",
		Short: "Пересоздать стенд и закрыть активную сессию",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()

			if err := runCompose(cmd.Context(), out, "down", "-v"); err != nil {
				return err
			}
			if err := runCompose(cmd.Context(), out, "up", "-d"); err != nil {
				return err
			}

			st, err := store.Open(opts.stateDB)
			if err != nil {
				return err
			}
			defer st.Close()

			active, err := st.GetActiveSession()
			if err != nil {
				return err
			}
			if active == nil {
				fmt.Fprintln(out, "Активной сессии нет.")
				return nil
			}
			if err := st.FinishSession(active.ID, store.StatusReset, active.HintsUsed); err != nil {
				return err
			}
			fmt.Fprintf(out, "Сессия %q закрыта как reset.\n", active.ScenarioID)
			return nil
		},
	}
}

// runCompose - административная операция через os/exec, не через Docker SDK.
func runCompose(ctx context.Context, out io.Writer, args ...string) error {
	full := append([]string{"compose"}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// loadScenario загружает каталог и находит сценарий по числовому id или title.
// Имя файла не обязано совпадать с id/title: сценарии ищутся по содержимому.
func loadScenario(dir, ref string) (*scenario.Scenario, error) {
	scs, err := scenario.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	return findScenario(scs, ref)
}

// randomScenarioRef - зарезервированное имя для случайного сценария. Title
// с таким значением запускается только по числовому id.
const randomScenarioRef = "random"

// findScenario принимает числовой id (1, 2, ...), title (replication-lag)
// или random.
func findScenario(scs []*scenario.Scenario, ref string) (*scenario.Scenario, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, contextf(ErrScenarioNotFound, "пустой id/title сценария")
	}
	if ref == randomScenarioRef {
		return pickRandomScenario(scs)
	}

	if id, err := strconv.Atoi(ref); err == nil {
		for _, sc := range scs {
			if sc.ID == id {
				return sc, nil
			}
		}
		return nil, contextf(ErrScenarioNotFound, "сценарий с id %d не найден", id)
	}

	for _, sc := range scs {
		if sc.Title == ref {
			return sc, nil
		}
	}
	return nil, contextf(ErrScenarioNotFound, "сценарий %q не найден (укажите id, title или random)", ref)
}

// pickRandomScenario выбирает один сценарий из загруженного списка.
func pickRandomScenario(scs []*scenario.Scenario) (*scenario.Scenario, error) {
	if len(scs) == 0 {
		return nil, contextf(ErrScenarioNotFound, "нет доступных сценариев для random")
	}
	return scs[rand.IntN(len(scs))], nil
}

// formatSeconds печатает длительность в человекочитаемом виде.
func formatSeconds(sec int) string {
	if sec <= 0 {
		return "0s"
	}
	return (time.Duration(sec) * time.Second).String()
}

// debugLogger - engine.Logger поверх stderr.
type debugLogger struct{ w io.Writer }

func (l debugLogger) Debugf(format string, args ...any) {
	if l.w == nil {
		return
	}
	fmt.Fprintf(l.w, "debug: "+format+"\n", args...)
}
