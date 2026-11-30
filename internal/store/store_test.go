package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openTestStore открывает in-memory хранилище и закрывает его по завершении теста.
func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(memoryDSN)
	if err != nil {
		t.Fatalf("Open(%q): %v", memoryDSN, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// --- Open / Close -----------------------------------------------------------

func TestOpen_DefaultPath_CreatesStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // windows

	s, err := Open("")
	if err != nil {
		t.Fatalf("Open(\"\"): %v", err)
	}
	defer func() { _ = s.Close() }()

	want := filepath.Join(home, stateDirName, stateFileName)
	if s.Path() != want {
		t.Fatalf("Path() = %q, ожидалось %q", s.Path(), want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("файл БД не создан: %v", err)
	}
}

func TestOpen_CustomPath_CreatesParentDirs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deep", "state.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	defer func() { _ = s.Close() }()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("файл БД не создан: %v", err)
	}
}

func TestOpen_Memory_AppliesSchema(t *testing.T) {
	s := openTestStore(t)
	// Схема применена, если запросы к обеим таблицам не падают.
	if _, err := s.GetActiveSession(); err != nil {
		t.Fatalf("GetActiveSession на пустой БД: %v", err)
	}
	if _, err := s.GetBestTime("нет-такого"); err != nil {
		t.Fatalf("GetBestTime на пустой БД: %v", err)
	}
}

func TestClose_Idempotent(t *testing.T) {
	s, err := Open(memoryDSN)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("первый Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("повторный Close должен быть no-op, получено: %v", err)
	}
}

func TestClosedStore_ReturnsErrClosed(t *testing.T) {
	s, err := Open(memoryDSN)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := s.StartSession("scn"); !errors.Is(err, ErrClosed) {
		t.Errorf("StartSession: ожидался ErrClosed, получено %v", err)
	}
	if err := s.FinishSession(1, StatusSolved, 0); !errors.Is(err, ErrClosed) {
		t.Errorf("FinishSession: ожидался ErrClosed, получено %v", err)
	}
	if _, err := s.GetActiveSession(); !errors.Is(err, ErrClosed) {
		t.Errorf("GetActiveSession: ожидался ErrClosed, получено %v", err)
	}
	if _, err := s.RecordBestTime("scn", 10, 0); !errors.Is(err, ErrClosed) {
		t.Errorf("RecordBestTime: ожидался ErrClosed, получено %v", err)
	}
	if _, err := s.GetBestTime("scn"); !errors.Is(err, ErrClosed) {
		t.Errorf("GetBestTime: ожидался ErrClosed, получено %v", err)
	}
}

// --- StartSession / GetActiveSession ----------------------------------------

func TestStartSession_ThenGetActiveSession(t *testing.T) {
	s := openTestStore(t)

	before := time.Now().Add(-time.Second)
	id, err := s.StartSession("scn-1")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if id <= 0 {
		t.Fatalf("id = %d, ожидался положительный", id)
	}

	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil {
		t.Fatal("ожидалась активная сессия, получен nil")
	}
	if active.ID != id {
		t.Errorf("ID = %d, ожидался %d", active.ID, id)
	}
	if active.ScenarioID != "scn-1" {
		t.Errorf("ScenarioID = %q, ожидался %q", active.ScenarioID, "scn-1")
	}
	if active.Status != StatusInProgress {
		t.Errorf("Status = %q, ожидался %q", active.Status, StatusInProgress)
	}
	if active.FinishedAt != nil {
		t.Errorf("FinishedAt = %v, ожидался nil", active.FinishedAt)
	}
	if active.HintsUsed != 0 {
		t.Errorf("HintsUsed = %d, ожидался 0", active.HintsUsed)
	}
	if active.StartedAt.Before(before) || active.StartedAt.After(time.Now().Add(time.Second)) {
		t.Errorf("StartedAt = %v, вне разумного интервала", active.StartedAt)
	}
}

func TestStartSession_TrimsScenarioID(t *testing.T) {
	s := openTestStore(t)

	if _, err := s.StartSession("  scn-trim  "); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil || active.ScenarioID != "scn-trim" {
		t.Fatalf("ScenarioID = %+v, ожидался %q", active, "scn-trim")
	}
}

func TestStartSession_InvalidArgs(t *testing.T) {
	s := openTestStore(t)

	for _, scenarioID := range []string{"", "   ", "\t\n"} {
		if _, err := s.StartSession(scenarioID); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("StartSession(%q): ожидался ErrInvalidArgument, получено %v", scenarioID, err)
		}
	}
}

func TestGetActiveSession_None(t *testing.T) {
	s := openTestStore(t)

	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active != nil {
		t.Fatalf("ожидался nil, получено %+v", active)
	}
}

func TestGetActiveSession_PicksLatestUnfinished(t *testing.T) {
	s := openTestStore(t)

	firstID, err := s.StartSession("scn-a")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	secondID, err := s.StartSession("scn-b")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil {
		t.Fatal("ожидалась активная сессия, получен nil")
	}
	if active.ID != secondID {
		t.Errorf("ID = %d, ожидалась последняя сессия %d (первая: %d)", active.ID, secondID, firstID)
	}
}

