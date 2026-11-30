package cli

import (
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/luthorwa/walrus/internal/scenario"
)

// DefaultNodes - лабораторный стенд: имя контейнера -> хостовый порт.
//
// Порты соответствуют пробросу из provisioning/docker-compose.yml
// (5432/5433/5434), креды - laboratory из group_vars/all.yml.
// HAProxy (5000/5001) сознательно не используется: детектор обязан смотреть
// на конкретный узел, а не на текущего лидера за балансировщиком.
var DefaultNodes = map[string]int{
	"walrus-pg1": 5432,
	"walrus-pg2": 5433,
	"walrus-pg3": 5434,
}

const (
	defaultDBUser     = "postgres"
	defaultDBPassword = "postgres"
	defaultDBName     = "postgres"
	defaultDBHost     = "localhost"
	defaultConnectSec = 5

	roleNamePrimary = "primary"
	roleNameReplica = "replica"

	// fallbackRecheckTimeout - страховка для сценария без detect.
	fallbackRecheckTimeout = 30 * time.Second
	// recheckPollFactor: сколько тиков поллинга должен покрыть Recheck,
	// если у detect не задан Timeout (0 = "без предела" по контракту engine).
	recheckPollFactor = 5
)

// nodeNames возвращает имена узлов в стабильном порядке.
func nodeNames(nodes map[string]int) []string {
	out := make([]string, 0, len(nodes))
	for name := range nodes {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// parseNodeOverrides применяет флаги --node name=port поверх DefaultNodes.
func parseNodeOverrides(specs []string) (map[string]int, error) {
	nodes := make(map[string]int, len(DefaultNodes)+len(specs))
	for name, port := range DefaultNodes {
		nodes[name] = port
	}
	for _, spec := range specs {
		idx := strings.LastIndex(spec, "=")
		if idx <= 0 || idx == len(spec)-1 {
			return nil, contextf(ErrNodeNotFound, "ожидалось имя=порт, получено %q", spec)
		}
		name := strings.TrimSpace(spec[:idx])
		port, err := strconv.Atoi(strings.TrimSpace(spec[idx+1:]))
		if err != nil || port <= 0 || port > 65535 {
			return nil, contextf(ErrNodeNotFound, "некорректный порт в %q", spec)
		}
		nodes[name] = port
	}
	return nodes, nil
}

// nodePort возвращает хостовый порт для контейнера.
func nodePort(nodes map[string]int, containerName string) (int, error) {
	port, ok := nodes[containerName]
	if !ok {
		return 0, contextf(ErrNodeNotFound, "контейнер %q не описан в карте узлов (известны: %s)",
			containerName, strings.Join(nodeNames(nodes), ", "))
	}
	return port, nil
}

// dsnFor строит DSN к узлу через проброшенный с хоста порт.
func dsnFor(nodes map[string]int, containerName string) (string, error) {
	port, err := nodePort(nodes, containerName)
	if err != nil {
		return "", err
	}
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(defaultDBUser, defaultDBPassword),
		Host:   net.JoinHostPort(defaultDBHost, strconv.Itoa(port)),
		Path:   "/" + defaultDBName,
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	q.Set("connect_timeout", strconv.Itoa(defaultConnectSec))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// recheckTimeout выводит таймаут "проверки перед solved" из характеристик
// сценария: max(detect.Timeout, detect.PollInterval*5) по всем detect.
func recheckTimeout(sc *scenario.Scenario) time.Duration {
	if sc == nil {
		return fallbackRecheckTimeout
	}
	var out time.Duration
	for _, d := range sc.Detect {
		candidate := d.PollInterval * recheckPollFactor
		if d.Timeout > candidate {
			candidate = d.Timeout
		}
		if candidate > out {
			out = candidate
		}
	}
	if out <= 0 {
		return fallbackRecheckTimeout
	}
	return out
}

// isRoleTarget сообщает, является ли target ролью, а не именем контейнера.
func isRoleTarget(target string) bool {
	return target == roleNamePrimary || target == roleNameReplica
}
