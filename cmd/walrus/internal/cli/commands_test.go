package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luthorwa/walrus/internal/scenario"
)

// Регрессия: у replication-lag Timeout=45s и PollInterval=2s.
// Прежняя константа 5s была слабее детектора (латентность 15-25s),
// из-за чего Recheck возвращал "исправлено" при живом симптоме.
func TestRecheckTimeout_ReplicationLag(t *testing.T) {
	sc := &scenario.Scenario{
		ID:    1,
		Title: "replication-lag",
		Detect: []scenario.Detect{{
			Type:         "sql",
			Target:       "primary",
			PollInterval: 2 * time.Second,
			Timeout:      45 * time.Second,
		}},
	}
	got := recheckTimeout(sc)
	if got != 45*time.Second {
		t.Fatalf("получено %s, ожидалось 45s (прежняя константа 5s - регрессия)", got)
	}
	if got <= 5*time.Second {
		t.Fatal("recheck снова короче прежней константы - правка откатилась")
	}
}

func TestList_HeaderAndColumns(t *testing.T) {
	dir := t.TempDir()
	const content = `id: 7
title: replication-lag
description: "Репликация отстаёт"
inject:
  - type: shell
    target: primary
    cmd: "echo hi"
detect:
  - type: sql
    target: primary
    query: "SELECT 1"
    expect: "1"
    poll_interval: 1s
`
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(content), 0o600); err != nil {
		t.Fatalf("запись сценария: %v", err)
	}

	buf := &bytes.Buffer{}
	cmd := newListCommand(&rootOptions{
		scenariosDir: dir,
		stateDB:      filepath.Join(dir, "state.db"),
	})
	cmd.SetOut(buf)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("list: %v", err)
	}

	fields := strings.Fields(buf.String())
	wantHeader := []string{"ID", "TITLE", "DESCRIPTION", "BEST"}
	if len(fields) < len(wantHeader)+3 {
		t.Fatalf("слишком короткий вывод: %q", buf.String())
	}
	for i, want := range wantHeader {
		if fields[i] != want {
			t.Fatalf("колонка %d = %q, ожидалось %q (вывод: %q)", i, fields[i], want, buf.String())
		}
	}
	row := fields[len(wantHeader):]
	if row[0] != "7" || row[1] != "replication-lag" {
		t.Fatalf("строка = %v, ожидались id 7 и title replication-lag", row)
	}
	if row[len(row)-1] != "-" {
		t.Fatalf("BEST = %q, ожидался прочерк", row[len(row)-1])
	}
	if !strings.Contains(buf.String(), "Репликация отстаёт") {
		t.Fatalf("в выводе нет description: %q", buf.String())
	}
}

func TestPrintSolution(t *testing.T) {
	sc := &scenario.Scenario{
		Hints: []string{"первая подсказка", "вторая подсказка"},
		Resolve: []scenario.Step{{
			Type:   "sql",
			Target: "primary",
			Query:  "SELECT pg_drop_replication_slot('orphaned_slot_demo')",
		}},
	}

	buf := &bytes.Buffer{}
	printSolution(buf, sc)
	got := buf.String()
	for _, want := range []string{
		"Решение:",
		"Подсказки:",
		"1. первая подсказка",
		"2. вторая подсказка",
		"Команды восстановления",
		"sql -> primary",
		"pg_drop_replication_slot('orphaned_slot_demo')",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("в решении нет %q:\n%s", want, got)
		}
	}
}

func TestFindScenario_ByIDAndTitle(t *testing.T) {
	scs := []*scenario.Scenario{
		{ID: 1, Title: "replication-lag"},
		{ID: 2, Title: "lock-contention"},
	}

	for _, tc := range []struct{ ref, want string }{
		{"1", "replication-lag"},
		{"replication-lag", "replication-lag"},
		{" 2 ", "lock-contention"},
	} {
		sc, err := findScenario(scs, tc.ref)
		if err != nil {
			t.Fatalf("findScenario(%q): %v", tc.ref, err)
		}
		if sc.Title != tc.want {
			t.Fatalf("findScenario(%q) = %q, ожидалось %q", tc.ref, sc.Title, tc.want)
		}
	}

	if _, err := findScenario(scs, "3"); err == nil {
		t.Fatal("несуществующий числовой id должен давать ошибку")
	}
	if _, err := findScenario(scs, "unknown"); err == nil {
		t.Fatal("несуществующий title должен давать ошибку")
	}
	if _, err := findScenario(scs, ""); err == nil {
		t.Fatal("пустая ссылка должна давать ошибку")
	}
}

func TestFindScenario_Random(t *testing.T) {
	scs := []*scenario.Scenario{
		{ID: 1, Title: "replication-lag"},
		{ID: 2, Title: "lock-contention"},
	}

	for i := 0; i < 20; i++ {
		sc, err := findScenario(scs, "random")
		if err != nil {
			t.Fatalf("findScenario(random): %v", err)
		}
		if sc != scs[0] && sc != scs[1] {
			t.Fatalf("random вернул сценарий вне списка: %+v", sc)
		}
	}

	// Один сценарий - random обязан вернуть именно его.
	one := scs[:1]
	sc, err := findScenario(one, "random")
	if err != nil {
		t.Fatalf("findScenario(random) с одним сценарием: %v", err)
	}
	if sc != one[0] {
		t.Fatalf("random вернул %+v, ожидался единственный сценарий", sc)
	}

	if _, err := findScenario(nil, "random"); err == nil {
		t.Fatal("random без сценариев должен давать ошибку")
	}
}

// Отменённый родитель не должен лишать cleanup времени.
func TestFinishContext_FreshAfterCancel(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	cancel()

	ctx, done := finishContext(parent)
	defer done()

	if ctx.Err() != nil {
		t.Fatal("контекст для cleanup не должен быть отменён")
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("ожидался deadline")
	}
	if time.Until(deadline) > finishTimeout+time.Second {
		t.Fatalf("deadline дальше ожидаемого: %s", time.Until(deadline))
	}
}

// Живой родитель сохраняется, бюджет всё равно ограничен.
func TestFinishContext_KeepsParent(t *testing.T) {
	ctx, done := finishContext(context.Background())
	defer done()

	if ctx.Err() != nil {
		t.Fatal("контекст не должен быть отменён")
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("ожидался deadline")
	}
}

func TestFinishContext_NilParent(t *testing.T) {
	ctx, done := finishContext(nil)
	defer done()
	if ctx.Err() != nil {
		t.Fatal("nil-родитель не должен приводить к отменённому контексту")
	}
}
