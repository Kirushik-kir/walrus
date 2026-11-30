package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luthorwa/walrus/internal/store"
)

// -----------------------------------------------------------------------------
// buildDSN
// -----------------------------------------------------------------------------

func TestBuildDSN(t *testing.T) {
	t.Parallel()

	dsn := buildDSN(Node{Container: "walrus-pg2", Port: 5433})

	checks := []struct{ name, want string }{
		{"схема", "postgres://"},
		{"пользователь", labUser + ":" + labPassword + "@"},
		{"хост и порт", "localhost:5433"},
		{"база", "/postgres"},
		{"sslmode", "sslmode=disable"},
		{"application_name", "application_name=walrus"},
	}
	for _, c := range checks {
		if !strings.Contains(dsn, c.want) {
			t.Errorf("%s: DSN %q не содержит %q", c.name, dsn, c.want)
		}
	}
}

func TestBuildDSN_DifferentPorts(t *testing.T) {
	t.Parallel()

	// Порты из docker-compose.yml: 5432/5433/5434 - разные узлы должны давать
	// разные DSN, иначе детектор будет смотреть не на тот сервер.
	seen := make(map[string]struct{}, 3)
	for _, n := range DefaultNodes() {
		dsn := buildDSN(n)
		if _, dup := seen[dsn]; dup {
			t.Fatalf("DSN для %s совпал с другим узлом: %s", n.Container, dsn)
		}
		seen[dsn] = struct{}{}
	}
}

// -----------------------------------------------------------------------------
// Topology
// -----------------------------------------------------------------------------

func TestTopology_DSN(t *testing.T) {
	t.Parallel()

	topo := NewTopology(DefaultNodes())

	t.Run("известный узел", func(t *testing.T) {
		t.Parallel()
		dsn, err := topo.DSN("walrus-pg3")
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if !strings.Contains(dsn, "localhost:5434") {
			t.Errorf("ожидался порт 5434, получено: %s", dsn)
		}
	})

	t.Run("неизвестный узел", func(t *testing.T) {
		t.Parallel()
		_, err := topo.DSN("walrus-pg9")
		if !errors.Is(err, ErrUnknownNode) {
			t.Fatalf("ожидался ErrUnknownNode, получено: %v", err)
		}
		// В сообщении должны быть перечислены известные узлы - иначе
		// пользователь не поймёт, что писать.
		if !strings.Contains(err.Error(), "walrus-pg1") {
			t.Errorf("в ошибке нет списка известных узлов: %v", err)
		}
	})
}

func TestTopology_CopiesInput(t *testing.T) {
	t.Parallel()

	nodes := DefaultNodes()
	topo := NewTopology(nodes)

	nodes[0].Container = "подменённый"
	if !topo.Has("walrus-pg1") {
		t.Error("топология должна хранить копию среза, а не ссылку на него")
	}
}

// -----------------------------------------------------------------------------
// PickRoleNode - ядро резолвинга ролей в узел
// -----------------------------------------------------------------------------

