// Package docker предоставляет доступ к лабораторному стенду Walrus двумя
// независимыми способами:
//
//  1. Docker Engine API -- выполнение команд внутри контейнеров стенда (Exec)
//     и управление сетевыми подключениями (NetworkConnect / NetworkDisconnect)
//     для сценариев с обрывом связи между узлами. Никакого os/exec "docker",
//     только типизированный HTTP-клиент: он же работает с DOCKER_HOST,
//     TLS-контекстами и не зависит от установленного в PATH CLI.
//
//  2. SQL по сети -- запросы к PostgreSQL-узлам через проброшенные с хоста
//     порты (pgx/pgxpool). psql внутри контейнера не используется сознательно:
//     проверка состояния не должна зависеть от того, жив ли демон на узле и
//     работает ли там docker exec.
//
// Пакет не задаёт таймаутов сам: каждый вызов обязан получить
// context.Context с deadline от вызывающего кода (движка сценариев). Иначе
// polling-цикл в детекторе повиснет навсегда.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Ошибки уровня пакета. Все обёрнуты через %w, проверяются через errors.Is.
// Транспортные ошибки Docker SDK и pgx сохраняются в цепочке -- их текст нужен
// диагностике сценария, поэтому не теряем исходную ошибку нигде.
var (
	ErrDockerUnavailable = errors.New("docker: демон недоступен")
	ErrContainerNotFound = errors.New("docker: контейнер не найден")
	ErrNetworkNotFound   = errors.New("docker: сеть не найдена")
	ErrExecFailed        = errors.New("docker: ошибка выполнения команды")
	ErrNetworkOperation  = errors.New("docker: ошибка операции с сетью")
	ErrQueryFailed       = errors.New("docker: ошибка SQL-запроса")
	ErrNoRows            = errors.New("docker: запрос не вернул строк")
	ErrInvalidArgument   = errors.New("docker: неверный аргумент")
	ErrClosed            = errors.New("docker: клиент закрыт")
)

// exitCodeUnknown возвращается, когда реальный код выхода получить невозможно
// (обрыв транспорта, отмена контекста, упавший exec-процесс).
const exitCodeUnknown = -1

// Client -- единая точка доступа к стенду: Docker Engine API + кеш пулов pgx.
//
// Безопасен для конкурентного использования: пулы защищены мьютексом,
// Docker-клиент потокобезопасен по контракту SDK.
type Client struct {
	cli *client.Client

	mu     sync.Mutex
	pools  map[string]*pgxpool.Pool
	closed bool
}

// NewClient создаёт клиент из переменных окружения (DOCKER_HOST,
// DOCKER_TLS_VERIFY, DOCKER_CERT_PATH) с согласованием версии API.
//
// Согласование версии (WithAPIVersionNegotiation) важно: стенд может быть
// поднят на Docker 26, а CLI собран против SDK 27 -- без него запросы упадут
// на несовпадении версии API.
func NewClient() (*Client, error) {
	cli, err := client.NewClientWithOpts(
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: создание клиента: %w", ErrDockerUnavailable, err)
	}

	return &Client{
		cli:   cli,
		pools: make(map[string]*pgxpool.Pool),
	}, nil
}

// Ping проверяет доступность демона. Используется при старте агента и в
// интеграционных тестах, чтобы отличить "стенд не поднят" от "команда упала".
func (c *Client) Ping(ctx context.Context) error {
	if _, err := c.cli.Ping(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrDockerUnavailable, err)
	}
	return nil
}

// Close закрывает Docker-клиент и все закешированные пулы соединений.
// Ошибки отдельных закрытий объединяются (errors.Join), чтобы одна упавшая
// часть не скрывала остальные.
func (c *Client) Close() error {
	c.mu.Lock()
	pools := make([]*pgxpool.Pool, 0, len(c.pools))
	for _, p := range c.pools {
		pools = append(pools, p)
	}
	c.pools = nil
	c.closed = true
	c.mu.Unlock()

	var errs []error
	for _, p := range pools {
		p.Close() // pgxpool.Close не возвращает ошибку: соединения просто закрываются
	}
	if err := c.cli.Close(); err != nil {
		errs = append(errs, fmt.Errorf("%w: закрытие docker-клиента: %w", ErrDockerUnavailable, err))
	}
	return errors.Join(errs...)
}

