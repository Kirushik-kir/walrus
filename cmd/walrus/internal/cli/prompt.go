package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxInputLine ограничивает длину строки ввода: bufio.Scanner по умолчанию
// падает на токенах длиннее 64K, что при копипасте случается.
const maxInputLine = 64 * 1024

// inputLine - одна порция ввода: либо строка, либо терминальная ошибка.
type inputLine struct {
	text string
	err  error
}

// prompter - минимальная обёртка над stdin без внешних библиотек.
// Один Scanner на всё время жизни: пересоздание Scanner на том же reader
// теряет уже прочитанный буфер.
type prompter struct {
	sc  *bufio.Scanner
	out io.Writer
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 4096), maxInputLine)
	return &prompter{sc: sc, out: out}
}

// Ask печатает приглашение и читает одну строку.
func (p *prompter) Ask(question string) (string, error) {
	fmt.Fprint(p.out, question)
	if !p.sc.Scan() {
		if err := p.sc.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return strings.TrimSpace(p.sc.Text()), nil
}

// Confirm - вопрос да/нет. На EOF возвращает значение по умолчанию: в
// неинтерактивном запуске (pipe) это единственное разумное поведение.
func (p *prompter) Confirm(question string, def bool) (bool, error) {
	suffix := " [y/N]: "
	if def {
		suffix = " [Y/n]: "
	}

	answer, err := p.Ask(question + suffix)
	if err != nil {
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(p.out)
			return def, nil
		}
		return false, err
	}
	return yesNo(answer, def), nil
}

// Lines отдаёт строки ввода через канал. Отдельная горутина нужна потому,
// что bufio.Scanner.Scan блокируется на stdin: без неё Ctrl+C во время
// интерактивного цикла не разбудил бы ожидание ввода.
//
// Цена: если вызывающий код уходит, не дочитав канал (например, по ctx.Done),
// горутина остаётся висеть на отправке. Для процесса CLI, который после
// этого завершается, это безвредно.
func (p *prompter) Lines() <-chan inputLine {
	ch := make(chan inputLine)

	go func() {
		defer close(ch)
		for p.sc.Scan() {
			ch <- inputLine{text: strings.TrimSpace(p.sc.Text())}
		}
		if err := p.sc.Err(); err != nil {
			ch <- inputLine{err: err}
			return
		}
		ch <- inputLine{err: io.EOF}
	}()

	return ch
}

// yesNo - чистая функция, покрыта юнит-тестом. Понимает русские ответы:
// в тренажёре для русскоязычного DBA это дешевле, чем объяснять "пиши yes".
func yesNo(answer string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes", "д", "да", "+", "1":
		return true
	case "n", "no", "н", "нет", "-", "0":
		return false
	default:
		return def
	}
}
