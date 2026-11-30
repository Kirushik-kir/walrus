//go:build integration

// Интеграционные тесты клиента. Требуют поднятого стенда:
//
//	docker compose up -d
//	go test ./internal/docker/ -tags=integration -v -count=1
//
// Без тега integration файл не компилируется в обычный `go test ./...`:
// иначе любой прогон unit-тестов на машине без Docker падал бы.
package docker

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testContainer = "walrus-pg1"
	testNetwork   = "walrus-net"

	pingTimeout  = 10 * time.Second
	queryTimeout = 15 * time.Second
)

// testDSN -- DSN к узлу walrus-pg1 напрямую (порт 5432 с хоста).
func testDSN() string {
	if v := os.Getenv("WALRUS_TEST_DSN"); v != "" {
		return v
	}
	return "postgres://postgres:walrus@localhost:5432/postgres?sslmode=disable"
}

// testPrimaryDSN -- DSN через HAProxy (порт 5000 всегда указывает на текущего
// лидера, независимо от того, кто им стал после failover).
func testPrimaryDSN() string {
	if v := os.Getenv("WALRUS_TEST_PRIMARY_DSN"); v != "" {
		return v
	}
	return "postgres://postgres:walrus@localhost:5000/postgres?sslmode=disable"
}

// newTestClient создаёт клиент и проверяет доступность демона. При отсутствии
// стенда тест падает с внятным сообщением, а не паникует на nil-указателе.
func newTestClient(t *testing.T) *Client {
	t.Helper()

	c, err := NewClient()
	if err != nil {
		t.Fatalf("не удалось создать docker-клиент (DOCKER_HOST=%q): %v", os.Getenv("DOCKER_HOST"), err)
	}
	t.Cleanup(func() {
		if cerr := c.Close(); cerr != nil {
			t.Logf("закрытие клиента: %v", cerr)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("стенд Walrus недоступен, поднимите его (docker compose up -d): %v", err)
	}
	return c
}

// asInt64 приводит числовое значение из pgx к int64.
// pgx v5 отдаёт int4 как int32, int8 как int64, а выражения вроде count(*)
// могут прийти строкой в зависимости от типа результата -- поэтому сравнение
// "напрямую с 1" было бы хрупким.
func asInt64(t *testing.T, v any) int64 {
	t.Helper()

	switch n := v.(type) {
	case int:
		return int64(n)
	case int8:
		return int64(n)
	case int16:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			t.Fatalf("не удалось разобрать %q как число: %v", n, err)
		}
		return parsed
	default:
		t.Fatalf("неожиданный тип значения %T (%v), ожидалось целое", v, v)
		return 0
	}
}

func TestExec_Echo(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	stdout, stderr, exitCode, err := c.Exec(ctx, testContainer, []string{"echo", "hello"})
	if err != nil {
		t.Fatalf("Exec вернул ошибку: %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("exit code = %d, ожидался 0", exitCode)
	}
	if stdout != "hello\n" {
		t.Fatalf("stdout = %q, ожидалось %q", stdout, "hello\n")
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, ожидалась пустая строка", stderr)
	}
}

func TestExec_NonZeroExit(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	_, _, exitCode, err := c.Exec(ctx, testContainer, []string{"sh", "-c", "exit 1"})
	if err != nil {
		t.Fatalf("команда выполнилась, но Exec вернул ошибку: %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("exit code = %d, ожидался 1", exitCode)
	}
}

// TestExec_StderrSeparated проверяет именно демультиплексирование: при
// смешанном потоке "err" попал бы в stdout (или наоборот), и детекторы
// сценариев не смогли бы отличить вывод psql от сообщения об ошибке.
func TestExec_StderrSeparated(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	stdout, stderr, exitCode, err := c.Exec(ctx, testContainer,
		[]string{"sh", "-c", "echo out; echo err >&2"})
	if err != nil {
		t.Fatalf("Exec вернул ошибку: %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("exit code = %d, ожидался 0", exitCode)
	}
	if stdout != "out\n" {
		t.Fatalf("stdout = %q, ожидалось %q", stdout, "out\n")
	}
	if stderr != "err\n" {
		t.Fatalf("stderr = %q, ожидалось %q", stderr, "err\n")
	}
}

func TestExec_ContainerNotFound(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	_, _, exitCode, err := c.Exec(ctx, "walrus-no-such-container", []string{"true"})
	if err == nil {
		t.Fatal("ожидалась ошибка для несуществующего контейнера")
	}
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("ошибка = %v, ожидалась ErrContainerNotFound", err)
	}
	if exitCode != exitCodeUnknown {
		t.Fatalf("exit code = %d, ожидался %d", exitCode, exitCodeUnknown)
	}
}

func TestQueryValue_Simple(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	v, err := c.QueryValue(ctx, testDSN(), "SELECT 1")
	if err != nil {
		t.Fatalf("QueryValue вернул ошибку: %v", err)
	}
	if got := asInt64(t, v); got != 1 {
		t.Fatalf("значение = %d, ожидалось 1", got)
	}
}

func TestQueryValue_NoRows(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	v, err := c.QueryValue(ctx, testDSN(), "SELECT 1 WHERE false")
	if !errors.Is(err, ErrNoRows) {
		t.Fatalf("ошибка = %v, ожидалась ErrNoRows", err)
	}
	if v != nil {
		t.Fatalf("значение = %v, ожидался nil", v)
	}
}

func TestQueryRow_ReplicationStatus(t *testing.T) {
	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()

	row, err := c.QueryRow(ctx, testPrimaryDSN(),
		"SELECT state, sync_state, application_name FROM pg_stat_replication LIMIT 1")
	if err != nil {
		if errors.Is(err, ErrNoRows) {
			// pg_stat_replication пуст, если на момент проверки ни одна реплика
			// ещё не подключилась (bootstrap или только что прошедший failover).
			// Это не дефект клиента -- пропускаем, чтобы стенд не флапал.
			t.Skipf("реплики ещё не подключились к лидеру: %v", err)
		}
		t.Fatalf("QueryRow вернул ошибку: %v", err)
	}

	state, ok := row["state"]
	if !ok {
		t.Fatalf("в строке нет колонки state, ключи: %v", mapKeys(row))
	}
	stateStr, ok := state.(string)
	if !ok {
		t.Fatalf("state имеет тип %T, ожидалась строка", state)
	}
	if !strings.Contains(stateStr, "streaming") && !strings.Contains(stateStr, "catchup") {
		t.Fatalf("state = %q, ожидалось streaming/catchup", stateStr)
	}
	if _, ok := row["application_name"]; !ok {
		t.Fatalf("в строке нет колонки application_name, ключи: %v", mapKeys(row))
	}
}

// TestNetworkRoundTrip проверяет отключение и возврат узла в сеть. По умолчанию
// пропускается: операция на несколько секунд реально изолирует контейнер, и
// при случайном прерывании стенд останется сломанным. Включается осознанно:
//
//	WALRUS_TEST_NETWORK=1 go test ./internal/docker/ -tags=integration -run Network -v
func TestNetworkRoundTrip(t *testing.T) {
	if os.Getenv("WALRUS_TEST_NETWORK") != "1" {
		t.Skip("деструктивный тест: включите WALRUS_TEST_NETWORK=1")
	}

	c := newTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Цель -- haproxy: его отключение не ломает кластер Patroni.
	const target = "walrus-haproxy"

	if err := c.NetworkDisconnect(ctx, testNetwork, target, false); err != nil {
		t.Fatalf("NetworkDisconnect: %v", err)
	}
	// Повторный вызов должен быть идемпотентным.
	if err := c.NetworkDisconnect(ctx, testNetwork, target, false); err != nil {
		t.Fatalf("повторный NetworkDisconnect должен быть no-op, получено: %v", err)
	}

	if err := c.NetworkConnect(ctx, testNetwork, target); err != nil {
		t.Fatalf("NetworkConnect: %v", err)
	}
	if err := c.NetworkConnect(ctx, testNetwork, target); err != nil {
		t.Fatalf("повторный NetworkConnect должен быть no-op, получено: %v", err)
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
