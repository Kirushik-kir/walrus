package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/luthorwa/walrus/internal/docker"
	"github.com/luthorwa/walrus/internal/scenario"
)

// inRecoveryQuery - единственный запрос, которым определяется роль узла.
const inRecoveryQuery = "SELECT pg_is_in_recovery()"

// debugLogger реализует engine.Logger.
type debugLogger struct {
	w       io.Writer
	enabled bool
}

func (l debugLogger) Debugf(format string, args ...any) {
	if !l.enabled || l.w == nil {
		return
	}
	fmt.Fprintf(l.w, "[debug] "+format+"\n", args...)
}

// stepExecutor реализует engine.Executor поверх internal/docker.Client.
// Отдельного "shell-раннера" через os/exec нет: шаги должны исполняться
// внутри контейнеров, а не на хосте.
type stepExecutor struct {
	client *docker.Client
	topo   Topology
}

func (e *stepExecutor) RunStep(ctx context.Context, step scenario.Step) error {
	switch step.Type {
	case stepTypeShell:
		return e.runShell(ctx, step)
	case stepTypeSQL:
		return e.runSQL(ctx, step)
	default:
		return fmt.Errorf("%w: шаг типа %q", ErrUnsupportedType, step.Type)
	}
}

func (e *stepExecutor) runShell(ctx context.Context, step scenario.Step) error {
	_, stderr, code, err := e.client.Exec(ctx, step.Target, []string{"sh", "-c", step.Cmd})
	if err != nil {
		return fmt.Errorf("%w: shell на %s: %w", ErrStepFailed, step.Target, err)
	}
	if code != 0 {
		msg := firstLine(strings.TrimSpace(stderr))
		if msg == "" {
			return fmt.Errorf("%w: shell на %s завершился с кодом %d",
				ErrStepFailed, step.Target, code)
		}
		return fmt.Errorf("%w: shell на %s завершился с кодом %d: %s",
			ErrStepFailed, step.Target, code, msg)
	}
	return nil
}

func (e *stepExecutor) runSQL(ctx context.Context, step scenario.Step) error {
	dsn, err := e.topo.DSN(step.Target)
	if err != nil {
		return err
	}
	if _, err := e.client.QueryValue(ctx, dsn, step.Query); err != nil {
		// SQL-шаг - побочный эффект (pg_terminate_backend, ALTER SYSTEM ...).
		// "Нет строк" для такого шага не ошибка; настоящую ошибку пробрасываем.
		if errors.Is(err, docker.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("%w: sql на %s: %w", ErrStepFailed, step.Target, err)
	}
	return nil
}

// detectChecker реализует engine.Checker. Engine передаёт Detect уже с
// резолвленным Target (реальное имя контейнера), поэтому топологию здесь
// спрашивать не нужно - только DSN.
type detectChecker struct {
	client *docker.Client
	topo   Topology
}

func (c *detectChecker) Check(ctx context.Context, d scenario.Detect) (string, error) {
	if d.Type != stepTypeSQL {
		return "", fmt.Errorf("%w: детект типа %q", ErrUnsupportedType, d.Type)
	}

	dsn, err := c.topo.DSN(d.Target)
	if err != nil {
		return "", err
	}

	v, err := c.client.QueryValue(ctx, dsn, d.Query)
	if err != nil {
		// В отличие от RunStep, здесь отсутствие строки - не "побочный эффект",
		// а неопределённость: сравнить нечего. Возвращаем ошибку, engine
		// залогирует её и продолжит поллинг.
		return "", fmt.Errorf("детект на %s: %w", d.Target, err)
	}
	return fmt.Sprintf("%v", v), nil
}

// topologyResolver реализует engine.TopologyResolver.
//
// Вызывается движком ПЕРЕД КАЖДЫМ Check: "primary" - это роль, а не адрес,
// после failover за ней другой контейнер. Кеширование имени здесь дало бы
// детектор, смотрящий на бывшую реплику.
type topologyResolver struct {
	client *docker.Client
	topo   Topology
}

func (r *topologyResolver) Resolve(ctx context.Context, target string) (string, error) {
	if err := ctx.Err(); err != nil {
		// Отменённый контекст не должен превращаться в "primary не найден":
		// вызывающий код (движок) различит эти случаи.
		return "", err
	}

	switch target {
	case targetPrimary, targetReplica:
		node, err := PickRoleNode(r.probe(ctx), target)
		if err != nil {
			return "", err
		}
		return node.Container, nil
	case "":
		return "", fmt.Errorf("%w: пустой target", ErrUnknownNode)
	default:
		// Явно заданное имя контейнера: роль резолвить не нужно, но проверить,
		// что такой узел вообще есть в стенде, полезно - иначе шаг упадёт
		// глубоко внутри Docker SDK с невнятным 404.
		if !r.topo.Has(target) {
			return "", fmt.Errorf("%w: %q (известны: %s)",
				ErrUnknownNode, target, r.topo.knownNodes())
		}
		return target, nil
	}
}

// probe опрашивает все узлы последовательно. Три узла по одному запросу с
// уже открытым пулом - это единицы миллисекунд; параллельность здесь дала бы
// выигрыш в пределах шума и лишнюю сложность.
func (r *topologyResolver) probe(ctx context.Context) []Probe {
	nodes := r.topo.Nodes()
	probes := make([]Probe, 0, len(nodes))

	for _, n := range nodes {
		p := Probe{Node: n}
		v, err := r.client.QueryValue(ctx, buildDSN(n), inRecoveryQuery)
		switch {
		case err != nil:
			p.Err = err
		default:
			inRec, perr := parseInRecovery(v)
			if perr != nil {
				p.Err = perr
			} else {
				p.InRecovery = inRec
			}
		}
		probes = append(probes, p)
	}
	return probes
}

// firstLine обрезает stderr до первой строки: docker exec отдаёт весь поток,
// а в сообщение об ошибке он не влезет.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
