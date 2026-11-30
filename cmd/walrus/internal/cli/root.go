// Package cli связывает слои Walrus в пользовательский интерфейс.
//
// Организация: всё в одном пакете (main + root + команды), без вложенных
// подпакетов. Для трёх команд отдельный уровень вида internal/cli/commands
// был бы лишней иерархией - ровно то, о чём предупреждало ТЗ.
//
// Зависимости: internal/{docker,engine,scenario,store} + cobra. Docker SDK и
// pgx напрямую здесь не используются - только через internal/docker.
package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// Коды возврата процесса.
const (
	exitOK          = 0
	exitError       = 1
	exitInterrupted = 130 // 128 + SIGINT, общепринятое соглашение
)

// options - состояние флагов, разделяемое всеми командами.
type options struct {
	scenariosDir string
	stateDB      string
	projectDir   string
	nodes        []Node
	verbose      bool
}

// newRootCmd собирает дерево команд. Вынесено из Execute, чтобы тесты могли
// обойтись без os.Exit.
func newRootCmd() *cobra.Command {
	opts := &options{}

	root := &cobra.Command{
		Use:   "walrus",
		Short: "Тренажёр для PostgreSQL DBA: сломай стенд и починь",
		Long: "Walrus поднимает лабораторный кластер PostgreSQL + Patroni в Docker,\n" +
			"внедряет сбой по выбранному сценарию и проверяет, заметили ли вы проблему.\n\n" +
			"Типичный цикл:\n" +
			"  walrus list             # какие есть сценарии и рекорды\n" +
			"  walrus run <id>         # сломать стенд и диагностировать\n" +
			"  walrus reset            # пересоздать стенд с нуля",
		// Ошибки печатаем сами в Execute - иначе они дублируются с usage.
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	pf := root.PersistentFlags()
	pf.StringVar(&opts.scenariosDir, "scenarios-dir", "scenarios",
		"каталог с YAML-сценариями")
	pf.StringVar(&opts.stateDB, "state-db", "",
		"путь к SQLite с историей; пусто - значение по умолчанию из internal/store (~/.walrus/state.db)")
	pf.StringVar(&opts.projectDir, "project-dir", ".",
		"каталог с docker-compose.yml (нужен команде reset)")
	pf.BoolVarP(&opts.verbose, "verbose", "v", false,
		"подробный вывод (в том числе нефатальные ошибки опроса в детекторах)")
	pf.StringArray("node", nil,
		"переопределить узел стенда: name=port (можно повторять); по умолчанию walrus-pg1=5432, walrus-pg2=5433, walrus-pg3=5434")

	// Один PersistentPreRunE на всё дерево: разбор узлов нужен и run, и list,
	// и делать это в каждой команде отдельно - дублирование.
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		opts.nodes = DefaultNodes()

		specs, err := cmd.Flags().GetStringArray("node")
		if err != nil {
			return fmt.Errorf("флаг --node: %w", err)
		}
		if len(specs) > 0 {
			nodes, err := parseNodeSpecs(specs)
			if err != nil {
				return err
			}
			opts.nodes = nodes
		}
		return nil
	}

	root.AddCommand(
		newListCmd(opts),
		newRunCmd(opts),
		newResetCmd(opts),
	)
	return root
}

// Execute - единственная функция, которую вызывает main.
func Execute() {
	root := newRootCmd()
	root.SetOut(os.Stdout)
	root.SetErr(os.Stderr)
	root.SetIn(os.Stdin)

	if err := root.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "ошибка: %v\n", err)
		os.Exit(exitCodeFor(err))
	}
	os.Exit(exitOK)
}

// exitCodeFor - чистая функция, покрыта юнит-тестом.
func exitCodeFor(err error) int {
	switch {
	case err == nil:
		return exitOK
	case isContextErr(err):
		return exitInterrupted
	default:
		return exitError
	}
}

// signalContext даёт ctx, который отменяется по Ctrl+C.
//
// Только os.Interrupt: SIGTERM на Windows не определён, а переносимость для
// CLI важнее экзотики. Отмена ctx - это единственный способ, которым CLI
// сообщает движку "пользователь ушёл"; сессию при этом никто не закрывает -
// решение принимает solverLoop/abortAfterInterrupt.
func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt)
}

// parseNodeSpec разбирает "name=port". Покрыта юнит-тестом.
func parseNodeSpec(spec string) (Node, error) {
	name, portStr, ok := strings.Cut(spec, "=")
	if !ok {
		return Node{}, fmt.Errorf("%w: %q (ожидается name=port)", ErrUnknownNode, strings.TrimSpace(spec))
	}

	name = strings.TrimSpace(name)
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if name == "" || err != nil || port < 1 || port > 65535 {
		return Node{}, fmt.Errorf("%w: %q (ожидается name=port, порт 1..65535)",
			ErrUnknownNode, strings.TrimSpace(spec))
	}
	return Node{Container: name, Port: port}, nil
}

// parseNodeSpecs разбирает повторяющийся флаг --node.
func parseNodeSpecs(specs []string) ([]Node, error) {
	nodes := make([]Node, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))

	for _, spec := range specs {
		n, err := parseNodeSpec(spec)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[n.Container]; dup {
			return nil, fmt.Errorf("%w: узел %q указан дважды", ErrUnknownNode, n.Container)
		}
		seen[n.Container] = struct{}{}
		nodes = append(nodes, n)
	}
	return nodes, nil
}
