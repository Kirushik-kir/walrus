package cli

import (
	"os"
	"path/filepath"
)

// defaultScenariosDir - каталог сценариев относительно текущей директории.
// Он остаётся первым кандидатом: при работе из корня репозитория правки в
// scenarios/ видны без переустановки.
const defaultScenariosDir = "scenarios"

// resolveScenariosDir выбирает каталог сценариев для запуска "из любой
// директории".
//
// Приоритет:
//  1. явный --scenarios-dir (не трогаем: относительный путь считается от CWD);
//  2. WALRUS_SCENARIOS_DIR;
//  3. ./scenarios (разработка из корня репозитория);
//  4. <каталог бинарника>/scenarios (portable-раскладка);
//  5. <каталог бинарника>/../share/walrus/scenarios (make install).
//
// Если ничего не найдено, возвращается ./scenarios: LoadDir покажет обычную
// ошибку с путём, а не молча подставит пустой набор.
func resolveScenariosDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if dir := os.Getenv("WALRUS_SCENARIOS_DIR"); dir != "" {
		return dir
	}
	exe, err := os.Executable()
	if err != nil {
		return defaultScenariosDir
	}
	return firstExistingDir(
		defaultScenariosDir,
		defaultScenariosDir,
		filepath.Join(filepath.Dir(exe), "scenarios"),
		filepath.Join(filepath.Dir(exe), "..", "share", "walrus", "scenarios"),
	)
}

// firstExistingDir возвращает первый существующий каталог, иначе fallback.
// Вынесено отдельно, чтобы проверять приоритеты без os.Executable.
func firstExistingDir(fallback string, candidates ...string) string {
	for _, dir := range candidates {
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			return dir
		}
	}
	return fallback
}
