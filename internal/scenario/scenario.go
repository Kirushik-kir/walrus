package scenario

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	ErrDuplicateID    = errors.New("scenario: повторяющийся id сценария")
	ErrDuplicateTitle = errors.New("scenario: повторяющееся title сценария")
	ErrFileNotFound   = errors.New("scenario: файл не найден")
	ErrValidation     = errors.New("scenario: ошибка валидации")
)

const (
	StepTypeShell = "shell"
	StepTypeSQL   = "sql"

	DetectTypeSQL = "sql"

	TargetPrimary = "primary"
	TargetReplica = "replica"
)

type Scenario struct {
	// ID - стабильный числовой идентификатор для запуска и отображения.
	// Номера существующих сценариев не меняются. Новый сценарий занимает
	// минимальный свободный номер (дырку после удаления), а когда дырок нет -
	// получает max(id)+1.
	ID int `yaml:"id"`
	// Title - короткое уникальное имя сценария (бывший строковый id).
	// По нему тоже можно запускать: walrus run replication-lag.
	Title string `yaml:"title"`
	// Description - человекочитаемое описание (бывший title).
	Description string   `yaml:"description"`
	Inject      []Step   `yaml:"inject"`
	Detect      []Detect `yaml:"detect"`
	Hints       []string `yaml:"hints"`
	Resolve     []Step   `yaml:"resolve"`
}

// StorageKey - ключ сессий и рекордов в SQLite. Это Title, а не ID:
// числовой номер удалённого сценария может достаться новому, и тот унаследовал
// бы чужие рекорды. Title совпадает с прежним строковым id, поэтому история,
// записанная до перехода на числовые id, продолжает находиться.
func (s *Scenario) StorageKey() string {
	return s.Title
}

type Step struct {
	Type   string `yaml:"type"`
	Target string `yaml:"target"`
	Cmd    string `yaml:"cmd,omitempty"`
	Query  string `yaml:"query,omitempty"`
}

type Detect struct {
	Type         string        `yaml:"type"`
	Target       string        `yaml:"target"`
	Query        string        `yaml:"query"`
	Expect       *string       `yaml:"expect,omitempty"`
	ExpectNot    *string       `yaml:"expect_not,omitempty"`
	PollInterval time.Duration `yaml:"poll_interval"`
	Timeout      time.Duration `yaml:"timeout,omitempty"`
}

func (d *Detect) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("detect: ожидался словарь, получено %q", value.Value)
	}

	var out Detect
	seen := make(map[string]struct{}, len(value.Content)/2)

	for i := 0; i+1 < len(value.Content); i += 2 {
		keyNode, valNode := value.Content[i], value.Content[i+1]
		key := keyNode.Value

		if _, dup := seen[key]; dup {
			return fmt.Errorf("detect: ключ %q указан дважды (строка %d)", key, keyNode.Line)
		}
		seen[key] = struct{}{}

		switch key {
		case "type":
			out.Type = strings.TrimSpace(valNode.Value)
		case "target":
			out.Target = strings.TrimSpace(valNode.Value)
		case "query":
			out.Query = valNode.Value
		case "expect":
			v, err := scalarOrNil(valNode, key)
			if err != nil {
				return err
			}
			out.Expect = v
		case "expect_not":
			v, err := scalarOrNil(valNode, key)
			if err != nil {
				return err
			}
			out.ExpectNot = v
		case "poll_interval":
			dur, err := durationNode(valNode, key)
			if err != nil {
				return err
			}
			out.PollInterval = dur
		case "timeout":
			dur, err := durationNode(valNode, key)
			if err != nil {
				return err
			}
			out.Timeout = dur
		default:
			return fmt.Errorf(
				"detect: неизвестный ключ %q (допустимо: type, target, query, expect, expect_not, poll_interval, timeout)",
				key,
			)
		}
	}

	*d = out
	return nil
}