// -----------------------------------------------------------------------------
// Docker Engine API
// -----------------------------------------------------------------------------

// Exec выполняет команду внутри контейнера и возвращает раздельные stdout и
// stderr, а также реальный код выхода.
//
// Поток демон мультиплексирует (8-байтовый заголовок кадра на каждый чанк),
// поэтому читать его напрямую нельзя -- смешаются stdout и stderr. Разделение
// делает stdcopy.StdCopy, который требует Tty=false: при Tty=true демон отдаёт
// сырой поток без заголовков и демультиплексировать нечего.
//
// Ненулевой код выхода НЕ является ошибкой: команда успешно выполнена и просто
// вернула 1/127/etc. err != nil означает, что результат получить не удалось
// (нет контейнера, упал транспорт, истёк контекст).
func (c *Client) Exec(ctx context.Context, containerName string, cmd []string) (stdout, stderr string, exitCode int, err error) {
	if strings.TrimSpace(containerName) == "" {
		return "", "", exitCodeUnknown, fmt.Errorf("%w: пустое имя контейнера", ErrInvalidArgument)
	}
	if len(cmd) == 0 {
		return "", "", exitCodeUnknown, fmt.Errorf("%w: пустая команда для %q", ErrInvalidArgument, containerName)
	}

	// Явно проверяем существование контейнера: без этого ошибка будет
	// получена от ContainerExecCreate в виде малоинформативного 404.
	if _, err := c.resolveContainerID(ctx, containerName); err != nil {
		return "", "", exitCodeUnknown, err
	}

	createResp, err := c.cli.ContainerExecCreate(ctx, containerName, container.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false, // критично для демультиплексирования, см. комментарий выше
		Cmd:          cmd,
	})
	if err != nil {
		if errdefs.IsConflict(err) {
			return "", "", exitCodeUnknown, fmt.Errorf(
				"%w: контейнер %q не запущен: %w", ErrExecFailed, containerName, err)
		}
		return "", "", exitCodeUnknown, fmt.Errorf(
			"%w: создание exec в %q: %w", ErrExecFailed, containerName, err)
	}

	attach, err := c.cli.ContainerExecAttach(ctx, createResp.ID, container.ExecAttachOptions{Tty: false})
	if err != nil {
		return "", "", exitCodeUnknown, fmt.Errorf(
			"%w: подключение к exec в %q: %w", ErrExecFailed, containerName, err)
	}
	defer attach.Close()

	var outBuf, errBuf bytes.Buffer

	// Копирование блокируется на сетевом чтении, поэтому выполняется в
	// отдельной горутине: иначе отмена контекста не прервёт зависший exec.
	// При ctx.Done() закрываем hijacked-соединение -- это разблокирует
	// stdcopy, после чего горутина гарантированно завершится.
	done := make(chan error, 1)
	go func() {
		_, cerr := stdcopy.StdCopy(&outBuf, &errBuf, attach.Reader)
		done <- cerr
	}()

	select {
	case <-ctx.Done():
		attach.Close()
		<-done
		return outBuf.String(), errBuf.String(), exitCodeUnknown, fmt.Errorf(
			"%w: exec в %q прерван: %w", ErrExecFailed, containerName, ctx.Err())
	case cerr := <-done:
		if cerr != nil {
			return outBuf.String(), errBuf.String(), exitCodeUnknown, fmt.Errorf(
				"%w: чтение потока exec из %q: %w", ErrExecFailed, containerName, cerr)
		}
	}

	// Код выхода известен только после завершения процесса -- узнаём его
	// отдельным вызовом, как и требует Engine API.
	inspect, err := c.cli.ContainerExecInspect(ctx, createResp.ID)
	if err != nil {
		return outBuf.String(), errBuf.String(), exitCodeUnknown, fmt.Errorf(
			"%w: получение кода выхода exec в %q: %w", ErrExecFailed, containerName, err)
	}

	return outBuf.String(), errBuf.String(), inspect.ExitCode, nil
}