func TestGetActiveSession_SkipsFinishedSessions(t *testing.T) {
	s := openTestStore(t)

	firstID, err := s.StartSession("scn-a")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if err := s.FinishSession(firstID, StatusSolved, 1); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}

	secondID, err := s.StartSession("scn-b")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil || active.ID != secondID {
		t.Fatalf("ожидалась сессия %d, получено %+v", secondID, active)
	}

	if err := s.FinishSession(secondID, StatusGaveUp, 0); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	active, err = s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active != nil {
		t.Fatalf("ожидался nil после завершения всех сессий, получено %+v", active)
	}
}

// --- FinishSession ----------------------------------------------------------

func TestFinishSession_ClosesActiveSession(t *testing.T) {
	for _, status := range []string{StatusSolved, StatusGaveUp, StatusReset} {
		t.Run(status, func(t *testing.T) {
			s := openTestStore(t)

			id, err := s.StartSession("scn")
			if err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			if err := s.FinishSession(id, status, 2); err != nil {
				t.Fatalf("FinishSession: %v", err)
			}

			active, err := s.GetActiveSession()
			if err != nil {
				t.Fatalf("GetActiveSession: %v", err)
			}
			if active != nil {
				t.Fatalf("после завершения ожидался nil, получено %+v", active)
			}
		})
	}
}

func TestFinishSession_RejectsInProgress(t *testing.T) {
	s := openTestStore(t)

	id, err := s.StartSession("scn")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	err = s.FinishSession(id, StatusInProgress, 0)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ожидался ErrInvalidArgument, получено %v", err)
	}

	// Сессия должна остаться активной: отклонённый вызов ничего не записал.
	active, err := s.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil || active.ID != id {
		t.Fatalf("сессия %d должна остаться активной, получено %+v", id, active)
	}
	if active.FinishedAt != nil {
		t.Errorf("FinishedAt = %v, ожидался nil", active.FinishedAt)
	}
}

func TestFinishSession_InvalidArgs(t *testing.T) {
	s := openTestStore(t)

	id, err := s.StartSession("scn")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	tests := []struct {
		name      string
		sessionID int64
		status    string
		hintsUsed int
	}{
		{name: "нулевой id", sessionID: 0, status: StatusSolved},
		{name: "отрицательный id", sessionID: -1, status: StatusSolved},
		{name: "пустой статус", sessionID: id, status: ""},
		{name: "пробелы вместо статуса", sessionID: id, status: "   "},
		{name: "неизвестный статус", sessionID: id, status: "abandoned"},
		{name: "статус в верхнем регистре", sessionID: id, status: "SOLVED"},
		{name: "отрицательные подсказки", sessionID: id, status: StatusSolved, hintsUsed: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := s.FinishSession(tc.sessionID, tc.status, tc.hintsUsed)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("ожидался ErrInvalidArgument, получено %v", err)
			}
		})
	}
}

func TestFinishSession_SessionNotFound(t *testing.T) {
	s := openTestStore(t)

	if err := s.FinishSession(4242, StatusSolved, 0); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("ожидался ErrSessionNotFound, получено %v", err)
	}
}

func TestFinishSession_PersistsFinishedAtAndHints(t *testing.T) {
	s := openTestStore(t)

	id, err := s.StartSession("scn")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	before := time.Now().Add(-time.Second)
	if err := s.FinishSession(id, StatusSolved, 3); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}

	// Публичного геттера по id нет, поэтому читаем напрямую (тест в том же пакете).
	var (
		finishedAt *string
		status     string
		hints      int
	)
	row := s.db.QueryRow(`SELECT finished_at, status, hints_used FROM sessions WHERE id = ?`, id)
	if err := row.Scan(&finishedAt, &status, &hints); err != nil {
		t.Fatalf("чтение сессии: %v", err)
	}
	if finishedAt == nil {
		t.Fatal("finished_at = NULL, ожидалось значение")
	}
	parsed, err := parseTime(*finishedAt)
	if err != nil {
		t.Fatalf("parseTime: %v", err)
	}
	if parsed.Before(before) || parsed.After(time.Now().Add(time.Second)) {
		t.Errorf("finished_at = %v, вне разумного интервала", parsed)
	}
	if status != StatusSolved {
		t.Errorf("status = %q, ожидался %q", status, StatusSolved)
	}
	if hints != 3 {
		t.Errorf("hints_used = %d, ожидалось 3", hints)
	}
}

// --- RecordBestTime / GetBestTime -------------------------------------------

func TestGetBestTime_NoRecord(t *testing.T) {
	s := openTestStore(t)

	best, err := s.GetBestTime("нет-рекорда")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best != nil {
		t.Fatalf("ожидался nil, получено %+v", best)
	}
}