func scalarOrNil(n *yaml.Node, key string) (*string, error) {
	if n.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("detect.%s: ожидалось скалярное значение", key)
	}
	if n.Tag == "!!null" {
		return nil, nil
	}
	v := n.Value
	return &v, nil
}

func durationNode(n *yaml.Node, key string) (time.Duration, error) {
	if n.Kind != yaml.ScalarNode {
		return 0, fmt.Errorf("detect.%s: ожидалась строка с единицами измерения, например \"2s\"", key)
	}
	if n.Tag == "!!null" {
		return 0, nil
	}
	if n.Tag != "!!str" {
		return 0, fmt.Errorf(
			"detect.%s: значение %q записано без единиц измерения -- используйте строку, например \"2s\" или \"500ms\"",
			key, n.Value,
		)
	}
	d, err := time.ParseDuration(n.Value)
	if err != nil {
		return 0, fmt.Errorf("detect.%s: не удалось разобрать %q: %w", key, n.Value, err)
	}
	return d, nil
}

func Load(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s: %w", ErrFileNotFound, path, err)
		}
		return nil, fmt.Errorf("scenario: чтение %s: %w", path, err)
	}

	sc, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := sc.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return sc, nil
}

func decode(data []byte) (*Scenario, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var sc Scenario
	if err := dec.Decode(&sc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: разбор YAML: файл пуст", ErrValidation)
		}
		return nil, fmt.Errorf("%w: разбор YAML: %w", ErrValidation, err)
	}

	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return nil, fmt.Errorf(
			"%w: в файле больше одного YAML-документа, ожидается ровно один (лишний разделитель в начале строки?)",
			ErrValidation,
		)
	case errors.Is(err, io.EOF):
	default:
		return nil, fmt.Errorf("%w: разбор YAML: %w", ErrValidation, err)
	}

	return &sc, nil
}

func LoadDir(dirPath string) ([]*Scenario, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: каталог %s: %w", ErrFileNotFound, dirPath, err)
		}
		return nil, fmt.Errorf("scenario: чтение каталога %s: %w", dirPath, err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		switch strings.ToLower(filepath.Ext(name)) {
		case ".yaml", ".yml":
			names = append(names, name)
		}
	}
	sort.Strings(names)

	out := make([]*Scenario, 0, len(names))
	byID := make(map[int]string, len(names))
	byTitle := make(map[string]string, len(names))
	var errs []error

	for _, name := range names {
		full := filepath.Join(dirPath, name)

		sc, err := Load(full)
		if err != nil {
			errs = append(errs, err)
			continue
		}

		if prev, dup := byID[sc.ID]; dup {
			errs = append(errs, fmt.Errorf(
				"%w: id %d встречается в %s и в %s", ErrDuplicateID, sc.ID, prev, full,
			))
			continue
		}
		if prev, dup := byTitle[sc.Title]; dup {
			errs = append(errs, fmt.Errorf(
				"%w: title %q встречается в %s и в %s", ErrDuplicateTitle, sc.Title, prev, full,
			))
			continue
		}
		byID[sc.ID] = full
		byTitle[sc.Title] = full
		out = append(out, sc)
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	// Список и запуск по id должны идти по возрастанию номера, а не по
	// алфавиту имён файлов. Пропуски (удалённые сценарии) сохраняются.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Scenario) Validate() error {
	if s == nil {
		return fmt.Errorf("%w: сценарий отсутствует", ErrValidation)
	}

	var errs []error

	if s.ID <= 0 {
		errs = append(errs, fmt.Errorf(
			"id: должен быть положительным целым числом (1, 2, 3, ...), получено %d", s.ID,
		))
	}
	if strings.TrimSpace(s.Title) == "" {
		errs = append(errs, errors.New("title: обязательное поле не заполнено"))
	}
	if strings.TrimSpace(s.Description) == "" {
		errs = append(errs, errors.New("description: обязательное поле не заполнено"))
	}
	if len(s.Inject) == 0 {
		errs = append(errs, errors.New("inject: нужен хотя бы один шаг"))
	}
	if len(s.Detect) == 0 {
		errs = append(errs, errors.New("detect: нужно хотя бы одно условие"))
	}

	for i, st := range s.Inject {
		errs = append(errs, validateStep(fmt.Sprintf("inject[%d]", i), st)...)
	}
	for i, st := range s.Resolve {
		errs = append(errs, validateStep(fmt.Sprintf("resolve[%d]", i), st)...)
	}
	for i, d := range s.Detect {
		errs = append(errs, d.validate(fmt.Sprintf("detect[%d]", i))...)
	}

	if len(errs) == 0 {
		return nil
	}
	return errors.Join(append([]error{ErrValidation}, errs...)...)
}

