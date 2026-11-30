// Package store реализует персистентный слой Walrus на SQLite.
//
// Файл БД живёт НА ХОСТЕ ($HOME/.walrus/state.db), а не в контейнере: история
// сессий и рекорды должны переживать `docker compose down -v` лабораторного
// стенда, пересборку образа и переустановку Patroni-кластера.
//
// Драйвер -- modernc.org/sqlite (чистый Go, без cgo): сборка и кросс-компиляция
// CLI под linux/darwin/windows не требуют системного libsqlite3 и C-тулчейна.
//
// Схема создаётся при старте через "CREATE TABLE IF NOT EXISTS": для MVP этого
// достаточно, внешние миграционные инструменты (goose/migrate) избыточны.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Драйвер регистрируется под именем "sqlite".
	_ "modernc.org/sqlite"
)

const (
	// driverName -- имя драйвера, под которым регистрируется modernc.org/sqlite.
	driverName = "sqlite"

	// stateDirName / stateFileName задают путь по умолчанию: $HOME/.walrus/state.db.
	stateDirName  = ".walrus"
	stateFileName = "state.db"

	// timeLayout -- формат хранения timestamp-полей в TEXT: RFC3339 с
	// наносекундами. Однозначен, сортируется лексикографически, читается
	// глазами через sqlite3 CLI.
	timeLayout = time.RFC3339Nano

	// memoryDSN -- DSN in-memory БД (используется в тестах).
	memoryDSN = ":memory:"
)

// Статусы сессии -- значения колонки sessions.status.
const (
	StatusInProgress = "in_progress"
	StatusSolved     = "solved"
	StatusGaveUp     = "gave_up"
	StatusReset      = "reset"
)

// validStatuses -- все допустимые статусы сессии.
var validStatuses = map[string]struct{}{
	StatusInProgress: {},
	StatusSolved:     {},
	StatusGaveUp:     {},
	StatusReset:      {},
}

// finalStatuses -- статусы, допустимые при завершении сессии.
//
// StatusInProgress сюда СОЗНАТЕЛЬНО не входит: "финиш" со статусом "в процессе"
// семантически бессмысленен и почти всегда означает ошибку вызывающего кода
// (перепутанные аргументы, неинициализированная переменная). Молча записать
// такой мусор в историю хуже, чем вернуть ErrInvalidArgument, поэтому
// FinishSession явно отвергает это значение.
var finalStatuses = map[string]struct{}{
	StatusSolved: {},
	StatusGaveUp: {},
	StatusReset:  {},
}

// Ошибки пакета -- для проверки через errors.Is вызывающим кодом.
var (
	// ErrSessionNotFound -- завершение несуществующей сессии.
	ErrSessionNotFound = errors.New("store: сессия не найдена")
	// ErrInvalidArgument -- некорректный аргумент (пустой scenario_id,
	// неизвестный или недопустимый статус, отрицательные счётчики).
	ErrInvalidArgument = errors.New("store: недопустимый аргумент")
	// ErrClosed -- обращение к закрытому хранилищу.
	ErrClosed = errors.New("store: хранилище закрыто")
)

// Session -- одна попытка прохождения сценария. Поля зеркалят колонки sessions.
type Session struct {
	ID         int64
	ScenarioID string
	StartedAt  time.Time
	// FinishedAt == nil означает, что сессия не завершена (прервана: Ctrl-C,
	// закрытый терминал, падение агента). Именно такие записи находит
	// GetActiveSession, чтобы при старте предложить continue/reset.
	FinishedAt *time.Time
	Status     string
	HintsUsed  int
}

// BestTime -- лучший результат по сценарию. Поля зеркалят колонки best_times.
type BestTime struct {
	ScenarioID  string
	BestSeconds int
	AchievedAt  time.Time
	HintsUsed   int
}

// Store -- персистентный слой поверх одного файла SQLite.
//
// Безопасен для последовательного использования из одного процесса (что и есть
// сценарий CLI: один пользователь, одна команда за раз).
type Store struct {
	db   *sql.DB
	path string
}