func TestGetBestTime_InvalidArgs(t *testing.T) {
	s := openTestStore(t)

	if _, err := s.GetBestTime(""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ожидался ErrInvalidArgument, получено %v", err)
	}
}

func TestRecordBestTime_Sequence(t *testing.T) {
	s := openTestStore(t)

	// 1. Первый результат -- всегда рекорд.
	improved, err := s.RecordBestTime("scn", 120, 0)
	if err != nil {
		t.Fatalf("RecordBestTime(120): %v", err)
	}
	if !improved {
		t.Fatal("первый результат должен считаться улучшением")
	}

	best, err := s.GetBestTime("scn")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best == nil || best.BestSeconds != 120 || best.HintsUsed != 0 {
		t.Fatalf("рекорд = %+v, ожидалось 120с / 0 подсказок", best)
	}

	// 2. Хуже текущего -- не улучшение, рекорд не меняется.
	improved, err = s.RecordBestTime("scn", 200, 2)
	if err != nil {
		t.Fatalf("RecordBestTime(200): %v", err)
	}
	if improved {
		t.Fatal("результат хуже рекорда не должен считаться улучшением")
	}
	best, err = s.GetBestTime("scn")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best.BestSeconds != 120 || best.HintsUsed != 0 {
		t.Fatalf("рекорд изменился на %+v, ожидалось 120с / 0 подсказок", best)
	}

	// 3. Лучше текущего -- улучшение, поля перезаписаны.
	improved, err = s.RecordBestTime("scn", 90, 1)
	if err != nil {
		t.Fatalf("RecordBestTime(90): %v", err)
	}
	if !improved {
		t.Fatal("результат лучше рекорда должен считаться улучшением")
	}
	best, err = s.GetBestTime("scn")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best.BestSeconds != 90 || best.HintsUsed != 1 {
		t.Fatalf("рекорд = %+v, ожидалось 90с / 1 подсказка", best)
	}
	if best.AchievedAt.IsZero() {
		t.Error("AchievedAt не проставлен")
	}
}

func TestRecordBestTime_EqualIsNotImprovement(t *testing.T) {
	s := openTestStore(t)

	if _, err := s.RecordBestTime("scn", 60, 0); err != nil {
		t.Fatalf("RecordBestTime: %v", err)
	}
	first, err := s.GetBestTime("scn")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}

	improved, err := s.RecordBestTime("scn", 60, 5)
	if err != nil {
		t.Fatalf("RecordBestTime (равное время): %v", err)
	}
	if improved {
		t.Fatal("равное время не должно считаться улучшением")
	}

	second, err := s.GetBestTime("scn")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if second.BestSeconds != 60 || second.HintsUsed != 0 {
		t.Errorf("рекорд = %+v, ожидалось 60с / 0 подсказок", second)
	}
	if !second.AchievedAt.Equal(first.AchievedAt) {
		t.Errorf("AchievedAt изменился (%v -> %v) при равном времени",
			first.AchievedAt, second.AchievedAt)
	}
}

func TestRecordBestTime_InvalidArgs(t *testing.T) {
	s := openTestStore(t)

	tests := []struct {
		name       string
		scenarioID string
		seconds    int
		hintsUsed  int
	}{
		{name: "пустой scenario_id", scenarioID: "", seconds: 10},
		{name: "пробелы в scenario_id", scenarioID: "  ", seconds: 10},
		{name: "отрицательные секунды", scenarioID: "scn", seconds: -1},
		{name: "отрицательные подсказки", scenarioID: "scn", seconds: 10, hintsUsed: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.RecordBestTime(tc.scenarioID, tc.seconds, tc.hintsUsed); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("ожидался ErrInvalidArgument, получено %v", err)
			}
		})
	}
}

// --- персистентность --------------------------------------------------------

func TestPersistence_SurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id, err := s.StartSession("scn-persist")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := s.RecordBestTime("scn-persist", 42, 1); err != nil {
		t.Fatalf("RecordBestTime: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Имитация перезапуска CLI: тот же файл, новый процесс.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("повторный Open: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	active, err := reopened.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active == nil || active.ID != id || active.ScenarioID != "scn-persist" {
		t.Fatalf("активная сессия не пережила переоткрытие: %+v", active)
	}

	best, err := reopened.GetBestTime("scn-persist")
	if err != nil {
		t.Fatalf("GetBestTime: %v", err)
	}
	if best == nil || best.BestSeconds != 42 {
		t.Fatalf("рекорд не пережил переоткрытие: %+v", best)
	}

	// И завершить её можно уже в "новом" процессе.
	if err := reopened.FinishSession(id, StatusSolved, 2); err != nil {
		t.Fatalf("FinishSession после переоткрытия: %v", err)
	}
	active, err = reopened.GetActiveSession()
	if err != nil {
		t.Fatalf("GetActiveSession: %v", err)
	}
	if active != nil {
		t.Fatalf("ожидался nil, получено %+v", active)
	}
}
