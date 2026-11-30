package cli

import "errors"

// Sentinel-ошибки CLI. Нужны, чтобы вызывающий код и тесты могли
// различать причины через errors.Is, не разбирая текст сообщения.
var (
	// ErrUnknownNode - имя контейнера отсутствует в таблице узлов стенда.
	ErrUnknownNode = errors.New("неизвестный узел стенда")

	// ErrUnknownRole - запрошена роль, отличная от primary/replica.
	ErrUnknownRole = errors.New("неизвестная роль узла")

	// ErrNoNodes - пустая таблица узлов (конфигурационная ошибка).
	ErrNoNodes = errors.New("список узлов стенда пуст")

	// ErrNoPrimary - ни один узел не ответил pg_is_in_recovery() = false.
	ErrNoPrimary = errors.New("primary не найден")

	// ErrNoReplica - ни один узел не ответил pg_is_in_recovery() = true.
	ErrNoReplica = errors.New("реплика не найдена")

	// ErrUnexpectedValue - драйвер вернул значение, которое не удалось
	// интерпретировать (например, pg_is_in_recovery() вернул NULL).
	ErrUnexpectedValue = errors.New("неожиданное значение из БД")

	// ErrUnsupportedType - шаг или детект с типом, который CLI не умеет.
	ErrUnsupportedType = errors.New("неподдерживаемый тип шага или детекта")

	// ErrStepFailed - шаг сценария завершился неуспешно. Обязательно
	// используется вместе с docker.ErrNoRows: отсутствие строк в SQL-шаге
	// ошибкой не считается.
	ErrStepFailed = errors.New("шаг сценария завершился ошибкой")

	// ErrScenarioNotFound - файл сценария не найден по id.
	ErrScenarioNotFound = errors.New("сценарий не найден")

	// ErrActiveSession - есть незавершённая сессия, которую пользователь
	// отказался закрывать.
	ErrActiveSession = errors.New("есть незавершённая сессия")

	// ErrComposeFailed - docker compose завершился с ненулевым кодом.
	ErrComposeFailed = errors.New("docker compose завершился ошибкой")
)

// solverAction - разобранная команда интерактивного цикла.
type solverAction int

const (
	actionHint solverAction = iota + 1
	actionDone
	actionGiveUp
)