func TestPickRoleNode(t *testing.T) {
	t.Parallel()

	pg1 := Node{Container: "walrus-pg1", Port: 5432}
	pg2 := Node{Container: "walrus-pg2", Port: 5433}
	pg3 := Node{Container: "walrus-pg3", Port: 5434}

	t.Run("primary - первый не в recovery", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{
			{Node: pg1, InRecovery: true},
			{Node: pg2, InRecovery: false},
			{Node: pg3, InRecovery: true},
		}
		got, err := PickRoleNode(probes, targetPrimary)
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if got.Container != "walrus-pg2" {
			t.Errorf("ожидался walrus-pg2, получено %s", got.Container)
		}
	})

	t.Run("replica - первый в recovery", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{
			{Node: pg1, InRecovery: false},
			{Node: pg2, InRecovery: true},
			{Node: pg3, InRecovery: true},
		}
		got, err := PickRoleNode(probes, targetReplica)
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if got.Container != "walrus-pg2" {
			t.Errorf("ожидался walrus-pg2 (первый в порядке probes), получено %s", got.Container)
		}
	})

	t.Run("нерабочие узлы пропускаются", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{
			{Node: pg1, Err: errors.New("connection refused")},
			{Node: pg2, InRecovery: false},
			{Node: pg3, Err: errors.New("timeout")},
		}
		got, err := PickRoleNode(probes, targetPrimary)
		if err != nil {
			t.Fatalf("моргнувший узел не должен ломать резолв: %v", err)
		}
		if got.Container != "walrus-pg2" {
			t.Errorf("ожидался walrus-pg2, получено %s", got.Container)
		}
	})

	t.Run("primary отсутствует", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{
			{Node: pg1, InRecovery: true},
			{Node: pg2, InRecovery: true},
		}
		_, err := PickRoleNode(probes, targetPrimary)
		if !errors.Is(err, ErrNoPrimary) {
			t.Fatalf("ожидался ErrNoPrimary, получено: %v", err)
		}
	})

	t.Run("реплик нет", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{{Node: pg1, InRecovery: false}}
		_, err := PickRoleNode(probes, targetReplica)
		if !errors.Is(err, ErrNoReplica) {
			t.Fatalf("ожидался ErrNoReplica, получено: %v", err)
		}
	})

	t.Run("все узлы недоступны", func(t *testing.T) {
		t.Parallel()
		var probes []Probe
		for _, n := range []Node{pg1, pg2, pg3} {
			probes = append(probes, Probe{Node: n, Err: errors.New("down")})
		}
		if _, err := PickRoleNode(probes, targetPrimary); !errors.Is(err, ErrNoPrimary) {
			t.Fatalf("ожидался ErrNoPrimary, получено: %v", err)
		}
	})

	t.Run("пустой список", func(t *testing.T) {
		t.Parallel()
		if _, err := PickRoleNode(nil, targetPrimary); !errors.Is(err, ErrNoNodes) {
			t.Fatalf("ожидался ErrNoNodes, получено: %v", err)
		}
	})

	t.Run("неизвестная роль", func(t *testing.T) {
		t.Parallel()
		probes := []Probe{{Node: pg1, InRecovery: false}}
		if _, err := PickRoleNode(probes, "leader"); !errors.Is(err, ErrUnknownRole) {
			t.Fatalf("ожидался ErrUnknownRole, получено: %v", err)
		}
	})
}

// -----------------------------------------------------------------------------
// parseInRecovery - терпимость к типу значения
// -----------------------------------------------------------------------------

func TestParseInRecovery(t *testing.T) {
	t.Parallel()

	ok := []struct {
		in   any
		want bool
	}{
		{true, true},
		{false, false},
		{"t", true},
		{"f", false},
		{"true", true},
		{"FALSE", false},
		{" on ", true},
		{[]byte("t"), true},
		{[]byte("f"), false},
		{[]byte("1"), true},
	}
	for _, c := range ok {
		got, err := parseInRecovery(c.in)
		if err != nil {
			t.Errorf("parseInRecovery(%#v): неожиданная ошибка %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseInRecovery(%#v) = %v, ожидалось %v", c.in, got, c.want)
		}
	}

	// NULL и мусор - ошибка, а не "false по умолчанию": молча решить, что
	// узел - primary, дороже, чем упасть.
	for _, bad := range []any{nil, "", "maybe", 1, []byte("??")} {
		if _, err := parseInRecovery(bad); !errors.Is(err, ErrUnexpectedValue) {
			t.Errorf("parseInRecovery(%#v): ожидался ErrUnexpectedValue, получено %v", bad, err)
		}
	}
}

// -----------------------------------------------------------------------------
// parseNodeSpec / parseNodeSpecs - флаг --node
// -----------------------------------------------------------------------------

func TestParseNodeSpec(t *testing.T) {
	t.Parallel()

	n, err := parseNodeSpec("walrus-pg2=5433")
	if err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if n.Container != "walrus-pg2" || n.Port != 5433 {
		t.Errorf("получено %+v", n)
	}

	bad := []string{"walrus-pg2", "=5432", "walrus-pg2=", "walrus-pg2=abc",
		"walrus-pg2=0", "walrus-pg2=70000"}
	for _, spec := range bad {
		if _, err := parseNodeSpec(spec); !errors.Is(err, ErrUnknownNode) {
			t.Errorf("parseNodeSpec(%q): ожидался ErrUnknownNode, получено %v", spec, err)
		}
	}
}

func TestParseNodeSpecs_Duplicate(t *testing.T) {
	t.Parallel()

	_, err := parseNodeSpecs([]string{"walrus-pg1=5432", "walrus-pg1=5433"})
	if !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("ожидался ErrUnknownNode на дубль узла, получено: %v", err)
	}
}

// -----------------------------------------------------------------------------
// findScenarioFile
// -----------------------------------------------------------------------------

func TestFindScenarioFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "replication-lag.yaml"), []byte("id: x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "split-brain.yml"), []byte("id: y"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run(".yaml по id", func(t *testing.T) {
		t.Parallel()
		got, err := findScenarioFile(dir, "replication-lag")
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if filepath.Base(got) != "replication-lag.yaml" {
			t.Errorf("получено %s", got)
		}
	})

	t.Run(".yml по id", func(t *testing.T) {
		t.Parallel()
		got, err := findScenarioFile(dir, "split-brain")
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if filepath.Base(got) != "split-brain.yml" {
			t.Errorf("получено %s", got)
		}
	})

	t.Run("id с расширением", func(t *testing.T) {
		t.Parallel()
		if _, err := findScenarioFile(dir, "replication-lag.yaml"); err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
	})

	t.Run("не найден", func(t *testing.T) {
		t.Parallel()
		_, err := findScenarioFile(dir, "no-such")
		if !errors.Is(err, ErrScenarioNotFound) {
			t.Fatalf("ожидался ErrScenarioNotFound, получено: %v", err)
		}
		if !strings.Contains(err.Error(), "walrus list") {
			t.Errorf("в ошибке нет подсказки про `walrus list`: %v", err)
		}
	})

	t.Run("пустой id", func(t *testing.T) {
		t.Parallel()
		if _, err := findScenarioFile(dir, "   "); !errors.Is(err, ErrScenarioNotFound) {
			t.Fatalf("ожидался ErrScenarioNotFound, получено: %v", err)
		}
	})

	t.Run("каталог вместо файла", func(t *testing.T) {
		t.Parallel()
		if err := os.Mkdir(filepath.Join(dir, "dir-id.yaml"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := findScenarioFile(dir, "dir-id"); !errors.Is(err, ErrScenarioNotFound) {
			t.Fatalf("каталог не должен считаться сценарием, получено: %v", err)
		}
	})
}

// -----------------------------------------------------------------------------
// parseSolverCommand
// -----------------------------------------------------------------------------

func TestParseSolverCommand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in    string
		want  solverAction
		known bool
	}{
		{"hint", actionHint, true},
		{"HINT", actionHint, true},
		{" h ", actionHint, true},
		{"подсказка", actionHint, true},
		{"done", actionDone, true},
		{"готово", actionDone, true},
		{"giveup", actionGiveUp, true},
		{"quit", actionGiveUp, true},
		{"сдаюсь", actionGiveUp, true},
		{"", 0, false},
		{"hint hint", 0, false},
		{"help", 0, false},
	}
	for _, c := range cases {
		got, known := parseSolverCommand(c.in)
		if known != c.known || got != c.want {
			t.Errorf("parseSolverCommand(%q) = (%v, %v), ожидалось (%v, %v)",
				c.in, got, known, c.want, c.known)
		}
	}
}

// -----------------------------------------------------------------------------
// yesNo
// -----------------------------------------------------------------------------

func TestYesNo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		def  bool
		want bool
	}{
		{"y", false, true},
		{"Y", false, true},
		{"да", false, true},
		{"д", false, true},
		{"n", true, false},
		{"нет", true, false},
		{"", true, true},   // Enter = значение по умолчанию
		{"", false, false}, // Enter = значение по умолчанию
		{"что-то", true, true},
		{"что-то", false, false},
	}
	for _, c := range cases {
		if got := yesNo(c.in, c.def); got != c.want {
			t.Errorf("yesNo(%q, %v) = %v, ожидалось %v", c.in, c.def, got, c.want)
		}
	}
}

// -----------------------------------------------------------------------------
// форматирование
// -----------------------------------------------------------------------------

func TestFormatSeconds(t *testing.T) {
	t.Parallel()

	cases := map[int]string{
		0:    "0s",
		42:   "42s",
		59:   "59s",
		60:   "1m00s",
		90:   "1m30s",
		3599: "59m59s",
		3600: "1h00m",
		3661: "1h01m",
		-5:   "0s",
	}
	for in, want := range cases {
		if got := formatSeconds(in); got != want {
			t.Errorf("formatSeconds(%d) = %q, ожидалось %q", in, got, want)
		}
	}
}

func TestFormatBestTime(t *testing.T) {
	t.Parallel()

	if got := formatBestTime(nil); got != "—" {
		t.Errorf("для отсутствующего рекорда ожидалось «—», получено %q", got)
	}

	bt := &store.BestTime{ScenarioID: "x", BestSeconds: 90, HintsUsed: 0,
		AchievedAt: time.Now()}
	if got := formatBestTime(bt); got != "1m30s" {
		t.Errorf("получено %q", got)
	}

	bt.HintsUsed = 2
	if got := formatBestTime(bt); !strings.Contains(got, "2 подсказки") {
		t.Errorf("ожидалась пометка про подсказки, получено %q", got)
	}
}