// schemaStatements -- DDL, применяемый при каждом открытии БД. Идемпотентен.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS sessions (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		scenario_id TEXT      NOT NULL,
		started_at  TIMESTAMP NOT NULL,
		finished_at TIMESTAMP,
		status      TEXT      NOT NULL,
		hints_used  INTEGER   NOT NULL DEFAULT 0
	)`,
	// Ускоряет единственный горячий запрос -- GetActiveSession.
	`CREATE INDEX IF NOT EXISTS sessions_status_finished_idx
		ON sessions (status, finished_at)`,
	`CREATE TABLE IF NOT EXISTS best_times (
		scenario_id  TEXT      PRIMARY KEY,
		best_seconds INTEGER   NOT NULL,
		achieved_at  TIMESTAMP NOT NULL,
		hints_used   INTEGER   NOT NULL
	)`,
}

// Open открывает (при необходимости -- создаёт) БД и применяет схему.
//
// dbPath == "" -- путь по умолчанию $HOME/.walrus/state.db; каталог создаётся
// автоматически. Для тестов можно передать ":memory:" либо путь к временному
// файлу (каталог-родитель тоже будет создан).
func Open(dbPath string) (*Store, error) {
	path, err := resolvePath(dbPath)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open(driverName, path)
	if err != nil {
		return nil, fmt.Errorf("store: открытие %q: %w", path, err)
	}

	// Одно соединение -- сознательно:
	//   1) :memory: существует только внутри одного соединения, иначе схема
	//      "теряется" на следующем запросе из пула;
	//   2) SQLite всё равно сериализует писателей, а параллельных читателей
	//      у CLI нет (один процесс, один пользователь).
	// Поэтому очередь из одного соединения ничего не стоит, но убирает
	// целый класс "мигающих" ошибок.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: подключение к %q: %w", path, err)
	}

	s := &Store{db: db, path: path}
	if err := s.applyPragmas(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// resolvePath вычисляет путь к файлу БД и гарантирует наличие каталога.
func resolvePath(dbPath string) (string, error) {
	path := strings.TrimSpace(dbPath)

	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("store: не удалось определить домашний каталог: %w", err)
		}
		dir := filepath.Join(home, stateDirName)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("store: создание каталога %q: %w", dir, err)
		}
		return filepath.Join(dir, stateFileName), nil
	}

	if isInMemory(path) {
		return path, nil
	}

	// Кастомный путь (tmp-файл в тестах): каталог тоже создаём, но не
	// пытаемся создать "." или корень.
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("store: создание каталога %q: %w", dir, err)
		}
	}
	return path, nil
}

// isInMemory определяет DSN in-memory БД: ":memory:" и file::memory:?mode=memory.
func isInMemory(dsn string) bool {
	lower := strings.ToLower(dsn)
	return lower == memoryDSN ||
		strings.Contains(lower, "mode=memory") ||
		strings.Contains(lower, ":memory:")
}

// applyPragmas выставляет настройки соединения.
func (s *Store) applyPragmas(ctx context.Context) error {
	pragmas := []string{
		// Ждать освобождения блокировки до 5с вместо мгновенного SQLITE_BUSY.
		"PRAGMA busy_timeout = 5000",
		// Внешние ключи -- на будущее (сейчас связей между таблицами нет).
		"PRAGMA foreign_keys = ON",
		// WAL: читатель не блокирует писателя. Для :memory: SQLite вернёт
		// "memory" -- это не ошибка, режим просто не применим.
		"PRAGMA journal_mode = WAL",
		// Меньше fsync на коммит. При жёстком сбое теряется максимум последняя
		// транзакция -- для истории тренажёра это приемлемый компромисс.
		"PRAGMA synchronous = NORMAL",
	}
	for _, stmt := range pragmas {
		// Query, а не Exec: часть PRAGMA возвращает строку (journal_mode),
		// и Exec на таком запросе может ругаться.
		rows, err := s.db.QueryContext(ctx, stmt)
		if err != nil {
			return fmt.Errorf("store: %s: %w", stmt, err)
		}
		_ = rows.Close()
	}
	return nil
}

// migrate применяет DDL. Идемпотентен, безопасен при каждом старте.
func (s *Store) migrate(ctx context.Context) error {
	for _, stmt := range schemaStatements {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: применение схемы: %w", err)
		}
	}
	return nil
}

// Close закрывает БД. Повторный вызов -- no-op (возвращает nil).
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	if err != nil {
		return fmt.Errorf("store: закрытие %q: %w", s.path, err)
	}
	return nil
}

// Path возвращает путь к файлу БД (для логов и диагностики).
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// dbHandle возвращает соединение либо ErrClosed.
func (s *Store) dbHandle() (*sql.DB, error) {
	if s == nil || s.db == nil {
		return nil, ErrClosed
	}
	return s.db, nil
}

// StartSession создаёт новую сессию в статусе in_progress и возвращает её id.
func (s *Store) StartSession(scenarioID string) (int64, error) {
	scenarioID = strings.TrimSpace(scenarioID)
	if scenarioID == "" {
		return 0, fmt.Errorf("%w: пустой scenario_id", ErrInvalidArgument)
	}
	db, err := s.dbHandle()
	if err != nil {
		return 0, err
	}

	res, err := db.ExecContext(context.Background(),
		`INSERT INTO sessions (scenario_id, started_at, finished_at, status, hints_used)
		 VALUES (?, ?, NULL, ?, 0)`,
		scenarioID, formatTime(time.Now()), StatusInProgress)
	if err != nil {
		return 0, fmt.Errorf("store: старт сессии %q: %w", scenarioID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: старт сессии %q: LastInsertId: %w", scenarioID, err)
	}
	return id, nil
}

// FinishSession завершает сессию: проставляет finished_at, финальный статус и
// число использованных подсказок.
//
// Допустимые статусы: solved, gave_up, reset. Статус in_progress отвергается
// с ErrInvalidArgument -- "завершить сессию, оставшись в процессе" не имеет
// смысла, а запись такого значения в историю сделала бы GetActiveSession
// недостоверным (она фильтрует по status = in_progress AND finished_at IS NULL,
// и подобная запись была бы "активной вечно").
func (s *Store) FinishSession(sessionID int64, status string, hintsUsed int) error {
	if sessionID <= 0 {
		return fmt.Errorf("%w: session_id должен быть > 0, получено %d", ErrInvalidArgument, sessionID)
	}
	status = strings.TrimSpace(status)
	if status == StatusInProgress {
		return fmt.Errorf("%w: статус %q недопустим при завершении сессии (ожидается %q, %q или %q)",
			ErrInvalidArgument, StatusInProgress, StatusSolved, StatusGaveUp, StatusReset)
	}
	if _, ok := finalStatuses[status]; !ok {
		return fmt.Errorf("%w: неизвестный статус %q (допустимо при завершении: %q, %q, %q)",
			ErrInvalidArgument, status, StatusSolved, StatusGaveUp, StatusReset)
	}
	if hintsUsed < 0 {
		return fmt.Errorf("%w: hints_used не может быть отрицательным, получено %d", ErrInvalidArgument, hintsUsed)
	}
	db, err := s.dbHandle()
	if err != nil {
		return err
	}

	res, err := db.ExecContext(context.Background(),
		`UPDATE sessions
		    SET finished_at = ?, status = ?, hints_used = ?
		  WHERE id = ?`,
		formatTime(time.Now()), status, hintsUsed, sessionID)
	if err != nil {
		return fmt.Errorf("store: завершение сессии id=%d: %w", sessionID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: завершение сессии id=%d: RowsAffected: %w", sessionID, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d", ErrSessionNotFound, sessionID)
	}
	return nil
}

// GetActiveSession возвращает незавершённую сессию (status = in_progress и
// finished_at IS NULL) либо nil, nil, если такой нет.
//
// Вызывается из cmd/ при старте агента: если сессия нашлась -- предложить
// пользователю продолжить её или сбросить (reset); решение принимает CLI,
// store лишь отдаёт факт.
func (s *Store) GetActiveSession() (*Session, error) {
	db, err := s.dbHandle()
	if err != nil {
		return nil, err
	}

	row := db.QueryRowContext(context.Background(),
		`SELECT `+sessionColumns+`
		   FROM sessions
		  WHERE status = ? AND finished_at IS NULL
		  ORDER BY started_at DESC, id DESC
		  LIMIT 1`, StatusInProgress)

	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: активная сессия: %w", err)
	}
	return session, nil
}

// RecordBestTime записывает результат сценария, если он лучше текущего рекорда.
//
// Возвращает improved = true, если рекорд действительно обновлён (в том числе
// при первом результате по сценарию). Равное время улучшением НЕ считается:
// иначе повторный проход перезаписывал бы дату достижения без причины.
//
// Реализовано одним UPSERT'ом: предварительный SELECT + INSERT/UPDATE дал бы
// гонку между двумя записями и лишний round-trip.
func (s *Store) RecordBestTime(scenarioID string, seconds int, hintsUsed int) (bool, error) {
	scenarioID = strings.TrimSpace(scenarioID)
	if scenarioID == "" {
		return false, fmt.Errorf("%w: пустой scenario_id", ErrInvalidArgument)
	}
	if seconds < 0 {
		return false, fmt.Errorf("%w: seconds не может быть отрицательным, получено %d", ErrInvalidArgument, seconds)
	}
	if hintsUsed < 0 {
		return false, fmt.Errorf("%w: hints_used не может быть отрицательным, получено %d", ErrInvalidArgument, hintsUsed)
	}
	db, err := s.dbHandle()
	if err != nil {
		return false, err
	}

	res, err := db.ExecContext(context.Background(),
		`INSERT INTO best_times (scenario_id, best_seconds, achieved_at, hints_used)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (scenario_id) DO UPDATE
		    SET best_seconds = excluded.best_seconds,
		        achieved_at  = excluded.achieved_at,
		        hints_used   = excluded.hints_used
		  WHERE excluded.best_seconds < best_times.best_seconds`,
		scenarioID, seconds, formatTime(time.Now()), hintsUsed)
	if err != nil {
		return false, fmt.Errorf("store: рекорд %q: %w", scenarioID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: рекорд %q: RowsAffected: %w", scenarioID, err)
	}
	// 1 -- вставили первую запись или обновили лучшую; 0 -- WHERE не пропустил.
	return n > 0, nil
}

// GetBestTime возвращает рекорд по сценарию либо nil, nil, если его нет.
func (s *Store) GetBestTime(scenarioID string) (*BestTime, error) {
	scenarioID = strings.TrimSpace(scenarioID)
	if scenarioID == "" {
		return nil, fmt.Errorf("%w: пустой scenario_id", ErrInvalidArgument)
	}
	db, err := s.dbHandle()
	if err != nil {
		return nil, err
	}

	row := db.QueryRowContext(context.Background(),
		`SELECT `+bestTimeColumns+` FROM best_times WHERE scenario_id = ?`, scenarioID)

	best, err := scanBestTime(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: рекорд %q: %w", scenarioID, err)
	}
	return best, nil
}

// --- низкоуровневые помощники ------------------------------------------------

const (
	sessionColumns  = `id, scenario_id, started_at, finished_at, status, hints_used`
	bestTimeColumns = `scenario_id, best_seconds, achieved_at, hints_used`
)

// rowScanner -- общий интерфейс *sql.Row и *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// formatTime переводит время в строку для хранения (всегда UTC).
func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// parseTime разбирает значение из БД. Основной формат -- RFC3339Nano; остальные
// добавлены, чтобы не падать на значениях, записанных вручную через sqlite3 CLI.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(timeLayout, s); err == nil {
		return t.UTC(), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("store: не удалось разобрать время %q", s)
}

// scanSession читает одну строку sessions.
func scanSession(row rowScanner) (*Session, error) {
	var (
		session    Session
		startedAt  string
		finishedAt sql.NullString
	)
	if err := row.Scan(&session.ID, &session.ScenarioID, &startedAt, &finishedAt,
		&session.Status, &session.HintsUsed); err != nil {
		return nil, err
	}
	t, err := parseTime(startedAt)
	if err != nil {
		return nil, err
	}
	session.StartedAt = t
	if finishedAt.Valid {
		ft, err := parseTime(finishedAt.String)
		if err != nil {
			return nil, err
		}
		session.FinishedAt = &ft
	}
	return &session, nil
}

// scanBestTime читает одну строку best_times.
func scanBestTime(row rowScanner) (*BestTime, error) {
	var (
		best       BestTime
		achievedAt string
	)
	if err := row.Scan(&best.ScenarioID, &best.BestSeconds, &achievedAt,
		&best.HintsUsed); err != nil {
		return nil, err
	}
	t, err := parseTime(achievedAt)
	if err != nil {
		return nil, err
	}
	best.AchievedAt = t
	return &best, nil
}
