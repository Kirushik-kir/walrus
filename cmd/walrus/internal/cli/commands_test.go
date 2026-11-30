package cli

import (
	"context"
	"testing"
	"time"

	"github.com/luthorwa/walrus/internal/scenario"
)

// Регрессия: у replication-lag Timeout=45s и PollInterval=2s.
// Прежняя константа 5s была слабее детектора (латентность 15-25s),
// из-за чего Recheck возвращал "исправлено" при живом симптоме.
func TestRecheckTimeout_ReplicationLag(t *testing.T) {
	sc := &scenario.Scenario{
		ID: "replication-lag",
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
