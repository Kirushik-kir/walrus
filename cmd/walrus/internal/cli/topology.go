package cli

import (
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Роли, которыми оперируют сценарии в Step.Target / Detect.Target, и типы
// шагов. Продублированы локальными константами, чтобы пакет не зависел от
// того, экспортирует ли их internal/scenario: если экспортирует, замена
// делается в одном месте.
const (
	targetPrimary = "primary"
	targetReplica = "replica"

	stepTypeShell = "shell"
	stepTypeSQL   = "sql"
)

// Лабораторные креденшелы: зеркалят provisioning/ansible/group_vars/all.yml
// (walrus_superuser_name / walrus_superuser_password). Стенд локальный,
// прятать эти значения смысла нет - иначе ломается "git clone -> up".
const (
	labUser     = "postgres"
	labPassword = "walrus"
	labDatabase = "postgres"
	labHost     = "localhost"
)

// Node - участник кластера: имя контейнера и порт, проброшенный на ХОСТ.
type Node struct {
	Container string
	Port      int
}

// DefaultNodes - маппинг из docker-compose.yml, секции pg1..pg3:
//
//	walrus-pg1 -> 5432:5432
//	walrus-pg2 -> 5433:5432
//	walrus-pg3 -> 5434:5432
//
// HAProxy (5000/5001) сознательно не используется: детектор должен видеть
// конкретный узел, а не "текущий лидер" за балансировщиком.
func DefaultNodes() []Node {
	return []Node{
		{Container: "walrus-pg1", Port: 5432},
		{Container: "walrus-pg2", Port: 5433},
		{Container: "walrus-pg3", Port: 5434},
	}
}

// Topology - таблица "имя контейнера -> DSN на хосте".
type Topology struct {
	nodes []Node
}

// NewTopology хранит копию среза: вызывающий код не должен уметь
// переписать топологию из-под работающего движка.
func NewTopology(nodes []Node) Topology {
	cp := make([]Node, len(nodes))
	copy(cp, nodes)
	return Topology{nodes: cp}
}

func (t Topology) Nodes() []Node {
	cp := make([]Node, len(t.nodes))
	copy(cp, t.nodes)
	return cp
}

func (t Topology) Has(container string) bool {
	_, ok := t.node(container)
	return ok
}

func (t Topology) node(container string) (Node, bool) {
	for _, n := range t.nodes {
		if n.Container == container {
			return n, true
		}
	}
	return Node{}, false
}

// DSN строит строку подключения к узлу по имени контейнера.
func (t Topology) DSN(container string) (string, error) {
	n, ok := t.node(container)
	if !ok {
		return "", fmt.Errorf("%w: %q (известны: %s)", ErrUnknownNode, container, t.knownNodes())
	}
	return buildDSN(n), nil
}

func (t Topology) knownNodes() string {
	names := make([]string, 0, len(t.nodes))
	for _, n := range t.nodes {
		names = append(names, n.Container)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// buildDSN - чистая функция, покрыта юнит-тестом.
func buildDSN(n Node) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(labUser, labPassword),
		Host:   net.JoinHostPort(labHost, strconv.Itoa(n.Port)),
		Path:   "/" + labDatabase,
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	q.Set("application_name", "walrus")
	u.RawQuery = q.Encode()
	return u.String()
}

// Probe - результат опроса одного узла на роль.
type Probe struct {
	Node       Node
	InRecovery bool
	Err        error
}

// PickRoleNode выбирает узел под запрошенную роль. Чистая функция: никакого
// ввода-вывода, поэтому тестируется без докера и без Postgres.
//
// Семантика:
//   - узел с Err != nil игнорируется: моргнувший узел не должен ломать резолв,
//     пока живы остальные;
//   - primary - первый узел, ответивший pg_is_in_recovery() = false;
//   - replica - первый узел, ответивший true;
//   - порядок probes = приоритет (pg1 -> pg2 -> pg3), поэтому при нескольких
//     кандидатах результат детерминирован.
func PickRoleNode(probes []Probe, role string) (Node, error) {
	if len(probes) == 0 {
		return Node{}, fmt.Errorf("%w: список узлов пуст", ErrNoNodes)
	}

	switch role {
	case targetPrimary:
		for _, p := range probes {
			if p.Err == nil && !p.InRecovery {
				return p.Node, nil
			}
		}
		return Node{}, fmt.Errorf(
			"%w: ни один из %d узлов не ответил pg_is_in_recovery()=false", ErrNoPrimary, len(probes))
	case targetReplica:
		for _, p := range probes {
			if p.Err == nil && p.InRecovery {
				return p.Node, nil
			}
		}
		return Node{}, fmt.Errorf(
			"%w: все доступные узлы либо primary, либо недоступны", ErrNoReplica)
	default:
		return Node{}, fmt.Errorf("%w: %q", ErrUnknownRole, role)
	}
}

// parseInRecovery приводит значение pg_is_in_recovery() к bool. pgx обычно
// отдаёт bool, но драйвер может вернуть строку или []byte - на этот случай
// разбор терпимый. Непонятное значение - ошибка, а не "false по умолчанию":
// молча решить, что узел - primary, дороже, чем упасть.
func parseInRecovery(v any) (bool, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case []byte:
		return parseInRecovery(string(x))
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "t", "true", "1", "on", "yes", "y":
			return true, nil
		case "f", "false", "0", "off", "no", "n":
			return false, nil
		}
	}
	return false, fmt.Errorf("%w: %v (тип %T)", ErrUnexpectedValue, v, v)
}