// NetworkDisconnect отключает контейнер от сети -- основа сценариев с обрывом
// связи между узлами (аналог физически выдернутого кабеля).
//
// Идемпотентен: если контейнер уже отключён, возвращает nil. Без этого
// повторный вызов из сценария падал бы на "container is not connected", и
// детектор не смог бы отличить норму от реальной проблемы.
// force=true принудительно отключает контейнер с активными соединениями.
func (c *Client) NetworkDisconnect(ctx context.Context, networkName, containerName string, force bool) error {
	networkID, err := c.resolveNetworkID(ctx, networkName)
	if err != nil {
		return err
	}
	containerID, err := c.resolveContainerID(ctx, containerName)
	if err != nil {
		return err
	}

	connected, err := c.isConnected(ctx, networkID, containerID)
	if err != nil {
		return err
	}
	if !connected && !force {
		return nil // уже отключён -- операция выполнена
	}

	if err := c.cli.NetworkDisconnect(ctx, networkID, containerID, force); err != nil {
		if force && !connected {
			return nil // отключать нечего, force не должен превращаться в ошибку
		}
		return fmt.Errorf("%w: отключение %q от %q: %w",
			ErrNetworkOperation, containerName, networkName, err)
	}
	return nil
}

// NetworkConnect подключает контейнер к сети -- возврат узла в строй.
//
// Идемпотентен по той же причине: повторное подключение к сети, к которой
// контейнер уже подключён, не является ошибкой сценария.
func (c *Client) NetworkConnect(ctx context.Context, networkName, containerName string) error {
	networkID, err := c.resolveNetworkID(ctx, networkName)
	if err != nil {
		return err
	}
	containerID, err := c.resolveContainerID(ctx, containerName)
	if err != nil {
		return err
	}

	connected, err := c.isConnected(ctx, networkID, containerID)
	if err != nil {
		return err
	}
	if connected {
		return nil // уже подключён
	}

	if err := c.cli.NetworkConnect(ctx, networkID, containerID, nil); err != nil {
		return fmt.Errorf("%w: подключение %q к %q: %w",
			ErrNetworkOperation, containerName, networkName, err)
	}
	return nil
}

// resolveContainerID превращает имя/ID контейнера в ID, попутно проверяя его
// существование и давая понятную ошибку вместо сырого 404 от API.
func (c *Client) resolveContainerID(ctx context.Context, nameOrID string) (string, error) {
	if strings.TrimSpace(nameOrID) == "" {
		return "", fmt.Errorf("%w: пустое имя контейнера", ErrInvalidArgument)
	}

	inspected, err := c.cli.ContainerInspect(ctx, nameOrID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return "", fmt.Errorf("%w: %q: %w", ErrContainerNotFound, nameOrID, err)
		}
		return "", fmt.Errorf("%w: инспекция контейнера %q: %w", ErrExecFailed, nameOrID, err)
	}
	return inspected.ID, nil
}

// resolveNetworkID аналогично резолвит имя сети в её ID.
func (c *Client) resolveNetworkID(ctx context.Context, nameOrID string) (string, error) {
	if strings.TrimSpace(nameOrID) == "" {
		return "", fmt.Errorf("%w: пустое имя сети", ErrInvalidArgument)
	}

	inspected, err := c.cli.NetworkInspect(ctx, nameOrID, network.InspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return "", fmt.Errorf("%w: %q: %w", ErrNetworkNotFound, nameOrID, err)
		}
		return "", fmt.Errorf("%w: инспекция сети %q: %w", ErrNetworkOperation, nameOrID, err)
	}
	return inspected.ID, nil
}

// isConnected проверяет членство контейнера в сети по её Inspect-представлению.
func (c *Client) isConnected(ctx context.Context, networkID, containerID string) (bool, error) {
	inspected, err := c.cli.NetworkInspect(ctx, networkID, network.InspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, fmt.Errorf("%w: %q: %w", ErrNetworkNotFound, networkID, err)
		}
		return false, fmt.Errorf("%w: инспекция сети %q: %w", ErrNetworkOperation, networkID, err)
	}
	_, ok := inspected.Containers[containerID]
	return ok, nil
}

