package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// Явный --scenarios-dir важнее env и автопоиска.
func TestResolveScenariosDir_Explicit(t *testing.T) {
	t.Setenv("WALRUS_SCENARIOS_DIR", "/from-env")
	if got := resolveScenariosDir("custom"); got != "custom" {
		t.Fatalf("получено %q, ожидалось custom", got)
	}
}

// WALRUS_SCENARIOS_DIR важнее автопоиска.
func TestResolveScenariosDir_Env(t *testing.T) {
	t.Setenv("WALRUS_SCENARIOS_DIR", "/from-env")
	if got := resolveScenariosDir(""); got != "/from-env" {
		t.Fatalf("получено %q, ожидалось /from-env", got)
	}
}

// Приоритет: ./scenarios важнее установленного share-каталога.
func TestFirstExistingDir_PrefersCWD(t *testing.T) {
	base := t.TempDir()
	cwd := filepath.Join(base, "cwd")
	exeDir := filepath.Join(base, "bin")
	share := filepath.Join(base, "share", "walrus", "scenarios")
	for _, dir := range []string{cwd, filepath.Join(exeDir, "scenarios"), share} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	got := firstExistingDir("fallback",
		cwd,
		filepath.Join(exeDir, "scenarios"),
		share,
	)
	if got != cwd {
		t.Fatalf("получено %q, ожидалось %q", got, cwd)
	}
}

// Если ./scenarios нет, берём каталог рядом с бинарником.
func TestFirstExistingDir_BinaryDir(t *testing.T) {
	base := t.TempDir()
	cwd := filepath.Join(base, "cwd")
	exeScenarios := filepath.Join(base, "bin", "scenarios")
	if err := os.MkdirAll(exeScenarios, 0o755); err != nil {
		t.Fatal(err)
	}

	got := firstExistingDir(cwd, exeScenarios, filepath.Join(base, "share"))
	if got != exeScenarios {
		t.Fatalf("получено %q, ожидалось %q", got, exeScenarios)
	}
}

// Если рядом с бинарником пусто, берём <prefix>/share/walrus/scenarios.
func TestFirstExistingDir_ShareDir(t *testing.T) {
	base := t.TempDir()
	cwd := filepath.Join(base, "cwd")
	share := filepath.Join(base, "share", "walrus", "scenarios")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}

	got := firstExistingDir(cwd, filepath.Join(base, "bin", "scenarios"), share)
	if got != share {
		t.Fatalf("получено %q, ожидалось %q", got, share)
	}
}

// Ничего не нашли - возвращаем fallback, чтобы ошибка указывала на ./scenarios.
func TestFirstExistingDir_Fallback(t *testing.T) {
	base := t.TempDir()
	cwd := filepath.Join(base, "cwd")
	got := firstExistingDir(cwd, filepath.Join(base, "bin", "scenarios"))
	if got != cwd {
		t.Fatalf("получено %q, ожидалось %q", got, cwd)
	}
}

// Файл с именем scenarios - не каталог, его игнорируем.
func TestFirstExistingDir_FileIsNotDir(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "scenarios")
	if err := os.WriteFile(file, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := firstExistingDir("fallback", file)
	if got != "fallback" {
		t.Fatalf("получено %q, ожидалось fallback", got)
	}
}
