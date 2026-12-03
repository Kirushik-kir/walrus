package cli

import (
	"errors"
	"fmt"
)

var (
	// ErrScenarioNotFound - сценарий с таким id/title не найден в --scenarios-dir.
	ErrScenarioNotFound = errors.New("scenario not found")
	// ErrNodeNotFound - контейнера нет в карте узлов.
	ErrNodeNotFound = errors.New("node not found")
	// ErrAborted - пользователь отказался продолжать.
	ErrAborted = errors.New("aborted")
	// ErrInvalidScenario - шаг или детектор неизвестного типа.
	ErrInvalidScenario = errors.New("invalid scenario")
)

// contextf оборачивает ошибку-категорию в сообщение с контекстом.
func contextf(kind error, format string, args ...any) error {
	return fmt.Errorf("%w: %s", kind, fmt.Sprintf(format, args...))
}