// -----------------------------------------------------------------------------
// SQL по сети
// -----------------------------------------------------------------------------

// pool возвращает пул для dsn, создавая его при первом обращении.
//
// Пулы кешируются сознательно: детекторы опрашивают кластер в цикле (polling
// каждые 1-2 секунды при ожидании failover), и создание пула на каждый вызов
// означало бы новый TCP-handshake + auth + backend-процесс в PostgreSQL.
// pgxpool.New не открывает соединения немедленно (MinConns=0), поэтому
// создание пула -- дешёвая операция, можно делать под мьютексом.
func (c *Client) pool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("%w: пустой DSN", ErrInvalidArgument)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, fmt.Errorf("%w: пул для %s", ErrClosed, redactDSN(dsn))
	}
	if p, ok := c.pools[dsn]; ok {
		return p, nil
	}

	p, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: пул для %s: %w", ErrQueryFailed, redactDSN(dsn), err)
	}
	c.pools[dsn] = p
	return p, nil
}

// QueryValue выполняет запрос и возвращает значение первой колонки первой
// строки. Используется в однозначных проверках ("SELECT pg_is_in_recovery()").
//
// Если строк нет -- возвращает ErrNoRows (обёрнутую), а не nil: детектор должен
// отличать "запрос вернул NULL" от "запрос не вернул ничего", это разные
// состояния кластера (например pg_stat_replication пуст, пока реплики
// не подключились).
func (c *Client) QueryValue(ctx context.Context, dsn string, query string, args ...any) (any, error) {
	p, err := c.pool(ctx, dsn)
	if err != nil {
		return nil, err
	}

	rows, err := p.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrQueryFailed, redactDSN(dsn), err)
	}
	// pgx v5 при Close дочитывает остаток результата и освобождает соединение,
	// поэтому первая строка читается без специальных ухищрений.
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrQueryFailed, redactDSN(dsn), err)
		}
		return nil, fmt.Errorf("%w: %s", ErrNoRows, redactDSN(dsn))
	}

	values, err := rows.Values()
	if err != nil {
		return nil, fmt.Errorf("%w: %s: разбор строки: %w", ErrQueryFailed, redactDSN(dsn), err)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("%w: %s: строка без колонок", ErrNoRows, redactDSN(dsn))
	}
	return values[0], nil
}

// QueryRow выполняет запрос и возвращает первую строку целиком как
// map[имя_колонки]значение -- для детекторов, которым нужны несколько полей
// сразу (state + write_lag + replay_lag из pg_stat_replication).
//
// Имена колонок берутся из FieldDescriptions, то есть совпадают с тем, что
// вернул сервер, включая псевдонимы из AS.
func (c *Client) QueryRow(ctx context.Context, dsn string, query string, args ...any) (map[string]any, error) {
	p, err := c.pool(ctx, dsn)
	if err != nil {
		return nil, err
	}

	rows, err := p.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrQueryFailed, redactDSN(dsn), err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrQueryFailed, redactDSN(dsn), err)
		}
		return nil, fmt.Errorf("%w: %s", ErrNoRows, redactDSN(dsn))
	}

	values, err := rows.Values()
	if err != nil {
		return nil, fmt.Errorf("%w: %s: разбор строки: %w", ErrQueryFailed, redactDSN(dsn), err)
	}
	fields := rows.FieldDescriptions()
	if len(fields) != len(values) {
		return nil, fmt.Errorf("%w: %s: колонок %d, значений %d",
			ErrQueryFailed, redactDSN(dsn), len(fields), len(values))
	}

	result := make(map[string]any, len(fields))
	for i, fd := range fields {
		result[fd.Name] = values[i]
	}
	return result, nil
}

// redactDSN вырезает пароль из DSN перед попаданием строки в текст ошибки:
// ошибки уходят в лог сценария и в отчёт пользователю, пароль лаборатории там
// не нужен. Невалидный DSN возвращается как есть -- лучше потерять маскировку,
// чем исходную ошибку подключения.
func redactDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn
	}
	if _, hasPassword := u.User.Password(); hasPassword {
		u.User = url.UserPassword(u.User.Username(), "xxxxx")
	}
	return u.Redacted()
}