func validateStep(prefix string, st Step) []error {
	var errs []error

	if strings.TrimSpace(st.Target) == "" {
		errs = append(errs, fmt.Errorf("%s.target: обязательное поле не заполнено", prefix))
	}

	switch strings.TrimSpace(st.Type) {
	case StepTypeShell:
		if strings.TrimSpace(st.Cmd) == "" {
			errs = append(errs, fmt.Errorf("%s.cmd: обязателен для type=%s", prefix, StepTypeShell))
		}
		if strings.TrimSpace(st.Query) != "" {
			errs = append(errs, fmt.Errorf("%s.query: недопустим для type=%s", prefix, StepTypeShell))
		}
	case StepTypeSQL:
		if strings.TrimSpace(st.Query) == "" {
			errs = append(errs, fmt.Errorf("%s.query: обязателен для type=%s", prefix, StepTypeSQL))
		}
		if strings.TrimSpace(st.Cmd) != "" {
			errs = append(errs, fmt.Errorf("%s.cmd: недопустим для type=%s", prefix, StepTypeSQL))
		}
	case "":
		errs = append(errs, fmt.Errorf("%s.type: обязательное поле не заполнено", prefix))
	default:
		errs = append(errs, fmt.Errorf(
			"%s.type: неизвестное значение %q (допустимо: %s, %s)",
			prefix, st.Type, StepTypeShell, StepTypeSQL,
		))
	}

	return errs
}

func (d Detect) validate(prefix string) []error {
	var errs []error

	switch strings.TrimSpace(d.Type) {
	case DetectTypeSQL:
	case "":
		errs = append(errs, fmt.Errorf("%s.type: обязательное поле не заполнено", prefix))
	default:
		errs = append(errs, fmt.Errorf(
			"%s.type: неизвестное значение %q (пока поддерживается только %s)",
			prefix, d.Type, DetectTypeSQL,
		))
	}

	if strings.TrimSpace(d.Target) == "" {
		errs = append(errs, fmt.Errorf("%s.target: обязательное поле не заполнено", prefix))
	}
	if strings.TrimSpace(d.Query) == "" {
		errs = append(errs, fmt.Errorf("%s.query: обязательное поле не заполнено", prefix))
	}

	switch {
	case d.Expect == nil && d.ExpectNot == nil:
		errs = append(errs, fmt.Errorf(
			"%s: нужно задать ровно одно из полей expect / expect_not, задано ни одного", prefix,
		))
	case d.Expect != nil && d.ExpectNot != nil:
		errs = append(errs, fmt.Errorf(
			"%s: поля expect и expect_not взаимоисключающие, заданы оба", prefix,
		))
	}

	if d.PollInterval <= 0 {
		errs = append(errs, fmt.Errorf("%s.poll_interval: обязателен и должен быть больше нуля", prefix))
	}
	if d.Timeout < 0 {
		errs = append(errs, fmt.Errorf("%s.timeout: не может быть отрицательным", prefix))
	}

	return errs
}

func (s *Scenario) Matches(d Detect, value string) bool {
	if d.Expect != nil && value == *d.Expect {
		return true
	}
	if d.ExpectNot != nil && value != *d.ExpectNot {
		return true
	}
	return false
}