func TestPluralHints(t *testing.T) {
	t.Parallel()

	cases := map[int]string{
		1:  "1 подсказка",
		2:  "2 подсказки",
		4:  "4 подсказки",
		5:  "5 подсказок",
		11: "11 подсказок",
		12: "12 подсказок",
		21: "21 подсказка",
		22: "22 подсказки",
	}
	for in, want := range cases {
		if got := pluralHints(in); got != want {
			t.Errorf("pluralHints(%d) = %q, ожидалось %q", in, got, want)
		}
	}
}

// -----------------------------------------------------------------------------
// exitCodeFor
// -----------------------------------------------------------------------------

func TestExitCodeFor(t *testing.T) {
	t.Parallel()

	if got := exitCodeFor(nil); got != exitOK {
		t.Errorf("nil: получено %d", got)
	}
	if got := exitCodeFor(errors.New("boom")); got != exitError {
		t.Errorf("обычная ошибка: получено %d", got)
	}
	if got := exitCodeFor(context.Canceled); got != exitInterrupted {
		t.Errorf("отмена: получено %d", got)
	}
	if got := exitCodeFor(context.DeadlineExceeded); got != exitInterrupted {
		t.Errorf("таймаут: получено %d", got)
	}
	// Ошибка, обёрнутая в Run, тоже должна распознаваться.
	wrapped := errors.Join(ErrStepFailed, context.Canceled)
	if got := exitCodeFor(wrapped); got != exitInterrupted {
		t.Errorf("обёрнутая отмена: получено %d", got)
	}
}

// -----------------------------------------------------------------------------
// prompter - единственная интерактивная часть, которую можно проверить
// -----------------------------------------------------------------------------

func TestPrompter_Ask(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	p := newPrompter(strings.NewReader("  привет  \n"), &out)

	got, err := p.Ask("вопрос: ")
	if err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if got != "привет" {
		t.Errorf("ожидалось обрезанное «привет», получено %q", got)
	}
	if !strings.Contains(out.String(), "вопрос: ") {
		t.Errorf("приглашение не напечатано: %q", out.String())
	}
}

func TestPrompter_AskEOF(t *testing.T) {
	t.Parallel()

	p := newPrompter(strings.NewReader(""), &bytes.Buffer{})
	if _, err := p.Ask("> "); !errors.Is(err, io.EOF) {
		t.Fatalf("ожидался io.EOF, получено %v", err)
	}
}

func TestPrompter_Confirm(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	p := newPrompter(strings.NewReader("да\n\nn\n"), &out)

	if got, err := p.Confirm("первый", false); err != nil || !got {
		t.Errorf("«да» -> true: получено (%v, %v)", got, err)
	}
	// Пустая строка = значение по умолчанию.
	if got, err := p.Confirm("второй", true); err != nil || !got {
		t.Errorf("Enter при def=true -> true: получено (%v, %v)", got, err)
	}
	if got, err := p.Confirm("третий", true); err != nil || got {
		t.Errorf("«n» -> false: получено (%v, %v)", got, err)
	}
}

func TestPrompter_Lines(t *testing.T) {
	t.Parallel()

	p := newPrompter(strings.NewReader("hint\ndone\n"), &bytes.Buffer{})
	lines := p.Lines()

	want := []string{"hint", "done"}
	i := 0
	for ln := range lines {
		// EOF - штатное завершение потока, а не ошибка: Lines отправляет
		// его последним элементом и закрывает канал.
		if errors.Is(ln.err, io.EOF) {
			break
		}
		if ln.err != nil {
			t.Fatalf("неожиданная ошибка после %d строк: %v", i, ln.err)
		}
		if i >= len(want) {
			t.Fatalf("лишняя строка: %q", ln.text)
		}
		if ln.text != want[i] {
			t.Errorf("строка %d: получено %q, ожидалось %q", i, ln.text, want[i])
		}
		i++
	}
	if i != len(want) {
		t.Errorf("прочитано %d строк, ожидалось %d", i, len(want))
	}
}

func TestPrompter_ConfirmDefaultOnEOF(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	p := newPrompter(strings.NewReader(""), &out)

	got, err := p.Confirm("вопрос", true)
	if err != nil {
		t.Fatalf("EOF не должен быть ошибкой: %v", err)
	}
	if !got {
		t.Error("при EOF ожидалось значение по умолчанию true")
	}
}
